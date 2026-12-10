//go:build unit

package service

import (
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

func TestCountTokensPreservesProxiedClaudeCodeBody(t *testing.T) {
	for _, userAgent := range []string{"claude-cli/2.1.22", "Go-http-client/1.1"} {
		t.Run(userAgent, func(t *testing.T) {
			body := []byte(`{"model":"claude-sonnet-4-6","metadata":{"user_id":"user_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef_account__session_12345678-1234-1234-1234-123456789abc"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.22; cc_entrypoint=cli;"},{"type":"text","text":"Preserve this repository policy"}],"tools":[{"name":"weather","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
			require.NoError(t, err)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
			c.Request.Header.Set("User-Agent", userAgent)
			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":42}`)),
			}}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream, rateLimitService: &RateLimitService{}}
			account := &Account{
				ID: 401, Platform: PlatformAnthropic, Type: AccountTypeSetupToken,
				Concurrency: 1, Credentials: map[string]any{"access_token": "test-oauth-token"},
			}
			require.NoError(t, svc.ForwardCountTokens(c.Request.Context(), c, account, parsed))
			require.Equal(t, http.StatusOK, c.Writer.Status())
			for _, field := range []string{"system", "tools", "metadata", "messages"} {
				require.JSONEq(t, gjson.GetBytes(body, field).Raw, gjson.GetBytes(upstream.lastBody, field).Raw, field)
			}
		})
	}
}
