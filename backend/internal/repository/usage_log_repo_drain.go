package repository

import (
	"context"
)

// Drain closes the usage-log batch queues and waits for their queued work to
// finish. New writes after the drain starts use the synchronous insert path.
func (r *usageLogRepository) Drain(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.batchMu.Lock()
	if !r.batchClosed {
		r.batchClosed = true
		if r.createBatchCh != nil {
			close(r.createBatchCh)
		}
		if r.bestEffortBatchCh != nil {
			close(r.bestEffortBatchCh)
		}
	}
	createDone := r.createBatchDone
	bestEffortDone := r.bestEffortBatchDone
	r.batchMu.Unlock()

	for _, done := range []<-chan struct{}{createDone, bestEffortDone} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *usageLogRepository) enqueueCreate(ctx context.Context, req usageLogCreateRequest) (bool, error) {
	r.batchMu.Lock()
	defer r.batchMu.Unlock()
	if r.batchClosed || r.createBatchCh == nil {
		return false, nil
	}
	select {
	case r.createBatchCh <- req:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (r *usageLogRepository) enqueueBestEffort(ctx context.Context, req usageLogBestEffortRequest) (bool, error) {
	r.batchMu.Lock()
	defer r.batchMu.Unlock()
	if r.batchClosed || r.bestEffortBatchCh == nil {
		return false, nil
	}
	select {
	case r.bestEffortBatchCh <- req:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
