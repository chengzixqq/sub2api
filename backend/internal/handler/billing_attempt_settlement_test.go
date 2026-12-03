//go:build unit

package handler

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestFailoverSettlesReportedAttemptsOnSuccess(t *testing.T) {
	var rows []service.FailureBillingDecision
	var accounts []int64
	g := newBillingSettlementGuard(guardDeps{attemptBase: "client:" + strings.Repeat("a", 80), sink: func(d service.FailureBillingDecision, a *service.Account) {
		rows = append(rows, d)
		accounts = append(accounts, a.ID)
	}})
	g.ObserveAttempt(&service.Account{ID: 1})
	g.ObserveOpenAIForwardResult(&service.OpenAIForwardResult{Usage: service.OpenAIUsage{InputTokens: 12, OutputTokens: 3}, SearchCount: 1})
	g.ObserveForwardOutcome(errors.New("interrupted"), true)
	g.ObserveAttempt(&service.Account{ID: 2})
	g.ObserveOpenAIForwardResult(&service.OpenAIForwardResult{VideoCount: 1, Usage: service.OpenAIUsage{OutputTokens: 4}})
	g.ObserveAttempt(&service.Account{ID: 3})
	g.ObserveForwardOutcome(errors.New("empty"), false)
	g.ObserveAttempt(&service.Account{ID: 4})
	g.ObservePartialUsage(service.ClaudeUsage{OutputTokens: 5})
	g.ObserveAttempt(&service.Account{ID: 5})
	g.MarkSettled()
	require.Len(t, rows, 2, "reported attempts are submitted before the successful record")
	g.Flush()
	g.Flush()
	require.Equal(t, []int64{1, 4}, accounts)
	require.Len(t, rows, 2)
	for _, d := range rows {
		require.LessOrEqual(t, len(d.RequestID), 64)
		require.True(t, strings.HasPrefix(d.RequestID, "attempt:"))
		require.Zero(t, d.SearchCount)
		require.Equal(t, service.BillingProvenanceFailedUpstream, d.Provenance)
	}
	require.NotEqual(t, rows[0].RequestID, rows[1].RequestID)
	require.Equal(t, 12, rows[0].Usage.InputTokens)
	require.Equal(t, 3, rows[0].Usage.OutputTokens)
	require.Equal(t, 5, rows[1].Usage.OutputTokens)
}

func TestGuardFreezesOutputBeforeErrorResponseAndRetry(t *testing.T) {
	var rows []service.FailureBillingDecision
	snap := service.StreamOutputMeterSnapshot{Accepted: true, MeteredOutputTokens: 17}
	g := newBillingSettlementGuard(guardDeps{meter: func() service.StreamOutputMeterSnapshot { return snap }, estimatedPromptTokens: func(string) int { return 12 }, sink: func(d service.FailureBillingDecision, _ *service.Account) { rows = append(rows, d) }})
	g.ObserveAttempt(&service.Account{ID: 1})
	g.ObserveForwardOutcome(errors.New("empty"), false)
	g.ObserveAttempt(&service.Account{ID: 2})
	snap = service.StreamOutputMeterSnapshot{Accepted: true}
	g.ObserveForwardOutcome(errors.New("interrupted"), false)
	snap = service.StreamOutputMeterSnapshot{MeteredOutputTokens: 9999, TerminalUsageSeen: true}
	g.Flush()
	require.Len(t, rows, 1)
	require.Equal(t, "accepted_no_output", rows[0].Reason)
	require.Equal(t, 12, rows[0].Usage.InputTokens)
	require.Equal(t, 1, rows[0].Usage.OutputTokens)
}

func TestFailoverKeepsEachAttemptsBillingGroup(t *testing.T) {
	var groups []string
	sink := func(group string) failureSettlementSink {
		return func(service.FailureBillingDecision, *service.Account) { groups = append(groups, group) }
	}
	g := newBillingSettlementGuard(guardDeps{attemptBase: "client:retry", sink: sink("original")})
	g.ObserveAttempt(&service.Account{ID: 1})
	g.ObservePartialUsage(service.ClaudeUsage{OutputTokens: 7})
	// The fallback handler replaces the pricing context before selecting its account.
	g.deps.sink = sink("fallback")
	g.ObserveAttempt(&service.Account{ID: 2})
	g.ObservePartialUsage(service.ClaudeUsage{OutputTokens: 3})
	g.Flush()
	require.Equal(t, []string{"original", "fallback"}, groups)
}

func TestFailedForwardSubmissionWhenDropQueueHasNoFreeSlots(t *testing.T) {
	pool := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{WorkerCount: 1, QueueSize: 1, OverflowPolicy: "drop", TaskTimeout: time.Second})
	t.Cleanup(pool.Stop)
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	pool.Submit(func(context.Context) { close(started); <-release })
	<-started
	pool.Submit(func(context.Context) {})
	h := OpenAIGatewayHandler{usageRecordWorkerPool: pool}
	var called bool
	h.submitForwardOutcomeUsage(t.Context(), &service.OpenAIForwardResult{}, errors.New("interrupted"), func(context.Context) { called = true })
	require.True(t, called)
}

func TestAttemptNamespacesAreDistinctAcrossGuards(t *testing.T) {
	var ids []string
	for range 2 {
		g := newBillingSettlementGuard(guardDeps{attemptBase: "client:same-request", sink: func(d service.FailureBillingDecision, _ *service.Account) { ids = append(ids, d.RequestID) }})
		g.ObserveAttempt(&service.Account{ID: 1})
		g.ObservePartialUsage(service.ClaudeUsage{InputTokens: 7})
		g.ObserveAttempt(&service.Account{ID: 2})
		g.MarkSettled()
		g.Flush()
	}
	require.Len(t, ids, 2)
	require.NotEqual(t, ids[0], ids[1])
	for _, id := range ids {
		require.LessOrEqual(t, len(id), 64)
	}
}

func TestAttemptAttributionFrozenBeforeNextForward(t *testing.T) {
	for _, openAI := range []bool{false, true} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		repo := &fakeFailureSinkUsageLogRepo{}
		key := &service.APIKey{ID: 501, User: &service.User{ID: 601}}
		var sink failureSettlementSink
		platform := service.PlatformAnthropic
		if openAI {
			platform = service.PlatformOpenAI
			sink = (&OpenAIGatewayHandler{gatewayService: newCyberUsageTestGatewayService(repo)}).openAIFailureSink(c, openAIFailureSinkParams{APIKey: key, ReqModel: "gpt-5.4"})
		} else {
			sink = (&GatewayHandler{gatewayService: newFailureSinkTestGatewayService(repo)}).claudeFailureSink(c, key, nil, "claude-sonnet-4-5", service.ChannelMappingResult{}, nil)
		}
		var rows []service.FailureBillingDecision
		g := newBillingSettlementGuard(guardDeps{attemptContext: c, openAIFamily: openAI, sink: func(d service.FailureBillingDecision, a *service.Account) {
			rows = append(rows, d)
			sink(d, a)
		}})
		g.ObserveAttempt(&service.Account{ID: 1, Platform: platform})
		setActualUpstreamEndpoint(c, "first-endpoint")
		g.ObservePartialUsage(service.ClaudeUsage{InputTokens: 12})
		g.ObserveForwardOutcome(errors.New("retry"), false)
		g.ObserveAttempt(&service.Account{ID: 2, Platform: platform})
		setActualUpstreamEndpoint(c, "last-endpoint")
		g.MarkSettled()
		g.Flush()
		require.Len(t, rows, 1)
		require.True(t, rows[0].AttributionCaptured)
		require.Equal(t, "first-endpoint", rows[0].UpstreamEndpoint)
		calls, log := repo.snapshot()
		require.Equal(t, 1, calls)
		require.NotNil(t, log)
		require.Equal(t, failureBillingStringPointer("first-endpoint"), log.UpstreamEndpoint)
	}
}

func TestAttemptOverflowRetainsEveryReportedInput(t *testing.T) {
	rows, input := 0, 0
	ids := map[string]bool{}
	g := newBillingSettlementGuard(guardDeps{sink: func(d service.FailureBillingDecision, _ *service.Account) {
		rows++
		input += d.Usage.InputTokens
		require.False(t, ids[d.RequestID])
		ids[d.RequestID] = true
	}})
	for i := 1; i <= 20; i++ {
		g.ObserveAttempt(&service.Account{ID: int64(i)})
		g.ObservePartialUsage(service.ClaudeUsage{InputTokens: i})
		g.ObserveForwardOutcome(errors.New("retry"), false)
	}
	g.Flush()
	g.Flush()
	require.Equal(t, 20, rows)
	require.Equal(t, 210, input)
}
