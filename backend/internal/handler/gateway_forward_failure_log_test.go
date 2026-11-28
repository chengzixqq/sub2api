//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type forwardFailureUpstream struct {
	service.HTTPUpstream
	status            int
	contentType, body string
	readErr           error
	accounts          []int64
	cancelOnClose     bool
	cancel            context.CancelFunc
}

func (u *forwardFailureUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.accounts = append(u.accounts, accountID)
	var reader io.Reader = strings.NewReader(u.body)
	if u.readErr != nil {
		reader = io.MultiReader(reader, iotest.ErrReader(u.readErr))
	}
	body := io.NopCloser(reader)
	if u.cancelOnClose {
		body = &stickyWritebackBody{Reader: reader, finish: u.cancel}
	}
	headers := make(http.Header)
	if u.contentType != "" {
		headers.Set("Content-Type", u.contentType)
	}
	return &http.Response{StatusCode: u.status, Header: headers, Body: body}, nil
}

func (u *forwardFailureUpstream) DoWithTLS(r *http.Request, p string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(r, p, id, n)
}

type forwardFailureAccountRepo struct{ service.AccountRepository }

func (*forwardFailureAccountRepo) SetRateLimited(context.Context, int64, time.Time) error { return nil }
func (*forwardFailureAccountRepo) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	return nil
}

type forwardFailureSessionSlots struct {
	service.SessionLimitCache
	registered, released []string
}

func (s *forwardFailureSessionSlots) RegisterSession(_ context.Context, _ int64, session string, _ int, _ time.Duration) (bool, error) {
	s.registered = append(s.registered, session)
	return true, nil
}
func (s *forwardFailureSessionSlots) UnregisterSession(_ context.Context, _ int64, session string) error {
	s.released = append(s.released, session)
	return nil
}

const forwardFailureRateLimit = `{"type":"error","error":{"type":"rate_limit_error","message":"upstream busy"}}`
const forwardFailureRateLimitFrame = "event: error\ndata: " + forwardFailureRateLimit + "\n\n"

func runForwardFailureRequest(t *testing.T, route string, stream bool, upstream *forwardFailureUpstream, accountCount int, slots service.SessionLimitCache, cache service.GatewayCache) *httptest.ResponseRecorder {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeSimple}
	groupID := int64(9300)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive, RateMultiplier: 1}
	proxy := &service.Proxy{ID: 9, Protocol: "http", Name: "test proxy", Host: "proxy.test", Port: 3128}
	var accounts []*service.Account
	for i := range accountCount {
		id := int64(9301 + i)
		account := &service.Account{
			ID: id, Name: fmt.Sprintf("account-%d", id), Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1, ProxyID: &proxy.ID, Proxy: proxy,
			Credentials: map[string]any{"api_key": "test-key"}, Extra: map[string]any{"anthropic_passthrough": route == "passthrough"},
			AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: groupID}},
		}
		if slots != nil {
			account.Type = service.AccountTypeSetupToken
			account.Credentials["access_token"] = "test-token"
			account.Extra["max_sessions"] = 1
		}
		accounts = append(accounts, account)
	}
	repo := &forwardFailureAccountRepo{}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: accounts}, nil, nil, nil, nil)
	rateLimits := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	gw := service.NewGatewayService(
		repo, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, cache, cfg,
		snapshot, nil, service.NewBillingService(cfg, nil), rateLimits, nil, nil, upstream,
		&service.DeferredService{}, nil, slots, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	h, cleanup := newTestGatewayHandler(t, group, accounts)
	t.Cleanup(cleanup)
	h.gatewayService = gw
	h.apiKeyService = service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg)
	h.maxAccountSwitches = 2
	if route == "passthrough" {
		route = "messages"
	}
	body := fmt.Sprintf(`{"model":"claude-sonnet-4-5","max_tokens":32,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, stream)
	if route == "responses" {
		body = fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%t,"input":"hello"}`, stream)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/"+route, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if upstream.cancelOnClose {
		ctx, cancel := context.WithCancel(c.Request.Context())
		upstream.cancel = cancel
		t.Cleanup(cancel)
		c.Request = c.Request.WithContext(ctx)
	}
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 9302, UserID: 9303, GroupID: &groupID, Group: group, User: &service.User{ID: 9303, Balance: 100}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9303})
	switch route {
	case "messages":
		h.Messages(c)
	case "chat/completions":
		h.ChatCompletions(c)
	case "responses":
		h.Responses(c)
	}
	c.Writer.WriteHeaderNow()
	return rec
}

func TestGatewayTerminalForwardFailureLogs(t *testing.T) {
	events := map[string]string{
		"messages": "gateway.forward_failed", "passthrough": "gateway.forward_failed",
		"chat/completions": "gateway.cc.forward_failed", "responses": "gateway.responses.forward_failed",
	}
	for _, route := range []string{"messages", "passthrough", "chat/completions", "responses"} {
		compat := route == "chat/completions" || route == "responses"
		for _, tc := range []struct {
			name                        string
			stream                      bool
			status                      int
			contentType, body           string
			readErr                     error
			accounts                    int
			wantLog, wantAlreadyWritten bool
		}{
			{"partial_read_error", true, 200, "text/event-stream", compatStreamUsagePartialStream, io.ErrUnexpectedEOF, 1, true, route != "passthrough"},
			{"partial_eof", true, 200, "text/event-stream", compatStreamUsagePartialStream, nil, 1, true, compat},
			{"partial_semantic", true, 200, "text/event-stream", compatStreamUsagePartialStream + forwardFailureRateLimitFrame, nil, 1, route == "passthrough", true},
			{"deterministic_http", false, 400, "application/json", `{"error":{"type":"invalid_request_error","message":"invalid input"}}`, nil, 1, true, true},
			{"retryable_http", true, 429, "application/json", forwardFailureRateLimit, nil, 2, false, false},
			{"buffered_semantic", false, 200, "text/event-stream", forwardFailureRateLimitFrame, nil, 2, compat, true},
			{"streaming_semantic", true, 200, "text/event-stream", forwardFailureRateLimitFrame, nil, 2, route == "passthrough", true},
			{"json_in_stream", true, 200, "application/json", forwardFailureRateLimit, nil, 2, !compat, route == "passthrough"},
			{"read_error_before_output", true, 200, "text/event-stream", "", io.ErrUnexpectedEOF, 1, route != "messages", compat},
			{"empty_json", true, 200, "application/json", "", nil, 1, !compat, route == "passthrough"},
			{"ping_read_error", true, 200, "text/event-stream", "event: ping\ndata: {\"type\":\"ping\"}\n\n", io.ErrUnexpectedEOF, 1, true, route != "passthrough"},
			{"flush_read_error", true, 200, "text/event-stream", "event: other\ndata: {\"type\":\"other\"}\n\n", io.ErrUnexpectedEOF, 1, true, route != "passthrough"},
			{"ping_eof", true, 200, "text/event-stream", "event: ping\ndata: {\"type\":\"ping\"}\n\n", nil, 1, !compat, false},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				sink, restore := captureHandlerStructuredLog(t)
				defer restore()
				upstream := &forwardFailureUpstream{status: tc.status, contentType: tc.contentType, body: tc.body, readErr: tc.readErr}
				cache := &stickyWritebackCache{accountID: 9301}
				rec := runForwardFailureRequest(t, route, tc.stream, upstream, tc.accounts, nil, cache)
				if route == "messages" && tc.name == "read_error_before_output" {
					require.Equal(t, []int64{9301, 9301, 9301, 9301}, upstream.accounts)
				} else {
					require.Len(t, upstream.accounts, tc.accounts)
				}
				bodyRequired := tc.name != "empty_json" || route != "responses" && route != "passthrough"
				bodyRequired = bodyRequired && (tc.name != "ping_eof" || route != "responses")
				if bodyRequired {
					require.NotEmpty(t, rec.Body.String())
				}
				if tc.name == "partial_read_error" {
					require.Equal(t, int64(9301), cache.accountID, "partial output keeps the sticky account")
				}
				sink.mu.Lock()
				defer sink.mu.Unlock()
				count := 0
				for _, entry := range sink.events {
					if entry.Message != events[route] {
						continue
					}
					count++
					require.Equal(t, "error", strings.ToLower(entry.Level))
					lastID := upstream.accounts[len(upstream.accounts)-1]
					require.Equal(t, fmt.Sprint(lastID), fmt.Sprint(entry.Fields["account_id"]))
					require.Equal(t, !tc.wantAlreadyWritten, entry.Fields["fallback_error_response_written"])
					require.Equal(t, tc.wantAlreadyWritten, entry.Fields["upstream_error_response_already_written"])
					require.NotEmpty(t, entry.Fields["error"])
					if tc.readErr != nil {
						require.Contains(t, entry.Fields["error"], tc.readErr.Error())
					}
					if !compat {
						require.Equal(t, "account-"+fmt.Sprint(lastID), entry.Fields["account_name"])
						require.Equal(t, service.PlatformAnthropic, entry.Fields["account_platform"])
						require.Equal(t, "9", fmt.Sprint(entry.Fields["proxy_id"]))
						require.Equal(t, "test proxy", entry.Fields["proxy_name"])
						require.Equal(t, "proxy.test", entry.Fields["proxy_host"])
						require.Equal(t, "3128", fmt.Sprint(entry.Fields["proxy_port"]))
					}
				}
				require.LessOrEqual(t, count, 1, events[route])
				require.Equal(t, tc.wantLog, count == 1, events[route])
			})
		}
	}
}

func TestGatewayMessagesTerminalForwardFailureSessionSlot(t *testing.T) {
	for _, tc := range []struct {
		name, body   string
		status       int
		readErr      error
		wantReleased bool
	}{
		{"partial_usage", compatStreamUsagePartialStream, 200, io.ErrUnexpectedEOF, false},
		{"account_exhausted", forwardFailureRateLimit, 429, nil, true},
		{"partial_sse_event", compatStreamUsagePartialStream + forwardFailureRateLimitFrame, 200, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots := &forwardFailureSessionSlots{}
			upstream := &forwardFailureUpstream{status: tc.status, contentType: "text/event-stream", body: tc.body, readErr: tc.readErr}
			runForwardFailureRequest(t, "messages", true, upstream, 1, slots, nil)
			require.Len(t, upstream.accounts, 1)
			require.Len(t, slots.registered, 1)
			if tc.wantReleased {
				require.Equal(t, slots.registered, slots.released)
			} else {
				require.Empty(t, slots.released)
			}
		})
	}
}

func TestGatewayPassthroughMultilineErrorLogs(t *testing.T) {
	for _, header := range []struct{ name, value string }{
		{"missing", ""}, {"sse", "text/event-stream"}, {"json", "application/json"},
	} {
		for _, prefix := range []struct{ name, body string }{
			{"first", ""},
			{"ping", "event: ping\ndata: {\"type\":\"ping\"}\n\n"},
			{"partial", compatStreamUsagePartialStream},
		} {
			for _, frame := range []struct {
				name, body         string
				wantAlreadyWritten bool
			}{
				{"split_after_type", "data: {\"type\":\"error\",\ndata: \"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad input\"}}\n\n", true},
				{"split_before_type", "data: {\ndata: \"type\":\"error\",\ndata: \"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad input\"}}\n\n", false},
				{"explicit", "event: error\ndata: {\ndata: \"type\":\"error\",\ndata: \"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad input\"}}\n\n", true},
			} {
				t.Run(header.name+"/"+prefix.name+"/"+frame.name, func(t *testing.T) {
					sink, restore := captureHandlerStructuredLog(t)
					defer restore()
					upstream := &forwardFailureUpstream{status: http.StatusOK, contentType: header.value, body: prefix.body + frame.body}
					rec := runForwardFailureRequest(t, "passthrough", true, upstream, 1, nil, nil)
					require.Equal(t, []int64{9301}, upstream.accounts)
					require.Equal(t, http.StatusOK, rec.Code)
					// Non-SSE content was relayed as a plain body by baseline passthrough.
					alreadyWritten := frame.wantAlreadyWritten || header.name == "json"
					sink.mu.Lock()
					defer sink.mu.Unlock()
					count := 0
					for _, entry := range sink.events {
						if entry.Message == "gateway.forward_failed" {
							count++
							require.Equal(t, !alreadyWritten, entry.Fields["fallback_error_response_written"])
							require.Equal(t, alreadyWritten, entry.Fields["upstream_error_response_already_written"])
						}
					}
					require.Equal(t, 1, count)
				})
			}
		}
	}
}

func TestGatewayMessagesStreamErrorFrameSource(t *testing.T) {
	const payload = `{"type":"error","error":{"type":"invalid_request_error","message":"bad thing"}}`
	const dataOnly = "data: " + payload + "\n\n"
	const explicit = "event: error\n" + dataOnly
	for _, header := range []struct{ name, value string }{
		{"missing", ""}, {"sse", "text/event-stream"}, {"json", "application/json"},
	} {
		for _, tc := range []struct {
			name, body            string
			wantStatus            int
			wantLog, wantReleased bool
		}{
			{"first/json", payload, 400, true, true},
			{"first/data_only", dataOnly, 400, true, true},
			{"first/explicit", explicit, 400, false, true},
			{"after_usage/json", compatStreamUsagePartialStream + payload, 200, true, false},
			{"after_usage/data_only", compatStreamUsagePartialStream + dataOnly, 200, true, false},
			{"after_usage/explicit", compatStreamUsagePartialStream + explicit, 200, false, true},
		} {
			t.Run(header.name+"/"+tc.name, func(t *testing.T) {
				sink, restore := captureHandlerStructuredLog(t)
				defer restore()
				slots := &forwardFailureSessionSlots{}
				upstream := &forwardFailureUpstream{status: http.StatusOK, contentType: header.value, body: tc.body}
				rec := runForwardFailureRequest(t, "messages", true, upstream, 1, slots, nil)
				require.Equal(t, []int64{9301}, upstream.accounts)
				require.Len(t, slots.registered, 1)
				assert.Equal(t, tc.wantLog, sink.ContainsMessageAtLevel("gateway.forward_failed", "error"), "forward failure log")
				sink.mu.Lock()
				for _, entry := range sink.events {
					if entry.Message == "gateway.forward_failed" {
						assert.Equal(t, true, entry.Fields["fallback_error_response_written"])
						assert.Equal(t, false, entry.Fields["upstream_error_response_already_written"])
					}
				}
				sink.mu.Unlock()
				if tc.wantReleased {
					assert.Equal(t, slots.registered, slots.released, "release the session slot")
				} else {
					assert.Empty(t, slots.released, "retain the metered session slot")
				}

				require.Equal(t, tc.wantStatus, rec.Code)
				if tc.wantStatus == http.StatusBadRequest {
					require.JSONEq(t, payload, rec.Body.String())
				} else {
					_, data, found := strings.Cut(rec.Body.String(), "event: error\ndata: ")
					require.True(t, found, "missing terminal error frame")
					require.JSONEq(t, payload, data)
				}
			})
		}
	}
}

// Obtain the service's actual committed-no-content marker, then carry it through
// a classified stream read failure. Both errors must survive to terminal cleanup.
func TestGatewayCompatTerminalFailoverReleasesCommittedNoContentBinding(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	body := []byte(`{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Header("Content-Type", "text/event-stream")
	_, err := c.Writer.WriteString(": ping\n\n")
	require.NoError(t, err)
	service.MarkResponseCommitted(c)
	account := &service.Account{ID: 23, Platform: service.PlatformAntigravity, Type: service.AccountTypeOAuth, Concurrency: 1, Credentials: map[string]any{
		"project_id": "test-project", "access_token": "test-token", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
		"model_mapping": map[string]any{"claude-sonnet-4-5": "claude-sonnet-4-5"},
	}}
	antigravity := service.NewAntigravityGatewayService(nil, nil, nil, service.NewAntigravityTokenProvider(nil, nil, nil), nil,
		claudeStreamFaultUpstream{body: strings.NewReader("")}, service.NewSettingService(&ingressRejectSettingRepo{}, &config.Config{}), nil)
	_, marker := antigravity.ForwardAsChatCompletions(c.Request.Context(), c, account, body, nil)
	require.True(t, service.IsAntigravityCompatCommittedNoContent(marker), "got %v", marker)
	for _, route := range []string{"chat/completions", "responses"} {
		for _, cancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/client_canceled=%t", route, cancel), func(t *testing.T) {
				sink, restore := captureHandlerStructuredLog(t)
				defer restore()
				cache := &geminiMessagesAntigravityCache{boundAccountID: 9301}
				upstream := &forwardFailureUpstream{status: 200, contentType: "text/event-stream", readErr: marker, cancelOnClose: cancel}
				rec := runForwardFailureRequest(t, route, true, upstream, 1, nil, cache)
				require.Equal(t, []int64{9301}, upstream.accounts)
				if cancel {
					require.Equal(t, statusClientClosedRequest, rec.Code)
				}
				require.Zero(t, cache.boundAccountID, "the next request must be scheduled afresh")
				require.Equal(t, []geminiMessagesAntigravitySession{cache.session}, cache.deletes)
				event := "gateway.cc.forward_failed"
				if route == "responses" {
					event = "gateway.responses.forward_failed"
				}
				require.True(t, sink.ContainsMessageAtLevel(event, "error"))
				sink.mu.Lock()
				defer sink.mu.Unlock()
				for _, entry := range sink.events {
					if entry.Message == event {
						require.Equal(t, false, entry.Fields["fallback_error_response_written"])
						require.Equal(t, !cancel, entry.Fields["upstream_error_response_already_written"])
					}
				}
			})
		}
	}
}

func TestGatewayMessagesForwardFailureCanceledBeforeOutput(t *testing.T) {
	for _, route := range []string{"messages", "passthrough"} {
		t.Run(route, func(t *testing.T) {
			sink, restore := captureHandlerStructuredLog(t)
			defer restore()
			upstream := &forwardFailureUpstream{status: 200, contentType: "text/event-stream", readErr: io.ErrUnexpectedEOF, cancelOnClose: true}
			runForwardFailureRequest(t, route, true, upstream, 1, nil, nil)
			require.Len(t, upstream.accounts, 1)
			require.Equal(t, route == "passthrough", sink.ContainsMessageAtLevel("gateway.forward_failed", "error"))
			sink.mu.Lock()
			defer sink.mu.Unlock()
			for _, entry := range sink.events {
				if entry.Message == "gateway.forward_failed" {
					require.Equal(t, false, entry.Fields["fallback_error_response_written"])
					require.Equal(t, false, entry.Fields["upstream_error_response_already_written"])
				}
			}
		})
	}
}
