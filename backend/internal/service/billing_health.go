package service

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
)

type billingMetricSources struct {
	pool    *UsageRecordWorkerPool
	lane    *UsageBillingLaneCombiner
	flusher *UserPlatformQuotaUsageFlusher
	refusal *RefusalPenaltyService
}

type BillingHealthSnapshot struct {
	Metrics metrics.Snapshot    `json:"metrics"`
	Retry   *BillingHealthRetry `json:"retry_queue,omitempty"`
}

type BillingHealthRetry struct {
	BillingRetryHealth
	ErrorClass string `json:"error_class,omitempty"`
	SQLState   string `json:"sqlstate,omitempty"`
}

var billingHealthSQLState = regexp.MustCompile(`\bSQLSTATE ([0-9A-Z]{5})\b`)

func safeBillingHealthRetry(stats BillingRetryHealth) BillingHealthRetry {
	result := BillingHealthRetry{BillingRetryHealth: stats}
	if stats.LastError != "" || stats.LastErrorClass != "" {
		switch stats.LastErrorClass {
		case "inline", "unavailable", "degrade", "permanent", "unknown", "version":
			result.ErrorClass = stats.LastErrorClass
		default:
			result.ErrorClass = "unknown"
		}
		if match := billingHealthSQLState.FindStringSubmatch(stats.LastError); match != nil {
			result.SQLState = match[1]
		}
	}
	result.LastError = ""
	return result
}

// BillingHealth reads existing collectors once per request. Never publish
// an unavailable database gauge as zero. Local metrics remain in the admin
// response when a durable collector is unavailable.
func (s *OpsService) BillingHealth(ctx context.Context) (BillingHealthSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h := BillingHealthSnapshot{Metrics: metrics.Default.Snapshot()}
	var sources billingMetricSources
	if s != nil {
		sources = s.billingMetrics
	}
	sources.appendRuntime(&h.Metrics, lifecycle.Default())
	var queueErr, spoolErr, refusalErr error
	worker := ActiveUsageBillingRetry()
	if worker != nil {
		var stats BillingRetryHealth
		stats, queueErr, spoolErr = worker.readHealth(ctx)
		safeStats := safeBillingHealthRetry(stats)
		h.Retry = &safeStats
		addMetric(&h.Metrics, "billing_retry_buffer_records", "gauge", nil, float64(stats.BufferLen))
		if queueErr == nil {
			appendQueueStats(&h.Metrics, stats)
		}
		if worker.spool != nil && spoolErr == nil {
			addMetric(&h.Metrics, "billing_spool_records", "gauge", nil, float64(stats.SpoolRecords))
			addMetric(&h.Metrics, "billing_spool_bytes", "gauge", nil, float64(stats.SpoolBytes))
		}
	} else {
		queueErr = errors.New("billing retry worker unavailable")
	}
	if sources.refusal != nil {
		var counts RefusalMetrics
		counts, refusalErr = sources.refusal.Metrics(ctx)
		if refusalErr == nil {
			appendRefusalStats(&h.Metrics, counts)
		}
	}
	addCollectorStatus(&h.Metrics, "retry_queue", queueErr == nil)
	addCollectorStatus(&h.Metrics, "spool", worker != nil && worker.spool != nil && spoolErr == nil)
	addCollectorStatus(&h.Metrics, "refusal", sources.refusal != nil && refusalErr == nil)
	return h, errors.Join(queueErr, spoolErr, refusalErr)
}

func addMetric(s *metrics.Snapshot, name, kind string, labels metrics.Labels, value float64) {
	*s = append(*s, metrics.Sample{Name: "sub2api_" + name, Type: kind, Labels: labels, Value: value})
}

func addCollectorStatus(s *metrics.Snapshot, source string, available bool) {
	var up float64
	if available {
		up = 1
	}
	addMetric(s, "collector_up", "gauge", metrics.Labels{"source": source}, up)
}

func appendQueueStats(s *metrics.Snapshot, h BillingRetryHealth) {
	addMetric(s, "billing_retry_pending", "gauge", nil, float64(h.Pending))
	addMetric(s, "billing_retry_pending_usd", "gauge", nil, h.PendingUSD)
	addMetric(s, "billing_retry_oldest_seconds", "gauge", nil, h.OldestSeconds)
	addMetric(s, "billing_retry_dead", "gauge", nil, float64(h.Dead))
}

func (sources billingMetricSources) appendRuntime(s *metrics.Snapshot, tracker *lifecycle.Tracker) {
	pool := sources.pool.Stats()
	addMetric(s, "usage_worker_queue_length", "gauge", nil, float64(pool.WaitingTasks))
	addMetric(s, "usage_worker_pool_dropped_total", "counter", nil, float64(pool.DroppedTasks))
	addMetric(s, "usage_worker_sync_total", "counter", nil, float64(pool.SyncFallbackTasks))
	addMetric(s, "usage_worker_dropped_total", "counter", metrics.Labels{"reason": "queue_full"}, float64(pool.DroppedQueueFull))
	addMetric(s, "usage_worker_dropped_total", "counter", metrics.Labels{"reason": "pool_stopped"}, float64(pool.DroppedPoolStopped))

	if sources.lane != nil {
		stats := sources.lane.Stats()
		addMetric(s, "billing_lane_single_applies_total", "counter", nil, float64(stats.SingleApplies))
		addMetric(s, "billing_lane_batches_total", "counter", nil, float64(stats.Batches))
		addMetric(s, "billing_lane_batched_commands_total", "counter", nil, float64(stats.BatchedCommands))
		addMetric(s, "billing_lane_fallbacks_total", "counter", nil, float64(stats.BatchFallbacks))
		addMetric(s, "billing_lane_max_batch_size", "gauge", nil, float64(stats.MaxBatchSize))
	}
	appendGatewayStats(s, sources.flusher)

	life := tracker.Snapshot()
	addMetric(s, "http_in_flight", "gauge", nil, float64(life.HTTP))
	addMetric(s, "websocket_sessions", "gauge", nil, float64(life.WebSockets))
	var draining float64
	if tracker.Draining() {
		draining = 1
	}
	addMetric(s, "draining", "gauge", nil, draining)
}

func appendGatewayStats(s *metrics.Snapshot, flusher *UserPlatformQuotaUsageFlusher) {
	outcome := func(name, result string, n int64) {
		addMetric(s, name, "counter", metrics.Labels{"result": result}, float64(n))
	}
	hit, miss, batch, fallback, errs := GatewayWindowCostPrefetchStats()
	const window = "gateway_window_cost_prefetch_total"
	outcome(window, "hit", hit)
	outcome(window, "miss", miss)
	outcome(window, "batch_sql", batch)
	outcome(window, "fallback", fallback)
	outcome(window, "error", errs)
	hit, miss, load, shared, fallback := GatewayUserGroupRateCacheStats()
	const rate = "gateway_user_rate_cache_total"
	outcome(rate, "hit", hit)
	outcome(rate, "miss", miss)
	outcome(rate, "load", load)
	outcome(rate, "shared", shared)
	outcome(rate, "fallback", fallback)
	hit, miss, store := GatewayModelsListCacheStats()
	const models = "gateway_models_list_cache_total"
	outcome(models, "hit", hit)
	outcome(models, "miss", miss)
	outcome(models, "store", store)
	main, legacy, sentinel := GatewayUserPlatformQuotaIncrStats()
	const quota = "gateway_platform_quota_errors_total"
	outcome(quota, "main_db", main)
	outcome(quota, "legacy_db", legacy)
	outcome(quota, "sentinel_cache", sentinel)
	if f := GatewayUserPlatformQuotaFlusherStats(flusher); f != nil {
		for _, result := range []string{"flush_success", "flush_error", "dirty_readd", "dirty_lost", "flush_fk_violation"} {
			outcome("platform_quota_flusher_events_total", result, f[result])
		}
		addMetric(s, "platform_quota_flusher_batch_items_total", "counter", nil, float64(f["flush_batch_size"]))
		addMetric(s, "platform_quota_flusher_max_latency_milliseconds", "gauge", nil, float64(f["flush_latency_ms_max"]))
	}
}

func appendRefusalStats(s *metrics.Snapshot, m RefusalMetrics) {
	categories := []string{"cyber", "bio", "frontier_llm", "reasoning_extraction", "general_harms", "unknown", "other"}
	fixed := make(map[string]RefusalCategoryCounts, len(categories))
	for _, cat := range categories {
		fixed[cat] = RefusalCategoryCounts{}
	}
	for cat, c := range m.ByCategory {
		if _, ok := fixed[cat]; !ok {
			cat = "other"
		}
		n := fixed[cat]
		n.Refusals += c.Refusals
		n.Blocks += c.Blocks
		n.Disables += c.Disables
		fixed[cat] = n
	}
	for _, cat := range categories {
		n := fixed[cat]
		labels := metrics.Labels{"category": cat}
		addMetric(s, "refusals_total", "counter", labels, float64(n.Refusals))
		addMetric(s, "refusal_blocks_total", "counter", labels, float64(n.Blocks))
		addMetric(s, "refusal_disables_total", "counter", labels, float64(n.Disables))
	}
	addMetric(s, "refusal_active_penalties", "gauge", metrics.Labels{"kind": "block"}, float64(m.ActiveBlocks))
	addMetric(s, "refusal_active_penalties", "gauge", metrics.Labels{"kind": "disable"}, float64(m.ActiveDisables))
}
