//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const basetenBudgetError = "Error from provider (Console Go): Upstream request failed: [invalid_request_error] must be greater than 1024 to reserve tokens for a final answer when Baseten reasoning is enabled"

func TestForwardBudgetRetryRequiresExplicitOptIn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		optIn     bool
		rectifier string
		wantRetry bool
	}{
		{name: "default"},
		{name: "enabled", optIn: true, wantRetry: true},
		{name: "legacy master disabled", optIn: true, rectifier: `{"enabled":false,"thinking_budget_enabled":true}`},
		{name: "legacy budget disabled", optIn: true, rectifier: `{"enabled":true,"thinking_budget_enabled":false}`},
		{name: "legacy settings corrupt", optIn: true, rectifier: `{"enabled":true,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := DefaultClaudeCustomizationSettings()
			policy.Preset = ClaudePresetCustom
			policy.ThinkingBudgetRetryEnabled = tc.optIn
			raw, err := json.Marshal(policy)
			require.NoError(t, err)
			settings := &fallbackPolicySettingRepo{values: map[string]string{
				SettingKeyClaudeCustomization: string(raw),
				SettingKeyRectifierSettings:   tc.rectifier,
			}}
			upstream := &fallbackSequenceUpstream{responses: []*http.Response{
				{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"thinking.budget_tokens must be >= 1024"}}`))},
				{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"type":"message","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":1}}`))},
			}}
			svc := fallbackNativeGatewayForTest(t, upstream, &config.Config{})
			svc.settingService = NewSettingService(settings, svc.cfg)
			body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":2000,"thinking":{"type":"enabled","budget_tokens":512},"messages":[{"role":"user","content":"hello"}]}`)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
			require.NoError(t, err)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(body)))
			_, err = svc.Forward(c.Request.Context(), c, fallbackNativeAccountForTest(false), parsed)
			require.Equal(t, int64(512), gjson.GetBytes(upstream.bodies[0], "thinking.budget_tokens").Int())
			require.Equal(t, int64(2000), gjson.GetBytes(upstream.bodies[0], "max_tokens").Int())
			if tc.wantRetry {
				require.NoError(t, err)
				require.Equal(t, 2, upstream.calls)
				require.Equal(t, int64(32000), gjson.GetBytes(upstream.bodies[1], "thinking.budget_tokens").Int())
				require.Equal(t, int64(64000), gjson.GetBytes(upstream.bodies[1], "max_tokens").Int())
			} else {
				require.Error(t, err)
				require.Equal(t, 1, upstream.calls)
			}
		})
	}
}

func TestThinkingBudgetConstraintErrors(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    bool
	}{
		{basetenBudgetError, true},
		{"MUST BE GREATER THAN 1024 TO RESERVE TOKENS FOR A FINAL ANSWER WHEN BASETEN REASONING IS ENABLED", true},
		{"thinking.budget_tokens must be >= 1024", true},
		{"thinking budget tokens must be greater than or equal to 1024", true},
		{"thinking.budget_tokens: Input should be greater than 1024", true},
		{"reasoning quota exceeded: 1024 tokens", false},
		{"must be greater than 1024", false},
		{"reserve tokens for a final answer when Baseten reasoning is enabled", false},
		{"must be greater than 2048 to reserve tokens for a final answer when Baseten reasoning is enabled", false},
		{"", false},
	} {
		t.Run(tc.message, func(t *testing.T) {
			require.Equal(t, tc.want, isThinkingBudgetConstraintError(tc.message))
		})
	}
}

func TestRectifyThinkingBudgetFinalAnswerReserve(t *testing.T) {
	for _, tc := range []struct {
		maxTokens int
		want      int64
		changed   bool
	}{
		{1024, 64000, true},
		{32000, 64000, true},
		{32001, 32001, false},
		{40000, 40000, false},
		{64000, 64000, false},
		{100000, 100000, false},
	} {
		t.Run(fmt.Sprint(tc.maxTokens), func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"example","max_tokens":%d,"thinking":{"type":"enabled","budget_tokens":32000},"messages":[{"role":"user","content":"hi"}]}`, tc.maxTokens))
			require.True(t, isThinkingBudgetConstraintError(basetenBudgetError))
			got, changed := RectifyThinkingBudget(body)
			require.Equal(t, tc.changed, changed)
			require.Equal(t, tc.want, gjson.GetBytes(got, "max_tokens").Int())
			require.Equal(t, int64(32000), gjson.GetBytes(got, "thinking.budget_tokens").Int())
			require.Equal(t, "hi", gjson.GetBytes(got, "messages.0.content").String())
		})
	}
	adaptive := []byte(`{"max_tokens":1024,"thinking":{"type":"adaptive"}}`)
	got, changed := RectifyThinkingBudget(adaptive)
	require.False(t, changed)
	require.Equal(t, adaptive, got)
	legacy := []byte(`{"max_tokens":32001,"thinking":{"type":"enabled","budget_tokens":32000}}`)
	got, changed = RectifyThinkingBudget(legacy)
	require.False(t, changed)
	require.Equal(t, legacy, got)
}

func TestRectifyThinkingBudgetPreservesOtherModes(t *testing.T) {
	for _, thinking := range []string{"", `,"thinking":null`, `,"thinking":{"type":"disabled"}`, `,"thinking":{"type":"adaptive"}`, `,"thinking":{"type":"between_tools"}`, `,"thinking":{"type":"custom"}`} {
		body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":2000,"messages":[]` + thinking + `}`)
		out, changed := RectifyThinkingBudget(body)
		require.False(t, changed, thinking)
		require.Equal(t, string(body), string(out))
	}
	for _, model := range []string{"claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-sonnet-5", "claude-fable-5", "claude-fable-5-1", "claude-mythos-5-1", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"} {
		body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":2000,"thinking":{"type":"enabled","budget_tokens":512},"messages":[]}`, model))
		out, changed := RectifyThinkingBudget(body)
		require.False(t, changed, model)
		require.Equal(t, string(body), string(out))
	}
}
