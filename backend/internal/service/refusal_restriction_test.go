//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestHandleUpstreamErrorRefusalRestriction(t *testing.T) {
	accounts := []struct {
		name, platform     string
		credentials, extra map[string]any
	}{
		{"anthropic", PlatformAnthropic, nil, nil},
		{"passthrough", PlatformAnthropic, nil, map[string]any{"anthropic_passthrough": true}},
		{"multi_protocol", PlatformKimi, nil, nil},
		{"command_code", PlatformCommandCode, nil, nil},
		{"cline", PlatformCline, nil, nil},
		{"openai", PlatformOpenAI, nil, nil},
		{"pool", PlatformAnthropic, map[string]any{"pool_mode": true}, nil},
		{"custom_codes", PlatformOpenAI, map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(500)}}, nil},
	}
	markers := []struct {
		name, header, body, retry string
		duration                  time.Duration
	}{
		{"active_header", "refusal_penalty", `{}`, "65", 65 * time.Second},
		{"disabled_header", "refusal_penalty_disabled", `{}`, "90", 90 * time.Second},
		{"active_code", "", `{"error":{"code":"refusal_penalty_active"}}`, "", 5 * time.Minute},
		{"disabled_code", "", `{"error":{"code":"refusal_penalty_disabled"}}`, "999999999999", 24 * time.Hour},
		{"invalid_retry", "refusal_penalty", `{}`, "invalid", 5 * time.Minute},
	}
	for _, a := range accounts {
		for _, status := range []int{401, 403} {
			for _, m := range markers {
				t.Run(a.name+"/"+http.StatusText(status)+"/"+m.name, func(t *testing.T) {
					repo := &rateLimitAccountRepoStub{}
					counter := &countingOpenAI403CounterCache{}
					blocker := &runtimeBlockRecorder{}
					svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
					svc.SetOpenAI403CounterCache(counter)
					svc.SetAccountRuntimeBlocker(blocker)
					account := &Account{ID: 1, Platform: a.platform, Type: AccountTypeAPIKey, Credentials: a.credentials, Extra: a.extra}
					headers := http.Header{}
					headers.Set("X-Sub2API-Restriction", m.header)
					headers.Set("Retry-After", m.retry)
					before := time.Now()
					require.True(t, svc.HandleUpstreamError(context.Background(), account, status, headers, []byte(m.body)))
					require.Equal(t, 1, repo.tempCalls)
					require.Zero(t, repo.setErrorCalls)
					require.Zero(t, counter.increments)
					require.WithinDuration(t, before.Add(m.duration), repo.lastTempUntil, time.Second)
					require.Len(t, blocker.until, 1)
					require.Equal(t, repo.lastTempUntil, blocker.until[0])
					require.Contains(t, repo.lastTempReason, "upstream refusal penalty")
				})
			}
		}
	}
}

func TestRefusalRestrictionPersistenceFailureNeverDisables(t *testing.T) {
	repo := &rateLimitAccountRepoStub{tempErr: errors.New("write failed")}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
	require.True(t, svc.HandleUpstreamError(context.Background(), account, 403, http.Header{"X-Sub2api-Restriction": []string{"refusal_penalty"}}, nil))
	require.Zero(t, repo.setErrorCalls)
	require.Equal(t, 1, repo.tempCalls)
}

func TestUnmarkedRefusalLikeResponseKeepsAuthError(t *testing.T) {
	for _, body := range []string{`{"error":{"code":"permission_denied","message":"refusal_penalty_active"}}`, `{"error":{"code":"refusal_penalty_active_extra"}}`, `{"message":"refusal_penalty_disabled"}`} {
		repo := &rateLimitAccountRepoStub{}
		svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
		require.True(t, svc.HandleUpstreamError(context.Background(), account, 403, http.Header{"X-Sub2api-Restriction": []string{"other"}}, []byte(body)))
		require.Equal(t, 1, repo.setErrorCalls)
		require.Zero(t, repo.tempCalls)
	}
}

func TestOpenAIRefusalRestrictionPrecedesAccessStateAndPolicies(t *testing.T) {
	for _, status := range []int{401, 403} {
		for _, direct := range []bool{false, true} {
			repo := &rateLimitAccountRepoStub{}
			counter := &countingOpenAI403CounterCache{}
			limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
			limits.SetOpenAI403CounterCache(counter)
			gateway := &OpenAIGatewayService{rateLimitService: limits}
			limits.SetAccountRuntimeBlocker(gateway)
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"pool_mode": true, "custom_error_codes_enabled": true, "custom_error_codes": []any{float64(500)}}}
			headers := http.Header{}
			headers.Set("X-Sub2API-Restriction", "refusal_penalty")
			headers.Set("Retry-After", "15")
			body := []byte(`{"error":{"code":"org_suspended","message":"Access denied"}}`)
			if direct {
				require.True(t, gateway.handleOpenAIAccountUpstreamError(context.Background(), account, status, headers, body))
			} else {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				resp := &http.Response{StatusCode: status, Header: headers}
				err := gateway.failoverOpenAIUpstreamHTTPError(context.Background(), c, account, resp, body, "Access denied", "test-model")
				require.NotNil(t, err)
				require.False(t, err.RetryableOnSameAccount)
			}
			require.Equal(t, 1, repo.tempCalls)
			require.Zero(t, repo.setErrorCalls)
			require.Zero(t, counter.increments)
			require.WithinDuration(t, time.Now().Add(15*time.Second), repo.lastTempUntil, time.Second)
			block := gateway.peekOpenAIAccountRuntimeBlock(account)
			require.True(t, block.blocked)
			require.WithinDuration(t, repo.lastTempUntil, block.until, time.Second)
		}
	}
}

func TestOpenAIRefusalRestrictionFailoverClassification(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	headers := http.Header{}
	headers.Set("X-Sub2API-Restriction", "refusal_penalty")
	body := []byte(`{"error":{"code":"cyber_policy_violation","message":"Request blocked"}}`)
	for _, status := range []int{401, 403} {
		require.True(t, gateway.shouldFailoverOpenAIUpstreamResponse(account, status, "", body, headers))
		require.True(t, shouldFailoverOpenAIPassthroughResponse(account, status, body, headers))
		require.True(t, shouldFailoverOpenAIPassthroughResponse(account, status, []byte(`{"error":{"code":"refusal_penalty_active"}}`)))
	}
}

func TestGatewayRetryExhaustedRefusalRestriction(t *testing.T) {
	repo := &rateLimitAccountRepoStub{}
	limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	gateway := &GatewayService{rateLimitService: limits}
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(500)}}}
	headers := http.Header{}
	headers.Set("X-Sub2API-Restriction", "refusal_penalty")
	headers.Set("Retry-After", "45")
	resp := &http.Response{StatusCode: 403, Header: headers, Body: io.NopCloser(strings.NewReader(`{}`))}
	gateway.handleRetryExhaustedSideEffects(context.Background(), resp, account)
	require.Equal(t, 1, repo.tempCalls)
	require.Zero(t, repo.setErrorCalls)
	require.WithinDuration(t, time.Now().Add(45*time.Second), repo.lastTempUntil, time.Second)
}

func TestRefusalRestrictionForcesNextAccount(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"pool_mode": true}}
	for _, status := range []int{401, 403} {
		for _, headerMarker := range []bool{false, true} {
			headers := http.Header{}
			body := []byte(`{"error":{"code":"refusal_penalty_active"}}`)
			if headerMarker {
				headers.Set("X-Sub2API-Restriction", "refusal_penalty")
				body = []byte(`{"error":{"message":"request capacity exceeded"}}`)
			}
			resp := &http.Response{StatusCode: status, Header: headers}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
			gateway := &GatewayService{}
			for _, failure := range []*UpstreamFailoverError{
				messagesHTTPFailoverError(c, account, resp, body),
				gateway.nativeMessagesFailure(c, account, resp, body, status, "http_error", false),
				newOpenAIUpstreamFailoverError(status, headers, body, "request capacity exceeded", true),
			} {
				require.False(t, failure.RetryableOnSameAccount)
				require.False(t, failure.RequestScopedTransient)
				require.True(t, failure.ShouldRetryNextAccount())
			}
		}
	}
	resp := &http.Response{StatusCode: 403, Header: http.Header{}}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	require.True(t, messagesHTTPFailoverError(c, account, resp, nil).RetryableOnSameAccount)
}

func TestRefusalRestrictionCooldownBounds(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"", 5 * time.Minute}, {"invalid", 5 * time.Minute}, {"0", 5 * time.Minute}, {"-1", 5 * time.Minute}, {"NaN", 5 * time.Minute},
		{"0.5", 500 * time.Millisecond}, {"86401", 24 * time.Hour}, {"1e100", 24 * time.Hour},
		{now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second},
		{now.Add(48 * time.Hour).Format(http.TimeFormat), 24 * time.Hour},
		{now.Add(-time.Minute).Format(http.TimeFormat), 5 * time.Minute},
	} {
		headers := http.Header{}
		headers.Set("Retry-After", tc.raw)
		require.Equal(t, tc.want, refusalRestrictionCooldown(headers, now), tc.raw)
	}
}

func TestAccountConnectionRefusalRestrictionNeverDisables(t *testing.T) {
	for _, platform := range []string{PlatformAnthropic, PlatformOpenAI, PlatformKimi} {
		for _, status := range []int{401, 403} {
			for _, marked := range []bool{false, true} {
				t.Run(platform+"/"+http.StatusText(status)+"/"+map[bool]string{true: "marked", false: "unmarked"}[marked], func(t *testing.T) {
					repo := &rateLimitAccountRepoStub{}
					resp := newJSONResponse(status, `{"error":{"message":"access denied"}}`)
					if marked {
						resp.Header.Set("X-Sub2API-Restriction", "refusal_penalty")
						resp.Header.Set("Retry-After", "45")
					}
					upstream := &httpUpstreamRecorder{responses: []*http.Response{resp}}
					svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: rawChatCompletionsTestConfig()}
					account := adaptiveCNAccountTestAccount(1, platform)
					c, _ := newTestContext()
					var err error
					switch platform {
					case PlatformAnthropic:
						err = svc.testClaudeAccountConnection(c, account, "claude-test")
					case PlatformOpenAI:
						err = svc.testOpenAIAccountConnection(c, account, "gpt-test", "", "")
					case PlatformKimi:
						err = svc.testCNProviderAnthropicConnection(c, account, "kimi-test")
					}
					require.Error(t, err)
					require.Len(t, upstream.requests, 1)
					if marked {
						require.Zero(t, repo.setErrorCalls)
						require.Equal(t, 1, repo.tempCalls)
						require.WithinDuration(t, time.Now().Add(45*time.Second), repo.lastTempUntil, time.Second)
						return
					}
					require.Zero(t, repo.tempCalls)
					wantErrors := 0
					if platform == PlatformKimi || (platform == PlatformAnthropic && status == 403) || (platform == PlatformOpenAI && status == 401) {
						wantErrors = 1
					}
					require.Equal(t, wantErrors, repo.setErrorCalls)
				})
			}
		}
	}
}

func TestOpenAIWebSocketRefusalRestrictionCoolsAndFailsOver(t *testing.T) {
	for _, status := range []int{401, 403} {
		for _, headerMarker := range []bool{false, true} {
			repo := &rateLimitAccountRepoStub{}
			gateway := &OpenAIGatewayService{rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil)}
			headers := http.Header{}
			headers.Set("Retry-After", "45")
			body := []byte(`{"error":{"code":"refusal_penalty_disabled"}}`)
			if headerMarker {
				headers.Set("X-Sub2API-Restriction", "refusal_penalty")
				body = []byte(`{}`)
			}
			dialErr := &openAIWSDialError{StatusCode: status, ResponseHeaders: headers, ResponseBody: body, Err: errors.New("handshake rejected")}
			gateway.handleOpenAIWSDialTransientFailure(context.Background(), &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "gpt-test", dialErr)
			require.Equal(t, 1, repo.tempCalls)
			require.Zero(t, repo.setErrorCalls)
			require.WithinDuration(t, time.Now().Add(45*time.Second), repo.lastTempUntil, time.Second)
			for _, err := range []error{dialErr, &openAIWSHandshakeError{Body: body}} {
				var failover *UpstreamFailoverError
				require.ErrorAs(t, gateway.mapOpenAIWSPassthroughDialError(err, status, headers), &failover)
				require.True(t, failover.ShouldRetryNextAccount())
				require.False(t, failover.RetryableOnSameAccount)
			}
		}
	}
}
