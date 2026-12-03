package service

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
)

var (
	billingFailures  = metrics.Default.Counters("sub2api_billing_failures_total", "error_class", "permanent", "degrade", "inline", "unavailable", "unknown")
	settlementCounts = metrics.Default.Counters("sub2api_failed_settlements_total", "provenance", "failed_upstream", "failed_estimated")
	enqueued         = metrics.Default.Counter("sub2api_billing_retry_enqueued_total", nil)
	retrySuccess     = metrics.Default.Counters("sub2api_billing_retry_success_total", "path", "inline", "queue")
	deadLetters      = metrics.Default.Counter("sub2api_billing_dead_letters_total", nil)

	billingFailureMinutes metrics.MinuteCounts
	deadLetterMinutes     metrics.MinuteCounts
	rateFallbackMinutes   metrics.MinuteCounts
)

func recordBillingFailure(err error) string {
	class := billingErrorClass(err)
	billingFailures[class].Inc()
	billingFailureMinutes.Record(time.Now())
	return class
}

func recordFailedSettlement(provenance *string) {
	if provenance != nil {
		if counter := settlementCounts[*provenance]; counter != nil {
			counter.Inc()
		}
	}
}

func recordUserRateFallback() {
	userGroupRateCacheFallbackTotal.Add(1)
	rateFallbackMinutes.Record(time.Now())
}

func recordDeadLetter() {
	deadLetters.Inc()
	deadLetterMinutes.Record(time.Now())
}

// Count confirmed inserts, including subsequent delivery from disk. Database
// deduplication ensures a memory copy or a second importer cannot add another.
func (w *UsageBillingRetryWorker) insertRetry(ctx context.Context, e BillingRetryEntry) (bool, error) {
	inserted, err := w.Queue.Enqueue(ctx, e)
	if err == nil && inserted {
		enqueued.Inc()
		if e.State == BillingRetryDead {
			recordDeadLetter()
		}
	}
	return inserted, err
}

func (w *UsageBillingRetryWorker) finishRetry(ctx context.Context, id int64, owner string) error {
	err := w.Queue.Finish(ctx, id, owner)
	if err == nil {
		retrySuccess["queue"].Inc()
	}
	return err
}

func (w *UsageBillingRetryWorker) rescheduleRetry(ctx context.Context, item BillingRetryItem, owner string, delay time.Duration) error {
	err := w.Queue.Reschedule(ctx, item, owner, delay)
	if err == nil && item.State == BillingRetryDead {
		recordDeadLetter()
	}
	return err
}

// BillingHealthAlertMetrics lists the site-wide rules available to the Ops API.
func BillingHealthAlertMetrics() []string {
	return []string{"billing_failure_count", "billing_dead_letter_count", "billing_retry_backlog", "user_rate_fallback_count", "ssrf_block_count"}
}

// These rules have no tenant or platform dimension. Event counts cover the
// evaluator leader's local events in [start,end). The backlog is shared DB state.
func billingRuleMetric(ctx context.Context, metric string, start, end time.Time) (float64, bool) {
	switch metric {
	case "billing_failure_count":
		return float64(billingFailureMinutes.Count(start, end)), true
	case "billing_dead_letter_count":
		return float64(deadLetterMinutes.Count(start, end)), true
	case "user_rate_fallback_count":
		return float64(rateFallbackMinutes.Count(start, end)), true
	case "ssrf_block_count":
		return float64(netguard.BlocksInWindow(start, end)), true
	case "billing_retry_backlog":
		if w := ActiveUsageBillingRetry(); w != nil {
			h, err := w.Queue.Stats(ctx)
			return float64(h.Pending), err == nil
		}
	}
	return 0, false
}
