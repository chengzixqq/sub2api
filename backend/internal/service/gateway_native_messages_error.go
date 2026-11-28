package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const nativeMessagesMissingTerminalReason GatewayFailureReason = "missing_terminal"

var errNativeMessagesMissingTerminal = errors.New("stream usage incomplete: missing terminal event")

func nativeMessagesErrorBody(body []byte) bool {
	if !json.Valid(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() || !root.Get("error").IsObject() {
		return false
	}
	typeField := root.Get("type")
	return typeField.String() == "error" || typeField.String() == "" && root.Get("error.type").String() == "rate_limit_error"
}

func (s *GatewayService) mergeNativeMessagesErrorUsage(data string, usage *ClaudeUsage) {
	var event map[string]any
	if usage == nil || json.Unmarshal([]byte(data), &event) != nil || event == nil {
		return
	}
	message, _ := event["message"].(map[string]any)
	errorObject, _ := event["error"].(map[string]any)
	// Preserve event-level iteration markers while each usage object is
	// observed exactly once below.
	markerEvent := make(map[string]any, len(event))
	for key, value := range event {
		if key != "usage" {
			markerEvent[key] = value
		}
	}
	if message != nil {
		markerMessage := make(map[string]any, len(message))
		for key, value := range message {
			if key != "usage" {
				markerMessage[key] = value
			}
		}
		markerEvent["message"] = markerMessage
	}
	explicitInput := usage.promptExplicitInputTokens
	priorInput := usage.InputTokens
	if !usage.promptTotalPresent && !usage.promptInputMayBeTotal {
		explicitInput = max(explicitInput, usage.InputTokens)
	}
	promptTotal := 0
	hasPromptTotal := usage.promptTotalPresent
	if hasPromptTotal {
		promptTotal = usage.promptTotalTokens
	}
	var incomingInput, cacheMiss int
	hasCacheMiss := false
	for _, node := range []any{event["usage"], message["usage"], errorObject["usage"]} {
		usageObject, ok := node.(map[string]any)
		if !ok {
			continue
		}
		previous := *usage
		wrapped := map[string]any{"type": "message_delta", "usage": usageObject}
		if raw, err := json.Marshal(wrapped); err == nil {
			observeClaudeIterationEvent(string(raw), usage)
		}
		patch := s.extractSSEUsagePatch(wrapped)
		if patch != nil {
			patch.eventType = ""
			if patch.hasInputTokens {
				incomingInput = max(incomingInput, patch.inputTokens)
			}
			if patch.promptTokens > 0 {
				promptTotal = max(promptTotal, patch.promptTokens)
				hasPromptTotal = true
			}
			if patch.promptCacheMissTokens != nil {
				cacheMiss = max(cacheMiss, *patch.promptCacheMissTokens)
				hasCacheMiss = true
			}
		}
		mergeSSEUsagePatch(usage, patch)
		usage.OutputTokens = max(previous.OutputTokens, usage.OutputTokens)
		usage.CacheReadInputTokens = max(previous.CacheReadInputTokens, usage.CacheReadInputTokens)
		usage.CacheCreation5mTokens = max(previous.CacheCreation5mTokens, usage.CacheCreation5mTokens)
		usage.CacheCreation1hTokens = max(previous.CacheCreation1hTokens, usage.CacheCreation1hTokens)
		if !previous.cacheCreationInputTokensFromDetails && previous.CacheCreationInputTokens > 0 && previous.CacheCreationInputTokens > usage.CacheCreationInputTokens {
			usage.CacheCreationInputTokens = previous.CacheCreationInputTokens
			usage.cacheCreationInputTokensPresent = previous.cacheCreationInputTokensPresent
			usage.cacheCreationInputTokensFromDetails = false
		}
		if usage.cacheCreationInputTokensFromDetails {
			usage.CacheCreationInputTokens = max(usage.CacheCreationInputTokens, usage.CacheCreation5mTokens+usage.CacheCreation1hTokens)
		}
	}
	if raw, err := json.Marshal(markerEvent); err == nil {
		observeClaudeIterationEvent(string(raw), usage)
	}
	// Resolve a prompt total only after all locations have contributed cache
	// usage. An intermediate derived input is not an independently observed
	// cumulative count and must not prevent the cache deduction.
	switch {
	case hasCacheMiss:
		usage.promptTotalPresent = false
		usage.promptExplicitInputTokens = max(explicitInput, cacheMiss)
		usage.InputTokens = max(explicitInput, cacheMiss)
	case hasPromptTotal:
		usage.promptTotalTokens = promptTotal
		usage.promptTotalPresent = true
		usage.promptExplicitInputTokens = explicitInput
		usage.InputTokens = max(explicitInput, promptTotal-usage.CacheReadInputTokens-usage.CacheCreationInputTokens, 0)
	default:
		usage.InputTokens = max(explicitInput, priorInput, incomingInput)
	}
}

func stopNativeMessagesRetryOnUsage(failure *UpstreamFailoverError, usage *ClaudeUsage) {
	if usage.hasObservedTokens() {
		failure.NextAccountAction = NextAccountStop
		failure.RetryableOnSameAccount = false
	}
}

func (s *GatewayService) nativeMessagesJSONFailure(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, body []byte, model string) (*ClaudeUsage, error) {
	failure := s.nativeMessagesSemanticFailure(ctx, c, account, resp, body, model, "http_error", false)
	usage := &ClaudeUsage{}
	s.mergeNativeMessagesErrorUsage(string(body), usage)
	if !usage.hasObservedTokens() {
		return nil, failure
	}
	stopNativeMessagesRetryOnUsage(failure, usage)
	return usage, failure
}

func nativeMessagesSSEErrorFrame(event, data string) bool {
	return strings.EqualFold(event, "error") || (data != "" && nativeMessagesErrorBody([]byte(data)))
}

// Some upstreams send SSE to a client expecting a single JSON message. Inspect
// only complete JSON payloads for usage. A clean EOF dispatches the final frame,
// but a bounded prefix from a failed read must contain its own frame delimiter.
func (s *GatewayService) nativeMessagesBufferedSSEError(body []byte, observer *upstreamResponseModelObserver, atEOF bool) (string, *ClaudeUsage, bool) {
	var parser openAICompatSSEFrameParser
	usage := &ClaudeUsage{}
	for len(body) > 0 || atEOF {
		var line []byte
		if len(body) > 0 {
			advance, raw, _ := scanSSELinesPreservingEndings(body, atEOF)
			if advance == 0 {
				break // truncated line at the end of a failed read
			}
			line, body = raw, body[advance:]
		} else {
			atEOF = false // dispatch the final event with an empty line
		}
		frame, ready := parser.AddLine(string(bytes.TrimSpace(line)))
		if nativeMessagesSSEErrorFrame(frame.EventType, frame.Data) {
			s.mergeNativeMessagesErrorUsage(frame.Data, usage)
			return frame.Data, usage, true
		}
		if ready && json.Valid([]byte(frame.Data)) {
			observer.ObserveAnthropic([]byte(frame.Data))
			parseSSEUsagePassthrough(frame.Data, usage)
		}
	}
	return "", usage, false
}

func (s *GatewayService) readNativeMessagesBody(c *gin.Context, resp *http.Response) ([]byte, *ClaudeUsage, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	var partialUsage *ClaudeUsage
	body, err := readUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError, func(prefix []byte, _ error) {
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			_, usage, _ := s.nativeMessagesBufferedSSEError(prefix, observer, false)
			if usage.hasObservedTokens() {
				partialUsage = usage
			}
		}
	})
	if err == nil {
		observer.ObserveAnthropic(body)
	}
	return body, partialUsage, err
}

func (s *GatewayService) nativeMessagesNonJSONFailure(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, body []byte, parseErr error, model string, passthrough bool) (*ClaudeUsage, error) {
	data, usage, semanticError := s.nativeMessagesBufferedSSEError(body, upstreamResponseModelObserverFromContext(c), true)
	var failure *UpstreamFailoverError
	if semanticError {
		failure = s.sseStreamErrorEventFailover(ctx, c, account, resp, data, model, false)
		if passthrough {
			failure.ClientStatusCode = http.StatusBadGateway
			failure.ClientMessage = "Upstream service temporarily unavailable"
		}
	} else {
		if passthrough {
			model = "" // Invalid passthrough JSON uses the account-wide error policy.
		}
		failure = invalidNonStreamingJSONFailoverError(ctx, s.rateLimitService, resp, account, body, parseErr, model).withOfficialHeaders(c, resp.Header)
	}
	if !usage.hasObservedTokens() {
		return nil, failure
	}
	// A subsequent attempt clears the settlement guard's observed usage.
	stopNativeMessagesRetryOnUsage(failure, usage)
	return usage, failure
}

func nativeMessagesErrorStatus(errorType string) int {
	switch errorType {
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "overloaded_error":
		return 529
	case "api_error":
		return http.StatusInternalServerError
	case "timeout_error":
		return http.StatusGatewayTimeout
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "invalid_request_error":
		return http.StatusBadRequest
	case "request_too_large":
		return http.StatusRequestEntityTooLarge
	case "not_found_error":
		return http.StatusNotFound
	case "billing_error":
		return http.StatusPaymentRequired
	case "conflict_error":
		return http.StatusConflict
	default:
		return http.StatusBadGateway
	}
}

// nativeMessagesSSEFields joins all data fields before interpreting an event.
// The caller retains the original lines for successful passthrough frames.
func nativeMessagesSSEFields(lines []string) (eventName, data string) {
	var fields []string
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
		if value, ok := extractAnthropicSSEDataLine(line); ok {
			fields = append(fields, value)
		}
	}
	if len(fields) == 0 {
		body := strings.Join(lines, "\n")
		if nativeMessagesErrorBody([]byte(body)) {
			return eventName, body
		}
	}
	return eventName, strings.Join(fields, "\n")
}

// An unterminated frame can still be complete at EOF. Never forward a partial
// JSON payload when the connection ends in the middle of a frame.
func nativeMessagesFinalFrameComplete(lines []string) bool {
	event, data := nativeMessagesSSEFields(lines)
	return data == "[DONE]" || json.Valid([]byte(data)) || data == "" && anthropicStreamEventIsTerminal(event, data)
}

// A streaming request can receive a JSON error response. Count each physical
// line while retaining the complete body for error handling. SSE events use
// their existing framing limits.
func nativeMessagesStreamSplit(cfg *config.Config, maxLineSize int, next bufio.SplitFunc, jsonBody, preambleToken *bool) bufio.SplitFunc {
	classified := false
	var body []byte
	var preamble []byte
	limits := newSSEEventLimits(cfg, maxLineSize)
	sseSplit := newBoundedSSESplit(cfg, maxLineSize, next)
	emitPreamble := func(consumed int) (int, []byte, error) {
		for remaining := preamble; len(remaining) > 0; {
			advance, _, err := sseSplit(remaining, true)
			if err != nil {
				return 0, nil, err
			}
			if advance <= 0 {
				return 0, nil, fmt.Errorf("invalid SSE preamble split")
			}
			remaining = remaining[advance:]
		}
		result := preamble
		preamble = nil
		*preambleToken = true
		return consumed, result, nil
	}
	return func(data []byte, atEOF bool) (int, []byte, error) {
		*preambleToken = false
		if !classified {
			if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 {
				classified = true
				*jsonBody = trimmed[0] == '{'
				if *jsonBody {
					body = preamble
					preamble = nil
				} else {
					leading := data[:bytes.Index(data, trimmed)]
					for len(leading) > 0 {
						advance, _, err := scanSSELinesPreservingEndings(leading, true)
						if err != nil {
							return 0, nil, err
						}
						if advance > maxLineSize || int64(advance) > limits.maxBytes-limits.bytes || limits.lines >= limits.maxLines {
							return 0, nil, limits.exceeded()
						}
						limits.bytes += int64(advance)
						limits.lines++
						leading = leading[advance:]
					}
				}
			} else {
				consumed := 0
				for consumed < len(data) {
					remaining := data[consumed:]
					advance, line, err := scanSSELinesPreservingEndings(remaining, atEOF)
					if err != nil {
						return 0, nil, err
					}
					if line == nil {
						if len(remaining) > maxLineSize || int64(len(remaining)) > limits.maxBytes-limits.bytes || limits.lines >= limits.maxLines {
							return 0, nil, limits.exceeded()
						}
						break
					}
					if advance > maxLineSize || int64(advance) > limits.maxBytes-limits.bytes || limits.lines >= limits.maxLines {
						return 0, nil, limits.exceeded()
					}
					preamble = append(preamble, line...)
					limits.bytes += int64(advance)
					limits.lines++
					consumed += advance
				}
				if atEOF {
					classified = true
					if len(preamble) > 0 {
						return emitPreamble(consumed)
					}
				}
				return consumed, nil, nil
			}
		}
		if !*jsonBody && len(preamble) > 0 {
			return emitPreamble(0)
		}
		if *jsonBody {
			consumed := 0
			for consumed < len(data) {
				remaining := data[consumed:]
				advance, line, err := scanSSELinesPreservingEndings(remaining, atEOF)
				if err != nil {
					return 0, nil, err
				}
				if line == nil {
					if len(remaining) > maxLineSize || int64(len(remaining)) > limits.maxBytes-limits.bytes || limits.lines >= limits.maxLines {
						return 0, nil, limits.exceeded()
					}
					break
				}
				if advance > maxLineSize || int64(advance) > limits.maxBytes-limits.bytes || limits.lines >= limits.maxLines {
					return 0, nil, limits.exceeded()
				}
				body = append(body, line...)
				limits.bytes += int64(advance)
				limits.lines++
				consumed += advance
			}
			if atEOF && len(body) > 0 {
				complete := body
				body = nil
				return consumed, complete, nil
			}
			return consumed, nil, nil
		}
		return sseSplit(data, atEOF)
	}
}

// A buffered preamble is returned as one scanner token so EOF replay cannot
// exhaust bufio.Scanner's limit on tokens that make no input progress.
func nativeMessagesReplayPreamble(data []byte, split bufio.SplitFunc, send func(string) bool) (bool, error) {
	for len(data) > 0 {
		advance, line, err := split(data, true)
		if err != nil {
			return false, err
		}
		if advance <= 0 {
			return false, fmt.Errorf("invalid SSE preamble split")
		}
		if line != nil && !send(string(line)) {
			return false, nil
		}
		data = data[advance:]
	}
	return true, nil
}

func nativeMessagesClientCanceled(ctx context.Context, c *gin.Context) bool {
	return ctx.Err() != nil || c != nil && c.Request != nil && c.Request.Context().Err() != nil
}

func appendNativeMessagesHTTPError(c *gin.Context, account *Account, resp *http.Response, body []byte, event OpsUpstreamErrorEvent) {
	if account.Platform == PlatformAnthropic && !account.IsBedrock() {
		event.UpstreamHTTPStatusCode = resp.StatusCode
		if errorType := gjson.GetBytes(body, "error.type"); errorType.Type == gjson.String {
			event.UpstreamErrorType = errorType.Str
		}
	}
	appendOpsUpstreamError(c, event)
}

func messagesHTTPFailoverError(c *gin.Context, account *Account, resp *http.Response, body []byte) *UpstreamFailoverError {
	return (&UpstreamFailoverError{
		StatusCode:              resp.StatusCode,
		ResponseBody:            body,
		RetryableOnSameAccount:  account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
		nativeMessagesHTTPError: account.Platform == PlatformAnthropic && IsAnthropicMessagesRequest(c),
	}).withOfficialHeaders(c, resp.Header)
}

func (s *GatewayService) nativeMessagesSemanticFailure(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, body []byte, model, kind string, outputStarted bool) *UpstreamFailoverError {
	status := nativeMessagesErrorStatus(gjson.GetBytes(body, "error.type").String())
	if status == 529 && !outputStarted && s.rateLimitService != nil {
		s.rateLimitService.HandleUpstreamError(ctx, account, status, resp.Header, body, model)
	}
	failure := s.nativeMessagesFailure(c, account, resp, body, status, kind, outputStarted)
	failure.SemanticError = true
	if kind == "stream_error" {
		failure.Reason = "stream_error"
	}
	return failure
}

func (s *GatewayService) nativeMessagesFailure(c *gin.Context, account *Account, resp *http.Response, body []byte, status int, kind string, outputStarted bool) *UpstreamFailoverError {
	errorType := gjson.GetBytes(body, "error.type").String()
	message := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	detail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		detail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, status, message, detail)
	passthrough, _ := c.Get("anthropic_passthrough")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		Passthrough:        passthrough == true,
		UpstreamStatusCode: status, UpstreamHTTPStatusCode: resp.StatusCode,
		UpstreamErrorType: errorType, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Kind: kind, Message: message, Detail: detail,
	})
	failure := &UpstreamFailoverError{
		StatusCode: status, ResponseBody: body, ResponseHeaders: resp.Header,
		RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(status),
	}
	if outputStarted || !s.shouldFailoverUpstreamError(status) {
		failure.NextAccountAction = NextAccountStop
		failure.RetryableOnSameAccount = false
	}
	return failure.withOfficialHeaders(c, resp.Header)
}

// Transport failures retain both the retry metadata and the original cause.
// Rendering belongs to the handler, including after partial output.
func (s *GatewayService) nativeMessagesStreamFailure(c *gin.Context, account *Account, resp *http.Response, status int, errorType, message string, cause error, attemptOutput ...bool) error {
	// Compatibility callers retain their existing default. Native streams pass
	// this attempt's output explicitly so a queue heartbeat cannot block retry.
	outputStarted := c.Writer.Written()
	if len(attemptOutput) > 0 {
		outputStarted = attemptOutput[0]
	}
	body, _ := json.Marshal(map[string]any{
		"type": "error", "error": map[string]string{"type": errorType, "message": message},
	})
	failure := s.nativeMessagesFailure(c, account, resp, body, status, "stream_error", outputStarted)
	failure.Reason = GatewayFailureReasonStreamReadError
	failure.RetryableOnSameAccount = !outputStarted
	if errors.Is(cause, ErrUpstreamIdleTimeout) || errorType == "response_too_large" || errorType == "invalid_upstream_sse" {
		failure.NextAccountAction = NextAccountStop
		failure.RetryableOnSameAccount = false
	}
	if errors.Is(cause, errNativeMessagesMissingTerminal) {
		// A clean EOF without message_stop is terminal, including an empty body.
		failure.Reason = nativeMessagesMissingTerminalReason
		failure.NextAccountAction = NextAccountStop
		failure.RetryableOnSameAccount = false
		failure.ClientStatusCode = http.StatusBadGateway
		failure.ClientMessage = "Upstream request failed"
		return fmt.Errorf("%w: %w", cause, failure)
	}
	if IsAnthropicMessagesRequest(c) && !account.IsAnthropicAPIKeyPassthroughEnabled() {
		// Preserve the native terminal frame independently of the semantic status used by rules.
		switch {
		case errors.Is(cause, ErrUpstreamIdleTimeout):
			failure.Reason = "stream_timeout"
			failure.ClientStatusCode = http.StatusGatewayTimeout
		case errorType == "response_too_large" || errorType == "invalid_upstream_sse":
			failure.Reason = GatewayFailureReason(errorType)
			failure.ClientStatusCode = http.StatusBadGateway
		case c.Writer.Written():
			failure.ClientStatusCode = http.StatusBadGateway
		}
		if failure.ClientStatusCode != 0 {
			failure.ClientMessage = message
		}
	}
	return fmt.Errorf("%w: %w", cause, failure)
}

func (s *GatewayService) nativeMessagesStreamReadFailure(c *gin.Context, account *Account, resp *http.Response, cause error, maxLineSize int, outputStarted bool) error {
	status, errorType := http.StatusBadGateway, "upstream_disconnected"
	message := "upstream stream disconnected: " + sanitizeStreamError(cause)
	var timeout net.Error
	switch {
	case errors.As(cause, &timeout) && timeout.Timeout():
		status, errorType = http.StatusGatewayTimeout, "timeout_error"
	case errors.Is(cause, bufio.ErrTooLong):
		errorType = "response_too_large"
		message = fmt.Sprintf("upstream SSE line exceeded %d bytes", maxLineSize)
	}
	return s.nativeMessagesStreamFailure(c, account, resp, status, errorType, message, fmt.Errorf("stream read error: %w", cause), outputStarted)
}

// Render the captured SSE frame after rule matching. Only a configured request-ID
// replacement needs to rewrite data fields. Comments, field order and endings
// are otherwise retained, including on a multiline event.
func nativeMessagesPassthroughErrorFrame(c *gin.Context, lines []string, body []byte, id string) string {
	filled := appendResponseRequestID(body, id)
	if len(lines) == 1 && json.Valid([]byte(lines[0])) {
		// Let the native writer frame a JSON response to a streaming request.
		return ""
	}
	var wire strings.Builder
	replaceData := !bytes.Equal(filled, body)
	wroteData := false
	for _, raw := range lines {
		line := trimSSELineEnding([]byte(raw))
		if replaceData && strings.HasPrefix(strings.TrimSpace(string(line)), "data:") {
			if wroteData {
				continue
			}
			_, _ = wire.WriteString("data: ")
			_, _ = wire.Write(filled)
			_, _ = wire.WriteString(raw[len(line):])
			wroteData = true
		} else {
			_, _ = wire.WriteString(raw)
		}
	}
	if len(trimSSELineEnding([]byte(lines[len(lines)-1]))) > 0 {
		// Dispatch a valid final frame even when the upstream omitted its blank line.
		lastLine := wire.String()
		switch {
		case strings.HasSuffix(lastLine, "\r\n"):
			_, _ = wire.WriteString("\r\n")
		case strings.HasSuffix(lastLine, "\r"):
			_ = wire.WriteByte('\r')
		case strings.HasSuffix(lastLine, "\n"):
			_ = wire.WriteByte('\n')
		default:
			_, _ = wire.WriteString("\n\n")
		}
	}
	return string(redactUpstreamResponseBodyForClient(c, []byte(wire.String())))
}

// WriteMessagesDeterministicDefault renders Messages defaults after the handler
// has checked passthrough rules.
func (e *UpstreamFailoverError) WriteMessagesDeterministicDefault(c *gin.Context, streamStarted bool) bool {
	if e == nil {
		return false
	}
	// The handler checks rules for nonempty bodies. A real HTTP 429 can have
	// no payload and still match a status rule after account retries finish.
	if e.nativeMessagesHTTPError && e.StatusCode == http.StatusTooManyRequests && len(e.ResponseBody) == 0 {
		status, errorType, message, matched := applyErrorPassthroughRule(c, PlatformAnthropic, e.StatusCode, e.ResponseBody, e.StatusCode, "upstream_error", "")
		if matched {
			e.ApplyOfficialResponseHeaders(c)
			if streamStarted {
				PreserveOpsErrorResponse(c, AnthropicErrorWithCodeAndRequestID(errorType, "", message, ""), "data: ")
			}
			WriteAnthropicError(c, status, errorType, errorType, "", message, FilledAnthropicRequestID(c), streamStarted)
			return true
		}
	}
	if len(e.passthroughErrorFrame) > 0 {
		e.ApplyOfficialResponseHeaders(c)
		body := redactUpstreamResponseBodyForClient(c, e.ResponseBody)
		errorType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
		if errorType == "" {
			errorType = "upstream_error"
		}
		message := sanitizeUpstreamErrorMessageForContext(c, ExtractUpstreamErrorMessage(body))
		id := selectResponseRequestID(c, cachedClaudeResponsePolicy(c), e.ResponseHeaders, body)
		frame := nativeMessagesPassthroughErrorFrame(c, e.passthroughErrorFrame, body, id)
		preserveGatewayErrorFrame(c, errorType, message)
		writeAnthropicErrorWithFrame(c, http.StatusOK, errorType, errorType, "", message, id, true, frame)
		return true
	}
	if e.ClientMessage != "" && (e.SemanticError || e.Reason == nativeMessagesMissingTerminalReason || e.Reason == GatewayFailureReasonStreamReadError) {
		e.ApplyOfficialResponseHeaders(c)
		wireType := MessagesErrorType(c, e.ClientStatusCode, "upstream_error")
		WriteAnthropicError(c, e.ClientStatusCode, "upstream_error", wireType, "", e.ClientMessage, FilledAnthropicRequestID(c), streamStarted || e.clientErrorAsSSE)
		return true
	}
	if !e.SemanticError || e.StatusCode != http.StatusBadRequest && e.StatusCode != http.StatusRequestEntityTooLarge {
		return false
	}
	e.ApplyOfficialResponseHeaders(c)
	policy := cachedClaudeResponsePolicy(c)
	MarkResponseCommitted(c)
	if e.StatusCode == http.StatusBadRequest {
		body := redactUpstreamResponseBodyForClient(c, e.ResponseBody)
		if !streamStarted {
			// Gin's Data renderer keeps any Content-Type prepared for the stream.
			c.Header("Content-Type", "application/json")
			c.Data(http.StatusBadRequest, "application/json", fillRequestID(c, policy, e.ResponseHeaders, body))
			return true
		}
		errorType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
		if errorType == "" {
			errorType = "invalid_request_error"
		}
		message := sanitizeUpstreamErrorMessageForContext(c, ExtractUpstreamErrorMessage(body))
		if message == "" {
			message = "Upstream rejected the request"
		}
		selectResponseRequestID(c, policy, e.ResponseHeaders, body)
		preserveGatewayErrorFrame(c, errorType, message)
		WriteAnthropicError(c, http.StatusBadRequest, errorType, errorType, "", message, FilledAnthropicRequestID(c), true)
		return true
	}
	selectResponseRequestID(c, policy, e.ResponseHeaders, nil)
	message := "Request body is too large. Reduce the request size and try again."
	preserveGatewayErrorFrame(c, "request_too_large", message)
	WriteAnthropicError(c, http.StatusRequestEntityTooLarge, "request_too_large", "request_too_large", "", message, FilledAnthropicRequestID(c), streamStarted)
	return true
}
