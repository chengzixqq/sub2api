//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnthropicCompatAccountErrorPolicy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		credentials  map[string]any
		wantError    int
		wantTemp     int
		wantFailover bool
	}{
		{
			name: "custom gone", status: http.StatusGone,
			credentials: map[string]any{
				"custom_error_codes_enabled": true,
				"custom_error_codes":         []any{float64(http.StatusGone)},
			},
			wantError: 1, wantFailover: true,
		},
		{
			name: "pool custom gone", status: http.StatusGone,
			credentials: map[string]any{
				"pool_mode":                    true,
				"pool_mode_retry_status_codes": []any{float64(http.StatusGone)},
				"custom_error_codes_enabled":   true,
				"custom_error_codes":           []any{float64(http.StatusGone)},
			},
			wantError: 1, wantFailover: true,
		},
		{
			name: "pool temporary gone", status: http.StatusGone,
			credentials: map[string]any{
				"pool_mode":                    true,
				"pool_mode_retry_status_codes": []any{float64(http.StatusGone)},
				"temp_unschedulable_enabled":   true,
				"temp_unschedulable_rules": []any{map[string]any{
					"scope":            "account",
					"error_code":       float64(http.StatusGone),
					"keywords":         []any{"Service moved"},
					"duration_minutes": float64(10),
				}},
			},
			wantTemp: 1, wantFailover: true,
		},
		{name: "unconfigured gone", status: http.StatusGone},
		{
			name: "excluded custom code", status: http.StatusGone,
			credentials: map[string]any{
				"custom_error_codes_enabled": true,
				"custom_error_codes":         []any{float64(http.StatusNotFound)},
			},
		},
		{name: "request error", status: http.StatusBadRequest},
		{name: "default server failover", status: http.StatusInternalServerError, wantFailover: true},
	} {
		for _, chat := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				name := tc.name + "/chat=" + strconv.FormatBool(chat) + "/stream=" + strconv.FormatBool(stream)
				t.Run(name, func(t *testing.T) {
					account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey,
						Credentials: map[string]any{"api_key": "fixture-key"}}
					for key, value := range tc.credentials {
						account.Credentials[key] = value
					}
					repo := &rateLimitAccountRepoStub{}
					upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
						StatusCode: tc.status, Header: http.Header{},
						Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"invalid_request_error","message":"Service moved"}}`)),
					}}
					svc := &GatewayService{
						cfg: &config.Config{}, httpUpstream: upstream,
						rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
					}
					body := `{"model":"claude-sonnet-4-5","input":"hello","stream":` + strconv.FormatBool(stream) + `}`
					path := "/v1/responses"
					if chat {
						body = `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}],"stream":` + strconv.FormatBool(stream) + `}`
						path = "/v1/chat/completions"
					}
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
					var err error
					if chat {
						_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body), nil)
					} else {
						_, err = svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
					}
					require.Error(t, err)
					require.Equal(t, tc.wantError, repo.setErrorCalls)
					require.Equal(t, tc.wantTemp, repo.tempCalls)
					var failoverErr *UpstreamFailoverError
					require.ErrorAs(t, err, &failoverErr)
					require.Equal(t, tc.status, failoverErr.StatusCode)
					require.Equal(t, tc.wantFailover, failoverErr.ShouldRetryNextAccount())
					require.False(t, failoverErr.RetryableOnSameAccount)
					require.False(t, c.Writer.Written(), "leave final error rendering to the handler")
					require.Empty(t, rec.Body.String())
				})
			}
		}
	}
}

type compatRateLimitRepo struct {
	rateLimitAccountRepoStub
	overloadCalls int
}

func (r *compatRateLimitRepo) SetOverloaded(context.Context, int64, time.Time) error {
	r.overloadCalls++
	return nil
}

func TestAnthropicCompatQueuePingAndBufferedUsage(t *testing.T) {
	for _, chat := range []bool{false, true} {
		for _, tc := range []struct {
			name                string
			status              int
			upstream            string
			stream, ping, retry bool
		}{
			{"http after queue ping", 429, `{"type":"error","error":{"type":"rate_limit_error","message":"limited"}}`, true, true, true},
			{"semantic after queue ping", 200, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n", true, true, true},
			{"usage then semantic", 200, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg\",\"usage\":{\"input_tokens\":12}}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n", false, false, false},
			{"zero usage then semantic", 200, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg\",\"usage\":{\"input_tokens\":0}}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n", false, false, true},
		} {
			t.Run(tc.name+"/chat="+strconv.FormatBool(chat), func(t *testing.T) {
				repo := &compatRateLimitRepo{}
				cfg := &config.Config{}
				svc := &GatewayService{cfg: cfg, httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.upstream))}}, rateLimitService: NewRateLimitService(repo, nil, cfg, nil, nil)}
				account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture-key"}}
				body := `{"model":"claude-sonnet-4-5","input":"hello","stream":` + strconv.FormatBool(tc.stream) + `}`
				if chat {
					body = `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}],"stream":` + strconv.FormatBool(tc.stream) + `}`
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				if tc.ping {
					_, _ = c.Writer.WriteString(": ping\n\n")
					c.Writer.Flush()
				}
				var result *ForwardResult
				var err error
				if chat {
					result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body), nil)
				} else {
					result, err = svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
				}
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.retry, failure.ShouldRetryNextAccount())
				if tc.name == "semantic after queue ping" {
					require.Equal(t, 1, repo.overloadCalls)
				}
				if !tc.stream {
					require.NotNil(t, result)
					require.False(t, failure.RetryableOnSameAccount)
				}
			})
		}
	}
}

func TestAnthropicCompatEmptyStreamPreservesBaseline(t *testing.T) {
	for _, endpoint := range []string{"chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(endpoint+"/stream="+strconv.FormatBool(stream), func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, nil)
				upstream := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}
				svc := &GatewayService{cfg: &config.Config{}, httpUpstream: &anthropicHTTPUpstreamRecorder{resp: upstream}}
				account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture-key"}}
				streamField := `,"stream":` + strconv.FormatBool(stream) + `}`
				var result *ForwardResult
				var err error
				if endpoint == "chat/completions" {
					body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]` + streamField)
					result, err = svc.ForwardAsChatCompletions(c.Request.Context(), c, account, body, nil)
				} else {
					body := []byte(`{"model":"claude-sonnet-4-5","input":"hello"` + streamField)
					result, err = svc.ForwardAsResponses(c.Request.Context(), c, account, body, nil)
				}
				_, recorded := c.Get(OpsUpstreamErrorsKey)
				require.False(t, recorded)
				if !stream {
					require.EqualError(t, err, "upstream stream ended without response")
					var failure *UpstreamFailoverError
					require.NotErrorAs(t, err, &failure)
					require.Equal(t, http.StatusBadGateway, w.Code)
					errorField := "code"
					if endpoint == "chat/completions" {
						errorField = "type"
					}
					require.JSONEq(t, `{"error":{"`+errorField+`":"server_error","message":"Upstream stream ended without a response"}}`, w.Body.String())
					return
				}

				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, http.StatusOK, w.Code)
				if endpoint == "chat/completions" {
					require.Contains(t, w.Body.String(), `"finish_reason":"stop"`)
					require.True(t, strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n"), w.Body.String())
				} else {
					require.False(t, c.Writer.Written())
					require.Empty(t, w.Body.String())
				}
			})
		}
	}
}

func TestAnthropicCompatBufferedUsageWithoutMessageStart(t *testing.T) {
	for _, chat := range []bool{false, true} {
		t.Run(strconv.FormatBool(chat), func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			upstream := "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n"
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(upstream))}}}
			account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture-key"}}
			body := []byte(`{"model":"claude-sonnet-4-5","input":"hello"}`)
			var result *ForwardResult
			var err error
			if chat {
				body = []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)
				result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
			} else {
				result, err = svc.ForwardAsResponses(context.Background(), c, account, body, nil)
			}
			require.Error(t, err)
			require.NotNil(t, result)
			require.Equal(t, 7, result.Usage.OutputTokens)
			require.Equal(t, http.StatusBadGateway, w.Code)
		})
	}
}

func TestAnthropicCompatErrorPreservesObservedInputUsage(t *testing.T) {
	for _, tc := range []struct {
		name, start, middle, errorUsage string
		wantInput                       int
	}{
		{"start input may be total", `{"input_tokens":100}`, ``, `{"prompt_tokens":100,"cached_tokens":90}`, 10},
		{"start input before ordinary prompt", `{"input_tokens":100}`, `{"prompt_tokens":100}`, `{"cached_tokens":90}`, 10},
		{"delta input before error prompt", `{}`, `{"input_tokens":25}`, `{"prompt_tokens":100,"cached_tokens":90}`, 25},
		{"delta input before ordinary prompt", `{}`, `{"input_tokens":25}` + "\n" + `{"prompt_tokens":100}`, `{"cached_tokens":90}`, 25},
		{"cache miss before ordinary prompt", `{}`, `{"prompt_cache_miss_tokens":25}` + "\n" + `{"prompt_tokens":100}`, `{"cached_tokens":90}`, 25},
		{"later billed read accounts for the earlier miss", `{}`, `{"input_tokens":100,"prompt_cache_miss_tokens":25}`, `{"prompt_tokens":100,"cached_tokens":90}`, 25},
		{"delta input with prompt may be total", `{}`, `{"input_tokens":100,"prompt_tokens":100}`, `{"cached_tokens":90}`, 10},
	} {
		for _, chat := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/chat=%t/stream=%t", tc.name, chat, stream), func(t *testing.T) {
					upstream := "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","usage":` + tc.start + `}}` + "\n\n"
					if tc.middle != "" {
						for _, usage := range strings.Split(tc.middle, "\n") {
							upstream += "event: message_delta\ndata: " + `{"type":"message_delta","usage":` + usage + `}` + "\n\n"
						}
					}
					upstream += "event: error\ndata: " + `{"type":"error","error":{"type":"rate_limit_error","message":"limited","usage":` + tc.errorUsage + `}}` + "\n\n"
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
					svc := &GatewayService{cfg: &config.Config{}, httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(upstream))}}}
					account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture-key"}}
					streamField := `,"stream":` + strconv.FormatBool(stream) + `}`
					var result *ForwardResult
					var err error
					if chat {
						result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]`+streamField), nil)
					} else {
						result, err = svc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"claude-sonnet-4-5","input":"hello"`+streamField), nil)
					}
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.NotNil(t, result)
					require.Equal(t, tc.wantInput, result.Usage.InputTokens)
					require.Equal(t, 90, result.Usage.CacheReadInputTokens)
				})
			}
		}
	}
}
