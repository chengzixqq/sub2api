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

func TestNormalizeClaudeOAuthRequestBody_PreservesOmittedOptionalDefaultsAcrossModels(t *testing.T) {
	cases := []struct {
		model     string
		wantModel string
	}{
		{model: "claude-3-5-sonnet-latest", wantModel: claude.NormalizeModelID("claude-3-5-sonnet-latest")},
		{model: "claude-haiku-4-5", wantModel: "claude-haiku-4-5-20251001"},
		{model: "claude-sonnet-4-6", wantModel: claude.NormalizeModelID("claude-sonnet-4-6")},
		{model: "claude-opus-4-7", wantModel: claude.NormalizeModelID("claude-opus-4-7")},
		{model: "claude-opus-5-5", wantModel: claude.NormalizeModelID("claude-opus-5-5")},
		{model: "claude-sonnet-5-5", wantModel: claude.NormalizeModelID("claude-sonnet-5-5")},
		{model: "claude-haiku-5-5", wantModel: claude.NormalizeModelID("claude-haiku-5-5")},
		{model: "claude-fable-5-2", wantModel: claude.NormalizeModelID("claude-fable-5-2")},
		{model: "claude-mythos-5-2", wantModel: claude.NormalizeModelID("claude-mythos-5-2")},
	}

	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			body := []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hello"}]}`)
			out, modelID := normalizeClaudeOAuthRequestBody(body, tc.model, claudeOAuthNormalizeOptions{})

			require.Equal(t, tc.wantModel, modelID)
			require.Equal(t, tc.wantModel, gjson.GetBytes(out, "model").String())
			for _, absent := range []string{"tools", "temperature", "max_tokens", "context_management", "tool_choice", "metadata"} {
				require.Falsef(t, gjson.GetBytes(out, absent).Exists(), "field %s must remain absent", absent)
			}
			if tc.wantModel == tc.model {
				require.Equal(t, string(body), string(out), "unchanged request should remain byte-identical")
			}
		})
	}
}

func TestNormalizeClaudeOAuthRequestBody_AdaptiveThinkingPreservesOmittedContextManagement(t *testing.T) {
	models := []string{"claude-sonnet-4-6", "claude-opus-4-7", "claude-opus-5-5", "claude-fable-5-2"}
	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			body := []byte(`{"model":"` + model + `","thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`)
			out, _ := normalizeClaudeOAuthRequestBody(body, model, claudeOAuthNormalizeOptions{})

			require.Equal(t, `{"type":"adaptive","display":"summarized"}`, gjson.GetBytes(out, "thinking").Raw)
			require.Equal(t, `{"effort":"high"}`, gjson.GetBytes(out, "output_config").Raw)
			require.False(t, gjson.GetBytes(out, "context_management").Exists())
			require.False(t, gjson.GetBytes(out, "max_tokens").Exists())
			require.False(t, gjson.GetBytes(out, "temperature").Exists())
			require.False(t, gjson.GetBytes(out, "tools").Exists())
		})
	}
}

func TestNormalizeClaudeOAuthRequestBody_PreservesExplicitToolChoiceAndEmptyTools(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		body      string
		wantTools bool
		wantTC    string
	}{
		{
			name:      "absent_tools_with_auto_legacy_model",
			model:     "claude-3-5-sonnet-latest",
			body:      `{"model":"claude-3-5-sonnet-latest","tool_choice":{"type":"auto"},"messages":[]}`,
			wantTools: false,
			wantTC:    `{"type":"auto"}`,
		},
		{
			name:      "empty_tools_with_none_sonnet46",
			model:     "claude-sonnet-4-6",
			body:      `{"model":"claude-sonnet-4-6","tools":[],"tool_choice":{"type":"none"},"messages":[]}`,
			wantTools: true,
			wantTC:    `{"type":"none"}`,
		},
		{
			name:      "absent_tools_with_specific_tool_haiku45",
			model:     "claude-haiku-4-5",
			body:      `{"model":"claude-haiku-4-5","tool_choice":{"type":"tool","name":"lookup"},"messages":[]}`,
			wantTools: false,
			wantTC:    `{"type":"tool","name":"lookup"}`,
		},
		{
			name:      "empty_tools_with_none_opus55",
			model:     "claude-opus-5-5",
			body:      `{"model":"claude-opus-5-5","tools":[],"tool_choice":{"type":"none"},"messages":[]}`,
			wantTools: true,
			wantTC:    `{"type":"none"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := normalizeClaudeOAuthRequestBody([]byte(tc.body), tc.model, claudeOAuthNormalizeOptions{})

			require.Equal(t, tc.wantTC, gjson.GetBytes(out, "tool_choice").Raw)
			require.Equal(t, tc.wantTools, gjson.GetBytes(out, "tools").Exists())
			if tc.wantTools {
				require.Equal(t, `[]`, gjson.GetBytes(out, "tools").Raw)
			}
		})
	}
}

func TestNormalizeClaudeOAuthRequestBody_TopPWithOmittedTemperature(t *testing.T) {
	for _, model := range []string{"claude-3-5-sonnet-latest", "claude-sonnet-4-6", "claude-opus-4-7", "claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5"} {
		t.Run(model, func(t *testing.T) {
			body := []byte(`{"model":"` + model + `","top_p":0.99,"messages":[]}`)
			out, _ := normalizeClaudeOAuthRequestBody(body, model, claudeOAuthNormalizeOptions{})

			require.False(t, gjson.GetBytes(out, "temperature").Exists())
			require.Equal(t, "0.99", gjson.GetBytes(out, "top_p").Raw)
			require.False(t, gjson.GetBytes(out, "max_tokens").Exists())
			require.False(t, gjson.GetBytes(out, "tools").Exists())
		})
	}
}

func TestNormalizeClaudeOAuthRequestBody_PreservesExplicitNullsAndRawLargeIntegers(t *testing.T) {
	t.Run("explicit_nulls", func(t *testing.T) {
		body := []byte(`{"model":"claude-haiku-4-5","thinking":null,"output_config":null,"max_tokens":null,"top_p":null,"temperature":null,"context_management":null,"tools":null,"tool_choice":null,"messages":[]}`)
		out, modelID := normalizeClaudeOAuthRequestBody(body, "claude-haiku-4-5", claudeOAuthNormalizeOptions{
			injectMetadata: true,
			metadataUserID: "user-null",
		})

		require.Equal(t, "claude-haiku-4-5-20251001", modelID)
		for _, field := range []string{"thinking", "output_config", "max_tokens", "top_p", "temperature", "context_management", "tools", "tool_choice"} {
			res := gjson.GetBytes(out, field)
			require.Truef(t, res.Exists(), "field %s must exist", field)
			require.Equalf(t, gjson.Null, res.Type, "field %s must remain null", field)
			require.Equalf(t, "null", res.Raw, "field %s raw value must remain null", field)
		}
		require.Equal(t, "user-null", gjson.GetBytes(out, "metadata.user_id").String())
	})

	t.Run("raw_large_integers", func(t *testing.T) {
		const largeInt = "9007199254740993"
		body := []byte(`{"model":"claude-haiku-4-5","max_tokens":` + largeInt + `,"thinking":{"type":"enabled","budget_tokens":` + largeInt + `},"output_config":{"effort":"high","seed":` + largeInt + `},"top_p":0.95,"temperature":0.25,"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":{"type":"thinking_turns","value":` + largeInt + `}}]},"messages":[]}`)
		out, modelID := normalizeClaudeOAuthRequestBody(body, "claude-haiku-4-5", claudeOAuthNormalizeOptions{
			injectMetadata: true,
			metadataUserID: "user-int",
		})

		require.Equal(t, "claude-haiku-4-5-20251001", modelID)
		require.Equal(t, largeInt, gjson.GetBytes(out, "max_tokens").Raw)
		require.Equal(t, largeInt, gjson.GetBytes(out, "thinking.budget_tokens").Raw)
		require.Equal(t, largeInt, gjson.GetBytes(out, "output_config.seed").Raw)
		require.Equal(t, largeInt, gjson.GetBytes(out, "context_management.edits.0.keep.value").Raw)
		require.Equal(t, "0.95", gjson.GetBytes(out, "top_p").Raw)
		require.Equal(t, "0.25", gjson.GetBytes(out, "temperature").Raw)
		require.Equal(t, "user-int", gjson.GetBytes(out, "metadata.user_id").String())
	})
}

func TestApplyClaudeCodeOAuthMimicryToBody_PreservesOmittedDefaultsAndExplicitFields(t *testing.T) {
	account := &Account{ID: 407, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	body := []byte(`{"model":"claude-sonnet-4-6","top_p":0.95,"thinking":{"type":"adaptive"},"tool_choice":{"type":"none"},"system":"Project rules","messages":[{"role":"user","content":"hello"}]}`)
	svc := &GatewayService{cfg: &config.Config{}}

	out := svc.applyClaudeCodeOAuthMimicryToBody(
		context.Background(), nil, account, body, "Project rules", "claude-sonnet-4-6",
	)

	require.False(t, gjson.GetBytes(out, "tools").Exists())
	require.False(t, gjson.GetBytes(out, "temperature").Exists())
	require.False(t, gjson.GetBytes(out, "max_tokens").Exists())
	require.False(t, gjson.GetBytes(out, "context_management").Exists())
	require.Equal(t, "0.95", gjson.GetBytes(out, "top_p").Raw)
	require.Equal(t, `{"type":"adaptive"}`, gjson.GetBytes(out, "thinking").Raw)
	require.Equal(t, `{"type":"none"}`, gjson.GetBytes(out, "tool_choice").Raw)
	require.GreaterOrEqual(t, len(gjson.GetBytes(out, "system").Array()), 2)
}

func TestForwardCountTokens_OAuthMimicPreservesOmittedDefaultsAndToolChoice(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
	c.Request.Header.Set("User-Agent", "third-party-client/1.0")

	body := []byte(`{"model":"claude-haiku-4-5","thinking":{"type":"adaptive"},"tool_choice":{"type":"none"},"messages":[{"role":"user","content":"hi"}]}`)
	parsed := &ParsedRequest{Body: NewRequestBodyRef(body), Model: "claude-haiku-4-5"}

	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"input_tokens":17}`)),
		},
	}
	svc := &GatewayService{
		cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		httpUpstream:     upstream,
		rateLimitService: &RateLimitService{},
	}
	account := &Account{
		ID:          408,
		Name:        "count-tokens-preservation-test",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeSetupToken,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "test-oauth-token"},
		Status:      StatusActive,
		Schedulable: true,
	}

	require.NoError(t, svc.ForwardCountTokens(context.Background(), c, account, parsed))
	require.Equal(t, "claude-haiku-4-5-20251001", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, `{"type":"adaptive"}`, gjson.GetBytes(upstream.lastBody, "thinking").Raw)
	require.Equal(t, `{"type":"none"}`, gjson.GetBytes(upstream.lastBody, "tool_choice").Raw)
	require.False(t, gjson.GetBytes(upstream.lastBody, "tools").Exists())
	require.False(t, gjson.GetBytes(upstream.lastBody, "temperature").Exists())
	require.False(t, gjson.GetBytes(upstream.lastBody, "max_tokens").Exists())
	require.False(t, gjson.GetBytes(upstream.lastBody, "context_management").Exists())
}
