package service

// 本文件由 gateway_service.go 纯移动拆分而来：Anthropic APIKey 直通
// （passthrough）转发路径及其流式/非流式响应与 usage 解析。仅做代码搬迁，
// 无任何行为变更。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

type anthropicPassthroughForwardInput struct {
	Body          []byte
	Parsed        *ParsedRequest
	RequestModel  string
	OriginalModel string
	RequestStream bool
	StartTime     time.Time
}

// preserveAnthropicSignedBody identifies requests whose historical thinking
// blocks carry signatures that must remain byte-stable. Compatible providers
// still use the existing sanitizers unless this signal is present.
func preserveAnthropicSignedBody(body []byte) bool {
	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return false
	}
	found := false
	messages.ForEach(func(_, message gjson.Result) bool {
		message.Get("content").ForEach(func(_, block gjson.Result) bool {
			typ := block.Get("type").String()
			if (typ == "thinking" || typ == "redacted_thinking") && strings.TrimSpace(block.Get("signature").String()) != "" {
				found = true
			}
			return !found
		})
		return !found
	})
	return found
}

func officialAnthropicAPIKeyAccount(account *Account) bool {
	if !isNativeAnthropicAPIKeyAccount(account) || account == nil {
		return false
	}
	u, err := url.Parse(account.GetBaseURL())
	return err == nil && strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "api.anthropic.com")
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	reqModel string,
	originalModel string,
	reqStream bool,
	startTime time.Time,
) (*ForwardResult, error) {
	// GatewayService.Forward checks the original client beta before dispatching
	// production passthrough requests to forwardAnthropicAPIKeyPassthroughWithInput.
	return s.forwardAnthropicAPIKeyPassthroughWithInput(ctx, c, account, anthropicPassthroughForwardInput{
		Body:          body,
		RequestModel:  reqModel,
		OriginalModel: originalModel,
		RequestStream: reqStream,
		StartTime:     startTime,
	})
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthroughWithInput(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	input anthropicPassthroughForwardInput,
) (*ForwardResult, error) {
	if err := s.validateAdvisorPricingForForward(ctx, c, input.Body); err != nil {
		return nil, err
	}
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("anthropic api key passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	logger.LegacyPrintf("service.gateway", "[Anthropic 自动透传] 命中 API Key 透传分支: account=%d name=%s model=%s stream=%v",
		account.ID, account.Name, input.RequestModel, input.RequestStream)

	if c != nil {
		c.Set("anthropic_passthrough", true)
	}
	// Keep signed thinking history stable for native Claude requests. The
	// compatibility sanitizers remain enabled for ordinary third-party traffic;
	// they are only skipped when the body contains an existing signed block.
	preserveSignedBody := officialAnthropicAPIKeyAccount(account) || preserveAnthropicSignedBody(input.Body)
	if !preserveSignedBody {
		// Pre-filter: strip empty text blocks (including nested in tool_result) to prevent upstream 400.
		input.Body = StripEmptyTextBlocks(input.Body)
		// Pre-filter: strip web-search history blocks the upstream cannot accept
		// (emulation-synthesized ones always; genuine ones additionally for
		// passback-required third-party upstreams such as GLM/Kimi/DeepSeek,
		// which reject server_tool_use with 400). input.RequestModel 已是映射后的模型 ID。
		input.Body = FilterWebSearchHistoryBlocks(input.Body, input.RequestModel)
	}
	if input.Parsed != nil {
		// 透传分支也会改写实际 wire body，成功 usage hash 依赖这里同步当前 body。
		if err := input.Parsed.ReplaceBody(input.Body); err != nil {
			return nil, err
		}
	}
	claudePolicy := DefaultClaudeCustomizationSettings()
	if s.settingService != nil {
		claudePolicy = s.settingService.ResolveClaudeCustomizationForRequest(ctx, c, account)
	}

	var resp *http.Response
	retryStart := time.Now()
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, input.RequestStream)
		upstreamReq, wireBody, err := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(upstreamCtx, c, account, input.Body, token)
		releaseUpstreamCtx()
		if err != nil {
			return nil, err
		}
		wireBody, err = s.alignAnthropicWireRequest(c, account, claudePolicy, upstreamReq, wireBody)
		if err != nil {
			return nil, err
		}
		if input.Parsed != nil && !bytes.Equal(wireBody, input.Body) {
			// build 阶段会按 beta 能力清理 body，发送前同步到 ParsedRequest 当前视图。
			if err := input.Parsed.ReplaceBody(wireBody); err != nil {
				return nil, err
			}
			input.Body = input.Parsed.Body.Bytes()
		}

		resp, err = s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
				Passthrough: true,
			})
		}

		// Keep passthrough body intact by default, but allow the same opt-in
		// post-error signature retry as the managed gateway path. This is the
		// only thinking rectifier in passthrough; no pre-filter is applied.
		if resp.StatusCode == http.StatusBadRequest && claudePolicy.ThinkingSignatureRetryEnabled {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			if readErr == nil && s.shouldRectifySignatureError(ctx, c, account, respBody, input.Body, input.RequestModel) {
				_ = resp.Body.Close()
				filteredBody := FilterThinkingBlocksForRetry(input.Body, input.RequestModel)
				if !bytes.Equal(filteredBody, input.Body) {
					retryCtx, releaseRetryCtx := detachStreamUpstreamContext(ctx, input.RequestStream)
					retryReq, retryWireBody, buildErr := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(retryCtx, c, account, filteredBody, token)
					releaseRetryCtx()
					if buildErr == nil {
						retryWireBody, err = s.alignAnthropicWireRequest(c, account, claudePolicy, retryReq, retryWireBody)
						if err != nil {
							return nil, err
						}
						retryResp, retryErr := s.httpUpstream.DoWithTLS(retryReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
						if retryErr == nil && retryResp != nil {
							if retryResp.StatusCode < 400 {
								resp = retryResp
								input.Body = retryWireBody
								if input.Parsed != nil {
									if err := input.Parsed.ReplaceBody(retryWireBody); err != nil {
										_ = retryResp.Body.Close()
										return nil, err
									}
								}
								logger.LegacyPrintf("service.gateway", "Anthropic passthrough account %d: signature retry succeeded", account.ID)
							} else {
								retryRespBody, _ := s.readUpstreamErrorBody(retryResp)
								if retryResp.Body != nil {
									_ = retryResp.Body.Close()
								}
								resp = &http.Response{StatusCode: retryResp.StatusCode, Header: retryResp.Header.Clone(), Body: io.NopCloser(bytes.NewReader(retryRespBody))}
							}
						} else {
							if retryResp != nil && retryResp.Body != nil {
								_ = retryResp.Body.Close()
							}
							resp = &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(bytes.NewReader(respBody)), Header: make(http.Header)}
						}
					} else {
						resp = &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(bytes.NewReader(respBody)), Header: make(http.Header)}
					}
				} else {
					// No safe body rewrite is available. Preserve the original
					// upstream response instead of replaying an identical request.
					resp.Body = io.NopCloser(bytes.NewReader(respBody))
				}
			} else if readErr == nil {
				// The replacement is only an in-memory replay. Release the transport
				// body first so its request cancellation and pool tracking still run.
				_ = resp.Body.Close()
				resp.Body = io.NopCloser(bytes.NewReader(respBody))
			}
		}

		// 透传分支不执行通用 400 body 降级；上面的签名重试是唯一例外。
		if resp.StatusCode >= 400 && resp.StatusCode != 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
			if attempt < maxRetryAttempts {
				elapsed := time.Since(retryStart)
				if elapsed >= maxRetryElapsed {
					break
				}

				delay := retryBackoffDelay(attempt)
				remaining := maxRetryElapsed - elapsed
				if delay > remaining {
					delay = remaining
				}
				if delay <= 0 {
					break
				}

				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				appendNativeMessagesHTTPError(c, account, resp, respBody, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
					Passthrough:        true,
					Kind:               "retry",
					Message:            sanitizeUpstreamErrorMessageForContext(c, extractUpstreamErrorMessage(respBody)),
					Detail: func() string {
						if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
							return truncateString(string(redactUpstreamResponseBodyForClient(c, respBody)), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
						}
						return ""
					}(),
				})
				logger.LegacyPrintf("service.gateway", "Anthropic passthrough account %d: upstream error %d, retry %d/%d after %v (elapsed=%v/%v)",
					account.ID, resp.StatusCode, attempt, maxRetryAttempts, delay, elapsed, maxRetryElapsed)
				if err := sleepWithContext(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			break
		}

		break
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
		if s.shouldFailoverUpstreamError(resp.StatusCode) {
			respBody, _ := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			logger.LegacyPrintfSkipOpsSystemLog("service.gateway", "[Anthropic Passthrough] Upstream error (retry exhausted, failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
				account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), s.upstreamErrorBodyForLog(c, respBody))

			s.handleRetryExhaustedSideEffects(ctx, resp, account, input.RequestModel)
			appendNativeMessagesHTTPError(c, account, resp, respBody, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Passthrough:        true,
				Kind:               "retry_exhausted_failover",
				Message:            sanitizeUpstreamErrorMessageForContext(c, extractUpstreamErrorMessage(respBody)),
				Detail: func() string {
					if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
						return truncateString(string(redactUpstreamResponseBodyForClient(c, respBody)), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
					}
					return ""
				}(),
			})
			return nil, messagesHTTPFailoverError(c, account, resp, respBody)
		}
		return s.handleRetryExhaustedError(ctx, resp, c, account, input.RequestModel)
	}

	if resp.StatusCode >= 400 && s.shouldFailoverUpstreamError(resp.StatusCode) {
		respBody, _ := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		logger.LegacyPrintfSkipOpsSystemLog("service.gateway", "[Anthropic Passthrough] Upstream error (failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
			account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), s.upstreamErrorBodyForLog(c, respBody))

		s.handleFailoverSideEffects(ctx, resp, account, input.RequestModel)
		appendNativeMessagesHTTPError(c, account, resp, respBody, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Passthrough:        true,
			Kind:               "failover",
			Message:            sanitizeUpstreamErrorMessageForContext(c, extractUpstreamErrorMessage(respBody)),
			Detail: func() string {
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					return truncateString(string(redactUpstreamResponseBodyForClient(c, respBody)), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
				}
				return ""
			}(),
		})
		return nil, messagesHTTPFailoverError(c, account, resp, respBody)
	}

	if resp.StatusCode >= 400 {
		return s.handleErrorResponse(ctx, resp, c, account, input.RequestModel)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	if input.RequestStream {
		outputStartSize := max(c.Writer.Size(), 0)
		streamResult, err := s.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, input.StartTime, input.RequestModel)
		if err != nil {
			var streamError *sseStreamErrorEventError
			var failure *UpstreamFailoverError
			if errors.As(err, &streamError) {
				s.mergeNativeMessagesErrorUsage(streamError.RawData, streamResult.usage)
				failure = s.sseStreamErrorEventFailover(ctx, c, account, resp, streamError.RawData, input.RequestModel, c.Writer.Size() > outputStartSize)
				stopNativeMessagesRetryOnUsage(failure, streamResult.usage)
				failure.NativeMessagesEventName = streamError.eventName
				failure.passthroughErrorFrame = streamError.passthroughFrame
				err = failure
			} else if errors.As(err, &failure) {
				switch failure.Reason {
				case nativeMessagesMissingTerminalReason:
					// The baseline passthrough stream flushed its 200 headers at clean EOF.
					failure.clientErrorAsSSE = true
				case GatewayFailureReasonStreamReadError:
					// Passthrough retries a failed response stream only when pool policy opts in.
					failure.RetryableOnSameAccount = failure.ShouldRetryNextAccount() && c.Writer.Size() <= outputStartSize && account.IsPoolMode() && account.IsPoolModeRetryableStatus(failure.StatusCode)
					if !failure.RetryableOnSameAccount {
						failure.NextAccountAction = NextAccountStop
					}
					failure.ClientStatusCode = http.StatusBadGateway
					failure.ClientMessage = "Upstream request failed"
				}
			}
			// 流中断时保留已观测到的 usage 与错误一起返回，避免上游已计量的请求
			// 完全漏记漏计费（issue #5148）。
			if partial := partialStreamUsageResult(c, resp, streamResult, input.OriginalModel, input.RequestModel, input.StartTime, err); partial != nil {
				return partial, err
			}
			return nil, err
		}
		usage = streamResult.usage
		firstTokenMs = streamResult.firstTokenMs
		clientDisconnect = streamResult.clientDisconnect
	} else {
		usage, err = s.handleNonStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, input.RequestModel)
		if err != nil {
			if partial := partialStreamUsageResult(c, resp, &streamingResult{usage: usage}, input.OriginalModel, input.RequestModel, input.StartTime, err); partial != nil {
				partial.Stream = false
				return partial, err
			}
			return nil, err
		}
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	return &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         input.OriginalModel,
		UpstreamModel:                 input.RequestModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        input.RequestStream,
		Duration:                      time.Since(input.StartTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
	}, nil
}

func (s *GatewayService) buildUpstreamRequestAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, []byte, error) {
	body = stripDeferredToolCacheControl(body)
	targetURL := claudeAPIURL
	baseURL := getAnthropicGatewayBaseURL(account)
	if baseURL != "" {
		validatedURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return nil, nil, err
		}
		targetURL = buildAnthropicMessagesURL(validatedURL)
	}

	// Other beta-gated fields still follow the effective upstream header.
	claudePolicy := DefaultClaudeCustomizationSettings()
	if s.settingService != nil {
		claudePolicy = s.settingService.ResolveClaudeCustomizationForRequest(ctx, c, account)
	}
	body, clientBeta := s.resolvePassthroughRequestBeta(ctx, c, account, body, claudePolicy)
	if sanitized, changed := sanitizeAnthropicBodyForBetaTokensWithFallbackPolicy(body, clientBeta, claudePolicy.FallbackPolicy, true); changed {
		body = sanitized
	}

	// Ollama Cloud DeepSeek 出站 max_tokens clamp：判定与上方 targetURL 的
	// base 取值同源，详见 helper 注释。
	body = clampOllamaCloudAnthropicMessagesMaxTokens(account, baseURL, body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if !allowedHeaders[lowerKey] {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	// 覆盖入站鉴权残留，并注入上游认证
	req.Header.Del("authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	req.Header.Del("cookie")
	// Ollama Cloud Anthropic 兼容端点按实际 base_url 强制 Bearer（同上方
	// targetURL 的 base 取值），其余保持 extra/default 行为。
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)

	if getHeaderRaw(req.Header, "content-type") == "" {
		setHeaderRaw(req.Header, "content-type", "application/json")
	}
	if getHeaderRaw(req.Header, "anthropic-version") == "" {
		setHeaderRaw(req.Header, "anthropic-version", "2023-06-01")
	}
	// 账号级请求头覆写覆盖通用来源；严格协议边界仍在下方做最终过滤。
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	// Strict remains authoritative over account-level header overrides.
	applyStrictAnthropicFallbackBetaHeader(req.Header, claudePolicy.FallbackPolicy)
	filterSonnet55ToolsetBetaHeader(req.Header, body, gjson.GetBytes(body, "model").String())

	return req, body, nil
}

func (s *GatewayService) handleStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	startTime time.Time,
	model string,
) (*streamingResult, error) {
	outputStartSize := max(c.Writer.Size(), 0)
	c.Set("anthropic_passthrough", true)
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	policy := cachedClaudeResponsePolicy(c)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	// A streaming request can receive a plain HTTP body. A declared non-SSE
	// type is only a candidate: some providers send actual SSE under that type.
	mayPassPlainBody := contentType != "" && !isEventStreamResponse(resp.Header) && !gatewaySSEStarted(c)
	sawPlainContent := false
	prepared := false
	prepareHeaders := func() {
		if prepared {
			return
		}
		prepared = true
		writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		if contentType == "" {
			contentType = "text/event-stream"
		}
		c.Header("Content-Type", contentType)
		if c.Writer.Header().Get("Cache-Control") == "" {
			c.Header("Cache-Control", "no-cache")
		}
		if c.Writer.Header().Get("Connection") == "" {
			c.Header("Connection", "keep-alive")
		}
		c.Header("X-Accel-Buffering", "no")
		if v := resp.Header.Get("x-request-id"); v != "" {
			c.Header("x-request-id", v)
		}
		prepareOfficialResponse(c, policy, resp.Header, nil)
	}
	if !officialResponseEnabled(policy) || c.Writer.Written() {
		prepareHeaders()
	}

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnected := false
	sawTerminalEvent := false

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	idleReader := newUpstreamIdleReader(resp.Body, streamInterval)
	scanner := bufio.NewScanner(idleReader)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	guard := newAnthropicSSEGuard(isNativeAnthropicResponse(account, resp))
	maxFrameBytes := maxLineSize * 4
	if maxFrameBytes < maxLineSize {
		maxFrameBytes = maxLineSize
	}
	pendingFrame := make([]string, 0, 4)
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	jsonBody := false
	preambleToken := false
	scanner.Split(nativeMessagesStreamSplit(s.cfg, maxLineSize, scanSSELinesPreservingEndings, &jsonBody, &preambleToken))

	type scanEvent struct {
		line     string
		err      error
		jsonBody bool
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	scannerDone := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		idleReader.pause()
		defer idleReader.resume()
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	go func(scanBuf *sseScannerBuf64K) {
		defer close(scannerDone)
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			if preambleToken {
				ok, err := nativeMessagesReplayPreamble(scanner.Bytes(), scanSSELinesPreservingEndings, func(line string) bool {
					return sendEvent(scanEvent{line: line})
				})
				if err != nil {
					_ = sendEvent(scanEvent{err: err})
					return
				}
				if !ok {
					return
				}
				continue
			}
			if !sendEvent(scanEvent{line: scanner.Text(), jsonBody: jsonBody}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	lifecycle := newAnthropicStreamScannerLifecycle(resp.Body, idleReader, scannerDone, done)
	defer lifecycle.stopAndWait()

	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}
	clientModel := compositeClientModel(ctx, "")

	flushPendingFrame := func() error {
		if len(pendingFrame) == 0 {
			return nil
		}
		defer func() {
			clear(pendingFrame)
			pendingFrame = pendingFrame[:0]
		}()
		eventName, data := nativeMessagesSSEFields(pendingFrame)
		if nativeMessagesSSEErrorFrame(eventName, data) {
			if clientDisconnected || nativeMessagesClientCanceled(ctx, c) {
				s.mergeNativeMessagesErrorUsage(data, usage)
				return nil
			}
			return &sseStreamErrorEventError{RawData: data, eventName: eventName, passthroughFrame: slices.Clone(pendingFrame)}
		}
		observer.ObserveAnthropic([]byte(data))
		parseSSEUsagePassthrough(data, usage)
		if anthropicStreamEventIsTerminal(eventName, data) {
			sawTerminalEvent = true
		}
		if firstTokenMs == nil && data != "" && data != "[DONE]" && !anthropicStreamIsPing(eventName, data) {
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
			c.Set(GatewayUpstreamDeliveredKey, true)
		}
		if clientDisconnected {
			return nil
		}
		// A valid final nonterminal frame still needs a boundary before the
		// handler appends a transport error. Successful terminal bytes stay exact.
		lastLine := pendingFrame[len(pendingFrame)-1]
		if sawPlainContent {
			// The original line-oriented passthrough terminated the final line.
			if !strings.HasSuffix(lastLine, "\n") {
				pendingFrame[len(pendingFrame)-1] = strings.TrimSuffix(lastLine, "\r") + "\n"
			}
		} else if !sawTerminalEvent && strings.TrimSpace(lastLine) != "" {
			if strings.HasSuffix(lastLine, "\n") {
				pendingFrame = append(pendingFrame, "\n")
			} else {
				pendingFrame = append(pendingFrame, "\n\n")
			}
		}
		prepareHeaders()
		for _, rawLine := range pendingFrame {
			if sawPlainContent {
				rawLine = strings.ReplaceAll(rawLine, "\r\n", "\n")
			}
			line := string(trimSSELineEnding([]byte(rawLine)))
			ending := rawLine[len(line):]
			if payload, ok := extractAnthropicSSEDataLine(line); ok && clientModel != "" && gjson.Get(payload, "type").String() == "message_start" && gjson.Get(payload, "message.model").Exists() {
				if rewritten, err := sjson.Set(payload, "message.model", clientModel); err == nil {
					rawLine = "data: " + rewritten + ending
				}
			}
			if _, err := io.WriteString(w, reverseToolNamesIfPresentString(c, rawLine)); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
				return nil
			}
		}
		flusher.Flush()
		lastDataAt = time.Now()
		resetKeepaliveTimer()
		return nil
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok || ev.err != nil {
				plainEOF := !ok && sawPlainContent
				if plainEOF || !errors.Is(ev.err, bufio.ErrTooLong) && nativeMessagesFinalFrameComplete(pendingFrame) {
					if err := flushPendingFrame(); err != nil {
						return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, err
					}
				}
				result := &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}
				if sawTerminalEvent {
					return result, nil
				}
				cause := ev.err
				if cause == nil {
					cause = errNativeMessagesMissingTerminal
				}
				if clientDisconnected || nativeMessagesClientCanceled(ctx, c) {
					result.clientDisconnect = true
					return result, fmt.Errorf("stream usage incomplete after disconnect: %w", cause)
				}
				if plainEOF {
					// Keep the delivered body and the original incomplete-usage outcome.
					return result, errNativeMessagesMissingTerminal
				}
				return result, s.nativeMessagesStreamReadFailure(c, account, resp, cause, maxLineSize, c.Writer.Size() > outputStartSize)
			}

			line := string(trimSSELineEnding([]byte(ev.line)))
			if trimmed := strings.TrimSpace(line); mayPassPlainBody && trimmed != "" {
				field, _, _ := strings.Cut(trimmed, ":")
				switch field {
				case "", "event", "data", "id", "retry":
					mayPassPlainBody = false
					sawPlainContent = false
				default:
					sawPlainContent = true
				}
			}
			if !ev.jsonBody {
				if err := guard.observeLine(line, maxFrameBytes); err != nil {
					result := &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}
					if clientDisconnected || nativeMessagesClientCanceled(ctx, c) {
						result.clientDisconnect = true
						return result, err
					}
					return result, s.nativeMessagesStreamFailure(c, account, resp, http.StatusBadGateway, "invalid_upstream_sse", "upstream returned an invalid Anthropic SSE sequence", err, c.Writer.Size() > outputStartSize)
				}
			}
			pendingFrame = append(pendingFrame, ev.line)
			if line == "" {
				if err := flushPendingFrame(); err != nil {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, err
				}
				if sawTerminalEvent {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
				}
			}

		case <-idleReader.C():
			if !idleReader.Expired() {
				continue
			}
			if clientDisconnected || nativeMessagesClientCanceled(ctx, c) {
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout: %w", ErrUpstreamIdleTimeout)
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Stream data interval timeout: account=%d model=%s interval=%s", account.ID, model, streamInterval)
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, model)
			}
			cause := fmt.Errorf("stream data interval timeout: %w (interval=%s)", ErrUpstreamIdleTimeout, streamInterval)
			return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, s.nativeMessagesStreamFailure(c, account, resp, http.StatusGatewayTimeout, "timeout_error", fmt.Sprintf("upstream stream idle for %s", streamInterval), cause, c.Writer.Size() > outputStartSize)

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if mayPassPlainBody || len(pendingFrame) > 0 {
				resetKeepaliveTimer()
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			prepareHeaders()
			if _, err := fmt.Fprint(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during keepalive ping, continue draining upstream for usage: account=%d", account.ID)
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}
}

func extractAnthropicSSEDataLine(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	start := len("data:")
	for start < len(line) {
		if line[start] != ' ' && line[start] != '\t' {
			break
		}
		start++
	}
	return line[start:], true
}

// parseSSEUsagePassthrough 从 Anthropic SSE data 行提取 usage（包级函数：
// Anthropic 平台 passthrough 与国产供应商原生 Anthropic 直通共用）。
func parseSSEUsagePassthrough(data string, usage *ClaudeUsage) {
	observeClaudeIterationEvent(data, usage)
	if usage == nil || data == "" || data == "[DONE]" {
		return
	}

	parsed := gjson.Parse(data)
	switch parsed.Get("type").String() {
	case "message_start":
		msgUsage := parsed.Get("message.usage")
		if msgUsage.Exists() {
			usage.InputTokens = int(msgUsage.Get("input_tokens").Int())
			// 与通用解析一致：保留 message_start 已上报的输出用量，message_delta 的累计值随后覆盖。
			if v := msgUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}

			mergeRawAnthropicCacheCreationUsage(msgUsage, usage)
		}
	case "message_delta":
		deltaUsage := parsed.Get("usage")
		if deltaUsage.Exists() {
			if v := deltaUsage.Get("input_tokens").Int(); v > 0 {
				usage.InputTokens = int(v)
			}
			if v := deltaUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}
			mergeRawAnthropicCacheCreationUsage(deltaUsage, usage)
		}
	default:
		usageNode := parsed.Get("usage")
		if !usageNode.Exists() || usageNode.Type == gjson.Null {
			usageNode = parsed.Get("message.usage")
		}
		mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	}

	// Kimi's Anthropic-compatible stream uses input_tokens with two meanings:
	// message_start reports total prompt input, while message_delta reports only
	// uncached input. prompt_tokens remains the total in both events. Normalize
	// to ClaudeUsage's mutually-exclusive buckets so downstream billing does not
	// subtract cache tokens from an already-uncached value.
	usageNode := parsed.Get("usage")
	if parsed.Get("type").String() == "message_start" {
		usageNode = parsed.Get("message.usage")
	}
	if !usageNode.Exists() || usageNode.Type == gjson.Null {
		usageNode = parsed.Get("message.usage")
	}
	input := usageNode.Get("input_tokens")
	if parsed.Get("type").String() == "message_start" && input.Int() > 0 {
		usage.promptInputMayBeTotal = true
	}
	if parsed.Get("type").String() == "message_delta" && input.Exists() && usageNode.Get("prompt_tokens").Int() <= 0 && !usageNode.Get("prompt_cache_miss_tokens").Exists() {
		usage.promptExplicitInputTokens = max(usage.promptExplicitInputTokens, int(input.Int()))
	}
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			if tokens := int(value.Int()); tokens > 0 {
				usage.CacheReadInputTokens = tokens
				break
			}
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
}

// normalizeAnthropicCompatiblePromptUsage converts provider-native OpenAI-style
// prompt/cache fields into Claude's mutually-exclusive usage buckets. Native
// Anthropic responses do not expose these aliases and are left alone.
func normalizeAnthropicCompatiblePromptUsage(usageNode gjson.Result, usage *ClaudeUsage) bool {
	if usage == nil || !usageNode.Exists() {
		return false
	}
	promptTokens := usageNode.Get("prompt_tokens")
	promptCacheHitTokens := usageNode.Get("prompt_cache_hit_tokens")
	promptCacheMissTokens := usageNode.Get("prompt_cache_miss_tokens")
	if (!promptTokens.Exists() || promptTokens.Int() <= 0) &&
		!promptCacheHitTokens.Exists() && !promptCacheMissTokens.Exists() && !usage.promptTotalPresent {
		return false
	}

	cacheReadTokens := usage.CacheReadInputTokens
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			cacheReadTokens = max(int(value.Int()), 0)
			if cacheReadTokens > 0 {
				break
			}
		}
	}

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if cacheReadTokens > 0 || usage.CacheReadInputTokens <= 0 {
		usage.CacheReadInputTokens = cacheReadTokens
	}
	var cacheMissTokens *int
	if promptCacheMissTokens.Exists() && promptCacheMissTokens.Type != gjson.Null {
		value := int(promptCacheMissTokens.Int())
		cacheMissTokens = &value
	}
	normalizeAnthropicPromptTotal(usage, int(promptTokens.Int()), cacheMissTokens)
	return true
}

func parseClaudeUsageFromResponseBody(body []byte) *ClaudeUsage {
	usage := &ClaudeUsage{}
	if len(body) == 0 {
		return usage
	}

	observeClaudeIterationEvent(string(body), usage)
	parsed := gjson.ParseBytes(body)
	usageNode := parsed.Get("usage")
	if !usageNode.Exists() {
		return usage
	}

	usage.InputTokens = int(usageNode.Get("input_tokens").Int())
	usage.OutputTokens = int(usageNode.Get("output_tokens").Int())
	usage.CacheReadInputTokens = int(usageNode.Get("cache_read_input_tokens").Int())

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if usage.CacheReadInputTokens == 0 {
		if cached := usageNode.Get("cached_tokens").Int(); cached > 0 {
			usage.CacheReadInputTokens = int(cached)
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
	return usage
}

// invalidNonStreamingJSONFailoverError 把"上游 2xx 返回非 JSON body"归一为
// failover 错误（包级函数：Anthropic 平台 passthrough 与国产供应商原生
// Anthropic 直通共用）。
func invalidNonStreamingJSONFailoverError(
	ctx context.Context,
	rateLimitService *RateLimitService,
	resp *http.Response,
	account *Account,
	body []byte,
	parseErr error,
	requestedModel ...string,
) *UpstreamFailoverError {
	const statusCode = http.StatusBadGateway

	accountID := int64(0)
	accountName := ""
	retryableOnSameAccount := false
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		retryableOnSameAccount = account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode)
	}

	logger.LegacyPrintf(
		"service.gateway",
		"Account %d(%s): upstream returned non-JSON 2xx response, attempting failover: status=%d request_id=%s error=%v",
		accountID,
		accountName,
		resp.StatusCode,
		resp.Header.Get("x-request-id"),
		parseErr,
	)

	if rateLimitService != nil && account != nil {
		if len(requestedModel) > 0 {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body, requestedModel[0])
		} else {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body)
		}
	}

	return &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           body,
		ResponseHeaders:        resp.Header,
		RetryableOnSameAccount: retryableOnSameAccount,
	}
}

func (s *GatewayService) handleNonStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	requestedModel ...string,
) (*ClaudeUsage, error) {
	c.Set("anthropic_passthrough", true)
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	body, partialUsage, err := s.readNativeMessagesBody(c, resp)
	if err != nil {
		return partialUsage, err
	}

	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		var raw json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			return s.nativeMessagesNonJSONFailure(ctx, c, account, resp, body, err, firstRequestedModel(requestedModel), true)
		}
	}

	if nativeMessagesErrorBody(body) {
		return s.nativeMessagesJSONFailure(ctx, c, account, resp, body, firstRequestedModel(requestedModel))
	}

	usage := parseClaudeUsageFromResponseBody(body)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	prepareOfficialResponse(c, cachedClaudeResponsePolicy(c), resp.Header, nil)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	body = restoreCompositeClientModel(ctx, body)
	body = reverseToolNamesIfPresent(c, body)
	c.Data(resp.StatusCode, contentType, body)
	return usage, nil
}

func classifyAnthropicResponseInputAsCacheRead(body []byte, usage *ClaudeUsage) ([]byte, error) {
	classified, err := sjson.SetBytes(body, "usage.input_tokens", 0)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing input tokens: %w", err)
	}
	classified, err = sjson.SetBytes(classified, "usage.cache_read_input_tokens", usage.CacheReadInputTokens+usage.InputTokens)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing cache read tokens: %w", err)
	}
	return classified, nil
}

func writeAnthropicPassthroughResponseHeaders(dst http.Header, src http.Header, filter *responseheaders.CompiledHeaderFilter) {
	if dst == nil || src == nil {
		return
	}
	if filter != nil {
		responseheaders.WriteFilteredHeaders(dst, src, filter)
		return
	}
	if v := strings.TrimSpace(src.Get("Content-Type")); v != "" {
		dst.Set("Content-Type", v)
	}
	if v := strings.TrimSpace(src.Get("x-request-id")); v != "" {
		dst.Set("x-request-id", v)
	}
}
