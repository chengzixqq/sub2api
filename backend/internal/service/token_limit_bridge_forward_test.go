//go:build unit

package service

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAnthropicBridgesPreserveUnsetTokenLimitOnWire(t *testing.T) {
	for _, provider := range []string{"anthropic_apikey", "anthropic_oauth", "native_anthropic", "bedrock", "ollama_anthropic", "ollama_native"} {
		for _, endpoint := range []string{"chat/completions", "responses"} {
			for _, tc := range []struct {
				name, chat, responses, want string
			}{
				{name: "omitted"},
				{name: "null", chat: `,"max_tokens":null,"max_completion_tokens":null`, responses: `,"max_output_tokens":null`},
				{name: "positive", chat: `,"max_tokens":2048`, responses: `,"max_output_tokens":2048`, want: "2048"},
				{name: "completion precedence", chat: `,"max_tokens":4096,"max_completion_tokens":2048`, responses: `,"max_output_tokens":2048`, want: "2048"},
			} {
				for _, thinking := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/thinking=%t", provider, endpoint, tc.name, thinking), func(t *testing.T) {
						account := newAnthropicAPIKeyAccountForTest()
						model := "claude-sonnet-4-5"
						native := false
						switch provider {
						case "anthropic_oauth":
							account = newAnthropicOAuthAccountForPartialUsageTest()
						case "native_anthropic":
							account = nativeAnthropicTestAccount()
							account.Credentials["base_url"] = "http://anthropic.example"
							native = true
						case "bedrock":
							account = newBedrockErrorTestAccount()
						case "ollama_anthropic":
							account = messagesClampOllamaAccount(771, PlatformAnthropic)
							model = "deepseek-v4-flash"
						case "ollama_native":
							account = messagesClampOllamaAccount(772, PlatformKimi)
							account.Credentials["api_protocol"] = APIProtocolAnthropic
							model = "deepseek-v4-flash"
							native = true
						}
						if account.Type == AccountTypeAPIKey {
							account.Credentials["model_mapping"] = map[string]any{"client-alias": model}
							model = "client-alias"
						}
						input := `"messages":[{"role":"user","content":"hello"}]` + tc.chat
						if thinking {
							input += `,"reasoning_effort":"high"`
						}
						if endpoint == "responses" {
							input = `"input":"hello"` + tc.responses
							if thinking {
								input += `,"reasoning":{"effort":"high"}`
							}
						}
						body := []byte(fmt.Sprintf(`{"model":%q,%s}`, model, input))
						c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
						upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
						if provider == "bedrock" {
							upstream.resp = bedrockBridgeStreamResponse()
						}
						var err error
						if native {
							svc := &OpenAIGatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
							if endpoint == "responses" {
								_, err = svc.Forward(t.Context(), c, account, body)
							} else {
								_, err = svc.ForwardAsChatCompletions(t.Context(), c, account, body, "", "")
							}
						} else {
							svc := &GatewayService{cfg: messagesClampTestConfig(), httpUpstream: upstream}
							if endpoint == "responses" {
								_, err = svc.ForwardAsResponses(t.Context(), c, account, body, nil)
							} else {
								_, err = svc.ForwardAsChatCompletions(t.Context(), c, account, body, nil)
							}
						}
						if provider == "bedrock" {
							require.NotNil(t, upstream.lastReq)
							require.Equal(t, "bedrock-runtime.us-east-1.amazonaws.com", upstream.lastReq.URL.Host)
							require.Contains(t, upstream.lastReq.URL.EscapedPath(), "/invoke-with-response-stream")
							require.Equal(t, "Bearer bedrock-key", upstream.lastReq.Header.Get("Authorization"))
							require.Equal(t, "bedrock-2023-05-31", gjson.GetBytes(upstream.lastBody, "anthropic_version").String())
							require.False(t, gjson.GetBytes(upstream.lastBody, "model").Exists())
							require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Exists())
						}
						require.NoError(t, err, recorder.Body.String())
						require.Len(t, upstream.bodies, 1)
						require.Equal(t, http.StatusOK, recorder.Code)
						require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "max_tokens").Raw, string(upstream.lastBody))
						if thinking {
							budget := int64(10240)
							if tc.want != "" {
								budget = 2047
							}
							require.Equal(t, budget, gjson.GetBytes(upstream.lastBody, "thinking.budget_tokens").Int())
						}
						if provider == "ollama_anthropic" || provider == "ollama_native" {
							require.Equal(t, "ollama.com", upstream.lastReq.URL.Host)
						}
					})
				}
			}
		}
	}
}

func bedrockBridgeStreamResponse() *http.Response {
	var frames bytes.Buffer
	for _, event := range []string{
		`{"type":"message_start","message":{"id":"msg_bedrock","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[],"usage":{"input_tokens":93,"cache_read_input_tokens":7,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"pong"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":16}}`,
		`{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":100,"outputTokenCount":18}}`,
	} {
		frames.Write(bedrockChunkFrame(event))
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":     []string{"application/vnd.amazon.eventstream"},
			"X-Amzn-Requestid": []string{"bedrock-bridge-request"},
		},
		Body: io.NopCloser(&frames),
	}
}

func TestGeminiBridgesPreserveUnsetTokenLimitOnWire(t *testing.T) {
	for _, accountType := range []string{AccountTypeAPIKey, AccountTypeServiceAccount} {
		for _, tc := range []struct {
			name, controls, want string
		}{
			{name: "omitted"},
			{name: "null", controls: `,"max_tokens":null,"max_completion_tokens":null`},
			{name: "positive", controls: `,"max_tokens":8`, want: "8"},
			{name: "completion precedence", controls: `,"max_tokens":4096,"max_completion_tokens":8`, want: "8"},
		} {
			t.Run(accountType+"/"+tc.name, func(t *testing.T) {
				account := geminiCompatThinkingTestAccount()
				if accountType == AccountTypeServiceAccount {
					account = vertexServiceAccount()
					account.Credentials["project_id"] = "proj"
					account.Credentials["region"] = "global"
				}
				account.Credentials["model_mapping"] = map[string]any{"client-alias": "gemini-3.8-flash"}
				upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(geminiVertexAPIKeyTestResponse)),
				}}}
				svc := &GeminiMessagesCompatService{
					cfg: &config.Config{Gateway: config.GatewayConfig{MinOutputTokens: 4096}}, httpUpstream: upstream,
					tokenProvider: NewGeminiTokenProvider(nil, &fakeGeminiTokenCache{token: "ya29.test-token"}, nil),
				}
				body := []byte(`{"model":"client-alias","reasoning_effort":"high","messages":[{"role":"user","content":"hello"}]` + tc.controls + `}`)
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)
				_, err := svc.ForwardAsChatCompletions(t.Context(), c, account, body)
				require.NoError(t, err, recorder.Body.String())
				require.Len(t, upstream.requestBodies, 1)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Equal(t, tc.want, gjson.GetBytes(upstream.requestBodies[0], "generationConfig.maxOutputTokens").Raw)
				require.Equal(t, "high", gjson.GetBytes(upstream.requestBodies[0], "generationConfig.thinkingConfig.thinkingLevel").String())
			})
		}
	}
}

func TestAntigravityBridgesPreserveUnsetTokenLimitOnWire(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5", "gemini-3.8-flash"} {
		for _, endpoint := range []string{"chat/completions", "responses"} {
			for _, identityPatch := range []bool{false, true} {
				for _, tc := range []struct {
					name, chat, responses, want string
				}{
					{name: "omitted"},
					{name: "null", chat: `,"max_tokens":null,"max_completion_tokens":null`, responses: `,"max_output_tokens":null`},
					{name: "positive", chat: `,"max_tokens":2048`, responses: `,"max_output_tokens":2048`, want: "2048"},
					{name: "completion precedence", chat: `,"max_tokens":4096,"max_completion_tokens":2048`, responses: `,"max_output_tokens":2048`, want: "2048"},
				} {
					t.Run(fmt.Sprintf("%s/%s/%s/identity=%t", model, endpoint, tc.name, identityPatch), func(t *testing.T) {
						upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
						svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
						svc.settingService.settingRepo = &antigravitySettingRepoStub{values: map[string]string{
							SettingKeyClaudeCustomization: fmt.Sprintf(`{"gemini_identity_patch_enabled":%t}`, identityPatch),
						}}
						account := newAntigravityCompatAccount(AccountTypeOAuth)
						account.Credentials["model_mapping"].(map[string]any)["client-alias"] = model
						input := `"messages":[{"role":"user","content":"hello"}]` + tc.chat
						if strings.HasPrefix(model, "gemini-") {
							input += `,"reasoning_effort":"high"`
						}
						if endpoint == "responses" {
							input = `"input":"hello"` + tc.responses
							if strings.HasPrefix(model, "gemini-") {
								input += `,"reasoning":{"effort":"high"}`
							}
						}
						body := []byte(`{"model":"client-alias",` + input + `}`)
						c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+endpoint, body)
						var err error
						if endpoint == "responses" {
							_, err = svc.ForwardAsResponses(t.Context(), c, account, body, nil)
						} else {
							_, err = svc.ForwardAsChatCompletions(t.Context(), c, account, body, nil)
						}
						require.NoError(t, err, recorder.Body.String())
						require.Len(t, upstream.requestBodies, 1)
						require.Equal(t, http.StatusOK, recorder.Code)
						require.Equal(t, tc.want, gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.maxOutputTokens").Raw, string(upstream.requestBodies[0]))
					})
				}
			}
		}
	}
}

func TestNativeMessagesPreserveTokenLimitOnWire(t *testing.T) {
	for _, provider := range []string{"anthropic_apikey", "anthropic_oauth", "native_anthropic", "bedrock", "bedrock_cc_compat"} {
		for _, tc := range []struct {
			name, field, want string
		}{
			{name: "omitted"},
			{name: "null", field: `,"max_tokens":null`, want: "null"},
			{name: "cache only zero", field: `,"max_tokens":0`, want: "0"},
			{name: "positive", field: `,"max_tokens":2048`, want: "2048"},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]` + tc.field + `}`)
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/messages", body)
				upstream := &httpUpstreamRecorder{resp: nativeAnthropicBufferedResponse()}
				if provider == "native_anthropic" {
					svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
					_, err := svc.ForwardAsAnthropic(t.Context(), c, nativeAnthropicTestAccount(), body, "", "")
					require.NoError(t, err, recorder.Body.String())
				} else {
					account := newAnthropicAPIKeyAccountForTest()
					switch provider {
					case "anthropic_oauth":
						account = newAnthropicOAuthAccountForPartialUsageTest()
					case "bedrock", "bedrock_cc_compat":
						account = newBedrockErrorTestAccount()
					}
					svc := fallbackNativeGatewayForTest(t, upstream, nil)
					if provider == "bedrock_cc_compat" {
						gateway, _ := bedrockCCContextGateway(t, "passthrough", true)
						svc.settingService, svc.channelService = gateway.settingService, gateway.channelService
						gid := int64(1)
						body = svc.ApplyBedrockCCCompat(c, body, "claude-sonnet-4-5", account, &gid)
					}
					parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
					require.NoError(t, err)
					_, err = svc.Forward(t.Context(), c, account, parsed)
					require.NoError(t, err, recorder.Body.String())
				}
				require.Len(t, upstream.bodies, 1)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "max_tokens").Raw, string(upstream.lastBody))
			})
		}
	}
}
