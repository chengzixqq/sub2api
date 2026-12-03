//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claudetok"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type compatStreamUsageUpstream struct {
	service.HTTPUpstream
	response *http.Response
	calls    int
}

func (u *compatStreamUsageUpstream) DoWithTLS(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error) {
	u.calls++
	return u.response, nil
}

type compatStreamUsageBillingRepo struct {
	service.UsageBillingRepository
	mu       sync.Mutex
	commands []*service.UsageBillingCommand
}

func (r *compatStreamUsageBillingRepo) Apply(ctx context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, cmd)
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

const compatStreamUsagePartialStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","usage":{"input_tokens":12,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n"

const compatStreamUsageCompletion = "event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

type compatStreamUsageRun struct {
	rec         *httptest.ResponseRecorder
	upstream    *compatStreamUsageUpstream
	usageRepo   *openAIWSUsageHandlerUsageLogRepoStub
	billingRepo *compatStreamUsageBillingRepo
}

// runCompatStreamUsageHandler 经 GatewayHandler 转发一次流式请求；上游写完 upstreamStream 后，
// closeUpstream 为 false 时保持连接不再发送数据。
func runCompatStreamUsageHandler(t *testing.T, endpoint, upstreamStream string, closeUpstream bool) compatStreamUsageRun {
	t.Helper()
	return runCompatUsageRequest(t, endpoint, upstreamStream, compatUsageRequest{closeUpstream: closeUpstream, stream: true})
}

type compatDisconnectWriter struct {
	*httptest.ResponseRecorder
	marker       string
	disconnected bool
}

func (w *compatDisconnectWriter) Write(data []byte) (int, error) {
	if w.disconnected || bytes.Contains(data, []byte(w.marker)) {
		w.disconnected = true
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(data)
}

func (w *compatDisconnectWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

type compatUsageRequest struct {
	closeUpstream bool
	stream        bool
	disconnectAt  string
	readErr       error
}

func runCompatUsageRequest(t *testing.T, endpoint, upstreamStream string, opts compatUsageRequest) compatStreamUsageRun {
	t.Helper()
	cfg := &config.Config{Gateway: config.GatewayConfig{StreamDataIntervalTimeout: 1}}
	groupID := int64(9300)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive, RateMultiplier: 1}
	account := &service.Account{
		ID: 9301, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		Credentials:   map[string]any{"api_key": "test-key"},
		AccountGroups: []service.AccountGroup{{AccountID: 9301, GroupID: groupID}},
	}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
	run := compatStreamUsageRun{
		rec:         httptest.NewRecorder(),
		usageRepo:   &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)},
		billingRepo: &compatStreamUsageBillingRepo{},
	}
	billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	go func() {
		_, _ = io.WriteString(pw, upstreamStream)
		if opts.closeUpstream {
			_ = pw.CloseWithError(opts.readErr)
		}
	}()
	run.upstream = &compatStreamUsageUpstream{response: &http.Response{
		StatusCode: http.StatusOK, Body: pr,
		Header: http.Header{"X-Request-Id": []string{"compat-stream-usage"}},
	}}
	repo := &forwardFailureAccountRepo{}
	rateLimits := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	gw := service.NewGatewayService(
		repo, &fakeGroupRepo{group: group}, run.usageRepo, run.billingRepo, nil, nil, nil, nil, cfg,
		snapshot, nil, service.NewBillingService(cfg, nil), rateLimits, nil, nil, run.upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	h := &GatewayHandler{
		gatewayService: gw, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
		apiKeyService:     service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
	}

	body := fmt.Sprintf(`{"model":"claude-sonnet-4.5","stream":%t,"input":"hello"}`, opts.stream)
	if endpoint != "responses" {
		body = fmt.Sprintf(`{"model":"claude-sonnet-4.5","stream":%t,"max_tokens":2048,"messages":[{"role":"user","content":"hello"}]}`, opts.stream)
	}
	var writer http.ResponseWriter = run.rec
	if opts.disconnectAt != "" {
		writer = &compatDisconnectWriter{ResponseRecorder: run.rec, marker: opts.disconnectAt}
	}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	apiKey := &service.APIKey{ID: 9302, UserID: 9303, GroupID: &groupID, Group: group, User: &service.User{ID: 9303, Balance: 100}}
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9303})

	switch endpoint {
	case "chat/completions":
		h.ChatCompletions(c)
	case "responses":
		h.Responses(c)
	case "messages":
		h.Messages(c)
	default:
		t.Fatalf("unknown endpoint %q", endpoint)
	}
	return run
}

func compatContentTokens(t *testing.T, text string) int {
	t.Helper()
	n, err := claudetok.CountText(text, claudetok.FamilyV3)
	require.NoError(t, err)
	return max(1, n)
}

// compatStreamUsageMarkers 返回成功收尾与终止错误的标记。
func compatStreamUsageMarkers(endpoint string) (success, failure string) {
	if endpoint == "responses" {
		return "event: response.completed", "event: response.failed"
	}
	return "[DONE]", `data: {"error":`
}

func TestGatewayCompatibilityHandlers_StreamUsageRecordedOnceWithTerminalEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, endpoint := range []string{"chat/completions", "responses"} {
		for _, tc := range []struct {
			name       string
			completion string
			wantOutput int
		}{
			{name: "complete", completion: compatStreamUsageCompletion, wantOutput: 7},
			{name: "idle_before_message_stop", wantOutput: compatContentTokens(t, "partial")},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				successMarker, failureMarker := compatStreamUsageMarkers(endpoint)
				wantMarker, denyMarker := successMarker, failureMarker
				if tc.completion == "" {
					wantMarker, denyMarker = failureMarker, successMarker
				}

				run := runCompatStreamUsageHandler(t, endpoint, compatStreamUsagePartialStream+tc.completion, tc.completion != "")

				require.Equal(t, 1, run.upstream.calls)
				out := run.rec.Body.String()
				require.Contains(t, out, "partial")
				require.Contains(t, out, wantMarker)
				require.NotContains(t, out, denyMarker)
				require.Equal(t, 1, strings.Count(out, wantMarker), "exactly one terminal event")
				require.NotContains(t, out, `data: {"type":"error"`, "the handler must not append a fallback frame")
				if tc.completion == "" {
					require.Contains(t, out, "stream_timeout")
				}

				run.billingRepo.mu.Lock()
				defer run.billingRepo.mu.Unlock()
				require.Len(t, run.billingRepo.commands, 1, "usage must be settled exactly once")
				require.Equal(t, 12, run.billingRepo.commands[0].InputTokens)
				require.Equal(t, tc.wantOutput, run.billingRepo.commands[0].OutputTokens)
				require.Len(t, run.usageRepo.created, 1)
			})
		}
	}
}

func TestGatewayCompatibilityHandlers_IdleBeforeAnyEventWritesStreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, endpoint := range []string{"chat/completions", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			successMarker, failureMarker := compatStreamUsageMarkers(endpoint)

			run := runCompatStreamUsageHandler(t, endpoint, "", false)

			require.Equal(t, 1, run.upstream.calls)
			require.Equal(t, http.StatusOK, run.rec.Code)
			require.Equal(t, "text/event-stream", run.rec.Header().Get("Content-Type"))
			out := run.rec.Body.String()
			require.Equal(t, 1, strings.Count(out, failureMarker), "exactly one terminal event")
			require.NotContains(t, out, `data: {"type":"error"`, "the handler must not append a fallback frame")
			require.Contains(t, out, "stream_timeout")
			require.NotContains(t, out, successMarker)

			run.billingRepo.mu.Lock()
			defer run.billingRepo.mu.Unlock()
			require.Empty(t, run.billingRepo.commands, "no usage was observed")
			require.Empty(t, run.usageRepo.created)
		})
	}
}

func TestGatewayCompatibilityHandlers_UpstreamErrorEventSettlesObservedUsageOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstreamError := "event: error\n" + `data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}` + "\n\n"
	for _, endpoint := range []string{"chat/completions", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			successMarker, failureMarker := compatStreamUsageMarkers(endpoint)

			run := runCompatStreamUsageHandler(t, endpoint, compatStreamUsagePartialStream+upstreamError, true)

			require.Equal(t, 1, run.upstream.calls)
			out := run.rec.Body.String()
			require.Contains(t, out, "partial")
			require.Equal(t, 1, strings.Count(out, failureMarker), "exactly one terminal event")
			require.NotContains(t, out, `data: {"type":"error"`, "the handler must not append a fallback frame")
			require.Contains(t, out, "Overloaded")
			require.NotContains(t, out, successMarker)

			run.billingRepo.mu.Lock()
			defer run.billingRepo.mu.Unlock()
			require.Len(t, run.billingRepo.commands, 1, "failure guard must settle observed usage exactly once")
			require.Equal(t, 12, run.billingRepo.commands[0].InputTokens)
			require.Equal(t, compatContentTokens(t, "partial"), run.billingRepo.commands[0].OutputTokens)
			require.Len(t, run.usageRepo.created, 1)
		})
	}
}

func TestGatewayCompatibilityHandlers_KeepNativeInputWithoutPromptTotal(t *testing.T) {
	for _, endpoint := range []string{"chat/completions", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			stream := strings.Replace(compatStreamUsagePartialStream, `"input_tokens":12`, `"input_tokens":100`, 1) + strings.Replace(compatStreamUsageCompletion, `"output_tokens":7`, `"input_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":20,"output_tokens":7`, 1)
			run := runCompatStreamUsageHandler(t, endpoint, stream, true)
			run.billingRepo.mu.Lock()
			defer run.billingRepo.mu.Unlock()
			require.Len(t, run.billingRepo.commands, 1)
			require.Equal(t, 100, run.billingRepo.commands[0].InputTokens)
			require.Len(t, run.usageRepo.created, 1)
		})
	}
}

func TestGatewayCompatibilityHandlers_ZeroUsageCannotEraseDeliveredContent(t *testing.T) {
	for _, endpoint := range []string{"chat/completions", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			stream := strings.Replace(compatStreamUsagePartialStream, `"input_tokens":12,"output_tokens":1`, `"input_tokens":0,"output_tokens":0`, 1) + "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":0}}\n\n"
			const text = "partial response before the upstream disconnect"
			stream = strings.Replace(stream, `"text":"partial"`, `"text":"`+text+`"`, 1)
			run := runCompatStreamUsageHandler(t, endpoint, stream, true)
			run.billingRepo.mu.Lock()
			defer run.billingRepo.mu.Unlock()
			require.Len(t, run.billingRepo.commands, 1)
			require.Positive(t, run.billingRepo.commands[0].InputTokens)
			require.Equal(t, compatContentTokens(t, text), run.billingRepo.commands[0].OutputTokens)
		})
	}
}

func TestGatewayHandlersSettleAllObservedAnthropicDeltas(t *testing.T) {
	for _, endpoint := range []string{"chat/completions", "responses", "messages"} {
		for _, tc := range []struct {
			name                      string
			stream, partial, terminal bool
			events                    int
		}{
			{"buffered_read_error", false, true, false, 200},
			{"buffered_no_usage", false, false, false, 200},
			{"client_disconnect_read_error", true, true, false, 201},
			{"client_disconnect_no_usage", true, false, false, 201},
			{"client_disconnect_terminal_usage", true, true, true, 201},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				prelude, _, _ := strings.Cut(compatStreamUsagePartialStream, "event: content_block_delta")
				if !tc.partial {
					prelude = strings.Replace(prelude, `,"usage":{"input_tokens":12,"output_tokens":1}`, "", 1)
				}
				var upstream, text strings.Builder
				upstream.WriteString(prelude)
				for i := range tc.events {
					delta := fmt.Sprintf("Observed sample %03d. ", i)
					text.WriteString(delta)
					fmt.Fprintf(&upstream, "event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`+"\n\n", delta)
				}
				want := compatContentTokens(t, text.String())
				require.Greater(t, want, tc.events)
				readErr := io.ErrUnexpectedEOF
				if tc.terminal {
					upstream.WriteString(compatStreamUsageCompletion)
					want = 7
					readErr = nil
				}
				marker := ""
				if tc.stream {
					marker = "Observed sample 001."
				}
				run := runCompatUsageRequest(t, endpoint, upstream.String(), compatUsageRequest{
					closeUpstream: true, stream: tc.stream, disconnectAt: marker, readErr: readErr,
				})
				require.Equal(t, 1, run.upstream.calls)
				if tc.stream {
					require.Contains(t, run.rec.Body.String(), "Observed sample 000.")
				}
				require.NotContains(t, run.rec.Body.String(), "Observed sample 001.")
				run.billingRepo.mu.Lock()
				defer run.billingRepo.mu.Unlock()
				require.Len(t, run.billingRepo.commands, 1)
				cmd := run.billingRepo.commands[0]
				if tc.partial {
					require.Equal(t, 12, cmd.InputTokens)
				} else {
					require.Positive(t, cmd.InputTokens)
				}
				require.Equal(t, want, cmd.OutputTokens)
				require.Len(t, run.usageRepo.created, 1)
				record := <-run.usageRepo.created
				require.Equal(t, cmd.OutputTokens, record.OutputTokens)
				if tc.terminal {
					require.Nil(t, record.BillingProvenance)
				} else {
					require.NotNil(t, record.BillingProvenance)
					require.Equal(t, string(service.BillingProvenanceFailedEstimated), *record.BillingProvenance)
				}
				t.Logf("events=%d billed output=%d", tc.events, cmd.OutputTokens)
			})
		}
	}
}
