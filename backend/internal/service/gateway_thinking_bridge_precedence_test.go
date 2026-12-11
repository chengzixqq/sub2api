//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeThinkingBridgeNativeParameterPrecedence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, native := range []bool{false, true} {
		for _, chat := range []bool{false, true} {
			for _, tc := range []struct {
				name       string
				model      string
				thinking   string
				output     string
				effort     string
				maxTokens  int
				wantMode   string
				wantEffort string
				wantError  bool
			}{
				{
					name: "disabled_prevents_manual_budget_synthesis", model: "claude-haiku-4-5-20251001",
					thinking: `{"type":"disabled"}`, effort: "high", maxTokens: 64,
					wantMode: "disabled", wantEffort: "high",
				},
				{
					name: "native_effort_overrides_reasoning", model: "claude-haiku-4-5-20251001",
					output: `{"effort":"low"}`, effort: "high", maxTokens: 64,
					wantEffort: "low",
				},
				{
					name: "format_preserves_reasoning_effort", model: "claude-sonnet-5-5",
					output: `{"format":{"type":"json_schema","schema":{"type":"object"}}}`,
					effort: "medium", maxTokens: 64, wantMode: "adaptive", wantEffort: "medium",
				},
				{
					name: "adaptive_preserves_low_effort", model: "claude-opus-4-6",
					thinking: `{"type":"adaptive","display":"omitted"}`, effort: "low", maxTokens: 64,
					wantMode: "adaptive", wantEffort: "low",
				},
				{
					name: "none_preserves_disabled_mode_with_native_effort", model: "claude-sonnet-5-5",
					output: `{"effort":"medium"}`, effort: "none", maxTokens: 64,
					wantMode: "between_tools", wantEffort: "medium",
				},
				{
					name: "none_conflicting_with_native_effort_is_client_error", model: "claude-sonnet-5-5",
					output: `{"effort":"xhigh"}`, effort: "none", maxTokens: 64, wantError: true,
				},
				{
					name: "manual_budget_without_native_override_is_client_error", model: "claude-haiku-4-5-20251001",
					effort: "high", maxTokens: 64, wantError: true,
				},
				{
					name: "unknown_effort_preserves_extension_without_synthesis", model: "claude-sonnet-4-5",
					effort: "future", maxTokens: 64, wantEffort: "future",
				},
				{
					name: "explicit_zero_limit_is_client_error", model: "claude-haiku-4-5-20251001",
					thinking: `{"type":"disabled"}`, effort: "high", maxTokens: 0, wantError: true,
				},
			} {
				name := "anthropic/responses/"
				if native {
					name = "native/responses/"
				}
				if chat {
					name = strings.Replace(name, "responses", "chat_completions", 1)
				}
				t.Run(name+tc.name, func(t *testing.T) {
					request := map[string]any{"model": tc.model}
					path := "/v1/responses"
					if chat {
						path = "/v1/chat/completions"
						request["messages"] = []map[string]string{{"role": "user", "content": "hello"}}
						request["reasoning_effort"] = tc.effort
						request["max_tokens"] = tc.maxTokens
					} else {
						request["input"] = "hello"
						request["reasoning"] = map[string]string{"effort": tc.effort}
						request["max_output_tokens"] = tc.maxTokens
					}
					if tc.thinking != "" {
						request["thinking"] = json.RawMessage(tc.thinking)
					}
					if tc.output != "" {
						request["output_config"] = json.RawMessage(tc.output)
					}
					body, err := json.Marshal(request)
					require.NoError(t, err)
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
					upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
					if native {
						svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
						if chat {
							_, err = svc.forwardChatCompletionsViaNativeAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "")
						} else {
							_, err = svc.forwardResponsesViaNativeAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "")
						}
					} else {
						svc := &GatewayService{
							cfg: &config.Config{}, httpUpstream: upstream,
							tlsFPProfileService: &TLSFingerprintProfileService{},
						}
						account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test-key"}}
						if chat {
							_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
						} else {
							_, err = svc.ForwardAsResponses(context.Background(), c, account, body, nil)
						}
					}
					if tc.wantError {
						require.Error(t, err)
						require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
						require.Empty(t, upstream.bodies)
						return
					}
					require.NoError(t, err)
					require.Len(t, upstream.bodies, 1)
					forwarded := upstream.bodies[0]
					require.Equal(t, int64(tc.maxTokens), gjson.GetBytes(forwarded, "max_tokens").Int())
					require.Equal(t, tc.wantMode, gjson.GetBytes(forwarded, "thinking.type").String())
					require.Equal(t, tc.wantEffort, gjson.GetBytes(forwarded, "output_config.effort").String())
					if tc.thinking != "" {
						require.JSONEq(t, tc.thinking, gjson.GetBytes(forwarded, "thinking").Raw)
					}
					if tc.output != "" {
						for key, value := range gjson.Parse(tc.output).Map() {
							require.JSONEq(t, value.Raw, gjson.GetBytes(forwarded, "output_config."+key).Raw)
						}
					}
				})
			}
		}
	}
}

func TestResponsesClaudeBridgePreservesSignedHistoryOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	blocks := []apicompat.AnthropicContentBlock{
		{Type: "thinking", Thinking: "before", Signature: "sig-before"},
		{Type: "tool_use", ID: "toolu_1", Name: "first", Input: json.RawMessage(`{"id":9007199254740993}`)},
		{Type: "text", Text: ""},
		{Type: "redacted_thinking", Data: "opaque"},
		{Type: "thinking", Thinking: "between", Signature: "sig-between"},
		{Type: "tool_use", ID: "toolu_2", Name: "second", Input: json.RawMessage(`{}`)},
	}
	response := apicompat.AnthropicToResponsesResponse(&apicompat.AnthropicResponse{Content: blocks})
	input, err := json.Marshal(response.Output)
	require.NoError(t, err)
	var items []apicompat.ResponsesInputItem
	require.NoError(t, json.Unmarshal(input, &items))
	for _, output := range response.Output {
		if output.Type == "function_call" {
			items = append(items, apicompat.ResponsesInputItem{Type: "function_call_output", CallID: output.CallID, Output: "ok"})
		}
	}
	for _, native := range []bool{false, true} {
		name := "anthropic"
		if native {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"model": "claude-sonnet-5-5", "max_output_tokens": 4096, "input": items})
			require.NoError(t, err)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
			if native {
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				_, err = svc.forwardResponsesViaNativeAnthropic(t.Context(), c, nativeAnthropicTestAccount(), body, "")
			} else {
				svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream, tlsFPProfileService: &TLSFingerprintProfileService{}}
				account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test-key"}}
				_, err = svc.ForwardAsResponses(t.Context(), c, account, body, nil)
			}
			require.NoError(t, err, recorder.Body.String())
			require.Len(t, upstream.bodies, 1)
			var restored []apicompat.AnthropicContentBlock
			require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(upstream.bodies[0], "messages.0.content").Raw), &restored))
			require.Equal(t, blocks, restored)
		})
	}
}
