//go:build unit

package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type claudeRuleWireUpstream struct {
	service.HTTPUpstream
	status     int
	body       string
	json       bool
	accountIDs []int64
}

type claudeRuleWireAccountRepo struct{ service.AccountRepository }

func (*claudeRuleWireAccountRepo) SetRateLimited(context.Context, int64, time.Time) error {
	return nil
}

func (*claudeRuleWireAccountRepo) SetError(context.Context, int64, string) error { return nil }

func (*claudeRuleWireAccountRepo) SetOverloaded(context.Context, int64, time.Time) error { return nil }

func (u *claudeRuleWireUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.accountIDs = append(u.accountIDs, accountID)
	header := make(http.Header)
	if u.json {
		header.Set("Content-Type", "application/json")
	} else {
		header.Set("Content-Type", "text/event-stream")
	}
	return &http.Response{StatusCode: u.status, Header: header, Body: io.NopCloser(strings.NewReader(u.body))}, nil
}

func (u *claudeRuleWireUpstream) DoWithTLS(r *http.Request, proxy string, id int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(r, proxy, id, concurrency)
}

func TestClaudeCompatHandlersUpstreamErrors(t *testing.T) {
	const promptMessage = "prompt is too long: 250000 tokens > 200000 maximum"
	const sizeMessage = "Request exceeds the maximum allowed number of bytes."
	const rateLimitBody = `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit"}}`
	const rateLimitBodyWithUsage = `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit"},"usage":{"input_tokens":12,"output_tokens":3}}`
	const customMessage = "custom rate limit message"
	rule := newBodyLimitPassthroughRule(http.StatusTeapot, customMessage)
	rule.Platforms = []string{service.PlatformAnthropic}
	rule.ErrorCodes = []int{http.StatusTooManyRequests}
	rule.Keywords = []string{"rate_limit_error"}
	rule.MatchMode = model.MatchModeAll
	rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)

	for _, route := range []string{"chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, body               string
				httpStatus               int
				sse                      bool
				wantAttempts, wantStatus int
				wantType, wantMessage    string
			}{
				{"request400", `{"type":"error","error":{"type":"invalid_request_error","message":"` + promptMessage + `"}}`, 400, false, 1, 400, "server_error", promptMessage},
				{"request400_redacted", `{"type":"error","error":{"type":"invalid_request_error","message":"  bad input?key=test-key  "}}`, 400, false, 1, 400, "server_error", "bad input?key=***"},
				{"request413", `{"type":"error","error":{"type":"request_too_large","message":"` + sizeMessage + `"}}`, 413, false, 1, 413, "server_error", sizeMessage},
				{"account400", `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"}}`, 400, false, 2, 400, "server_error", "All available accounts exhausted"},
				{"http429", rateLimitBody, 429, false, 2, 418, "upstream_error", customMessage},
				{"json200", rateLimitBody, 200, false, 2, 418, "upstream_error", customMessage},
				{"sse200", "event: error\ndata: " + rateLimitBody + "\n\n", 200, true, 2, 418, "upstream_error", customMessage},
				{"sse_json_content_type", "event: error\ndata: " + rateLimitBody + "\n\n", 200, false, 2, 418, "upstream_error", customMessage},
				{"bare_after_unterminated_sse", "data: {\"type\":\"ping\"}\n" + rateLimitBody + "\n", 200, true, 2, 418, "upstream_error", customMessage},
				{"json_null_type", `{"type":null,"error":{"type":"rate_limit_error","message":"raw upstream limit"}}`, 200, false, 2, 418, "upstream_error", customMessage},
				{"json_empty_type", `{"type":"","error":{"type":"rate_limit_error","message":"raw upstream limit"}}`, 200, false, 2, 418, "upstream_error", customMessage},
				{"sse_with_usage", "event: error\ndata: " + rateLimitBodyWithUsage + "\n\n", 200, true, 1, 418, "upstream_error", customMessage},
				{"json_with_usage", rateLimitBodyWithUsage, 200, false, 1, 418, "upstream_error", customMessage},
				{"zero_usage", `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit"},"usage":{"input_tokens":0}}`, 200, false, 2, 418, "upstream_error", customMessage},
				{"empty_usage", `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit"},"usage":{}}`, 200, false, 2, 418, "upstream_error", customMessage},
				{"malformed_usage", `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit"},"usage":[]}`, 200, false, 2, 418, "upstream_error", customMessage},
				{"nested_usage", `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit","usage":{"output_tokens":3}}}`, 200, false, 1, 418, "upstream_error", customMessage},
				{"message_usage", `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream limit"},"message":{"usage":{"output_tokens":3}}}`, 200, false, 1, 418, "upstream_error", customMessage},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route, stream, tc.name), func(t *testing.T) {
					upstream := &claudeRuleWireUpstream{status: tc.httpStatus, body: tc.body, json: !tc.sse}
					rec := runClaudeCompatErrorHandler(t, route, stream, upstream, rules)
					if tc.name == "bare_after_unterminated_sse" && route == "chat/completions" && stream {
						require.Len(t, upstream.accountIDs, 1)
						require.Equal(t, http.StatusOK, rec.Code)
						require.Contains(t, rec.Body.String(), customMessage)
						return
					}
					require.Len(t, upstream.accountIDs, tc.wantAttempts)
					if tc.wantAttempts == 2 {
						require.NotEqual(t, upstream.accountIDs[0], upstream.accountIDs[1])
					}
					require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
					require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
					typeField := "type"
					if route == "responses" {
						typeField = "code"
					}
					require.JSONEq(t, fmt.Sprintf(`{"error":{%q:%q,"message":%q}}`, typeField, tc.wantType, tc.wantMessage), rec.Body.String())
				})
			}
		}
	}
}

func TestClaudeCompatHandlersPreserveNonFailoverHTTPError(t *testing.T) {
	statuses := []int{
		http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusRequestTimeout, http.StatusConflict, http.StatusGone,
		http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity, http.StatusUnavailableForLegalReasons,
	}
	rule := newBodyLimitPassthroughRule(http.StatusTeapot, "custom client sentinel")
	rule.Platforms = []string{service.PlatformAnthropic}
	rule.ErrorCodes = statuses
	rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)
	for _, route := range []string{"chat/completions", "responses"} {
		typeField := "type"
		if route == "responses" {
			typeField = "code"
		}
		for _, stream := range []bool{false, true} {
			for _, status := range statuses {
				t.Run(fmt.Sprintf("%s/stream=%t/%d", route, stream, status), func(t *testing.T) {
					upstream := &claudeRuleWireUpstream{
						status: status, json: true,
						body: `{"type":"error","error":{"type":"invalid_request_error","message":"  upstream detail?key=test-key  "}}`,
					}
					rec := runClaudeCompatErrorHandler(t, route, stream, upstream, rules)
					require.Len(t, upstream.accountIDs, 1)
					require.Equal(t, status, rec.Code, rec.Body.String())
					require.JSONEq(t, fmt.Sprintf(`{"error":{%q:"server_error","message":"upstream detail?key=***"}}`, typeField), rec.Body.String())
				})
			}
			t.Run(fmt.Sprintf("%s/stream=%t/empty", route, stream), func(t *testing.T) {
				upstream := &claudeRuleWireUpstream{status: http.StatusNotFound}
				rec := runClaudeCompatErrorHandler(t, route, stream, upstream, rules)
				require.Len(t, upstream.accountIDs, 1)
				require.Equal(t, http.StatusNotFound, rec.Code)
				require.JSONEq(t, fmt.Sprintf(`{"error":{%q:"server_error","message":""}}`, typeField), rec.Body.String())
			})
		}
	}
}

func TestClaudeCompatHandlersEmptyHTTP429RuleMatching(t *testing.T) {
	const customMessage = "custom 429 message"
	for _, route := range []string{"chat/completions", "responses"} {
		typeField, defaultType, defaultMessage := "type", "server_error", "All available accounts exhausted"
		if route == "responses" {
			typeField, defaultType, defaultMessage = "code", "rate_limit_error", "All available accounts are currently rate-limited. Please retry later."
		}
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name                  string
				keywords              []string
				wantStatus            int
				wantType, wantMessage string
			}{
				{"status_only", nil, http.StatusTeapot, "upstream_error", customMessage},
				{"requires_keyword", []string{"rate_limit_error"}, http.StatusTooManyRequests, defaultType, defaultMessage},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route, stream, tc.name), func(t *testing.T) {
					rule := newBodyLimitPassthroughRule(http.StatusTeapot, customMessage)
					rule.Platforms = []string{service.PlatformAnthropic}
					rule.ErrorCodes = []int{http.StatusTooManyRequests}
					rule.Keywords = tc.keywords
					rule.MatchMode = model.MatchModeAll
					rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)
					upstream := &claudeRuleWireUpstream{status: http.StatusTooManyRequests}
					rec := runClaudeCompatErrorHandler(t, route, stream, upstream, rules)
					require.Len(t, upstream.accountIDs, 2)
					require.NotEqual(t, upstream.accountIDs[0], upstream.accountIDs[1])
					require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
					require.JSONEq(t, fmt.Sprintf(`{"error":{%q:%q,"message":%q}}`, typeField, tc.wantType, tc.wantMessage), rec.Body.String())
				})
			}
		}
	}
}

func runClaudeCompatErrorHandler(t *testing.T, route string, stream bool, upstream service.HTTPUpstream, rules *service.ErrorPassthroughService) *httptest.ResponseRecorder {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeSimple}
	group := &service.Group{ID: 1, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive, RateMultiplier: 1}
	var accounts []*service.Account
	for _, id := range []int64{2, 3} {
		accounts = append(accounts, &service.Account{
			ID: id, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1,
			Credentials:   map[string]any{"api_key": "test-key"},
			AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: group.ID}},
		})
	}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: accounts}, nil, nil, nil, nil)
	billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	rateLimits := service.NewRateLimitService(&claudeRuleWireAccountRepo{}, nil, cfg, nil, nil)
	gateway := service.NewGatewayService(nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, nil, cfg,
		snapshot, nil, service.NewBillingService(cfg, nil), rateLimits, nil, nil, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := &GatewayHandler{gatewayService: gateway, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
		errorPassthroughService: rules,
		concurrencyHelper:       NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0)}

	handle := h.Responses
	input := `"input":"hello"`
	if route == "chat/completions" {
		handle = h.ChatCompletions
		input = `"messages":[{"role":"user","content":"hello"}]`
	}
	body := fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,%s}`, stream, input)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	key := &service.APIKey{ID: 4, UserID: 5, GroupID: &group.ID, Group: group, User: &service.User{ID: 5, Balance: 100}}
	c.Set(string(middleware.ContextKeyAPIKey), key)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.UserID})
	handle(c)
	return rec
}

func TestClaudeUpstream429UsesCustomRuleAcrossProtocols(t *testing.T) {
	const errorBody = `{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream sentinel"}}`
	for _, route := range []string{"messages", "passthrough", "chat/completions", "responses"} {
		for _, streaming := range []bool{false, true} {
			for _, wire := range []struct {
				name   string
				status int
				body   string
				json   bool
			}{
				{"http429", 429, errorBody, true},
				{"json200", 200, errorBody, true},
				{"event200", 200, "event: error\ndata: " + errorBody + "\n\n", false},
				{"data200", 200, "data: " + errorBody, false},
				{"multiline200", 200, "data: {\ndata: \"type\":\"error\",\ndata: \"error\":{\"type\":\"rate_limit_error\",\"message\":\"raw upstream sentinel\"}}\n\n", false},
				{"partial200", 200, compatStreamUsagePartialStream + "data: " + errorBody + "\n\n", false},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route, streaming, wire.name), func(t *testing.T) {
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					path := route
					if route == "passthrough" {
						path = "messages"
					}
					c.Request = httptest.NewRequest("POST", "/v1/"+path, nil)
					setOpsSelectedAccount(c, 1, service.PlatformAnthropic)
					rule := newBodyLimitPassthroughRule(418, "custom client sentinel")
					rule.Platforms = []string{service.PlatformAnthropic}
					rule.ErrorCodes = []int{429}
					rule.Keywords = []string{"rate_limit_error"}
					rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)
					service.BindErrorPassthroughService(c, rules)
					cfg := &config.Config{}
					upstream := &claudeRuleWireUpstream{status: wire.status, body: wire.body, json: wire.json}
					rateLimits := service.NewRateLimitService(&claudeRuleWireAccountRepo{}, nil, cfg, nil, nil)
					gateway := service.NewGatewayService(nil, nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, rateLimits, nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
					account := &service.Account{
						ID: 1, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
						Credentials: map[string]any{"api_key": "test-key"},
						Extra:       map[string]any{"anthropic_passthrough": route == "passthrough"},
					}
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","max_tokens":16,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, streaming))
					if route == "responses" {
						body = []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"input":"hello"}`, streaming))
					}
					parsed, err := service.ParseGatewayRequest(service.NewRequestBodyRef(body), service.PlatformAnthropic)
					require.NoError(t, err)
					switch route {
					case "chat/completions":
						_, err = gateway.ForwardAsChatCompletions(c.Request.Context(), c, account, body, parsed)
					case "responses":
						_, err = gateway.ForwardAsResponses(c.Request.Context(), c, account, body, parsed)
					default:
						_, err = gateway.Forward(c.Request.Context(), c, account, parsed)
					}
					require.Error(t, err)
					var failure *service.UpstreamFailoverError
					if errors.As(err, &failure) {
						require.Equal(t, 429, failure.StatusCode)
						h := &GatewayHandler{errorPassthroughService: rules}
						switch route {
						case "chat/completions":
							h.handleCCFailoverExhausted(c, failure, c.Writer.Written())
						case "responses":
							h.handleResponsesFailoverExhausted(c, failure, c.Writer.Written())
						default:
							h.handleFailoverExhausted(c, failure, service.PlatformAnthropic, c.Writer.Written())
						}
					}
					require.NotContains(t, w.Body.String(), "raw upstream sentinel")
					require.Equal(t, 1, strings.Count(w.Body.String(), "custom client sentinel"), w.Body.String())
					if streaming && wire.name == "partial200" {
						require.Equal(t, 200, w.Code)
					} else {
						require.Equal(t, 418, w.Code)
					}
					if route == "responses" && streaming && wire.name == "partial200" {
						var responseID string
						lastSequence := int64(-1)
						for _, line := range strings.Split(w.Body.String(), "\n") {
							if !strings.HasPrefix(line, "data: ") {
								continue
							}
							payload := strings.TrimPrefix(line, "data: ")
							seq := gjson.Get(payload, "sequence_number").Int()
							require.Greater(t, seq, lastSequence)
							lastSequence = seq
							if id := gjson.Get(payload, "response.id").String(); id != "" {
								if responseID == "" {
									responseID = id
								}
								require.Equal(t, responseID, id)
							}
						}
						require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed\n"))
						require.NotContains(t, w.Body.String(), "event: response.completed\n")
					}
				})
			}
		}
	}
}

func TestClaudeMessagesFailoverPreservesRequestErrorDefaults(t *testing.T) {
	const rejected = "request rejected sentinel"
	for _, tc := range []struct {
		status       int
		upstreamType string
		semantic     bool
		wantStatus   int
		wantType     string
		wantMessage  string
	}{
		{http.StatusBadRequest, "invalid_request_error", true, http.StatusBadRequest, "invalid_request_error", rejected},
		{http.StatusRequestEntityTooLarge, "request_too_large", true, http.StatusRequestEntityTooLarge, "request_too_large", "Request body is too large. Reduce the request size and try again."},
		{http.StatusBadRequest, "invalid_request_error", false, http.StatusBadGateway, "api_error", "Upstream request failed"},
		{http.StatusRequestEntityTooLarge, "request_too_large", false, http.StatusBadGateway, "api_error", "Upstream request failed"},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/semantic=%t/stream=%t", tc.status, tc.semantic, streaming), func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
				if streaming {
					c.Header("Content-Type", "text/event-stream")
					_, _ = c.Writer.WriteString(": ping\n\n")
					c.Writer.Flush()
				}
				failure := &service.UpstreamFailoverError{
					StatusCode:    tc.status,
					SemanticError: tc.semantic,
					ResponseBody:  []byte(fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, tc.upstreamType, rejected)),
				}
				(&GatewayHandler{}).handleFailoverExhausted(c, failure, service.PlatformAnthropic, streaming)
				wantStatus := tc.wantStatus
				payload := w.Body.String()
				if streaming {
					wantStatus = http.StatusOK
					const prefix = ": ping\n\nevent: error\ndata: "
					require.True(t, strings.HasPrefix(payload, prefix), payload)
					payload = strings.TrimPrefix(payload, prefix)
				}
				require.Equal(t, wantStatus, w.Code)
				require.JSONEq(t, fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, tc.wantType, tc.wantMessage), payload)
			})
		}
	}
}

func TestClaudeCompatFailoverPreservesDefaultResponse(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses"} {
		for _, status := range []int{400, 413, 429, 529, 504} {
			t.Run(fmt.Sprintf("%s/%d", route, status), func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
				setOpsSelectedAccount(c, 1, service.PlatformAnthropic)
				failure := &service.UpstreamFailoverError{StatusCode: status, SemanticError: true, ResponseBody: []byte(`{"error":{"message":"request validation failed"}}`)}
				wantType, wantMessage := "server_error", "All available accounts exhausted"
				if status == 400 || status == 413 {
					wantMessage = "request validation failed"
				}
				if route == "responses" {
					if status == 429 {
						wantType, wantMessage = "rate_limit_error", "All available accounts are currently rate-limited. Please retry later."
					}
					(&GatewayHandler{}).handleResponsesFailoverExhausted(c, failure, false)
					require.Equal(t, wantType, gjson.Get(w.Body.String(), "error.code").String())
				} else {
					(&GatewayHandler{}).handleCCFailoverExhausted(c, failure, false)
					require.Equal(t, wantType, gjson.Get(w.Body.String(), "error.type").String())
				}
				require.Equal(t, status, w.Code)
				require.Equal(t, wantMessage, gjson.Get(w.Body.String(), "error.message").String())
			})
		}
	}
}

func TestBedrockCompatHandlersRequestErrors(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, message string
				status        int
			}{
				{"validation", "bad input?key=test-key", http.StatusBadRequest},
				{"content_filter", "Input is blocked by content filtering policy?key=test-key", http.StatusServiceUnavailable},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route, stream, tc.name), func(t *testing.T) {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
					setOpsSelectedAccount(c, 77, service.PlatformAnthropic)
					cfg := &config.Config{}
					upstream := &claudeRuleWireUpstream{status: tc.status, body: fmt.Sprintf(`{"message":%q}`, tc.message), json: true}
					rateLimits := service.NewRateLimitService(&claudeRuleWireAccountRepo{}, nil, cfg, nil, nil)
					gateway := service.NewGatewayService(nil, nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, rateLimits, nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
					account := &service.Account{ID: 77, Platform: service.PlatformAnthropic, Type: service.AccountTypeBedrock, Credentials: map[string]any{
						"auth_mode": "apikey", "api_key": "bedrock-key", "aws_region": "us-east-1",
					}}
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"messages":[{"role":"user","content":"hello"}],"input":"hello"}`, stream))
					var err error
					if route == "chat/completions" {
						_, err = gateway.ForwardAsChatCompletions(c.Request.Context(), c, account, body, nil)
					} else {
						_, err = gateway.ForwardAsResponses(c.Request.Context(), c, account, body, nil)
					}
					var failure *service.UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.False(t, failure.ShouldRetryNextAccount())
					require.Equal(t, tc.status, failure.ObservedStatusCode())
					require.Empty(t, recorder.Body.String())
					typeField := "type"
					if route == "chat/completions" {
						(&GatewayHandler{}).handleCCFailoverExhausted(c, failure, false)
					} else {
						typeField = "code"
						(&GatewayHandler{}).handleResponsesFailoverExhausted(c, failure, false)
					}
					require.Equal(t, http.StatusBadRequest, recorder.Code)
					require.JSONEq(t, fmt.Sprintf(`{"error":{%q:"server_error","message":%q}}`, typeField, strings.ReplaceAll(tc.message, "test-key", "***")), recorder.Body.String())
					require.Equal(t, []int64{account.ID}, upstream.accountIDs)
				})
			}
		}
	}
}

func TestClaudeCompatRuleMatchesOnlyClassified429(t *testing.T) {
	const marker = "upstream keyword"
	const custom = "custom rate limit"
	rule := newBodyLimitPassthroughRule(http.StatusTeapot, custom)
	rule.Platforms = []string{service.PlatformAnthropic}
	rule.ErrorCodes = []int{http.StatusInternalServerError}
	rule.Keywords = []string{marker}
	rule.MatchMode = model.MatchModeAny
	rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)
	for _, route := range []string{"chat/completions", "responses"} {
		field := "type"
		if route == "responses" {
			field = "code"
		}
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name                  string
				status                int
				typ, message          string
				wantStatus            int
				wantType, wantMessage string
				attempts              int
			}{
				{"code_match_500", 500, "api_error", "internal error", 500, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_401", 401, "rate_limit_error", marker, 401, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_403", 403, "rate_limit_error", marker, 403, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_503", 503, "rate_limit_error", marker, 503, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_504", 504, "rate_limit_error", marker, 504, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_529", 529, "rate_limit_error", marker, 529, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_400_failover", 400, "invalid_request_error", "Your credit balance is too low: " + marker, 400, "server_error", "All available accounts exhausted", 2},
				{"keyword_match_422", 422, "rate_limit_error", marker, 422, "server_error", marker, 1},
				{"keyword_match_http429", 429, "api_error", marker, 418, "upstream_error", custom, 2},
				{"keyword_match_semantic429", 200, "rate_limit_error", marker, 418, "upstream_error", custom, 2},
				{"keyword_match_semantic400", 200, "invalid_request_error", marker, 400, "server_error", marker, 1},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route, stream, tc.name), func(t *testing.T) {
					upstream := &claudeRuleWireUpstream{status: tc.status, json: true, body: fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, tc.typ, tc.message)}
					rec := runClaudeCompatErrorHandler(t, route, stream, upstream, rules)
					require.Len(t, upstream.accountIDs, tc.attempts)
					require.Equal(t, tc.wantStatus, rec.Code)
					require.JSONEq(t, fmt.Sprintf(`{"error":{%q:%q,"message":%q}}`, field, tc.wantType, tc.wantMessage), rec.Body.String())
				})
			}
		}
	}
}

func TestClaudeChatStreamTerminalErrorAfterPingOrFlush(t *testing.T) {
	rule := newBodyLimitPassthroughRule(http.StatusTeapot, "custom rate limit")
	rule.Platforms = []string{service.PlatformAnthropic}
	rule.ErrorCodes = []int{http.StatusTooManyRequests}
	rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)
	for _, prefix := range []struct{ name, upstream, downstream string }{
		{"ping", "event: ping\ndata: {\"type\":\"ping\"}\n\n", ": ping\n\n"},
		{"empty_flush", "event: other\ndata: {\"type\":\"other\"}\n\n", ""},
	} {
		for _, tc := range []struct {
			name, typ, message, wantType, wantMessage string
			rules                                     *service.ErrorPassthroughService
		}{
			{"overloaded", "overloaded_error", "Overloaded", "overloaded_error", "Overloaded", rules},
			{"invalid", "invalid_request_error", "  bad input?key=test-key  ", "invalid_request_error", "bad input?key=***", rules},
			{"empty_fields", "", "", "upstream_error", "upstream stream error", nil},
			{"rate_limit_default", "rate_limit_error", "quota exceeded", "rate_limit_error", "quota exceeded", nil},
			{"rate_limit_rule", "rate_limit_error", "quota exceeded", "upstream_error", "custom rate limit", rules},
		} {
			t.Run(prefix.name+"/"+tc.name, func(t *testing.T) {
				upstream := &claudeRuleWireUpstream{status: http.StatusOK, body: prefix.upstream + fmt.Sprintf("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":%q,\"message\":%q}}\n\n", tc.typ, tc.message)}
				rec := runClaudeCompatErrorHandler(t, "chat/completions", true, upstream, tc.rules)
				require.Len(t, upstream.accountIDs, 1)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
				require.Equal(t, prefix.downstream+fmt.Sprintf("data: {\"error\":{\"message\":%q,\"type\":%q}}\n\n", tc.wantMessage, tc.wantType), rec.Body.String())
			})
		}
	}
}

// A classified Claude 429 must reach the same custom rule after conversion,
// including when an earlier chunk has already committed HTTP 200.
func TestClaudeCompatFailoverPreservesCustomRule(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses"} {
		for _, output := range []string{"", ": ping\n\n", "data: {\"partial\":true}\n\n"} {
			t.Run(fmt.Sprintf("%s/output=%q", route, output), func(t *testing.T) {
				rule := newBodyLimitPassthroughRule(http.StatusTeapot, "custom client sentinel")
				rule.Platforms = []string{service.PlatformAnthropic}
				rule.ErrorCodes = []int{http.StatusTooManyRequests}
				rule.Keywords = []string{"raw upstream sentinel"}
				rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
				setOpsSelectedAccount(c, 1, service.PlatformAnthropic)
				if output != "" {
					c.Header("Content-Type", "text/event-stream")
					_, err := c.Writer.WriteString(output)
					require.NoError(t, err)
					c.Writer.Flush()
				}
				failure := &service.UpstreamFailoverError{
					StatusCode:   http.StatusTooManyRequests,
					ResponseBody: []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"raw upstream sentinel"}}`),
				}
				h := &GatewayHandler{errorPassthroughService: rules}
				if route == "responses" {
					h.handleResponsesFailoverExhausted(c, failure, output != "")
				} else {
					h.handleCCFailoverExhausted(c, failure, output != "")
				}
				require.NotContains(t, w.Body.String(), "raw upstream sentinel")
				require.Equal(t, 1, strings.Count(w.Body.String(), "custom client sentinel"), w.Body.String())
				if output == "" {
					require.Equal(t, http.StatusTeapot, w.Code)
					require.Equal(t, "custom client sentinel", gjson.Get(w.Body.String(), "error.message").String())
				} else {
					require.Equal(t, http.StatusOK, w.Code)
					if route == "responses" {
						require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed\n"))
					} else {
						require.Contains(t, w.Body.String(), `data: {"error":{"message":"custom client sentinel","type":"upstream_error"}}`)
					}
				}
			})
		}
	}
}

func TestClaudeCompatFailoverDoesNotAppendToCommittedError(t *testing.T) {
	for _, responses := range []bool{false, true} {
		t.Run(fmt.Sprint(responses), func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			setOpsSelectedAccount(c, 1, service.PlatformAnthropic)
			c.Header("Content-Type", "text/event-stream")
			_, err := c.Writer.WriteString("data: existing terminal\n\n")
			require.NoError(t, err)
			service.MarkResponseCommitted(c)
			failure := &service.UpstreamFailoverError{StatusCode: 429}
			if responses {
				(&GatewayHandler{}).handleResponsesFailoverExhausted(c, failure, true)
			} else {
				(&GatewayHandler{}).handleCCFailoverExhausted(c, failure, true)
			}
			require.Equal(t, "data: existing terminal\n\n", w.Body.String())
		})
	}
}

func TestClaudeCompatRegressionDefaults(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses"} {
		t.Run(route, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
			setOpsSelectedAccount(c, 1, service.PlatformAnthropic)
			failure := &service.UpstreamFailoverError{StatusCode: 400, ResponseHeaders: http.Header{"Retry-After": {"3600"}}, ResponseBody: []byte(`{"error":{"type":"invalid_request_error","message":"credit exhausted"}}`)}
			if route == "responses" {
				(&GatewayHandler{}).handleResponsesFailoverExhausted(c, failure, false)
			} else {
				(&GatewayHandler{}).handleCCFailoverExhausted(c, failure, false)
			}
			require.Equal(t, "All available accounts exhausted", gjson.Get(w.Body.String(), "error.message").String())
			require.Empty(t, w.Header().Get("Retry-After"))
		})
	}
}

func TestClaudeResponsesStreamPreservesUpstreamErrorType(t *testing.T) {
	for _, errorType := range []string{"rate_limit_error", "api_error", "invalid_request_error", "overloaded_error"} {
		t.Run(errorType, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			setOpsSelectedAccount(c, 1, service.PlatformAnthropic)
			_, _ = c.Writer.WriteString("data: partial\n\n")
			failure := &service.UpstreamFailoverError{StatusCode: 500, StreamErrorAfterOutput: true, ResponseBody: []byte(fmt.Sprintf(`{"error":{"type":%q,"message":"failed"}}`, errorType))}
			(&GatewayHandler{}).handleResponsesFailoverExhausted(c, failure, true)
			require.Contains(t, w.Body.String(), `"code":"`+errorType+`"`)
			require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed\n"))
		})
	}
}
