package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// ForwardAsAnthropic accepts an Anthropic Messages request body, converts it
// to OpenAI Responses API format, forwards to the OpenAI upstream, and converts
// the response back to Anthropic Messages format. This enables Claude Code
// clients to access OpenAI models through the standard /v1/messages endpoint.
func (s *OpenAIGatewayService) ForwardAsAnthropic(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	promptCacheKey string,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	policy := s.openAIRequestMutationPolicy(ctx, c, account)
	// 工具 Schema 清洗必须先于所有分流：下游每条路径（原生 Anthropic 直通、
	// Chat Completions 转换、Responses 转换）都会把 tools 原样带给上游，而
	// xAI / Moonshot 等严格校验方会因 input_schema 里的 required:null 或
	// type:null 直接 400。
	if sanitized, changed, err := sanitizeOpenAIResponsesToolSchemasForPlatform(body, account.Platform); err != nil {
		return nil, err
	} else if changed {
		body = sanitized
	}
	rememberOpenCodeInboundBody(c, body)
	beginUpstreamResponseModelObservation(c)
	if c != nil && s.settingService != nil && account != nil && account.Type == AccountTypeAPIKey {
		c.Set(redactUpstreamURLContextKey, policy.URLRedactionEnabled)
	}
	ClearActualOpenAIUpstreamEndpoint(c)
	// Web Search 模拟：Chat Completions 转换会丢掉 web_search 工具，纯 web_search
	// 请求在此直接调用搜索 API 构造 Anthropic 响应，不访问上游。
	if groupID := getOpenAIGroupIDFromContext(c); shouldEmulateWebSearchFor(ctx, s.settingService, s.channelService, account, &groupID, body) {
		stream := gjson.GetBytes(body, "stream").Bool()
		w := &openAIBufferedDeliveryWriter{ResponseWriter: c.Writer}
		c.Writer = w
		defer func() { c.Writer = w.ResponseWriter }()
		res, err := writeEmulatedWebSearch(ctx, c, account, body, gjson.GetBytes(body, "model").String(), stream)
		if err != nil {
			return nil, err
		}
		return &OpenAIForwardResult{Model: res.Model, Stream: stream, Duration: res.Duration, ClientContentDelivered: w.delivered}, nil
	}
	if shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	}
	setCodexToolNameReverse(c, nil)
	if _, err := s.prepareCodexAccountIdentitySource(ctx, c, account); err != nil {
		return nil, err
	}

	// 上游协议统一由 resolveUpstreamProtocol 判定（按模型分流时带上游模型目录）。Anthropic 分流必须先于
	// ShouldUseResponsesAPI：Anthropic 协议账号经 probe 落标
	// openai_responses_supported=false，否则会命中 CC 直转。
	routingModel := upstreamRoutingModel(account, body, defaultMappedModel)
	if account.IsOpenCodeGo() && IsOpenCodeUnsupportedModel(routingModel) {
		return nil, writeOpenCodeUnsupportedModelError(c, true, routingModel)
	}
	switch s.resolveUpstreamProtocolFor(ctx, account, APIProtocolAnthropic, routingModel) {
	case APIProtocolAnthropic:
		// 上游为供应商原生 Anthropic 端点：/v1/messages 零转换直通（仅模型名映射 +
		// 少量 body 清洗），完整保留 thinking / tool_use / cache 语义。
		return s.forwardAnthropicViaNativeAnthropicEndpoint(ctx, c, account, body, defaultMappedModel)
	case APIProtocolChatCompletions:
		// 固定 chat_completions 的多协议账号、规则命中 CC 的按模型分流账号，以及
		// 不支持 Responses 的其他 APIKey 账号，均将 Messages 转为 CC。
		return s.forwardAnthropicViaRawChatCompletions(ctx, c, account, body, defaultMappedModel)
	}
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)

	startTime := time.Now()

	// 1. Parse Anthropic request
	var anthropicReq apicompat.AnthropicRequest
	if err := json.Unmarshal(body, &anthropicReq); err != nil {
		return nil, fmt.Errorf("parse anthropic request: %w", err)
	}
	anthropicDigestReq := cloneAnthropicRequestForDigest(&anthropicReq)
	originalModel := anthropicReq.Model
	applyOpenAICompatModelNormalization(&anthropicReq)
	normalizedModel := anthropicReq.Model
	clientStream := anthropicReq.Stream // client's original stream preference

	// 2. Model mapping
	billingModel := resolveOpenAIForwardModel(account, normalizedModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateGPT61RawEffort(body, upstreamModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	promptCacheKey = strings.TrimSpace(promptCacheKey)
	apiKeyID := getAPIKeyIDFromContext(c)
	anthropicDigestChain := ""
	anthropicMatchedDigestChain := ""
	compatPromptCacheInjected := false
	// Grok is outside the gpt-5/codex compat injector, but Claude Code still
	// carries a stable session id. Prefer that as the Grok prompt-cache seed so
	// multi-turn /v1/messages traffic can hit xAI's server-side cache.
	if promptCacheKey == "" && account.Platform == PlatformGrok {
		if sessionSeed := extractClaudeCodeSessionID(c, body); sessionSeed != "" {
			promptCacheKey = sessionSeed
			compatPromptCacheInjected = true
		} else if sessionSeed := promptCacheKeyFromAnthropicMetadataSession(&anthropicReq); sessionSeed != "" {
			promptCacheKey = sessionSeed
			compatPromptCacheInjected = true
		}
	}
	if promptCacheKey == "" && shouldAutoInjectPromptCacheKeyForCompat(upstreamModel) {
		promptCacheKey = promptCacheKeyFromAnthropicMetadataSession(&anthropicReq)
		if promptCacheKey == "" {
			promptCacheKey = deriveAnthropicCacheControlPromptCacheKey(&anthropicReq)
		}
		if promptCacheKey == "" {
			anthropicDigestChain = buildOpenAICompatAnthropicDigestChain(anthropicDigestReq)
			if reusedKey, matchedChain := s.findOpenAICompatAnthropicDigestPromptCacheKey(account, apiKeyID, anthropicDigestChain); reusedKey != "" {
				promptCacheKey = reusedKey
				anthropicMatchedDigestChain = matchedChain
			} else {
				promptCacheKey = promptCacheKeyFromAnthropicDigest(anthropicDigestChain)
			}
		}
		compatPromptCacheInjected = promptCacheKey != ""
	}
	compatReplayTrimmed := false
	compatReplayGuardEnabled := shouldAutoInjectPromptCacheKeyForCompat(upstreamModel)
	compatContinuationEnabled := openAICompatContinuationEnabled(account, upstreamModel)
	previousResponseID := ""
	if compatContinuationEnabled {
		previousResponseID = s.getOpenAICompatSessionResponseID(ctx, c, account, promptCacheKey)
	}
	compatContinuationDisabled := compatContinuationEnabled &&
		s.isOpenAICompatSessionContinuationDisabled(ctx, c, account, promptCacheKey)
	compatTurnState := ""
	// ChatGPT/Codex credentials rely on session_id + x-codex-turn-state; trimming to a
	// sliding 12-message window makes the cached prefix stall at system/tools.
	// Keep full replay there so upstream prompt caching can grow turn by turn.
	if compatReplayGuardEnabled && !account.UsesOpenAICodexProtocol() && previousResponseID == "" && !compatContinuationDisabled {
		compatReplayTrimmed = applyAnthropicCompatFullReplayGuard(&anthropicReq)
	}

	// 3. Convert Anthropic → Responses after compatibility-only replay guard.
	anthropicReq.Model = upstreamModel
	responsesReq, err := apicompat.AnthropicToResponsesWithOptions(&anthropicReq, apicompat.AnthropicToResponsesOptions{
		MinOutputTokens:                configuredMinOutputTokens(s.cfg),
		DeferReasoningEffortValidation: true,
	})
	if err != nil {
		return nil, fmt.Errorf("convert anthropic to responses: %w", err)
	}

	// Upstream always uses streaming (upstream may not support sync mode).
	// The client's original preference determines the response format.
	responsesReq.Stream = true
	isStream := true

	// 3b. Handle BetaFastMode → service_tier: "priority"
	if containsBetaToken(c.GetHeader("anthropic-beta"), claude.BetaFastMode) {
		responsesReq.ServiceTier = "priority"
	}

	// 3c. ChatGPT/Codex accounts whose model supports tool_search get Claude
	// Code's ToolSearch as the native protocol, keeping deferred tools out of
	// the top-level tools.
	if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok &&
		string(accountCodexToolCapabilities(account, upstreamModel)["supports_search_tool"]) == "true" {
		if err := apicompat.ApplyNativeToolSearch(&anthropicReq, responsesReq); err != nil {
			return nil, fmt.Errorf("apply native tool_search: %w", err)
		}
	}

	responsesReq.Model = upstreamModel
	if responsesReq.Reasoning != nil {
		responsesReq.Reasoning.Effort = openAICompatAnthropicReasoningEffort(&anthropicReq, upstreamModel, responsesReq.Reasoning.Effort)
	}
	if previousResponseID != "" {
		responsesReq.PreviousResponseID = previousResponseID
		trimAnthropicCompatResponsesInputToLatestTurn(responsesReq)
	}
	if compatReplayGuardEnabled && !account.UsesOpenAICodexProtocol() {
		appendOpenAICompatClaudeCodeTodoGuard(responsesReq)
	}

	logFields := []zap.Field{
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("normalized_model", normalizedModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", isStream),
	}
	if compatPromptCacheInjected {
		logFields = append(logFields,
			zap.Bool("compat_prompt_cache_key_injected", true),
			zap.String("compat_prompt_cache_key_sha256", hashSensitiveValueForLog(promptCacheKey)),
		)
	}
	if compatReplayTrimmed {
		logFields = append(logFields,
			zap.Bool("compat_full_replay_trimmed", true),
			zap.Int("compat_messages_after_trim", len(anthropicReq.Messages)),
		)
	}
	if previousResponseID != "" {
		logFields = append(logFields,
			zap.Bool("compat_previous_response_id_attached", true),
			zap.String("compat_previous_response_id", truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen)),
		)
	}
	if compatTurnState != "" {
		logFields = append(logFields, zap.Bool("compat_turn_state_attached", true))
	}
	logger.L().Debug("openai messages: model mapping applied", logFields...)
	if account.Platform == PlatformOpenAI {
		apicompat.IncludeWebSearchSources(responsesReq)
	}

	// 4. Marshal Responses request body, then apply the ChatGPT/Codex transform.
	responsesBody, err := json.Marshal(responsesReq)
	if err != nil {
		return nil, fmt.Errorf("marshal responses request: %w", err)
	}
	// responsesReq lives until billing after the stream; only its scalar
	// fields are read from here on, so drop the body-sized input.
	responsesReq.Input = nil

	if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok {
		var reqBody map[string]any
		if err := json.Unmarshal(responsesBody, &reqBody); err != nil {
			return nil, fmt.Errorf("unmarshal for codex transform: %w", err)
		}
		codexResult := applyCodexOAuthTransformWithOptions(reqBody, codexOAuthTransformOptions{
			SkipDefaultInstructions: true,
			PreserveToolCallIDs:     true,
		})
		if codexResult.Error != nil {
			writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", codexResult.Error.Error())
			return nil, codexResult.Error
		}
		setCodexToolNameReverse(c, codexResult.ToolNameReverse)
		forcedTemplateText := ""
		if s.cfg != nil {
			forcedTemplateText = s.cfg.Gateway.ForcedCodexInstructionsTemplate
		}
		templateUpstreamModel := upstreamModel
		if codexResult.NormalizedModel != "" {
			templateUpstreamModel = codexResult.NormalizedModel
		}
		existingInstructions, _ := reqBody["instructions"].(string)
		if strings.TrimSpace(existingInstructions) == "" {
			existingInstructions = extractPromptLikeInstructionsFromInput(reqBody)
		}
		if _, err := applyForcedCodexInstructionsTemplate(reqBody, forcedTemplateText, forcedCodexInstructionsTemplateData{
			ExistingInstructions: strings.TrimSpace(existingInstructions),
			OriginalModel:        originalModel,
			NormalizedModel:      normalizedModel,
			BillingModel:         billingModel,
			UpstreamModel:        templateUpstreamModel,
		}); err != nil {
			return nil, err
		}
		ensureCodexOAuthInstructionsField(reqBody)
		if shouldAutoInjectPromptCacheKeyForCompat(upstreamModel) {
			appendOpenAICompatClaudeCodeTodoGuardToRequestBody(reqBody)
		}
		if codexResult.NormalizedModel != "" {
			upstreamModel = codexResult.NormalizedModel
		}
		if codexResult.PromptCacheKey != "" {
			promptCacheKey = codexResult.PromptCacheKey
		}
		applyCodexAccountIdentityClientMetadataMap(reqBody, codexAccountIdentitySource(c, account), apiKeyID, codexClientSessionID(c))
		delete(reqBody, "prompt_cache_key")
		if shouldAutoInjectPromptCacheKeyForCompat(upstreamModel) {
			compatTurnState = s.getOpenAICompatSessionTurnState(ctx, c, account, promptCacheKey)
		}
		// OAuth codex transform forces stream=true upstream, so always use
		// the streaming response handler regardless of what the client asked.
		isStream = true
		responsesBody, err = json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("remarshal after codex transform: %w", err)
		}
	}

	// For API key accounts (including OpenAI-compatible upstream gateways),
	// ensure promptCacheKey is also propagated via the request body so that
	// upstreams using the Responses API can derive a stable session identifier
	// from prompt_cache_key. This makes our Anthropic /v1/messages compatibility
	// path behave more like a native Responses client.
	if account.Type == AccountTypeAPIKey {
		if trimmedKey := strings.TrimSpace(promptCacheKey); trimmedKey != "" {
			var reqBody map[string]any
			if err := json.Unmarshal(responsesBody, &reqBody); err != nil {
				return nil, fmt.Errorf("unmarshal for prompt cache key injection: %w", err)
			}
			if existing, ok := reqBody["prompt_cache_key"].(string); !ok || strings.TrimSpace(existing) == "" {
				reqBody["prompt_cache_key"] = trimmedKey
				updated, err := json.Marshal(reqBody)
				if err != nil {
					return nil, fmt.Errorf("remarshal after prompt cache key injection: %w", err)
				}
				responsesBody = updated
			}
		}
	}
	if account.Platform == PlatformOpenAI {
		policyBody, changed, policyErr := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, responsesBody)
		if policyErr != nil {
			if IsReasoningEffortPolicyDenied(policyErr) {
				MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
				writeAnthropicError(c, http.StatusForbidden, "forbidden_error", policyErr.Error())
			}
			return nil, policyErr
		}
		if changed {
			responsesBody = policyBody
			if responsesReq.Reasoning != nil {
				responsesReq.Reasoning.Effort = gjson.GetBytes(responsesBody, "reasoning.effort").String()
			}
		}
	}

	setStreamSentModel(c, upstreamModel)
	if err := validateGPT61CompatRequest(responsesBody, upstreamModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}

	// 4c. Apply OpenAI fast policy (may filter service_tier or block the request).
	// Mirrors the Claude anthropic-beta "fast-mode-2026-02-01" filter, but keyed
	// on the body-level service_tier field (priority/flex).
	updatedBody, policyErr := s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, responsesBody)
	if policyErr != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(policyErr, &blocked) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeAnthropicError(c, http.StatusForbidden, "forbidden_error", blocked.Message)
		}
		return nil, policyErr
	}
	responsesBody = updatedBody
	responsesReq.ServiceTier = normalizedOpenAIServiceTierValue(gjson.GetBytes(responsesBody, "service_tier").String())
	grokCacheIdentity := ""
	if account.Platform == PlatformGrok {
		grokIntentBody := responsesBody
		grokCacheIdentity = resolveGrokCacheIdentity(c, grokIntentBody, promptCacheKey, upstreamModel)
		patchedBody, patchErr := patchGrokResponsesBody(grokIntentBody, upstreamModel)
		if patchErr != nil {
			return nil, patchErr
		}
		responsesBody, patchErr = applyGrokResponsesCacheIdentity(patchedBody, grokIntentBody, grokCacheIdentity, account.IsGrokOAuth())
		if patchErr != nil {
			return nil, fmt.Errorf("apply grok prompt cache identity: %w", patchErr)
		}
		responsesBody, patchErr = applyGrokFreeMessagesFunctionToolCacheRoute(responsesBody, grokIntentBody, account, grokCacheIdentity)
		if patchErr != nil {
			return nil, fmt.Errorf("apply grok Free function-tool cache route: %w", patchErr)
		}
	}

	// 5. Get access token
	token, _, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, fmt.Errorf("get access token: %w", err)
	}

	// 6. Build upstream request
	if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok {
		// Messages 兼容桥即使 body 未带 todo-guard/prompt_cache_key 标记（如映射到非
		// gpt-5/codex 模型），也必须让 buildUpstreamRequest 走 bridge 分支，以保留
		// 既有 body/session/conversation 行为。身份头在 post-build 阶段统一恢复。
		setOpenAICompatMessagesBridgeContext(c, true)
	}
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
	var upstreamReq *http.Request
	if account.Platform == PlatformGrok {
		upstreamReq, err = buildGrokResponsesRequest(upstreamCtx, c, account, responsesBody, token, grokCacheIdentity, s.cfg, s.settingService)
	} else {
		upstreamReq, err = s.buildUpstreamRequest(upstreamCtx, c, account, responsesBody, token, isStream, promptCacheKey, false)
	}
	releaseUpstreamCtx()
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}

	// Override session_id with a deterministic UUID derived from the isolated
	// session key, ensuring different API keys produce different upstream sessions.
	if account.Platform != PlatformGrok && promptCacheKey != "" {
		isolatedSessionID := generateSessionUUID(isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), promptCacheKey))
		upstreamReq.Header.Set("session_id", isolatedSessionID)
		if upstreamReq.Header.Get("conversation_id") != "" {
			upstreamReq.Header.Set("conversation_id", isolatedSessionID)
		}
	}
	if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok {
		// buildUpstreamRequest 保留 Messages bridge 的 body/session 兼容行为，并会先
		// 清除身份头。真正发送前恢复完整 Codex 身份，避免 ChatGPT Codex 上游因缺失
		// originator/OpenAI-Beta 返回 404（issue #3901）。
		ensureCodexIdentityHeaders(upstreamReq.Header)
		enforceCodexIdentityHeaders(upstreamReq.Header)
		logger.L().Debug("openai messages: upstream identity restored",
			zap.Int64("account_id", account.ID),
			zap.String("upstream_model", upstreamModel),
			zap.Bool("compat_identity_restored", true),
		)
	}
	if account.UsesOpenAICodexProtocol() && promptCacheKey != "" && strings.TrimSpace(c.GetHeader("conversation_id")) == "" {
		upstreamReq.Header.Del("conversation_id")
	}
	if compatTurnState != "" && upstreamReq.Header.Get("x-codex-turn-state") == "" {
		upstreamReq.Header.Set("x-codex-turn-state", compatTurnState)
	}

	// 7. Send request
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	// Grok may reject encrypted reasoning replayed under a different OAuth
	// account/cache identity. Match forwardGrokResponses: one strip+retry before
	// treating the 400 as a hard failure / failover trigger.
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if account.Platform != PlatformGrok {
				break
			}
			upstreamCtxRetry, releaseRetry := detachUpstreamContext(ctx)
			upstreamReq, err = buildGrokResponsesRequest(upstreamCtxRetry, c, account, responsesBody, token, grokCacheIdentity, s.cfg, s.settingService)
			releaseRetry()
			if err != nil {
				return nil, fmt.Errorf("build grok retry request: %w", err)
			}
		}
		resp, err = s.doOpenAIUpstream(upstreamReq, proxyURL, account)
		if err != nil {
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
		}
		if account.Platform != PlatformGrok || !policy.OpenAIEncryptedReasoningRetryEnabled || attempt > 0 || resp.StatusCode != http.StatusBadRequest {
			break
		}
		respBody := s.readUpstreamErrorBody(resp)
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		// Prefer explicit decrypt errors; also strip once on any 400 when the
		// outbound body still carries reasoning.encrypted_content (account
		// switch often returns opaque "Upstream error: 400").
		shouldStrip := isGrokInvalidEncryptedContentResponse(resp.StatusCode, respBody) ||
			requestHasGrokEncryptedReasoning(responsesBody)
		if !shouldStrip {
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			break
		}
		retryBody, changed, trimErr := trimGrokInvalidEncryptedContentRetryBody(responsesBody)
		if trimErr != nil {
			return nil, fmt.Errorf("prepare Grok invalid encrypted_content retry: %w", trimErr)
		}
		if !changed {
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			break
		}
		responsesBody = retryBody
		logger.L().Info("openai messages: retrying after stripping invalid Grok encrypted_content",
			zap.Int64("account_id", account.ID),
			zap.Bool("cache_identity_present", strings.TrimSpace(grokCacheIdentity) != ""),
			zap.String("upstream_error_preview", truncateOpenAIWSLogValue(string(respBody), 240)),
		)
	}
	defer func() { _ = resp.Body.Close() }()

	// 8. Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		if !agentIdentityTaskRecoveryWasTried(ctx) && s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, respBody) {
			expectedTaskID := account.GetCredential("task_id")
			if err := s.recoverAgentIdentityTask(ctx, account, expectedTaskID); err != nil {
				return nil, fmt.Errorf("agent identity task recovery failed: %w", err)
			}
			return s.ForwardAsAnthropic(markAgentIdentityTaskRecoveryTried(ctx), c, account, body, promptCacheKey, defaultMappedModel)
		}
		if previousResponseID != "" && (isOpenAICompatPreviousResponseNotFound(resp.StatusCode, upstreamMsg, respBody) || isOpenAICompatPreviousResponseUnsupported(resp.StatusCode, upstreamMsg, respBody)) {
			if isOpenAICompatPreviousResponseUnsupported(resp.StatusCode, upstreamMsg, respBody) {
				s.disableOpenAICompatSessionContinuation(ctx, c, account, promptCacheKey)
			} else {
				s.deleteOpenAICompatSessionResponseID(ctx, c, account, promptCacheKey)
			}
			logger.L().Info("openai messages: previous_response_id unavailable, retrying without continuation",
				zap.Int64("account_id", account.ID),
				zap.String("previous_response_id", truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen)),
				zap.String("upstream_model", upstreamModel),
			)
			return s.ForwardAsAnthropic(ctx, c, account, body, promptCacheKey, defaultMappedModel)
		}
		// Grok account-switched history often fails decrypt; strip encrypted
		// reasoning once at the client-body level so failover accounts can accept
		// the multi-turn tool continuation instead of cascading 400s.
		if policy.OpenAIEncryptedReasoningRetryEnabled && account.Platform == PlatformGrok &&
			isGrokInvalidEncryptedContentResponse(resp.StatusCode, respBody) &&
			!grokEncryptedContentStripRetried(ctx) {
			if strippedBody, ok := stripAnthropicThinkingSignatures(body); ok {
				logger.L().Info("openai messages: stripping thinking signatures for Grok failover retry",
					zap.Int64("account_id", account.ID),
				)
				return s.ForwardAsAnthropic(markGrokEncryptedContentStripRetried(ctx), c, account, strippedBody, promptCacheKey, defaultMappedModel)
			}
		}
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		// Non-failover error: return Anthropic-formatted error to client
		return s.handleAnthropicErrorResponse(resp, c, account, billingModel)
	}
	if account.Platform == PlatformGrok && account.Type == AccountTypeOAuth && !account.IsShadow() {
		s.updateGrokUsageFromResponse(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.Header, resp.StatusCode)
	}

	if account.UsesOpenAICodexProtocol() && promptCacheKey != "" {
		if turnState := strings.TrimSpace(resp.Header.Get("x-codex-turn-state")); turnState != "" {
			s.bindOpenAICompatSessionTurnState(ctx, c, account, promptCacheKey, turnState)
		}
	}

	// 9. Handle normal response
	// Upstream is always streaming; choose response format based on client preference.
	var result *OpenAIForwardResult
	var handleErr error
	if clientStream {
		result, handleErr = s.handleAnthropicStreamingResponse(resp, c, account, originalModel, billingModel, upstreamModel, startTime)
	} else {
		// Client wants JSON: buffer the streaming response and assemble a JSON reply.
		result, handleErr = s.handleAnthropicBufferedStreamingResponse(resp, c, account, originalModel, billingModel, upstreamModel, startTime)
	}

	// cyber_policy：标记已设、error 已按 Anthropic 格式发给客户端。丢弃 result、返回哨兵，
	// 使 handler 落入 tokens=0 免费用量行（对齐 /v1/responses），不计费、不 failover。
	if GetOpsCyberPolicy(c) != nil {
		if handleErr == nil {
			handleErr = errOpenAICyberPolicyForwarded
		}
		if result != nil && result.NativeSearchCount > 0 {
			return &OpenAIForwardResult{NativeSearchCount: result.NativeSearchCount}, handleErr
		}
		return nil, handleErr
	}

	// Propagate ServiceTier and ReasoningEffort to result for billing
	if handleErr == nil && result != nil {
		if compatContinuationEnabled && promptCacheKey != "" && result.ResponseID != "" {
			s.bindOpenAICompatSessionResponseID(ctx, c, account, promptCacheKey, result.ResponseID)
		}
		if promptCacheKey != "" && anthropicDigestChain != "" {
			s.bindOpenAICompatAnthropicDigestPromptCacheKey(account, apiKeyID, anthropicDigestChain, promptCacheKey, anthropicMatchedDigestChain)
		}
		// 计费 tier 优先采用上游回显值；上游未回显时回退到最终出站 body（经过
		// fast policy filter/force 之后）里的 tier。
		if tier := resolvedOpenAIUpstreamServiceTier(c, extractOpenAIServiceTierFromBody(responsesBody)); tier != nil {
			result.ServiceTier = tier
		}
		if responsesReq.Reasoning != nil && responsesReq.Reasoning.Effort != "" {
			re := responsesReq.Reasoning.Effort
			result.ReasoningEffort = &re
		}
	}

	// Extract and save Codex usage snapshot from response headers (for OAuth accounts).
	// 排除 spark 影子:其 codex_* 仅由 QueryUsage(/wham/usage bengalfox)更新(外审第7轮 P1)。
	if handleErr == nil && account.Type == AccountTypeOAuth && !account.IsShadow() && account.Platform != PlatformGrok {
		if snapshot := ParseCodexRateLimitHeaders(resp.Header); snapshot != nil {
			s.updateCodexUsageSnapshot(ctx, account.ID, snapshot)
		}
	} else if handleErr == nil && account.IsShadow() && account.ParentAccountID != nil {
		notifyOpenAIAutoReset(*account.ParentAccountID)
	}

	stampOpenAIResponsesUpstreamEndpoint(c, result)
	return result, handleErr
}

func ensureCodexOAuthInstructionsField(reqBody map[string]any) {
	if reqBody == nil {
		return
	}
	if value, ok := reqBody["instructions"]; !ok || value == nil {
		reqBody["instructions"] = ""
		return
	}
	if _, ok := reqBody["instructions"].(string); !ok {
		reqBody["instructions"] = ""
	}
}

// handleAnthropicErrorResponse reads an upstream error and returns it in
// Anthropic error format.
func (s *OpenAIGatewayService) handleAnthropicErrorResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	requestedModel ...string,
) (*OpenAIForwardResult, error) {
	return s.handleCompatErrorResponse(resp, c, account, writeAnthropicError, requestedModel...)
}

// handleAnthropicBufferedStreamingResponse reads all Responses SSE events from
// the upstream streaming response, finds the terminal event (response.completed
// / response.incomplete / response.failed), converts the complete response to
// Anthropic Messages JSON format, and writes it to the client.
// This is used when the client requested stream=false but the upstream is always
// streaming.
func (s *OpenAIGatewayService) handleAnthropicBufferedStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	startTime time.Time,
) (result *OpenAIForwardResult, resultErr error) {
	requestID := resp.Header.Get("x-request-id")

	finalResponse, usage, acc, prior, err := s.readOpenAICompatBufferedTerminalWithUsage(resp, c, account, "openai messages buffered", requestID, s.observeMessagesUsage)
	defer func() {
		if resultErr != nil && result == nil {
			result = openAICompatBufferedPartialUsageResult(c, resp, finalResponse, usage, prior, originalModel, billingModel, upstreamModel, startTime)
		}
	}()
	if err != nil {
		var readErr *openAICompatBufferedReadError
		if errors.As(err, &readErr) && readErr != nil {
			return nil, readErr.cause
		}
		return nil, err
	}

	if finalResponse == nil {
		writeAnthropicError(c, http.StatusBadGateway, "api_error", "Upstream stream ended without a terminal response event")
		return nil, fmt.Errorf("upstream stream ended without terminal event")
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	prior.apply(observer)
	observer.Observe(finalResponse.Model, true)
	observer.ObserveServiceTier(finalResponse.ServiceTier, true)

	if strings.TrimSpace(finalResponse.Status) == "failed" {
		payload, _ := json.Marshal(gin.H{"type": "response.failed", "response": finalResponse})
		if hit, code, msg := detectOpenAICyberPolicy(payload); hit {
			MarkOpsCyberPolicy(c, CyberPolicyMark{
				Code:           code,
				Message:        msg,
				Body:           truncateString(string(payload), 4096),
				UpstreamStatus: http.StatusOK,
				UpstreamInTok:  usage.InputTokens,
				UpstreamOutTok: usage.OutputTokens,
			})
			clientMsg := msg
			if clientMsg == "" {
				clientMsg = "Request blocked by upstream cyber-security policy"
			}
			writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", clientMsg)
			return nil, fmt.Errorf("openai cyber_policy: %s", msg)
		}
		message := openAICompatFailedResponseMessage(finalResponse)
		if openAIStreamFailedEventShouldFailover(payload, message) {
			return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, payload, message, upstreamModel, resp.Header)
		}
		message = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payload, message)
		// 统一走语义状态推断 + body 归一化（与 /v1/responses 路径一致），
		// 使按错误码配置的透传规则可命中。
		if status, errType, errMsg, matched := applyOpenAIStreamFailedErrorPassthroughRule(
			c, account.Platform, payload, message,
		); matched {
			if errMsg == "" {
				errMsg = message
			}
			WriteAnthropicError(c, status, errType, errType, "", errMsg, FilledAnthropicRequestID(c), false)
			return nil, fmt.Errorf("upstream response failed (passthrough): %s", errMsg)
		}
		writeAnthropicError(c, http.StatusBadGateway, "api_error", message)
		return nil, fmt.Errorf("upstream response failed: %s", message)
	}
	if strings.TrimSpace(finalResponse.Status) == "completed" {
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, "response.completed", false)
	}

	// When the terminal event has an empty output array, reconstruct from
	// accumulated delta events so the client receives the full content.
	acc.SupplementResponseOutput(finalResponse)

	anthropicResp := apicompat.ResponsesToAnthropic(finalResponse, compositeClientModel(c.Request.Context(), originalModel))

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	delivered := writeOpenAIConvertedJSON(c, &usage, anthropicResp)

	result = &OpenAIForwardResult{
		NativeSearchCount:             prior.nativeSearchCount,
		SearchCount:                   prior.grokSearchCount,
		ClientContentDelivered:        delivered,
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		ResponseID:                    finalResponse.ID,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}
	return result, nil
}

// Preserve observed usage on failed buffered attempts. The handler decides
// whether to retry and replaces this snapshot before the next attempt; only
// the final attempt can reach failure settlement.
func openAICompatBufferedPartialUsageResult(c *gin.Context, resp *http.Response, response *apicompat.ResponsesResponse, usage OpenAIUsage, prior openAICompatPriorModelAudit, originalModel, billingModel, upstreamModel string, startTime time.Time) *OpenAIForwardResult {
	if !hasOpenAIPartialUsage(&usage) && prior.nativeSearchCount == 0 && prior.grokSearchCount == 0 {
		return nil
	}
	result := &OpenAIForwardResult{
		NativeSearchCount:             prior.nativeSearchCount,
		SearchCount:                   prior.grokSearchCount,
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}
	if response != nil {
		result.ResponseID = response.ID
	}
	return result
}

func isOpenAICompatResponsesTerminalEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error":
		return true
	default:
		return false
	}
}

func (s *OpenAIGatewayService) recordOpenAIMessagesStreamUpstreamError(c *gin.Context, account *Account, upstreamRequestID, kind, message string) {
	if c == nil {
		return
	}
	message = sanitizeUpstreamErrorMessage(message)
	setOpsUpstreamError(c, http.StatusBadGateway, message, "")
	event := OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           PlatformOpenAI,
		UpstreamStatusCode: http.StatusBadGateway,
		UpstreamRequestID:  strings.TrimSpace(upstreamRequestID),
		Kind:               kind,
		Message:            message,
	}
	if account != nil {
		event.Platform = account.Platform
		event.AccountID = account.ID
		event.AccountName = account.Name
	}
	appendOpsUpstreamError(c, event)
}

func isOpenAICompatDoneSentinelLine(line string) bool {
	payload, ok := extractOpenAISSEDataLine(line)
	return ok && strings.TrimSpace(payload) == "[DONE]"
}

// openAICompatBufferedReadError 只标记错误发生在上游响应体读取阶段；
// 具体端点自行决定是否允许重放请求，避免共享读取器扩大重试范围。
type openAICompatBufferedReadError struct {
	cause error
}

func (e *openAICompatBufferedReadError) Error() string { return e.cause.Error() }
func (e *openAICompatBufferedReadError) Unwrap() error { return e.cause }

func openAICompatTerminalResponse(event *apicompat.ResponsesStreamEvent, payload []byte) *apicompat.ResponsesResponse {
	if event == nil {
		return nil
	}
	if event.Response != nil {
		return event.Response
	}
	switch strings.TrimSpace(event.Type) {
	case "response.failed", "error":
		message := extractOpenAISSEErrorMessage(payload)
		if message == "" {
			message = "Upstream response failed"
		}
		return &apicompat.ResponsesResponse{
			Status: "failed",
			Error:  &apicompat.ResponsesError{Code: event.Code, Message: message},
		}
	default:
		return nil
	}
}

func openAICompatBufferedPriorModel(event *apicompat.ResponsesStreamEvent) (string, bool) {
	if event == nil || event.Response == nil || isOpenAICompatResponsesTerminalEvent(event.Type) {
		return "", false
	}
	model := strings.TrimSpace(event.Response.Model)
	if model == "" {
		return "", false
	}
	return model, true
}

// openAICompatPriorModelAudit 是一次缓冲读取的固定大小审计状态。
// 只有 Grok 折叠非终止 model：保留一条按既有上限截断的声明和冲突位。
// 后面的不同声明只置冲突，不按事件数量或原文长度继续保存。
type openAICompatPriorModelAudit struct {
	nativeSearchCount int
	grokSearchCount   int
	enabled           bool
	observer          upstreamResponseModelObserver
}

func newOpenAICompatPriorModelAudit(account *Account) openAICompatPriorModelAudit {
	return openAICompatPriorModelAudit{enabled: account != nil && account.IsGrok()}
}

func (a *openAICompatPriorModelAudit) record(event *apicompat.ResponsesStreamEvent) {
	if a == nil || !a.enabled {
		return
	}
	model, ok := openAICompatBufferedPriorModel(event)
	if !ok {
		return
	}
	a.observer.Observe(model, false)
}

func (a openAICompatPriorModelAudit) apply(observer *upstreamResponseModelObserver) {
	if !a.enabled || observer == nil {
		return
	}
	if a.observer.first != "" {
		observer.Observe(a.observer.first, false)
	}
	if a.observer.conflict {
		observer.conflict = true
	}
}

func (s *OpenAIGatewayService) readOpenAICompatBufferedTerminal(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	logPrefix string,
	requestID string,
) (*apicompat.ResponsesResponse, OpenAIUsage, *apicompat.BufferedResponseAccumulator, openAICompatPriorModelAudit, error) {
	return s.readOpenAICompatBufferedTerminalWithUsage(resp, c, account, logPrefix, requestID, func(payload []byte, event *apicompat.ResponsesStreamEvent, usage *OpenAIUsage) {
		s.parseSSEUsageBytesWithType(payload, event.Type, usage)
	})
}

func (s *OpenAIGatewayService) readOpenAICompatBufferedTerminalWithUsage(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	logPrefix string,
	requestID string,
	observeUsage func([]byte, *apicompat.ResponsesStreamEvent, *OpenAIUsage),
) (*apicompat.ResponsesResponse, OpenAIUsage, *apicompat.BufferedResponseAccumulator, openAICompatPriorModelAudit, error) {
	acc := apicompat.NewBufferedResponseAccumulator()
	acc.XAIServerSideSearch = account != nil && account.IsGrok()
	outputSlots := &openAICompatOutputSlots{xaiServerSideSearch: acc.XAIServerSideSearch}
	var usage OpenAIUsage
	if resp == nil || resp.Body == nil {
		return nil, usage, acc, openAICompatPriorModelAudit{}, errors.New("upstream response body is nil")
	}
	var searches openAINativeSearchCounter
	countNative := openAINativeSearchPriced(c, account)
	var grokSearch grokSearchStreamCounter
	prior := newOpenAICompatPriorModelAudit(account)
	recordPrior := func(payload string, event *apicompat.ResponsesStreamEvent) {
		if countNative {
			searches.observeConverted(payload, event)
			prior.nativeSearchCount = searches.count()
		}
		if acc.XAIServerSideSearch {
			grokSearch.observe([]byte(payload), event.Type)
			prior.grokSearchCount = grokSearch.count
		}
		prior.record(event)
	}

	scanner := s.newUpstreamSSEScanner(resp.Body)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var timeoutCh <-chan time.Time
	var timeoutTimer *time.Timer
	resetTimeout := func() {
		if streamInterval <= 0 {
			return
		}
		if timeoutTimer == nil {
			timeoutTimer = time.NewTimer(streamInterval)
			timeoutCh = timeoutTimer.C
			return
		}
		if !timeoutTimer.Stop() {
			select {
			case <-timeoutTimer.C:
			default:
			}
		}
		timeoutTimer.Reset(streamInterval)
	}
	stopTimeout := func() {
		if timeoutTimer == nil {
			return
		}
		if !timeoutTimer.Stop() {
			select {
			case <-timeoutTimer.C:
			default:
			}
		}
	}
	resetTimeout()
	defer stopTimeout()

	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	go func() {
		defer close(events)
		for scanner.Scan() {
			if !queueBudget.acquire(len(scanner.Bytes()), done) {
				return
			}
			select {
			case events <- scanEvent{line: scanner.Text()}:
			case <-done:
				queueBudget.release(len(scanner.Bytes()))
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case events <- scanEvent{err: err}:
			case <-done:
			}
		}
	}()
	defer close(done)

	var parser openAICompatSSEFrameParser
	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				if frame, ok := parser.Finish(); ok {
					payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
					payload = string(restoreCodexToolNamesFromContext(c, []byte(payload)))
					outputSlots.Observe([]byte(payload))
					var event apicompat.ResponsesStreamEvent
					if err := json.Unmarshal([]byte(payload), &event); err == nil {
						observeUsage([]byte(payload), &event, &usage)
						acc.ProcessEvent(&event)
						recordPrior(payload, &event)
						if response := openAICompatTerminalResponse(&event, []byte(payload)); isOpenAICompatResponsesTerminalEvent(event.Type) && response != nil {
							if event.Usage != nil {
								if response.Usage == nil {
									response.Usage = event.Usage
								}
							}
							outputSlots.fillTerminalOutput(event.Type, response)
							return response, usage, acc, prior, nil
						}
					}
				}
				return nil, usage, acc, prior, nil
			}
			resetTimeout()
			if ev.err != nil {
				if !errors.Is(ev.err, context.Canceled) && !errors.Is(ev.err, context.DeadlineExceeded) {
					logger.L().Warn(logPrefix+": read error",
						zap.Error(ev.err),
						zap.String("request_id", requestID),
					)
				}
				return nil, usage, acc, prior, &openAICompatBufferedReadError{cause: ev.err}
			}

			if isOpenAICompatDoneSentinelLine(ev.line) {
				return nil, usage, acc, prior, nil
			}
			frame, ok := parser.AddLine(ev.line)
			if !ok {
				continue
			}
			payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
			payload = string(restoreCodexToolNamesFromContext(c, []byte(payload)))
			outputSlots.Observe([]byte(payload))

			var event apicompat.ResponsesStreamEvent
			if err := json.Unmarshal([]byte(payload), &event); err != nil {
				logger.L().Warn(logPrefix+": failed to parse event",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
				continue
			}
			observeUsage([]byte(payload), &event, &usage)

			acc.ProcessEvent(&event)
			recordPrior(payload, &event)

			if response := openAICompatTerminalResponse(&event, []byte(payload)); isOpenAICompatResponsesTerminalEvent(event.Type) && response != nil {
				if event.Usage != nil {
					if response.Usage == nil {
						response.Usage = event.Usage
					}
				}
				outputSlots.fillTerminalOutput(event.Type, response)
				return response, usage, acc, prior, nil
			}

		case <-timeoutCh:
			_ = resp.Body.Close()
			logger.L().Warn(logPrefix+": data interval timeout",
				zap.String("request_id", requestID),
				zap.Duration("interval", streamInterval),
			)
			return nil, usage, acc, prior, fmt.Errorf("stream data interval timeout")
		}
	}
}

// handleAnthropicStreamingResponse reads Responses SSE events from upstream,
// converts each to Anthropic SSE events, and writes them to the client.
// When StreamKeepaliveInterval is configured, it uses a goroutine + channel
// pattern to send Anthropic ping events during periods of upstream silence,
// preventing proxy/client timeout disconnections.
func (s *OpenAIGatewayService) handleAnthropicStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	state := apicompat.NewResponsesEventToAnthropicState()
	state.Model = compositeClientModel(c.Request.Context(), originalModel)
	state.XAIServerSideSearch = account != nil && account.IsGrok()
	var usage OpenAIUsage
	responseID := ""
	var firstTokenMs *int
	firstChunk := true
	clientDisconnected := false
	clientOutputStarted := false
	sawUpstreamLine := false
	var streamFailoverErr error
	var streamNonFailoverErr error
	terminalEventType := ""
	var grokSearch grokSearchStreamCounter
	var nativeSearch openAINativeSearchCounter
	countNative := openAINativeSearchPriced(c, account)
	countSearch := account != nil && account.IsGrok()

	scanner := s.newUpstreamSSEScanner(resp.Body)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}

	// resultWithUsage builds the final result snapshot.
	var delivered, heldContent bool
	resultWithUsage := func() *OpenAIForwardResult {
		out := &OpenAIForwardResult{
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			ResponseID:                    responseID,
			ClientContentDelivered:        delivered,
			Usage:                         usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
			ClientDisconnect:              clientDisconnected,
		}
		out.NativeSearchCount = nativeSearch.count()
		out.SearchCount = grokSearch.count
		return out
	}

	// Until the first content_block_delta the translated prelude is held, so a
	// failure before any content reaches the client still fails over and the
	// next attempt starts a fresh message.
	var held strings.Builder
	emit := func(sse string, release bool) error {
		if !clientOutputStarted && !release {
			_, _ = held.WriteString(sse)
			return nil
		}
		writeStreamHeaders()
		if held.Len() > 0 {
			sse = held.String() + sse
			held.Reset()
		}
		if _, err := fmt.Fprint(c.Writer, sse); err != nil {
			return err
		}
		delivered = delivered || heldContent
		heldContent = false
		clientOutputStarted = true
		return nil
	}
	// A failure that does not fail over still shows the client the prelude it
	// would have seen without holding.
	releaseHeld := func() {
		if held.Len() > 0 && !clientDisconnected && emit("", true) == nil {
			c.Writer.Flush()
		}
	}

	// processDataLine handles a single "data: ..." SSE line from upstream.
	processDataLine := func(payload string) bool {
		payload = string(restoreCodexToolNamesFromContext(c, []byte(payload)))
		if firstChunk {
			firstChunk = false
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}
		// 同 chat_completions 路径：TTFT 与投递标记拆开门控，标记只认真实内容帧，
		// 避免上游零投递（只回错误帧/前导帧）的请求被计费 = 多算。
		if openAIResponsesStreamEventDeliversRealContent(
			payload, strings.TrimSpace(gjson.Get(payload, "type").String()),
		) {
			c.Set(GatewayUpstreamDeliveredKey, true)
		}
		if countSearch {
			grokSearch.observe([]byte(payload), "")
		}

		var event apicompat.ResponsesStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			logger.L().Warn("openai messages stream: failed to parse event",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			return false
		}
		if countNative {
			nativeSearch.observeConverted(payload, &event)
		}
		observer.ObserveOpenAI([]byte(payload), event.Type)
		s.observeMessagesUsage([]byte(payload), &event, &usage)

		eventType := strings.TrimSpace(event.Type)
		isBareErrorEvent := eventType == "error"
		isTerminalEvent := isOpenAICompatResponsesTerminalEvent(eventType) || isBareErrorEvent
		if isTerminalEvent {
			terminalEventType = eventType
			if event.Response != nil {
				if id := strings.TrimSpace(event.Response.ID); id != "" {
					responseID = id
				}
			}
			// cyber_policy 致命不可重试：标记供 handler 事后记录；以 Anthropic SSE error 事件
			// 回写让客户端感知并停止重试（F4），丢弃后续转换输出。
			if eventType == "response.failed" || isBareErrorEvent {
				payloadBytes := []byte(payload)
				if hit, code, msg := detectOpenAICyberPolicy(payloadBytes); hit {
					MarkOpsCyberPolicy(c, CyberPolicyMark{
						Code:           code,
						Message:        msg,
						Body:           truncateString(payload, 4096),
						UpstreamStatus: http.StatusOK,
						UpstreamInTok:  usage.InputTokens,
						UpstreamOutTok: usage.OutputTokens,
					})
					if !clientDisconnected {
						clientMsg := msg
						if clientMsg == "" {
							clientMsg = "Request blocked by upstream cyber-security policy"
						}
						if emit(buildAnthropicStreamErrorSSE(MessagesErrorType(c, http.StatusBadRequest, "invalid_request_error"), clientMsg), true) == nil {
							c.Writer.Flush()
						}
						clientDisconnected = true
					}
					return true
				}
				message := extractOpenAISSEErrorMessage(payloadBytes)
				// Once Anthropic output has started, switching accounts would splice
				// two model streams together. Surface a proper Anthropic error event
				// instead of returning a failover error that the handler cannot retry.
				shouldFailover := openAIStreamFailedEventShouldFailover(payloadBytes, message)
				if isBareErrorEvent {
					shouldFailover = openAIStreamErrorEventShouldFailover(payloadBytes, message)
				}
				if !clientOutputStarted && shouldFailover {
					streamFailoverErr = s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, payloadBytes, message, upstreamModel, resp.Header)
					return true
				}
				s.handleOpenAIStreamTerminalAccountSideEffects(c, account, payloadBytes, message, resp.Header, upstreamModel)
				message = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payloadBytes, message)
				errStatus, errType, errMsg := http.StatusBadGateway, "api_error", message
				var ruleRequestID string
				// 统一走语义状态推断 + body 归一化（与 /v1/responses 路径一致），
				// 使按错误码配置的透传规则可命中。
				if status, et, em, matched := applyOpenAIStreamFailedErrorPassthroughRule(
					c, account.Platform, payloadBytes, message,
				); matched {
					if em == "" {
						em = errMsg
					}
					errStatus, errType, errMsg = status, et, em
					ruleRequestID = FilledAnthropicRequestID(c)
					MarkResponseCommitted(c)
				}
				if !clientDisconnected {
					if !clientOutputStarted && held.Len() == 0 {
						WriteAnthropicError(c, errStatus, errType, errType, "", errMsg, FilledAnthropicRequestID(c), false)
						clientOutputStarted = true
					} else {
						c.Set(OpsAnthropicErrorTypeKey, errType)
						if emit(anthropicErrorFrame(errType, "", errMsg, ruleRequestID), true) == nil {
							c.Writer.Flush()
						}
					}
				}
				streamNonFailoverErr = fmt.Errorf("upstream response failed: %s", errMsg)
				return true
			}
		}

		// Convert to Anthropic events
		events := apicompat.ResponsesEventToAnthropicEvents(&event, state)
		if !clientDisconnected {
			for _, evt := range events {
				sse, err := apicompat.ResponsesAnthropicEventToSSE(evt)
				if err != nil {
					logger.L().Warn("openai messages stream: failed to marshal event",
						zap.Error(err),
						zap.String("request_id", requestID),
					)
					continue
				}
				heldContent = heldContent || anthropicEventHasContent(evt)
				if err := emit(sse, isTerminalEvent || evt.Type == "content_block_delta"); err != nil {
					clientDisconnected = true
					logger.L().Info("openai messages stream: client disconnected, continuing to drain upstream for billing",
						zap.String("request_id", requestID),
					)
					break
				}
			}
		}
		// gin's Flush commits the 200 header first; flushing while the prelude
		// is held would make the attempt ineligible for failover.
		if clientOutputStarted && len(events) > 0 && !clientDisconnected {
			c.Writer.Flush()
		}
		return isTerminalEvent
	}

	// finalizeStream sends any remaining Anthropic events and returns the result.
	finalizeStream := func() (*OpenAIForwardResult, error) {
		if streamFailoverErr != nil {
			return resultWithUsage(), streamFailoverErr
		}
		if streamNonFailoverErr != nil {
			return resultWithUsage(), streamNonFailoverErr
		}
		if finalEvents := apicompat.FinalizeResponsesAnthropicStream(state); len(finalEvents) > 0 && !clientDisconnected {
			for _, evt := range finalEvents {
				sse, err := apicompat.ResponsesAnthropicEventToSSE(evt)
				if err != nil {
					continue
				}
				heldContent = heldContent || anthropicEventHasContent(evt)
				if err := emit(sse, true); err != nil {
					clientDisconnected = true
					logger.L().Info("openai messages stream: client disconnected during final flush",
						zap.String("request_id", requestID),
					)
					break
				}
			}
			if !clientDisconnected {
				c.Writer.Flush()
			}
		}
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, terminalEventType, clientDisconnected)
		return resultWithUsage(), nil
	}

	// The handler supplies the error for an unwritten response or a tracked
	// keepalive. Once content or a queue ping has committed SSE, finish it here.
	finishReadError := func(err error) (*OpenAIForwardResult, error) {
		releaseHeld()
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn("openai messages stream: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
		writeOpenAIMessagesStreamReadError(c, err, clientDisconnected, sawUpstreamLine)
		return resultWithUsage(), fmt.Errorf("stream usage incomplete: %w", err)
	}
	missingTerminalErr := func() (*OpenAIForwardResult, error) {
		if !clientOutputStarted && c.Request.Context().Err() != nil {
			clientDisconnected = true
		}
		result := resultWithUsage()
		if clientDisconnected {
			return result, fmt.Errorf("stream usage incomplete: missing terminal event")
		}
		message := "OpenAI messages stream ended before a terminal event"
		if !clientOutputStarted {
			return result, s.newOpenAIStreamFailoverError(c, account, false, requestID, nil, message)
		}
		s.recordOpenAIMessagesStreamUpstreamError(c, account, requestID, "stream_missing_terminal", message)
		return result, fmt.Errorf("stream usage incomplete: missing terminal event")
	}
	processFrame := func(frame openAICompatSSEFrame) bool {
		payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
		return processDataLine(payload)
	}

	// ── Determine keepalive interval ──
	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}

	// ── No keepalive: fast synchronous path (no goroutine overhead) ──
	if streamInterval <= 0 && keepaliveInterval <= 0 {
		var parser openAICompatSSEFrameParser
		for scanner.Scan() {
			sawUpstreamLine = true
			line := scanner.Text()
			if isOpenAICompatDoneSentinelLine(line) {
				return missingTerminalErr()
			}
			frame, ok := parser.AddLine(line)
			if !ok {
				continue
			}
			if processFrame(frame) {
				return finalizeStream()
			}
		}
		if err := scanner.Err(); err != nil {
			return finishReadError(err)
		}
		if frame, ok := parser.Finish(); ok {
			if strings.TrimSpace(frame.Data) == "[DONE]" {
				return missingTerminalErr()
			}
			if processFrame(frame) {
				return finalizeStream()
			}
		}
		return missingTerminalErr()
	}

	// ── With keepalive: goroutine + channel + select ──
	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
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
	go func() {
		defer close(events)
		for scanner.Scan() {
			atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			if !sendEvent(scanEvent{line: scanner.Text()}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}()
	defer close(done)

	var keepaliveTicker *time.Ticker
	if keepaliveInterval > 0 {
		keepaliveTicker = time.NewTicker(keepaliveInterval)
		defer keepaliveTicker.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTicker != nil {
		keepaliveCh = keepaliveTicker.C
	}
	lastDataAt := time.Now()
	var parser openAICompatSSEFrameParser

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				// Upstream closed
				if frame, ok := parser.Finish(); ok {
					if strings.TrimSpace(frame.Data) == "[DONE]" {
						return missingTerminalErr()
					}
					if processFrame(frame) {
						return finalizeStream()
					}
				}
				return missingTerminalErr()
			}
			if ev.err != nil {
				return finishReadError(ev.err)
			}
			sawUpstreamLine = true
			lastDataAt = time.Now()
			line := ev.line
			if isOpenAICompatDoneSentinelLine(line) {
				return missingTerminalErr()
			}
			frame, ok := parser.AddLine(line)
			if !ok {
				continue
			}
			if processFrame(frame) {
				return finalizeStream()
			}

		case <-intervalCh:
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return resultWithUsage(), fmt.Errorf("stream usage incomplete after timeout")
			}
			logger.L().Warn("openai messages stream: data interval timeout",
				zap.String("request_id", requestID),
				zap.String("model", originalModel),
				zap.Duration("interval", streamInterval),
			)
			releaseHeld()
			return resultWithUsage(), fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			// While the prelude is held nothing else reaches the client, so every
			// tick pings. Account headers stay private and the bytes count as
			// keepalive: the attempt that finally answers may be another one.
			if clientOutputStarted && time.Since(lastDataAt) < keepaliveInterval {
				continue
			}
			if clientOutputStarted {
				writeStreamHeaders()
			} else {
				setSSEHeaders(c)
			}
			n, err := fmt.Fprint(c.Writer, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
			if err != nil {
				// Client disconnected
				logger.L().Info("openai messages stream: client disconnected during keepalive",
					zap.String("request_id", requestID),
				)
				clientDisconnected = true
				continue
			}
			if !clientOutputStarted {
				recordOpenAIStreamKeepaliveBytes(c, n)
			}
			c.Writer.Flush()
		}
	}
}

const OpsOpenAIMessagesPreWriteReadErrorKey = "ops_openai_messages_pre_write_read_error"

// Both OpenAI upstream protocols use the native Messages read-error frame once
// SSE has started. The handler owns unwritten responses and tracked keepalives.
func writeOpenAIMessagesStreamReadError(c *gin.Context, err error, clientDisconnected, sawUpstreamLine bool) {
	if clientDisconnected || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, bufio.ErrTooLong) || !IsAnthropicMessagesRequest(c) || c.Request.Context().Err() != nil {
		return
	}
	if !c.Writer.Written() {
		var timeout net.Error
		if sawUpstreamLine || err == nil || errors.Is(err, io.EOF) || (errors.As(err, &timeout) && timeout.Timeout()) {
			return
		}
		c.Set(OpsOpenAIMessagesPreWriteReadErrorKey, true)
		return
	}
	if !gatewaySSEStarted(c) || OpenAICompactKeepaliveAdjustedWrittenSize(c) < 0 {
		return
	}

	const reason = "stream_read_error"
	message := "upstream stream disconnected: " + sanitizeStreamError(err)
	markOpsAnthropicTerminalError(c, reason, AnthropicErrorWithCodeAndRequestID(reason, "", message, ""))
	wireType := MessagesErrorType(c, http.StatusBadGateway, "upstream_error")
	MarkResponseCommitted(c)
	_, _ = c.Writer.WriteString(buildAnthropicStreamErrorSSEWithID(wireType, message, FilledAnthropicRequestID(c)))
	c.Writer.Flush()
}

// writeAnthropicError writes an error response in Anthropic Messages API format.
// Once the response is committed as SSE (keepalive pings went out), a bare JSON
// body would be unreadable to the client's SSE parser, so the error is written
// as an SSE error event instead.
func writeAnthropicError(c *gin.Context, statusCode int, errType, message string) {
	if !IsAnthropicMessagesRequest(c) {
		envelope := gin.H{"type": "error", "error": gin.H{"type": errType, "message": message}}
		if gatewaySSEStarted(c) {
			payload, _ := json.Marshal(envelope)
			if _, err := fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", payload); err == nil {
				c.Writer.Flush()
			}
			return
		}
		c.JSON(statusCode, envelope)
		return
	}
	WriteAnthropicError(c, statusCode, errType, MessagesErrorType(c, statusCode, errType), "", message, FilledAnthropicRequestID(c), false)
}

// buildAnthropicStreamErrorSSE builds one Anthropic SSE `error` event so a
// streaming response can terminate with a visible error (e.g. upstream
// cyber_policy) and programmatic clients stop retrying.
// Marshal 失败的兜底仅保留固定提示。
func buildAnthropicStreamErrorSSE(errType, message string) string {
	return buildAnthropicStreamErrorSSEWithID(errType, message, "")
}

func buildAnthropicStreamErrorSSEWithID(errType, message, id string) string {
	return anthropicErrorFrame(errType, "", message, id)
}

// Messages clients and settlement share one terminal snapshot. Progressive
// frames may omit totals; a meaningful terminal report replaces them as a unit.
func (s *OpenAIGatewayService) observeMessagesUsage(payload []byte, event *apicompat.ResponsesStreamEvent, usage *OpenAIUsage) {
	terminal := isOpenAICompatResponsesTerminalEvent(event.Type)
	var nested *apicompat.ResponsesUsage
	if event.Response != nil {
		nested = event.Response.Usage
	}
	if !terminal && nested == nil && event.Usage == nil &&
		!bytes.Contains(payload, []byte(`"tool_usage"`)) && !bytes.Contains(payload, []byte(`"usage"`)) {
		return // The usual text/content delta carries no metering evidence.
	}
	primary := readMessagesUsageReport(payload, "response.", nested)
	sibling := readMessagesUsageReport(payload, "", event.Usage)
	if !terminal {
		// Compatible upstreams may use top-level usage or a data wrapper on
		// progressive frames. Preserve their existing lookup order.
		primary, sibling = sibling, primary
		if event.Usage == nil && nested == nil && bytes.Contains(payload, []byte(`"usage"`)) {
			for _, prefix := range []string{"data.", "data.response."} {
				var typed apicompat.ResponsesUsage
				if node := gjson.GetBytes(payload, prefix+"usage"); node.IsObject() && json.Unmarshal([]byte(node.Raw), &typed) == nil {
					primary = readMessagesUsageReport(payload, prefix, &typed)
					break
				}
			}
		}
	}
	// An image count can be billed on its own, but never outranks reported totals.
	if !primary.hasTotals() && (sibling.hasTotals() || (!primary.hasDirectImageOutput() && sibling.hasDirectImageOutput())) {
		primary, sibling = sibling, primary
	}
	*usage = primary.resolve(sibling, *usage, terminal)
	if !terminal || (nested == nil && event.Usage == nil && !openAIUsageHasTokens(usage)) {
		return
	}
	// Project only the public counters. Raw images and write TTLs stay private.
	projection := &apicompat.ResponsesUsage{
		InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
		CacheCreationInputTokens: usage.CacheCreationInputTokens,
		InputTokensDetails:       &apicompat.ResponsesInputTokensDetails{CachedTokens: usage.CacheReadInputTokens},
	}
	if event.Response != nil {
		event.Response.Usage = projection
	} else {
		event.Usage = projection
	}
}

// Keep source totals attached to raw image fields until their parents have
// been selected. Presence (including null or zero) blocks lower-priority data.
type messagesImageCount struct {
	field     gjson.Result
	total     int
	fromUsage bool
}

func readMessagesImageCount(node, tool gjson.Result, total int, parent, alias string) messagesImageCount {
	path := parent + "_details.image_tokens"
	for _, field := range []gjson.Result{node.Get(path), node.Get(alias + "_details.image_tokens")} {
		if field.Exists() {
			return messagesImageCount{field: field, total: total, fromUsage: true}
		}
	}
	// A tool with no separate total can describe the primary usage beside it.
	// When usage is absent only the tool's own matching total can anchor it.
	if own := tool.Get(parent); own.Exists() {
		total, _ = boundedJSONNonNegativeInt(own)
	}
	return messagesImageCount{field: tool.Get(path), total: total}
}

func (m messagesImageCount) value() int {
	n, _ := boundedJSONNonNegativeInt(m.field)
	if m.total > 0 && n > m.total {
		return 0 // Not a subset of the reported parent.
	}
	return n
}

func resolveMessagesImageCount(total int, primary, sibling messagesImageCount, previousTotal, previousCount int, retainedTotal bool) int {
	if primary.field.Exists() && primary.total == total && (total > 0 || primary.fromUsage) {
		return primary.value()
	}
	if total > 0 && sibling.field.Exists() && sibling.total == total {
		return sibling.value()
	}
	if previousTotal == total && (total > 0 || retainedTotal) {
		return previousCount
	}
	return 0
}

type messagesUsageReport struct {
	node                                   gjson.Result
	usage                                  OpenAIUsage
	hasInput, hasOutput, hasRead, hasWrite bool
	imageInput, imageOutput                messagesImageCount
	cachedImage                            gjson.Result
}

func readMessagesUsageReport(payload []byte, prefix string, typed *apicompat.ResponsesUsage) messagesUsageReport {
	var r messagesUsageReport
	var node gjson.Result
	if typed != nil {
		node = gjson.GetBytes(payload, prefix+"usage")
		r.node = node
		r.usage, _ = openAIUsageFromGJSON(node)
		// Every source, including sidecars and progressive frames, uses the
		// released Responses converter's precedence before certifying a TTL split.
		if r.usage.CacheCreationInputTokens != typed.CacheCreationInputTokens {
			r.usage.CacheCreationInputTokens = typed.CacheCreationInputTokens
			r.usage.CacheCreation30mInputTokens, r.usage.CacheCreation12hInputTokens, r.usage.cacheCreationTTLDetailsPresent = openAICacheCreationTTLTokensFromUsage(node, typed.CacheCreationInputTokens)
		}
		explicitZero := func(paths ...string) bool {
			for _, path := range paths {
				if n, ok := boundedJSONNonNegativeInt(node.Get(path)); ok && n == 0 {
					return true
				}
			}
			return false
		}
		r.hasInput = r.usage.InputTokens > 0 || explicitZero("input_tokens", "prompt_tokens")
		// The raw parser includes independent reasoning only if total_tokens
		// proves an output gap. Reasoning alone is not a reported output zero.
		r.hasOutput = r.usage.OutputTokens > 0 || explicitZero("output_tokens", "completion_tokens")
		r.hasRead = r.usage.CacheReadInputTokens > 0 || explicitZero("input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens", "cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens")
		r.hasWrite = r.usage.CacheCreationInputTokens > 0 || explicitZero("input_tokens_details.cache_write_tokens", "prompt_tokens_details.cache_write_tokens", "input_tokens_details.cache_creation_tokens", "prompt_tokens_details.cache_creation_tokens", "cache_creation_input_tokens", "cache_write_input_tokens", "cache_creation_tokens", "cache_write_tokens")
		r.cachedImage = node.Get("input_tokens_details.cached_tokens_details.image_tokens")
		if !r.cachedImage.Exists() {
			r.cachedImage = node.Get("prompt_tokens_details.cached_tokens_details.image_tokens")
		}
	}
	tool := gjson.GetBytes(payload, prefix+"tool_usage.image_gen")
	r.imageInput = readMessagesImageCount(node, tool, r.usage.InputTokens, "input_tokens", "prompt_tokens")
	r.imageOutput = readMessagesImageCount(node, tool, r.usage.OutputTokens, "output_tokens", "completion_tokens")
	return r
}

func (r messagesUsageReport) hasTotals() bool {
	return r.hasInput || r.hasOutput || r.hasRead || r.hasWrite
}

func (r messagesUsageReport) hasDirectImageOutput() bool {
	return r.imageOutput.fromUsage && r.imageOutput.value() > 0
}

func (r messagesUsageReport) resolve(sibling messagesUsageReport, previous OpenAIUsage, terminal bool) OpenAIUsage {
	current := r.usage
	if !r.hasDirectImageOutput() && preservesEarlierOpenAIUsage(&previous, &current) && reportsOnlyZeroOpenAITokens(r.node) {
		previous.RetainedAfterZero = true
		previous.ReportedOutputFloor = max(previous.ReportedOutputFloor, sibling.usage.ReportedOutputFloor)
		return previous
	}
	keepPrevious := !r.hasTotals()
	if keepPrevious {
		// A detail-only report cannot replace the observed totals. Resolve its
		// image count below against the output it actually describes.
		current = previous
	} else if !terminal {
		if !r.hasInput {
			current.InputTokens = previous.InputTokens
		}
		if !r.hasOutput {
			current.OutputTokens = previous.OutputTokens
			current.OutputFromUnclassifiedUsage = previous.OutputFromUnclassifiedUsage
		}
		if !r.hasRead {
			current.CacheReadInputTokens = previous.CacheReadInputTokens
		}
		if !r.hasWrite {
			current.CacheCreationInputTokens = previous.CacheCreationInputTokens
		}
	}
	current.ReportedOutputFloor = max(r.usage.ReportedOutputFloor, sibling.usage.ReportedOutputFloor, previous.ReportedOutputFloor)
	inheritOpenAICacheCreationTTL(&current, sibling.usage)
	inheritOpenAICacheCreationTTL(&current, previous)
	current.ImageInputTokens = resolveMessagesImageCount(current.InputTokens, r.imageInput, sibling.imageInput, previous.InputTokens, previous.ImageInputTokens, keepPrevious || (!terminal && !r.hasInput))
	current.ImageOutputTokens = resolveMessagesImageCount(current.OutputTokens, r.imageOutput, sibling.imageOutput, previous.OutputTokens, previous.ImageOutputTokens, keepPrevious || (!terminal && !r.hasOutput))
	// Cached image tokens must be a subset of both resolved parent counts.
	current.ImageCacheReadTokens = 0
	for _, source := range []messagesUsageReport{r, sibling} {
		if source.cachedImage.Exists() && current.InputTokens > 0 && current.InputTokens == source.usage.InputTokens &&
			current.CacheReadInputTokens > 0 && current.CacheReadInputTokens == source.usage.CacheReadInputTokens &&
			(!source.imageInput.field.Exists() || source.imageInput.total != current.InputTokens || source.imageInput.value() == current.ImageInputTokens) {
			n, _ := boundedJSONNonNegativeInt(source.cachedImage)
			current.ImageCacheReadTokens = min(n, current.ImageInputTokens, current.CacheReadInputTokens)
			return current
		}
	}
	if current.InputTokens > 0 && current.InputTokens == previous.InputTokens && current.CacheReadInputTokens == previous.CacheReadInputTokens && current.ImageInputTokens == previous.ImageInputTokens {
		current.ImageCacheReadTokens = previous.ImageCacheReadTokens
	}
	return current
}

func copyOpenAIUsageFromResponsesUsage(usage *apicompat.ResponsesUsage) OpenAIUsage {
	if usage == nil {
		return OpenAIUsage{}
	}
	result := OpenAIUsage{
		InputTokens:              usage.InputTokens,
		OutputTokens:             usage.OutputTokens,
		CacheCreationInputTokens: usage.CacheCreationInputTokens,
	}
	if usage.InputTokensDetails != nil {
		result.CacheReadInputTokens = usage.InputTokensDetails.CachedTokens
	}
	return result
}
