# Billing health and operations metrics

`GET /api/v1/admin/ops/billing/health` returns `data.metrics` and `data.retry_queue` when Ops monitoring is enabled. Administrators and read-only admin access tokens can read it. Scoped admin keys need the global `ops.read` permission. Vendors cannot access site-wide metrics. If a collector fails, the API returns HTTP 503 with the available data. The retry summary includes the latest recovery error class and SQLSTATE when available, together with the count of quarantined spool files. Diagnostic text is available through the separately authorized retry item routes. Inspect individual items and perform manual retries or discards through the existing `/api/v1/admin/ops/usage-billing-retry` routes.

Set `metrics.enabled: true` and supply a dedicated `metrics.bearer_token` to expose `GET /metrics` in Prometheus text format. Send `Authorization: Bearer <token>` with every scrape. The route returns 404 while disabled, 401 for failed authentication, and 503 if no snapshot can be collected. During a partial outage it exports available series with HTTP 200. Background alerting and the admin API work with scraping disabled.

## Alert rules

| Metric type | Evaluated value |
| --- | --- |
| `billing_failure_count` | Initial billing errors observed in the evaluation window, including those subsequently recovered inline. |
| `billing_retry_backlog` | Current number of pending rows in the shared retry database, including leased rows. |
| `billing_dead_letter_count` | Confirmed inserts into the dead state and transitions from pending to dead during the window. Manual requeue followed by a new dead-letter transition counts again. |
| `user_rate_fallback_count` | User rate lookups that fell back to the group default in the window. |
| `ssrf_block_count` | Outbound host, DNS or socket policy rejections in the window. |

The rule editor also exposes the existing `refusal_disable_count` rule. It counts deduplicated refusal events that disabled a user in the shared database over the same window and supports group and platform filters.

The evaluator sums event counts over the last 1, 5 or 60 completed UTC minutes, including the start and excluding the end. Each evaluation keeps the same window end for all its rules, even when it crosses a minute boundary. Each process retains its own minute buckets, starting at process startup. In a deployment with several replicas, an elected evaluator sees events on its own instance, including events recorded before it became leader. A restart clears that instance's history. The backlog uses a fresh database snapshot at evaluation time. These five rules use site-wide scope and the existing severity, sustained-breach, cooldown, silence, email and push settings.

For fleet-wide event rates, scrape each replica and sum counter increases over the desired interval. Database-backed refusal totals and retry gauges cover the shared database. A spool gauge covers the directory visible to the collector. Replicas sharing that database or spool report the same underlying inventory.

## Series

All names below carry the `sub2api_` prefix on both interfaces. Process counters reset on restart. Fixed labels never include request identifiers, URLs, account identifiers or upstream-provided free text.

| Name without prefix | Type | Labels | Source |
| --- | --- | --- | --- |
| `collector_up` | Gauge | `source` = retry_queue, spool, refusal | Availability of each source for this collection, 0 or 1. Unavailable gauges are omitted. |
| `billing_failures_total` | Counter | `error_class` = inline, unavailable, degrade, permanent, unknown | Initial gateway billing errors classified by the recovery policy |
| `billing_retry_enqueued_total` | Counter | — | Confirmed new retry rows, including delivery from the buffer or spool |
| `billing_retry_success_total` | Counter | `path` = inline, queue | Successful inline recovery or confirmed removal of a completed queue entry |
| `billing_dead_letters_total` | Counter | — | Confirmed inserts or transitions to dead letter |
| `billing_retry_pending`, `billing_retry_dead` | Gauge | — | Pending and dead rows in the retry database |
| `billing_retry_pending_usd`, `billing_retry_oldest_seconds` | Gauge | — | Sum of pending actual costs and age of the oldest pending row |
| `billing_retry_buffer_records` | Gauge | — | This worker's in-memory queue |
| `billing_spool_records`, `billing_spool_bytes` | Gauge | — | Physical JSONL records (including claimed and quarantined files) and total spool bytes from retry health |
| `usage_worker_queue_length`, `usage_worker_sync_total` | Gauge, counter | — | Waiting tasks and synchronous fallback executions from worker pool stats |
| `usage_worker_pool_dropped_total` | Counter | — | Worker pool's underlying dropped-task count |
| `usage_worker_dropped_total` | Counter | `reason` = queue_full, pool_stopped | Discard decisions by the usage worker |
| `billing_lane_single_applies_total`, `billing_lane_batches_total`, `billing_lane_batched_commands_total`, `billing_lane_fallbacks_total` | Counter | — | Single applies, batches, commands batched, and batch fallbacks in the billing lane combiner |
| `billing_lane_max_batch_size` | Gauge | — | Largest batch observed by the lane combiner |
| `gateway_window_cost_prefetch_total` | Counter | `result` = hit, miss, batch_sql, fallback, error | Gateway window-cost prefetch stats |
| `gateway_user_rate_cache_total` | Counter | `result` = hit, miss, load, shared, fallback | User group rate cache and resolver stats |
| `gateway_models_list_cache_total` | Counter | `result` = hit, miss, store | Available-model list cache stats |
| `gateway_platform_quota_errors_total` | Counter | `result` = main_db, legacy_db, sentinel_cache | Direct quota-write and sentinel cache errors |
| `platform_quota_flusher_events_total` | Counter | `result` = flush_success, flush_error, dirty_readd, dirty_lost, flush_fk_violation | Platform quota flusher stats |
| `platform_quota_flusher_batch_items_total`, `platform_quota_flusher_max_latency_milliseconds` | Counter, gauge | — | Total flushed items and highest flush latency |
| `failed_settlements_total` | Counter | `provenance` = failed_upstream, failed_estimated | Failed-request settlements reaching usage log construction in the Claude or OpenAI pipeline, after pricing policy suppresses ineligible attempts and before the billing outcome is known |
| `ssrf_blocks_total` | Counter | `reason` = metadata, loopback, private, link_local, reserved, invalid_host, empty_dns | Outbound network policy decisions that return a block |
| `session_revocation_fallbacks_total` | Counter | `source` = redis_error, marker_missing, rebuilding, dirty | Durable revocation reads after a cache error, missing readiness marker, rebuild or local invalidation |
| `http_in_flight`, `websocket_sessions`, `draining` | Gauge | — | Lifecycle tracker HTTP count, active WebSockets and draining flag (0 or 1) |
| `refusals_total`, `refusal_blocks_total`, `refusal_disables_total` | Counter | `category` = cyber, bio, frontier_llm, reasoning_extraction, general_harms, unknown, other | Deduplicated refusal events and actions retained in the database. Unrecognized categories aggregate into other. |
| `refusal_active_penalties` | Gauge | `kind` = block, disable | Current unexpired, unlifted and non-overridden penalties in the database |

## Registering a ratio

Register a histogram in `internal/pkg/metrics` for each supported label combination at initialization. Call `ObserveRatio(measured, reported)` when both measurements are available. Zero denominators and non-finite quotients are skipped. Use `Observe` for an already computed finite value. A histogram snapshot includes the observation count, sum and cumulative buckets. Prometheus exposition adds the `+Inf` bucket. The mean across instances is the sum of histogram sum increases divided by the sum of count increases over the same interval.
