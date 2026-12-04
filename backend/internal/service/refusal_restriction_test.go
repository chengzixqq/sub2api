//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
		{"", 5 * time.Minute}, {"invalid", 5 * time.Minute}, {"0", time.Second}, {"-1", 5 * time.Minute}, {"NaN", 5 * time.Minute},
		{"0.5", time.Second}, {"0.000000001", time.Second}, {"0x1p+0", 5 * time.Minute}, {"1_0", 5 * time.Minute}, {"+Inf", 5 * time.Minute},
		{"86401", 24 * time.Hour}, {"1e100", 24 * time.Hour},
		{now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second},
		{now.Add(48 * time.Hour).Format(http.TimeFormat), 24 * time.Hour},
		{now.Add(-time.Minute).Format(http.TimeFormat), 5 * time.Minute},
	} {
		headers := http.Header{}
		headers.Set("Retry-After", tc.raw)
		t.Run(tc.raw, func(t *testing.T) {
			require.Equal(t, tc.want, refusalRestrictionCooldown(headers, now), tc.raw)
		})
	}
	t.Run("subsecond_http_date", func(t *testing.T) {
		headers := http.Header{"Retry-After": []string{now.Add(time.Second).Format(http.TimeFormat)}}
		require.Equal(t, time.Second, refusalRestrictionCooldown(headers, now.Add(500*time.Millisecond)))
	})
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

func TestGeminiRefusalRestrictionPaths(t *testing.T) {
	for _, path := range []string{"messages", "native", "chat_completions"} {
		for _, policy := range []string{"pool", "custom_codes"} {
			for _, status := range []int{401, 403} {
				for _, marker := range []string{"none", "header", "body"} {
					t.Run(fmt.Sprintf("%s/%s/%d/%s", path, policy, status, marker), func(t *testing.T) {
						repo := &rateLimitAccountRepoStub{}
						limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
						account := &Account{ID: 1, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive,
							Credentials: map[string]any{"api_key": "test-key"}}
						if policy == "pool" {
							account.Credentials["pool_mode"] = true
						} else {
							account.Credentials["custom_error_codes_enabled"] = true
							account.Credentials["custom_error_codes"] = []any{float64(500)}
						}
						upstreamBody := `{"error":{"message":"access denied"}}`
						headers := http.Header{}
						headers.Set("Retry-After", "45")
						if marker == "header" {
							headers.Set(RefusalRestrictionHeader, RefusalRestrictionActive)
						}
						if marker == "body" {
							upstreamBody = `{"error":{"code":"refusal_penalty_disabled"}}`
						}
						upstream := &geminiCompatHTTPUpstreamStub{response: &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(upstreamBody))}}
						svc := &GeminiMessagesCompatService{rateLimitService: limits, httpUpstream: upstream, cfg: &config.Config{}}
						body := []byte(`{"model":"gemini-2.5-flash","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
						w := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(w)
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
						var err error
						switch path {
						case "messages":
							_, err = svc.Forward(t.Context(), c, account, body)
						case "native":
							_, err = svc.ForwardNative(t.Context(), c, account, "gemini-2.5-flash", "generateContent", false, []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`))
						case "chat_completions":
							_, err = svc.ForwardAsChatCompletions(t.Context(), c, account, body)
						}
						require.Error(t, err)
						require.Equal(t, 1, upstream.calls)
						var failover *UpstreamFailoverError
						if marker != "none" {
							require.Zero(t, repo.setErrorCalls)
							require.ErrorAs(t, err, &failover)
							require.False(t, failover.RetryableOnSameAccount)
							require.True(t, failover.ShouldRetryNextAccount())
							require.Equal(t, 1, repo.tempCalls)
							require.WithinDuration(t, time.Now().Add(45*time.Second), repo.lastTempUntil, time.Second)
							require.False(t, c.Writer.Written())
							return
						}
						require.Zero(t, repo.tempCalls)
						require.Zero(t, repo.setErrorCalls)
						require.ErrorAs(t, err, &failover)
						require.Equal(t, policy == "pool", failover.RetryableOnSameAccount)
					})
				}
			}
		}
	}
}

func TestAntigravityRefusalRestrictionPaths(t *testing.T) {
	for _, policy := range []string{"pool", "custom_codes", "oauth"} {
		for _, status := range []int{401, 403} {
			for _, marker := range []string{"none", "header", "body"} {
				t.Run(fmt.Sprintf("%s/%d/%s", policy, status, marker), func(t *testing.T) {
					repo := &rateLimitAccountRepoStub{}
					account := &Account{ID: 1, Platform: PlatformAntigravity, Type: AccountTypeAPIKey,
						Credentials: map[string]any{"access_token": "token", "project_id": "project"}}
					switch policy {
					case "pool":
						account.Credentials["pool_mode"] = true
						require.True(t, account.IsPoolMode())
					case "custom_codes":
						account.Credentials["custom_error_codes_enabled"] = true
						account.Credentials["custom_error_codes"] = []any{float64(500)}
						require.True(t, account.IsCustomErrorCodesEnabled())
					case "oauth":
						account.Type = AccountTypeOAuth
					}
					headers := http.Header{"Retry-After": []string{"45"}}
					body := `{"error":{"message":"access denied"}}`
					if marker == "header" {
						headers.Set(RefusalRestrictionHeader, RefusalRestrictionActive)
					}
					if marker == "body" {
						body = `{"error":{"code":"refusal_penalty_disabled"}}`
					}
					upstream := &geminiCompatHTTPUpstreamStub{response: &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}}
					gateway := &AntigravityGatewayService{accountRepo: repo, rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
						tokenProvider: &AntigravityTokenProvider{}, httpUpstream: upstream,
						settingService: NewSettingService(&antigravitySettingRepoStub{}, &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}})}
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
					var err error
					if policy == "oauth" {
						_, err = gateway.Forward(t.Context(), c, account, []byte(`{"model":"claude-opus-4-6","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`), false)
					} else {
						// Pool/custom-code policies apply to API keys. Exercise their shared retry-loop entry directly.
						var result *antigravityRetryLoopResult
						result, err = gateway.antigravityRetryLoop(antigravityRetryLoopParams{
							ctx: t.Context(), account: account, accessToken: "token", action: "streamGenerateContent", body: []byte(`{}`),
							c: c, httpUpstream: upstream, accountRepo: repo, handleError: gateway.handleUpstreamError, requestedModel: "claude-opus-4-6",
						})
						if marker == "none" {
							require.NoError(t, err)
							require.Equal(t, http.StatusInternalServerError, result.resp.StatusCode)
							_ = result.resp.Body.Close()
						} else {
							switchErr, ok := IsAntigravityAccountSwitchError(err)
							require.True(t, ok)
							err = antigravityAccountSwitchFailoverError(c, switchErr)
						}
					}
					require.Equal(t, 1, upstream.calls)
					var failover *UpstreamFailoverError
					if marker != "none" {
						require.ErrorAs(t, err, &failover)
						require.False(t, failover.RetryableOnSameAccount)
						require.True(t, failover.ShouldRetryNextAccount())
						require.Equal(t, status, failover.ObservedStatusCode())
						require.Equal(t, 1, repo.tempCalls)
						require.Zero(t, repo.setErrorCalls)
						require.WithinDuration(t, time.Now().Add(45*time.Second), repo.lastTempUntil, time.Second)
						require.False(t, c.Writer.Written())
						return
					}
					require.Zero(t, repo.tempCalls)
					if policy == "oauth" {
						require.ErrorAs(t, err, &failover)
						require.Equal(t, status, failover.StatusCode)
						require.Equal(t, 1, repo.setErrorCalls)
					} else {
						require.Zero(t, repo.setErrorCalls)
					}
				})
			}
		}
	}
}

type refusalDisableLookupRepo struct {
	UserRepository
	until   time.Time
	err     error
	reads   atomic.Int64
	started chan struct{}
	release chan struct{}
}

func (r *refusalDisableLookupRepo) RefusalDisableUntil(ctx context.Context, _ int64) (time.Time, error) {
	r.reads.Add(1)
	if r.started != nil {
		close(r.started)
		select {
		case <-r.release:
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		}
	}
	return r.until, r.err
}

func TestRefusalDisableUntilCachesForThirtySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &refusalDisableLookupRepo{}
		svc := NewAPIKeyService(nil, repo, nil, nil, nil, nil, &config.Config{})
		user := &User{ID: 1, Status: StatusDisabled}
		repo.until = time.Now().Add(10 * time.Minute)
		for range 20 {
			require.Equal(t, repo.until, svc.RefusalDisableUntil(t.Context(), user))
		}
		require.EqualValues(t, 1, repo.reads.Load())
		time.Sleep(20 * time.Second)
		require.Equal(t, 9*time.Minute+40*time.Second, time.Until(svc.RefusalDisableUntil(t.Context(), user)))
		// An administrator lifting the ban takes effect within 30 seconds of the lookup.
		repo.until = time.Time{}
		time.Sleep(9 * time.Second)
		require.False(t, svc.RefusalDisableUntil(t.Context(), user).IsZero())
		require.EqualValues(t, 1, repo.reads.Load())
		time.Sleep(time.Second + time.Nanosecond)
		require.True(t, svc.RefusalDisableUntil(t.Context(), user).IsZero())
		require.EqualValues(t, 2, repo.reads.Load())
		// Negative results also have a fixed TTL and are isolated by user ID.
		repo.until = time.Now().Add(time.Hour)
		require.True(t, svc.RefusalDisableUntil(t.Context(), user).IsZero())
		require.Equal(t, repo.until, svc.RefusalDisableUntil(t.Context(), &User{ID: 2, Status: StatusDisabled}))
		require.EqualValues(t, 3, repo.reads.Load())
		time.Sleep(30*time.Second + time.Nanosecond)
		require.Equal(t, repo.until, svc.RefusalDisableUntil(t.Context(), user))
		require.EqualValues(t, 4, repo.reads.Load())
	})
}

func TestRefusalDisableUntilDoesNotCacheFailures(t *testing.T) {
	repo := &refusalDisableLookupRepo{err: errors.New("database unavailable")}
	svc := NewAPIKeyService(nil, repo, nil, nil, nil, nil, &config.Config{})
	user := &User{ID: 1, Status: StatusDisabled}
	for range 3 {
		require.True(t, svc.RefusalDisableUntil(t.Context(), user).IsZero())
	}
	require.EqualValues(t, 3, repo.reads.Load())
	repo.err, repo.until = nil, time.Now().Add(time.Hour)
	for range 3 {
		require.Equal(t, repo.until, svc.RefusalDisableUntil(t.Context(), user))
	}
	require.EqualValues(t, 4, repo.reads.Load())
	require.True(t, svc.RefusalDisableUntil(t.Context(), nil).IsZero())
	require.True(t, svc.RefusalDisableUntil(t.Context(), &User{ID: 1, Status: StatusActive}).IsZero())
	require.EqualValues(t, 4, repo.reads.Load())
}

func TestRefusalDisableUntilCoalescesConcurrentLookups(t *testing.T) {
	repo := &refusalDisableLookupRepo{until: time.Now().Add(time.Hour)}
	svc := NewAPIKeyService(nil, repo, nil, nil, nil, nil, &config.Config{})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			got := svc.RefusalDisableUntil(t.Context(), &User{ID: 1, Status: StatusDisabled})
			if !got.Equal(repo.until) {
				t.Errorf("unexpected disable expiry %v", got)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, repo.reads.Load())
}

func TestRefusalCooldownDoesNotEscalateOrdinary401(t *testing.T) {
	for _, priorRefusal := range []bool{false, true} {
		for _, dbFallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("prior_refusal=%t/db_fallback=%t", priorRefusal, dbFallback), func(t *testing.T) {
				repo := &rateLimitAccountRepoStub{}
				limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
				synctest.Test(t, func(t *testing.T) {
					account := &Account{ID: 1, Platform: PlatformGemini, Type: AccountTypeAPIKey,
						Credentials: map[string]any{"temp_unschedulable_enabled": true, "temp_unschedulable_rules": []any{
							map[string]any{"error_code": 401, "keywords": []any{"unauthorized"}, "duration_minutes": 10},
						}}}
					if priorRefusal {
						headers := http.Header{}
						headers.Set(RefusalRestrictionHeader, RefusalRestrictionActive)
						headers.Set("Retry-After", "1")
						require.True(t, limits.HandleUpstreamError(t.Context(), account, 401, headers, nil))
						account.TempUnschedulableReason = repo.lastTempReason
						time.Sleep(2 * time.Second)
						require.True(t, time.Now().After(repo.lastTempUntil))
					}
					if dbFallback {
						stored := *account
						repo.accountsByID = map[int64]*Account{1: &stored}
						account.TempUnschedulableReason = ""
					}
					require.Equal(t, ErrorPolicyTempUnscheduled, limits.CheckErrorPolicy(t.Context(), account, 401, []byte(`{"error":{"message":"unauthorized"}}`)))
					require.Zero(t, repo.setErrorCalls)
					wantTempCalls := 1
					if priorRefusal {
						wantTempCalls++
					}
					require.Equal(t, wantTempCalls, repo.tempCalls)
					// A real 401 rule hit must still participate in the existing escalation.
					require.True(t, wasTempUnschedByStatusCode(repo.lastTempReason, 401))
				})
			})
		}
	}
}

func TestRefusalDisableUntilLeaderCancellationDoesNotAffectWaiters(t *testing.T) {
	repo := &refusalDisableLookupRepo{until: time.Now().Add(time.Hour), started: make(chan struct{}), release: make(chan struct{})}
	svc := NewAPIKeyService(nil, repo, nil, nil, nil, nil, &config.Config{})
	user := &User{ID: 1, Status: StatusDisabled}
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leader := make(chan time.Time, 1)
	go func() { leader <- svc.RefusalDisableUntil(leaderCtx, user) }()
	<-repo.started
	follower := make(chan time.Time, 1)
	go func() { follower <- svc.RefusalDisableUntil(t.Context(), user) }()
	// The leader's client disconnects while the shared lookup is still running.
	cancelLeader()
	time.Sleep(20 * time.Millisecond)
	close(repo.release)
	require.True(t, (<-leader).Equal(repo.until))
	require.True(t, (<-follower).Equal(repo.until))
	require.EqualValues(t, 1, repo.reads.Load())
}
