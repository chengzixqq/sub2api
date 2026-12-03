package service

import "context"

type RefusalCategoryCounts struct {
	Refusals int64
	Blocks   int64
	Disables int64
}

type RefusalMetrics struct {
	ByCategory       map[string]RefusalCategoryCounts
	ActiveBlocks     int64
	ActiveDisables   int64
	FailOpen         uint64
	ObserveRetries   uint64
	ObserveFailures  uint64
	RecoveryFailures uint64
}

// Metrics exposes durable, deduplicated totals and current gauges to collectors.
func (s *RefusalPenaltyService) Metrics(ctx context.Context) (RefusalMetrics, error) {
	m, err := s.RefusalCounts(ctx)
	m.FailOpen = s.failOpen.Load()
	m.ObserveRetries = s.observeRetries.Load()
	m.ObserveFailures = s.observeFailures.Load()
	return m, err
}
