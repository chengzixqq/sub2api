//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func forwardCompositeThinkingRequest(t *testing.T, publicModel, upstreamModel, clientBody string) (*httptest.ResponseRecorder, *anthropicHTTPUpstreamRecorder, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := []byte(clientBody)
	ctx := context.Background()
	if upstreamModel != publicModel {
		body = RewriteCompositeRequestModel(body, "model", upstreamModel)
		ctx = WithCompositeRouteDecision(ctx, CompositeRouteDecision{
			Matched: true, Source: CompositeRouteSourceExplicit,
			PublicModel: publicModel, TargetPlatform: PlatformAnthropic, UpstreamModel: upstreamModel,
		})
	}
	c.Request = c.Request.WithContext(ctx)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
	require.NoError(t, err)

	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"` + upstreamModel + `","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
	}}
	svc := newForwardPartialUsageServiceForTest(upstream)
	_, err = svc.Forward(ctx, c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	return rec, upstream, err
}

func TestCompositeRewriteToOpus55RejectsEnabledThinking(t *testing.T) {
	rec, upstream, err := forwardCompositeThinkingRequest(t, "claude-sonnet-5", "claude-opus-5-5",
		`{"model":"claude-sonnet-5","max_tokens":64,"stream":false,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}]}`)

	require.ErrorContains(t, err, `"thinking.type.enabled" is not supported for this model.`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Nil(t, upstream.lastReq)
}

func TestCompositeRewriteToSonnet55RejectsDisabledThinking(t *testing.T) {
	rec, upstream, err := forwardCompositeThinkingRequest(t, "claude-sonnet-5", "claude-sonnet-5-5",
		`{"model":"claude-sonnet-5","max_tokens":64,"stream":false,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`)

	require.ErrorContains(t, err, `"thinking.type.disabled" is not supported for this model.`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Nil(t, upstream.lastReq)
}

func TestCompositeRewritePreservesExplicitThinkingConfiguration(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2", "claude-mythos-5-2"} {
		for _, thinking := range []string{
			``,
			`,"thinking":{"type":"enabled","budget_tokens":512,"extension":9007199254740993}`,
			`,"thinking":{"type":"disabled"}`,
			`,"thinking":{"type":"adaptive","display":"omitted","block_binding":"none"}`,
			`,"thinking":{"type":"between_tools"}`,
		} {
			t.Run(model+"/"+thinking, func(t *testing.T) {
				body := `{"model":"public-claude","max_tokens":2000,"output_config":{"effort":"low","extension":9007199254740993},"messages":[{"role":"user","content":"hello"}]` + thinking + `}`
				expected := strings.Replace(body, `"model":"public-claude"`, `"model":"`+model+`"`, 1)
				rewritten := RewriteCompositeRequestModel([]byte(body), "model", model)
				require.Equal(t, expected, string(rewritten))
			})
		}
	}
}

func TestCompositeRewriteToSonnet55ForwardsExplicitBetweenTools(t *testing.T) {
	rec, upstream, err := forwardCompositeThinkingRequest(t, "public-claude", "claude-sonnet-5-5",
		`{"model":"public-claude","max_tokens":2000,"stream":false,"thinking":{"type":"between_tools"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`)

	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, "claude-sonnet-5-5", gjson.GetBytes(upstream.lastBody, "model").String())
	require.JSONEq(t, `{"type":"between_tools"}`, gjson.GetBytes(upstream.lastBody, "thinking").Raw)
	require.JSONEq(t, `{"effort":"low"}`, gjson.GetBytes(upstream.lastBody, "output_config").Raw)
	require.Equal(t, int64(2000), gjson.GetBytes(upstream.lastBody, "max_tokens").Int())
}

// Without a model rewrite the client's own invalid thinking mode is still
// rejected.
func TestDirectOpus55RequestWithEnabledThinkingIsStillRejected(t *testing.T) {
	rec, upstream, err := forwardCompositeThinkingRequest(t, "claude-opus-5-5", "claude-opus-5-5",
		`{"model":"claude-opus-5-5","max_tokens":64,"stream":false,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}]}`)

	require.ErrorContains(t, err, `"thinking.type.enabled" is not supported for this model.`)
	require.ErrorContains(t, err, "claude-opus-5-5")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Nil(t, upstream.lastReq)
}
