package handler

import (
	"context"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"net/http"
	"strings"
)

// applyMessagesFallbackBillingContext keeps upstream features, pricing
// preflight, and both settlement paths on the same fallback group snapshot.
func (h *GatewayHandler) applyMessagesFallbackBillingContext(c *gin.Context, guard *billingSettlementGuard, parsedReq *service.ParsedRequest, apiKey *service.APIKey, reqModel string, body []byte) service.ChannelMappingResult {
	c.Set(string(middleware2.ContextKeyAPIKey), apiKey)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Group, apiKey.Group))
	parsedReq.GroupID = apiKey.GroupID
	mapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, reqModel)
	guard.deps.sink = h.claudeFailureSink(c, apiKey, nil, reqModel, mapping, body)
	return mapping
}

func hasNativeStreamTerminalError(c *gin.Context, failure *service.UpstreamFailoverError) bool {
	if failure.ClientStatusCode == 0 {
		return false
	}
	switch failure.Reason {
	case service.GatewayFailureReasonStreamReadError:
		return c.Writer.Written()
	case "response_too_large", "invalid_upstream_sse", "stream_timeout":
		return true
	default:
		return false
	}
}

func writeNativeStreamTerminalError(c *gin.Context, failure *service.UpstreamFailoverError) bool {
	if !hasNativeStreamTerminalError(c, failure) {
		return false
	}
	reason := string(failure.Reason)

	const opsType = "upstream_error"
	const opsMessage = "Upstream request failed"
	service.SetOpsUpstreamError(c, http.StatusBadGateway, opsMessage, reason)
	c.Set(opsNativeStreamTerminalKey, true)
	c.Set(service.OpsTerminalStreamReasonKey, reason)
	c.Set(service.OpsAnthropicErrorMessageKey, opsMessage)
	service.PreserveOpsErrorResponse(c, service.AnthropicErrorWithRequestID(reason, failure.ClientMessage, ""), "event: error\ndata: ")

	// The legacy terminal event could be the first frame of the stream.
	if !c.Writer.Written() {
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
	}
	wireType := service.MessagesErrorType(c, failure.ClientStatusCode, opsType)
	service.WriteAnthropicError(c, http.StatusBadGateway, opsType, wireType, "", failure.ClientMessage, service.FilledAnthropicRequestID(c), true)
	return true
}

// handleLocalStreamingAwareError normalizes only locally generated failures.
func (h *GatewayHandler) handleLocalStreamingAwareError(c *gin.Context, status int, errType, message string, streamStarted bool) {
	h.handleStreamingAwareError(c, status, errType, message, streamStarted)
}

// Only an explicit, case-sensitive "event: error" used the native semantic
// failover path. Payload-only errors and passthrough stream errors were
// ordinary forward failures.
func messagesFailoverWasForwardError(account *service.Account, stream bool, failure *service.UpstreamFailoverError) bool {
	if !stream || account.Platform != service.PlatformAnthropic || account.IsBedrock() {
		return false
	}
	if failure.SemanticError {
		return account.IsAnthropicAPIKeyPassthroughEnabled() || failure.NativeMessagesEventName != "error"
	}
	// Native transport failures carry the former terminal response when one existed.
	return failure.ClientStatusCode != 0
}

// Preserve the source of the terminal response in forward_failed even when
// the handler now renders it after retry and rule selection.
func messagesStreamErrorFromForward(c *gin.Context, account *service.Account, failure *service.UpstreamFailoverError, beforeForward int) bool {
	if !account.IsAnthropicAPIKeyPassthroughEnabled() {
		return hasNativeStreamTerminalError(c, failure)
	}
	if failure.PassthroughStreamHadErrorEvent() {
		return true
	}
	contentType := strings.ToLower(strings.TrimSpace(failure.ResponseHeaders.Get("Content-Type")))
	if contentType == "" || strings.Contains(contentType, "text/event-stream") {
		return false
	}
	// Passthrough used to relay plain bodies and flush their headers at EOF.
	return failure.SemanticError || (failure.Reason == "missing_terminal" && (beforeForward < 0 || c.Writer.Size() > beforeForward))
}

// Buffered compatibility errors, deterministic HTTP rejections and transport
// failures used to be returned as ordinary errors. Streaming semantic errors
// and retryable HTTP responses already had their own failover diagnostics.
func shouldLogCompatFailover(account *service.Account, stream bool, failure *service.UpstreamFailoverError) bool {
	if account.Platform != service.PlatformAnthropic {
		return false
	}
	if failure.SemanticError {
		return !stream
	}
	return failure.Reason == service.GatewayFailureReasonStreamReadError || !failure.ShouldRetryNextAccount()
}

func logMessagesForwardFailure(c *gin.Context, reqLog *zap.Logger, account *service.Account, err error, wroteFallback, upstreamErrorAlreadyCommunicated bool) {
	forwardFailedFields := []zap.Field{
		zap.Int64("account_id", account.ID),
		zap.String("account_name", account.Name),
		zap.String("account_platform", account.Platform),
		zap.Bool("fallback_error_response_written", wroteFallback),
		zap.Bool("upstream_error_response_already_written", upstreamErrorAlreadyCommunicated),
		zap.String("error", service.SanitizeUpstreamErrorMessageForContext(c, err.Error())),
	}
	if account.Proxy != nil {
		forwardFailedFields = append(forwardFailedFields,
			zap.Int64("proxy_id", account.Proxy.ID),
			zap.String("proxy_name", account.Proxy.Name),
			zap.String("proxy_host", account.Proxy.Host),
			zap.Int("proxy_port", account.Proxy.Port),
		)
	} else if account.ProxyID != nil {
		forwardFailedFields = append(forwardFailedFields, zap.Int64p("proxy_id", account.ProxyID))
	}
	reqLog.Error("gateway.forward_failed", forwardFailedFields...)
}

func (h *GatewayHandler) writeClaudeError(c *gin.Context, status int, errType, code, message string, stream bool) {
	prefix := ""
	if stream {
		prefix = "data: "
	}
	originalMessage := service.OpsOriginalErrorMessage(c, message)
	payload := service.OpsClaudeErrorPayload(errType, code, originalMessage)
	if stream {
		payload = service.AnthropicErrorWithCodeAndRequestID(errType, code, originalMessage, "")
	}
	service.PreserveOpsErrorResponse(c, payload, prefix)
	id := h.settingService.FillClaudeHandlerErrorID(c)
	service.WriteAnthropicError(c, status, errType, middleware2.AnthropicErrorType(status), code, message, id, stream)
}

// billingErrorDetailsForRequest adapts shared billing errors at the protocol
// boundary. Keep service messages and non-Anthropic responses unchanged.
func billingErrorDetailsForRequest(c *gin.Context, err error) (status int, code, message string, retryAfter int) {
	status, code, message, retryAfter = billingErrorDetails(err)
	if !middleware2.UsesAnthropicGatewayErrors(c) {
		return
	}
	c.Set(service.OpsAnthropicErrorMessageKey, message)
	switch {
	case errors.Is(err, service.ErrAPIKeyRateLimit5hExceeded):
		message = "API key 5-hour rate limit exceeded"
	case errors.Is(err, service.ErrAPIKeyRateLimit1dExceeded):
		message = "API key daily rate limit exceeded"
	case errors.Is(err, service.ErrAPIKeyRateLimit7dExceeded):
		message = "API key 7-day rate limit exceeded"
	case errors.Is(err, service.ErrAPIKeyQuotaExhausted):
		message = "API key quota has been exhausted"
	case errors.Is(err, service.ErrAPIKeyExpired):
		message = "API key has expired"
	}
	return
}
