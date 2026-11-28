//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const anthropicHTTPErrorOpsMessagesBody = `{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`

func anthropicHTTPErrorOpsResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"req_http_error"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestAnthropicHTTPErrorOpsAcrossEntrypoints(t *testing.T) {
	for _, entry := range []struct {
		name, path, body string
		passthrough      bool
		forward          func(*GatewayService, context.Context, *gin.Context, *Account, []byte, *ParsedRequest) (*ForwardResult, error)
	}{
		{name: "messages", path: "/v1/messages", body: anthropicHTTPErrorOpsMessagesBody},
		{name: "passthrough", path: "/v1/messages", body: anthropicHTTPErrorOpsMessagesBody, passthrough: true},
		{name: "chat_completions", path: "/v1/chat/completions", body: anthropicHTTPErrorOpsMessagesBody, forward: (*GatewayService).ForwardAsChatCompletions},
		{name: "responses", path: "/v1/responses", body: `{"model":"claude-sonnet-4-5","input":"hello"}`, forward: (*GatewayService).ForwardAsResponses},
	} {
		for _, tc := range []struct {
			status    int
			errorType string
			failover  bool
		}{
			{http.StatusTooManyRequests, "rate_limit_error", true},
			{http.StatusServiceUnavailable, "overloaded_error", true},
			{http.StatusBadRequest, "invalid_request_error", false},
			{http.StatusBadRequest, "", false},
		} {
			t.Run(fmt.Sprintf("%s/%d/%s", entry.name, tc.status, tc.errorType), func(t *testing.T) {
				upstreamBody := `{"type":"error","error":{"message":"upstream rejected the request"}}`
				if tc.errorType != "" {
					upstreamBody = fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"upstream rejected the request"}}`, tc.errorType)
				}
				resp := anthropicHTTPErrorOpsResponse(tc.status, upstreamBody)
				upstream := &fallbackSequenceUpstream{responses: []*http.Response{resp}}
				svc := newForwardPartialUsageServiceForTest(nil)
				svc.httpUpstream = upstream
				repo := &systemOnePolicyAccountRepo{}
				svc.rateLimitService = NewRateLimitService(repo, nil, svc.cfg, nil, nil)
				account := newAnthropicAPIKeyAccountForTest()
				account.Extra["anthropic_passthrough"] = entry.passthrough
				c, rec := nativeMessagesErrorContext()
				c.Request = httptest.NewRequest(http.MethodPost, entry.path, strings.NewReader(entry.body))

				var err error
				if entry.forward != nil {
					_, err = entry.forward(svc, c.Request.Context(), c, account, []byte(entry.body), nil)
				} else {
					parsed, parseErr := ParseGatewayRequest(NewRequestBodyRef([]byte(entry.body)), PlatformAnthropic)
					require.NoError(t, parseErr)
					_, err = svc.Forward(c.Request.Context(), c, account, parsed)
				}
				require.Error(t, err)
				require.Equal(t, 1, upstream.calls)
				wantKind := "http_error"
				if tc.failover || entry.forward != nil {
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, tc.status, failure.StatusCode)
					require.Equal(t, tc.failover, failure.ShouldRetryNextAccount())
					require.JSONEq(t, upstreamBody, string(failure.ResponseBody))
					require.False(t, c.Writer.Written())
					if entry.forward == nil {
						wantKind = "failover"
					}
				} else {
					require.Equal(t, tc.status, rec.Code)
					require.JSONEq(t, upstreamBody, rec.Body.String())
				}
				if tc.status == http.StatusTooManyRequests {
					require.Equal(t, 1, repo.rateLimitedCalls)
				} else {
					require.Zero(t, repo.rateLimitedCalls+repo.overloadedCalls+repo.errorCalls)
				}
				events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
				require.Len(t, events, 1)
				require.Equal(t, wantKind, events[0].Kind)
				require.Equal(t, tc.status, events[0].UpstreamStatusCode)
				require.Equal(t, tc.status, events[0].UpstreamHTTPStatusCode)
				require.Equal(t, tc.errorType, events[0].UpstreamErrorType)
				require.Equal(t, "req_http_error", events[0].UpstreamRequestID)
			})
		}
	}
}

func TestAnthropicHTTPErrorOpsRetryExhaustion(t *testing.T) {
	const retryBody = `{"type":"error","error":{"type":"api_error","message":"upstream failure"}}`
	const finalBody = `{"type":"error","error":{"type":"relay_unavailable","message":"upstream unavailable"}}`
	for _, passthrough := range []bool{false, true} {
		for _, finalStatus := range []int{http.StatusNotFound, http.StatusBadGateway} {
			t.Run(fmt.Sprintf("passthrough=%t/%d", passthrough, finalStatus), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					upstream := &fallbackSequenceUpstream{}
					for range 4 {
						upstream.responses = append(upstream.responses, anthropicHTTPErrorOpsResponse(http.StatusInternalServerError, retryBody))
					}
					upstream.responses = append(upstream.responses, anthropicHTTPErrorOpsResponse(finalStatus, finalBody))
					svc := newForwardPartialUsageServiceForTest(nil)
					svc.httpUpstream = upstream
					account := newAnthropicAPIKeyAccountForTest()
					account.Extra["anthropic_passthrough"] = passthrough
					account.Credentials["custom_error_codes_enabled"] = true
					account.Credentials["custom_error_codes"] = []any{float64(http.StatusUnauthorized)}
					c, rec := nativeMessagesErrorContext()
					parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(anthropicHTTPErrorOpsMessagesBody)), PlatformAnthropic)
					require.NoError(t, err)

					_, err = svc.Forward(c.Request.Context(), c, account, parsed)
					require.Error(t, err)
					require.Equal(t, 5, upstream.calls)
					wantKind := "retry_exhausted"
					if finalStatus == http.StatusBadGateway {
						var failure *UpstreamFailoverError
						require.ErrorAs(t, err, &failure)
						require.Equal(t, finalStatus, failure.StatusCode)
						require.JSONEq(t, finalBody, string(failure.ResponseBody))
						require.False(t, c.Writer.Written())
						wantKind = "retry_exhausted_failover"
					} else {
						require.Equal(t, http.StatusBadGateway, rec.Code)
					}

					events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
					require.Len(t, events, 5)
					for _, event := range events[:4] {
						require.Equal(t, "retry", event.Kind)
						require.Equal(t, http.StatusInternalServerError, event.UpstreamHTTPStatusCode)
						require.Equal(t, "api_error", event.UpstreamErrorType)
						require.Equal(t, passthrough, event.Passthrough)
					}
					terminal := events[4]
					require.Equal(t, wantKind, terminal.Kind)
					require.Equal(t, finalStatus, terminal.UpstreamStatusCode)
					require.Equal(t, finalStatus, terminal.UpstreamHTTPStatusCode)
					require.Equal(t, "relay_unavailable", terminal.UpstreamErrorType)
				})
			})
		}
	}
}

func TestAnthropicHTTPErrorOpsKeepsOtherProvidersUnchanged(t *testing.T) {
	for _, account := range []*Account{
		{Platform: PlatformGemini, Type: AccountTypeAPIKey},
		{Platform: PlatformAnthropic, Type: AccountTypeBedrock},
	} {
		t.Run(account.Platform+"/"+account.Type, func(t *testing.T) {
			c, rec := nativeMessagesErrorContext()
			const body = `{"type":"error","error":{"type":"invalid_request_error","message":"bad field"}}`
			svc := &GatewayService{}
			_, err := svc.handleErrorResponse(c.Request.Context(), anthropicHTTPErrorOpsResponse(http.StatusBadRequest, body), c, account)
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			require.Equal(t, http.StatusBadRequest, events[0].UpstreamStatusCode)
			require.Zero(t, events[0].UpstreamHTTPStatusCode)
			require.Empty(t, events[0].UpstreamErrorType)
		})
	}
}
