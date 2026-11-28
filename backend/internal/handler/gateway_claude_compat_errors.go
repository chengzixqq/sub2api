package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func isClaudeCompatUpstream(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.Context().Value(ctxkey.Platform) == service.PlatformAnthropic
}

// claudeCompatFailoverResponse applies Messages rules to classified rate limits.
func (h *GatewayHandler) claudeCompatFailoverResponse(c *gin.Context, failure *service.UpstreamFailoverError, defaultType, defaultMessage string) (status int, errType, message string, matched bool) {
	upstreamMessage := service.SanitizeUpstreamErrorMessageForContext(c, service.ExtractUpstreamErrorMessage(failure.ResponseBody))
	service.SetOpsUpstreamError(c, failure.ObservedStatusCode(), upstreamMessage, "")
	status, errType, message = failure.StatusCode, defaultType, defaultMessage
	if !failure.SemanticError && failure.Reason == "" && !failure.ShouldRetryNextAccount() && status != http.StatusTooManyRequests {
		// The compatibility forwarders historically returned these HTTP errors directly.
		return status, errType, service.SanitizeUpstreamErrorMessage(strings.TrimSpace(upstreamMessage)), false
	}
	if failure.Reason == service.GatewayFailureReasonStreamReadError {
		status, message = 502, upstreamMessage
		if c.GetBool(opsStreamKey) {
			errType = gjson.GetBytes(failure.ResponseBody, "error.type").String()
		}
	}
	if failure.StreamErrorAfterOutput {
		errType, message = service.AnthropicCompatStreamErrorFields(string(failure.ResponseBody))
	} else if failure.SemanticError && status < 500 && status != 401 && status != 403 && status != 429 {
		message = upstreamMessage
	}
	if h.errorPassthroughService != nil && failure.StatusCode == http.StatusTooManyRequests {
		if rule := h.errorPassthroughService.MatchRule(service.PlatformAnthropic, failure.StatusCode, failure.ResponseBody); rule != nil {
			matched = true
			status, errType, message = failure.StatusCode, "upstream_error", upstreamMessage
			if !rule.PassthroughCode && rule.ResponseCode != nil {
				status = *rule.ResponseCode
			}
			if !rule.PassthroughBody && rule.CustomMessage != nil {
				message = *rule.CustomMessage
			}
			if rule.SkipMonitoring {
				c.Set(service.OpsSkipPassthroughKey, true)
			}
		}
	}
	message = service.SanitizeUpstreamErrorMessageForContext(c, message)
	return status, errType, message, matched
}

func writeClaudeCompatCCStreamError(c *gin.Context, status int, errType, message string) {
	service.MarkOpsStreamError(c, errType, message, status)
	service.MarkResponseCommitted(c)
	payload, _ := json.Marshal(gin.H{"error": gin.H{"type": errType, "message": message}})
	if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", payload); err != nil {
		_ = c.Error(err)
		return
	}
	c.Writer.Flush()
}
