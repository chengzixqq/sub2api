package service

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

type healthQueue struct {
	retryQueueStub
	health BillingRetryHealth
}

func (q *healthQueue) Stats(context.Context) (BillingRetryHealth, error) { return q.health, q.fail }

func TestBillingHealthQueueAndEvents(t *testing.T) {
	q := &healthQueue{health: BillingRetryHealth{Pending: 7, PendingUSD: 1.25, OldestSeconds: 90, Dead: 2}}
	w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(t.TempDir()))
	old := activeBillingRetry.Swap(w)
	t.Cleanup(func() { activeBillingRetry.Store(old) })
	p := BillingRetryPayload{Command: UsageBillingCommand{RequestID: "r"}}
	dead := deadLetters.Value()
	queued := enqueued.Value()
	_, err := w.enqueue(p, ErrUsageBillingRequestConflict)
	require.NoError(t, err)
	require.Equal(t, queued+1, enqueued.Value())
	require.Equal(t, dead+1, deadLetters.Value())
	q.fail = driver.ErrBadConn
	_, err = w.enqueue(p, driver.ErrBadConn)
	require.NoError(t, err)
	partial, err := (&OpsService{}).BillingHealth(t.Context())
	require.ErrorIs(t, err, driver.ErrBadConn)
	require.Equal(t, 1.0, sampleValue(t, partial.Metrics, "sub2api_billing_spool_records", "", ""))
	require.Equal(t, 0.0, sampleValue(t, partial.Metrics, "sub2api_collector_up", "source", "retry_queue"))
	require.NotContains(t, partial.Metrics.Prometheus(), "# TYPE sub2api_billing_retry_pending ")
	q.fail = nil
	s, err := (&OpsService{}).BillingHealth(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(7), s.Retry.Pending)
	out := s.Metrics.Prometheus()
	for _, line := range []string{"sub2api_billing_retry_pending 7", "sub2api_billing_retry_pending_usd 1.25", "sub2api_billing_retry_oldest_seconds 90", "sub2api_billing_spool_records 1"} {
		require.Contains(t, out, line+"\n")
	}
	require.Positive(t, s.Retry.SpoolBytes)
}

func TestOpsBillingRuleMetricsWindow(t *testing.T) {
	start := time.Now().Truncate(time.Minute)
	end := start.Add(2 * time.Minute)
	q := &healthQueue{health: BillingRetryHealth{Pending: 11}}
	old := activeBillingRetry.Swap(&UsageBillingRetryWorker{Queue: q})
	t.Cleanup(func() { activeBillingRetry.Store(old) })
	evaluator := &OpsAlertEvaluatorService{}
	for _, name := range []string{"billing_failure_count", "billing_dead_letter_count", "user_rate_fallback_count", "ssrf_block_count", "billing_retry_backlog"} {
		rule := &OpsAlertRule{MetricType: name}
		before, ok := evaluator.computeRuleMetric(t.Context(), rule, nil, start, end, "", nil)
		require.True(t, ok, name)
		switch name {
		case "billing_failure_count":
			recordBillingFailure(errors.New("fixture"))
		case "billing_dead_letter_count":
			recordDeadLetter()
		case "user_rate_fallback_count":
			recordUserRateFallback()
		case "ssrf_block_count":
			require.ErrorIs(t, netguard.PublicOnly.ValidateHost(t.Context(), "localhost"), netguard.ErrBlocked)
		case "billing_retry_backlog":
			require.Equal(t, float64(11), before)
			q.health.Pending++
		}
		after, ok := evaluator.computeRuleMetric(t.Context(), rule, nil, start, end, "", nil)
		require.True(t, ok)
		require.Equal(t, before+1, after, name)
		if name != "billing_retry_backlog" {
			excluded, ok := evaluator.computeRuleMetric(t.Context(), rule, nil, end, end.Add(time.Minute), "", nil)
			require.True(t, ok)
			require.Zero(t, excluded)
		}
	}
	q.fail = errors.New("offline")
	_, ok := evaluator.computeRuleMetric(t.Context(), &OpsAlertRule{MetricType: "billing_retry_backlog"}, nil, start, end, "", nil)
	require.False(t, ok)
}

func TestFailedSettlementProvenanceAtUsageRecording(t *testing.T) {
	for _, provenance := range []string{"failed_upstream", "failed_estimated"} {
		before := settlementCounts[provenance].Value()
		rows := &openAIRecordUsageLogRepoStub{}
		repo := &retryApplyStub{result: &UsageBillingApplyResult{Applied: true}}
		svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(rows, repo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		err := svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{BillingProvenance: &provenance, Result: &OpenAIForwardResult{RequestID: "failure", Model: "gpt-5.1", Usage: OpenAIUsage{InputTokens: 10, OutputTokens: 4}}, User: &User{ID: 1}, Account: &Account{ID: 2}, APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 3, false)})
		require.NoError(t, err)
		require.Equal(t, before+1, settlementCounts[provenance].Value())
	}
}

func sampleValue(t *testing.T, s metrics.Snapshot, name, key, value string) float64 {
	t.Helper()
	for _, row := range s {
		if row.Name == name && row.Labels[key] == value {
			return row.Value
		}
	}
	t.Fatalf("missing metric %s %s=%s", name, key, value)
	return 0
}

func runtimeMetrics(sources billingMetricSources) metrics.Snapshot {
	var s metrics.Snapshot
	sources.appendRuntime(&s, lifecycle.Default())
	return s
}

func TestBillingHealthLifecycle(t *testing.T) {
	tracker := lifecycle.NewTracker()
	r := gin.New()
	r.Use(tracker.Middleware())
	r.GET("/work", func(c *gin.Context) {
		_, done := tracker.TrackWebSocket(c.Request.Context(), "gateway")
		defer done()
		tracker.BeginDrain()
		var s metrics.Snapshot
		billingMetricSources{}.appendRuntime(&s, tracker)
		require.Equal(t, 1.0, sampleValue(t, s, "sub2api_http_in_flight", "", ""))
		require.Equal(t, 1.0, sampleValue(t, s, "sub2api_websocket_sessions", "", ""))
		require.Equal(t, 1.0, sampleValue(t, s, "sub2api_draining", "", ""))
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/work", nil))
	var s metrics.Snapshot
	billingMetricSources{}.appendRuntime(&s, tracker)
	require.Zero(t, sampleValue(t, s, "sub2api_http_in_flight", "", ""))
	require.Zero(t, sampleValue(t, s, "sub2api_websocket_sessions", "", ""))
}

type refusalHealthStore struct {
	RefusalPenaltyStore
	counts RefusalMetrics
}

func (s *refusalHealthStore) RefusalCounts(context.Context) (RefusalMetrics, error) {
	return s.counts, nil
}

func TestBillingHealthRefusalCategoryCounts(t *testing.T) {
	store := &refusalHealthStore{}
	s := OpsService{billingMetrics: billingMetricSources{refusal: NewRefusalPenaltyService(store, nil, nil)}}
	old := activeBillingRetry.Swap(&UsageBillingRetryWorker{Queue: &healthQueue{}})
	t.Cleanup(func() { activeBillingRetry.Store(old) })
	before, err := s.BillingHealth(t.Context())
	require.NoError(t, err)
	require.Zero(t, sampleValue(t, before.Metrics, "sub2api_refusals_total", "category", "bio"))
	store.counts = RefusalMetrics{ByCategory: map[string]RefusalCategoryCounts{"bio": {5, 2, 1}, "additional": {1, 1, 0}, "new_category": {2, 0, 1}}, ActiveBlocks: 2, ActiveDisables: 1}
	after, err := s.BillingHealth(t.Context())
	require.NoError(t, err)
	for _, tc := range []struct {
		name, label string
		want        float64
	}{
		{"refusals_total", "bio", 5}, {"refusal_blocks_total", "bio", 2}, {"refusal_disables_total", "bio", 1},
		{"refusals_total", "other", 3}, {"refusal_blocks_total", "other", 1}, {"refusal_disables_total", "other", 1},
	} {
		require.Equal(t, tc.want, sampleValue(t, after.Metrics, "sub2api_"+tc.name, "category", tc.label))
	}
	require.Equal(t, 2.0, sampleValue(t, after.Metrics, "sub2api_refusal_active_penalties", "kind", "block"))
	require.Equal(t, 1.0, sampleValue(t, after.Metrics, "sub2api_refusal_active_penalties", "kind", "disable"))
}

func TestBillingHealthDoesNotExposeDiagnosticText(t *testing.T) {
	q := &healthQueue{health: BillingRetryHealth{LastError: "SQLSTATE 23505 duplicate person@example.test", LastErrorClass: "permanent"}}
	w := &UsageBillingRetryWorker{Queue: q}
	old := activeBillingRetry.Swap(w)
	t.Cleanup(func() { activeBillingRetry.Store(old) })
	health, err := (&OpsService{}).BillingHealth(t.Context())
	require.NoError(t, err)
	encoded, err := json.Marshal(health)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "person@example.test")
	require.NotContains(t, string(encoded), "last_error")
	require.Contains(t, string(encoded), `"sqlstate":"23505"`)
	require.Contains(t, string(encoded), `"error_class":"permanent"`)
}

func TestBillingHealthSpoolErrorClassification(t *testing.T) {
	q := &healthQueue{health: BillingRetryHealth{LastError: "SQLSTATE 40001", LastErrorClass: "inline"}}
	w := &UsageBillingRetryWorker{Queue: q}
	w.report("spool failure", &pq.Error{Code: "23505", Detail: "person@example.test"})
	old := activeBillingRetry.Swap(w)
	t.Cleanup(func() { activeBillingRetry.Store(old) })
	health, err := (&OpsService{}).BillingHealth(t.Context())
	require.NoError(t, err)
	require.Equal(t, "permanent", health.Retry.ErrorClass)
	require.Equal(t, "23505", health.Retry.SQLState)
}

func TestBillingHealthRetainsClassWithoutDiagnosticText(t *testing.T) {
	q := &healthQueue{health: BillingRetryHealth{LastErrorClass: "version"}}
	old := activeBillingRetry.Swap(&UsageBillingRetryWorker{Queue: q})
	t.Cleanup(func() { activeBillingRetry.Store(old) })
	health, err := (&OpsService{}).BillingHealth(t.Context())
	require.NoError(t, err)
	require.Equal(t, "version", health.Retry.ErrorClass)
	require.Empty(t, health.Retry.SQLState)
}
