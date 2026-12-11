//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Explicit per-message effort is forwarded for validation against the client's
// beta header, including empty system control messages.
func TestSanitizeAnthropicBodyForBetaTokens_PreservesMessageEffort(t *testing.T) {
	for _, content := range []string{`null`, `""`, `[]`, `[{"type":"text","text":""}]`, `"instructions"`, `[{"type":"future_block","data":"opaque"}]`} {
		for _, beta := range []string{"", "oauth-2025-04-20", claude.BetaMidConversationOutputConfig, "per-turn-control-2026-07-01"} {
			body := []byte(`{"model":"claude-opus-5","output_config":{"effort":"high"},"messages":[{"role":"system","content":` + content + `,"output_config":{"effort":"low"}},{"role":"user","content":"hello"}]}`)
			out, changed := sanitizeAnthropicBodyForBetaTokens(body, beta)
			require.False(t, changed)
			require.Equal(t, string(body), string(out))
		}
	}
}

func TestForward_PerTurnControlMessageOutputConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const perTurnBeta = "per-turn-control-2026-07-01"
	const body = `{"model":"claude-opus-5","max_tokens":256,"output_config":{"effort":"high"},` +
		`"metadata":{"user_id":"user_a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2_account_550e8400-e29b-41d4-a716-446655440000_session_123e4567-e89b-12d3-a456-426614174000"},` +
		`"messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":"Hi"},` +
		`{"role":"system","content":[],"output_config":{"effort":"low"}},` +
		`{"role":"user","content":"Summarize that in one sentence."}]}`
	for _, mode := range []string{"oauth_claude_code", "oauth_mimic", "apikey", "apikey_passthrough"} {
		for _, withBeta := range []bool{true, false} {
			name := "without_beta"
			if withBeta {
				name = "with_beta"
			}
			t.Run(mode+"/"+name, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				c.Request.Header.Set("User-Agent", "claude-cli/2.1.321")
				if mode == "oauth_mimic" {
					c.Request.Header.Set("User-Agent", "third-party-client/1.0")
				}
				if withBeta {
					c.Request.Header.Set("Anthropic-Beta", "claude-code-20250219,"+perTurnBeta)
				}
				account := newAnthropicAPIKeyAccountForTest()
				account.Extra["anthropic_passthrough"] = mode == "apikey_passthrough"
				if strings.HasPrefix(mode, "oauth") {
					account = newAnthropicOAuthAccountForPartialUsageTest()
				}
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"id":"msg_test","type":"message","role":"assistant",` +
						`"model":"claude-opus-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn",` +
						`"usage":{"input_tokens":10,"output_tokens":1}}`)),
				}}
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
				require.NoError(t, err)
				svc := newForwardPartialUsageServiceForTest(upstream)
				_, err = svc.Forward(context.Background(), c, account, parsed)
				require.NoError(t, err)
				require.NotNil(t, upstream.lastReq)

				beta := getHeaderRaw(upstream.lastReq.Header, "anthropic-beta")
				require.Equal(t, withBeta && mode != "oauth_mimic", anthropicBetaTokensContains(beta, perTurnBeta))
				messages := gjson.GetBytes(upstream.lastBody, "messages").Array()
				require.Len(t, messages, 4)
				require.Equal(t, "system", messages[2].Get("role").String())
				require.Equal(t, "[]", messages[2].Get("content").Raw)
				require.Equal(t, "low", messages[2].Get("output_config.effort").String())
				require.Equal(t, "Hello", messages[0].Get("content").String())
				require.Equal(t, "Hi", messages[1].Get("content").String())
				require.Equal(t, "Summarize that in one sentence.", messages[len(messages)-1].Get("content").String())
				require.Equal(t, "high", gjson.GetBytes(upstream.lastBody, "output_config.effort").String())
			})
		}
	}
}

func TestBuildUpstreamRequest_PerTurnControlPolicyFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const perTurnBeta = "per-turn-control-2026-07-01"
	const midConversationBeta = "mid-conversation-output-config-2026-07-01"
	body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"Hello"},` +
		`{"role":"system","content":[],"output_config":{"effort":"low"}}]}`)
	for _, tc := range []struct {
		name string
		drop []string
		keep bool
	}{
		{"drop_per_turn_only", []string{perTurnBeta}, true},
		{"drop_mid_conversation_only", []string{midConversationBeta}, true},
		{"drop_both", []string{perTurnBeta, midConversationBeta}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("Anthropic-Beta", "claude-code-20250219,"+perTurnBeta+","+midConversationBeta)
			account := newAnthropicOAuthAccountForPartialUsageTest()
			setBetaPolicyFilterSet(c, account, "claude-opus-5", buildBetaTokenSet(tc.drop))
			svc := &GatewayService{cfg: &config.Config{}}
			req, _, err := svc.buildUpstreamRequest(context.Background(), c,
				account, body,
				"oauth-token", "oauth", "claude-opus-5", false, false)
			require.NoError(t, err)
			for _, token := range tc.drop {
				require.False(t, anthropicBetaTokensContains(getHeaderRaw(req.Header, "anthropic-beta"), token))
			}
			out := readUpstreamBodyForTest(t, req)
			require.Equal(t, tc.keep, gjson.GetBytes(out, "messages.1.output_config").Exists())
			if tc.keep {
				require.Equal(t, "low", gjson.GetBytes(out, "messages.1.output_config.effort").String())
			} else {
				require.Len(t, gjson.GetBytes(out, "messages").Array(), 1)
			}
		})
	}
}

// Client effort remains intact when an explicit policy changes the beta header.
func TestBuildUpstreamRequestOAuthMimic_MidConversationOutputConfig(t *testing.T) {
	cases := []struct {
		name              string
		policyFilterDrops bool
		wantHeaderHasBeta bool
		wantMsgLen        int
		wantFieldOnFirst  bool
	}{
		{"default_mimic_keeps_beta", false, true, 2, true},
		{"policy_filter_drops_beta", true, false, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			gin.SetMode(gin.TestMode)
			if tc.policyFilterDrops {
				c.Set(betaPolicyFilterSetKey, map[string]struct{}{claude.BetaMidConversationOutputConfig: {}})
			}
			account := &Account{ID: 701, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "oauth-tok"},
				Status:      StatusActive,
				Schedulable: true,
			}
			if tc.policyFilterDrops {
				setBetaPolicyFilterSet(c, account, "claude-opus-5", map[string]struct{}{claude.BetaMidConversationOutputConfig: {}})
			}
			body := []byte(`{"model":"claude-opus-5","output_config":{"effort":"high"},"messages":[` +
				`{"role":"system","content":[],"output_config":{"effort":"high"}},` +
				`{"role":"user","content":"hello"}]}`)

			svc := &GatewayService{cfg: &config.Config{}}
			req, _, err := svc.buildUpstreamRequest(
				context.Background(), c, account, body,
				"oauth-tok", "oauth", "claude-opus-5", false, true, // mimicClaudeCode=true
			)
			require.NoError(t, err)

			outBody := readUpstreamBodyForTest(t, req)
			outBeta := getHeaderRaw(req.Header, "anthropic-beta")
			require.Equalf(t, tc.wantHeaderHasBeta,
				anthropicBetaTokensContains(outBeta, claude.BetaMidConversationOutputConfig),
				"outgoing anthropic-beta 必须与 filter 结果一致（outgoing beta=%q）", outBeta)

			msgs := gjson.GetBytes(outBody, "messages").Array()
			require.Len(t, msgs, tc.wantMsgLen,
				"explicit effort control messages are preserved")
			require.Equal(t, tc.wantFieldOnFirst, msgs[0].Get("output_config").Exists())

			var userContent string
			for _, m := range msgs {
				if m.Get("role").String() == "user" {
					userContent = m.Get("content").String()
				}
			}
			require.Equal(t, "hello", userContent, "用户消息文本必须始终保留")

			require.Equal(t, "high", gjson.GetBytes(outBody, "output_config.effort").String(),
				"顶层 effort 不受该 beta 约束")
		})
	}
}

// Passthrough keeps the client's beta header and explicit per-message effort.
func TestBuildUpstreamRequestAnthropicAPIKeyPassthrough_MidConversationOutputConfigConsistentWithClientHeader(t *testing.T) {
	cases := []struct {
		name       string
		clientBeta string
		wantField  bool
		wantMsgLen int
	}{
		{
			name:       "client_header_has_beta",
			clientBeta: "oauth-2025-04-20," + claude.BetaMidConversationOutputConfig,
			wantField:  true,
			wantMsgLen: 2,
		},
		{
			name:       "client_header_missing_beta",
			clientBeta: "oauth-2025-04-20",
			wantField:  false,
			wantMsgLen: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("Anthropic-Beta", tc.clientBeta)

			body := []byte(`{"model":"claude-opus-5","output_config":{"effort":"high"},"messages":[` +
				`{"role":"system","content":[],"output_config":{"effort":"high"}},` +
				`{"role":"user","content":"hello"}]}`)

			svc := &GatewayService{cfg: &config.Config{}}
			req, _, err := svc.buildUpstreamRequestAnthropicAPIKeyPassthrough(
				context.Background(), c, newAnthropicAPIKeyPassthroughAccountForBetaTest(), body, "token",
			)
			require.NoError(t, err)

			outBody := readUpstreamBodyForTest(t, req)
			outBeta := getHeaderRaw(req.Header, "anthropic-beta")

			require.Equalf(t, tc.wantField, anthropicBetaTokensContains(outBeta, claude.BetaMidConversationOutputConfig),
				"出站 header 必须与客户端传入的 beta 一致（outgoing beta=%q）", outBeta)
			require.True(t, gjson.GetBytes(outBody, "messages.0.output_config").Exists())
			require.Len(t, gjson.GetBytes(outBody, "messages").Array(), tc.wantMsgLen,
				"explicit effort control messages are preserved")
		})
	}
}
