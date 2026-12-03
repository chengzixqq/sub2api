package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

const (
	BillingRetryPending = iota
	BillingRetryDead
	BillingRetryDiscarded
)
const billingRetryVersion = 1

// ErrBillingRetrySpilled accompanies a queue delivery error when the local
// spool has safely retained the undelivered entries for the next process.
var ErrBillingRetrySpilled = errors.New("billing retries persisted in spool")

// BillingRetryEntry is also the spool record. Payload stays opaque during claim
// and import so an older instance can hand future versions back to the queue.
type BillingRetryEntry struct {
	RequestID   string          `json:"request_id"`
	APIKeyID    int64           `json:"api_key_id"`
	UserID      int64           `json:"user_id"`
	AccountID   int64           `json:"account_id"`
	Fingerprint string          `json:"fingerprint"`
	ActualCost  float64         `json:"actual_cost"`
	Version     int             `json:"version"`
	Payload     json.RawMessage `json:"payload"`
	State       int             `json:"state"`
	Class       string          `json:"error_class"`
	LastError   string          `json:"last_error"`
	Origin      string          `json:"instance"`
	CreatedAt   time.Time       `json:"created_at"`
}

type BillingRetryItem struct {
	Fingerprint        string          `json:"-"`
	ID                 int64           `json:"id"`
	RequestID          string          `json:"request_id"`
	APIKeyID           int64           `json:"api_key_id"`
	UserID             int64           `json:"user_id"`
	AccountID          int64           `json:"account_id"`
	ActualCost         float64         `json:"actual_cost"`
	Version            int             `json:"payload_version"`
	State              int             `json:"state"`
	Class              string          `json:"error_class"`
	LastError          string          `json:"last_error"`
	Degraded           string          `json:"degraded,omitempty"`
	Attempts           int             `json:"attempts"`
	CreatedAt          time.Time       `json:"created_at"`
	AvailableAt        time.Time       `json:"available_at"`
	NonConnectionSince *time.Time      `json:"-"`
	Payload            json.RawMessage `json:"-"`
}

type BillingRetryHealth struct {
	Pending           int64   `json:"pending"`
	PendingUSD        float64 `json:"pending_usd"`
	OldestSeconds     float64 `json:"oldest_age_seconds"`
	Dead              int64   `json:"dead"`
	BufferLen         int     `json:"buffer_len"`
	SpoolBytes        int64   `json:"spool_bytes"`
	SpoolInvalidFiles int     `json:"spool_invalid_files"`
	LastError         string  `json:"last_error,omitempty"`
}
type BillingRetryQueue interface {
	FinalizePlatform(ctx context.Context, cmd UsageBillingCommand, apply func(context.Context) error) error
	Enqueue(context.Context, BillingRetryEntry) (bool, error)
	Claim(ctx context.Context, owner string, limit int, lease time.Duration) ([]BillingRetryItem, error)
	Finish(ctx context.Context, id int64, owner string) error
	Reschedule(ctx context.Context, item BillingRetryItem, owner string, delay time.Duration) error
	Stats(context.Context) (BillingRetryHealth, error)
	List(ctx context.Context, state, limit, offset int) ([]BillingRetryItem, error)
	Resolve(ctx context.Context, id int64, retry bool, actor, note string) error
}

type BillingSpoolDirectory string
type UsageBillingRetryWorker struct {
	Queue     BillingRetryQueue
	raw       UsageBillingWithUsageLogRepository
	cache     *BillingCacheService
	instance  string
	spool     *billingSpool
	flushMu   sync.Mutex // only one importer may consume the memory buffer
	mu        sync.Mutex
	buffer    []bufferedBillingRetry
	lastError string
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}
type bufferedBillingRetry struct {
	entry  BillingRetryEntry
	onDisk bool
}

func NewUsageBillingRetryWorker(queue BillingRetryQueue, raw UsageBillingWithUsageLogRepository, cache *BillingCacheService, dir BillingSpoolDirectory) *UsageBillingRetryWorker {
	host, _ := os.Hostname()
	w := &UsageBillingRetryWorker{Queue: queue, raw: raw, cache: cache, instance: fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())}
	var err error
	w.spool, err = newBillingSpool(filepath.Join(string(dir), "billing-spool"), w.instance)
	if err != nil {
		w.report("ALERT: billing retry spool disabled", err)
	}
	return w
}

func ProvideUsageBillingRetryWorker(queue BillingRetryQueue, raw UsageBillingBatchRepository, cache *BillingCacheService, dir BillingSpoolDirectory) (*UsageBillingRetryWorker, error) {
	atomicRepo, ok := raw.(UsageBillingWithUsageLogRepository)
	if !ok {
		return nil, errors.New("billing retry requires atomic usage repository")
	}
	w := NewUsageBillingRetryWorker(queue, atomicRepo, cache, dir)
	w.Start()
	return w, nil
}

func (w *UsageBillingRetryWorker) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	activeBillingRetry.Store(w)
	w.wg.Add(2)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A shutdown stops future claims but lets this batch finish so its
				// leases are finalized before the queue connection is closed.
				if err := w.ProcessBatch(context.Background()); err != nil && ctx.Err() == nil {
					w.report("claim or update billing retry", err)
				}
			}
		}
	}()
	go w.flushLoop(ctx)
	if w.spool != nil {
		w.wg.Add(1)
		go w.syncLoop(ctx)
	}
}

func (w *UsageBillingRetryWorker) Stop() {
	_ = w.StopGracefully(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := w.FlushOrSpill(ctx); err != nil {
		w.report("ALERT: final billing retry flush failed", err)
	}
	cancel()
}

// StopGracefully prevents new retry claims and waits for an in-flight batch to
// finish. Each claim and replay operation has its own bounded context.
func (w *UsageBillingRetryWorker) StopGracefully(ctx context.Context) error {
	if w == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	activeBillingRetry.CompareAndSwap(w, nil)
	if w.cancel != nil {
		w.cancel()
	}
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// Do not close the queue's database connection while a claimed batch
		// may still be committing or releasing its lease.
		<-done
		return ctx.Err()
	}
}

// FlushOrSpill transfers buffered retry entries to the durable queue when it
// is available and retains them in the write-ahead spool when it is not.
func (w *UsageBillingRetryWorker) FlushOrSpill(ctx context.Context) error {
	if w == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var deliveryErr error
	if w.flushMu.TryLock() {
		defer w.flushMu.Unlock()
		deliveryCtx := ctx
		if deadline, ok := ctx.Deadline(); ok {
			// Reserve time for the spool if a queue operation needs its entire timeout.
			var cancel context.CancelFunc
			deliveryCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
			defer cancel()
		}
		deliveryErr = w.flushLocked(deliveryCtx, false)
	}
	// A forced shutdown can reach this point while the background importer
	// still owns a batch. Persist the memory copy without consuming its head.
	spillErr := w.spillBuffered()
	if w.spool != nil {
		spillErr = errors.Join(spillErr, w.syncSpool())
		if spillErr == nil && onlyRetryDeliveryErrors(deliveryErr) {
			return errors.Join(ErrBillingRetrySpilled, deliveryErr)
		}
	}
	return errors.Join(deliveryErr, spillErr)
}

func (w *UsageBillingRetryWorker) spillBuffered() error {
	w.mu.Lock()
	if len(w.buffer) == 0 {
		w.mu.Unlock()
		return nil
	}
	if w.spool == nil {
		w.mu.Unlock()
		err := errors.New("billing retry buffer cannot be persisted because spool is disabled")
		w.report("ALERT: persist buffered billing retry", err)
		return err
	}

	var failures []error
	for index := range w.buffer {
		item := &w.buffer[index]
		if item.onDisk {
			continue
		}
		if err := w.spool.append(item.entry); err != nil {
			failures = append(failures, err)
			continue
		}
		item.onDisk = true
	}
	w.mu.Unlock()
	err := errors.Join(failures...)
	if err != nil {
		w.report("ALERT: persist buffered billing retry", err)
	}
	return err
}

func (w *UsageBillingRetryWorker) report(message string, err error, attrs ...any) {
	attrs = append([]any{"error", safeBillingError(err)}, attrs...)
	slog.Error(message, attrs...)
	w.mu.Lock()
	w.lastError = message + ": " + safeBillingError(err)
	w.mu.Unlock()
}

func (w *UsageBillingRetryWorker) enqueue(payload BillingRetryPayload, cause error) (bool, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		w.report("ALERT: encode billing retry", err)
		return false, err
	}
	cmd := payload.Command
	entry := BillingRetryEntry{
		RequestID: cmd.RequestID, APIKeyID: cmd.APIKeyID, UserID: cmd.UserID, AccountID: cmd.AccountID,
		Fingerprint: cmd.RequestFingerprint, ActualCost: payload.Post.ActualCost, Version: billingRetryVersion, Payload: raw,
		Class: billingErrorClass(cause), LastError: safeBillingError(cause), Origin: w.instance, CreatedAt: time.Now().UTC(),
	}
	if entry.Class == "permanent" {
		entry.State = BillingRetryDead
		w.report("ALERT: permanent usage billing failure", cause)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	inserted, err := w.Queue.Enqueue(ctx, entry)
	if err == nil {
		return inserted, nil
	}
	w.report("billing retry enqueue failed", err)
	onDisk := false
	if w.spool != nil {
		if err = w.spool.append(entry); err != nil {
			w.report("ALERT: write billing retry spool", err)
		} else {
			onDisk = true
		}
	}
	w.mu.Lock()
	if len(w.buffer) < 10000 {
		w.buffer = append(w.buffer, bufferedBillingRetry{entry, onDisk})
		w.mu.Unlock()
		return true, nil
	}
	w.mu.Unlock()
	if onDisk {
		return true, nil
	}
	err = errors.New("billing retry buffer full and spool unavailable")
	w.report("ALERT: billing retry dropped", err)
	return false, err
}

func (w *UsageBillingRetryWorker) Health(ctx context.Context) (BillingRetryHealth, error) {
	h, err := w.Queue.Stats(ctx)
	w.mu.Lock()
	h.BufferLen = len(w.buffer)
	if w.lastError != "" {
		h.LastError = w.lastError
	}
	w.mu.Unlock()
	if w.spool != nil {
		var sizeErr error
		h.SpoolBytes, h.SpoolInvalidFiles, sizeErr = w.spool.stats()
		err = errors.Join(err, sizeErr)
	}
	return h, err
}

var errBillingRetryPanic = errors.New("panic in billing retry")

// Panic values may contain payloads or driver credentials. Log only the type
// and a bounded stack alongside the safe operation and error class.
func (w *UsageBillingRetryWorker) recoverPanic(operation string, err *error) {
	if value := recover(); value != nil {
		*err = errBillingRetryPanic
		stack := debug.Stack()
		w.report("ALERT: panic in billing retry "+operation, *err,
			"panic_type", fmt.Sprintf("%T", value), "stack", string(stack[:min(len(stack), 8<<10)]))
	}
}

func (w *UsageBillingRetryWorker) ProcessBatch(ctx context.Context) (err error) {
	defer w.recoverPanic("batch", &err)
	const lease = 60 * time.Second
	owner := w.instance + "-" + uuid.NewString()
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	items, err := w.Queue.Claim(claimCtx, owner, 32, lease)
	if err != nil {
		return err
	}

	// Four waves of at most 10s of replay plus 2s of rescheduling fit
	// inside the lease, even if all 32 entries hit independent row locks.
	var group errgroup.Group
	group.SetLimit(8)
	for _, item := range items {
		group.Go(func() error { return w.replay(ctx, item, owner) })
	}
	return group.Wait()
}

func (w *UsageBillingRetryWorker) replay(parent context.Context, item BillingRetryItem, owner string) (err error) {
	defer w.recoverPanic("reschedule", &err)
	if err := parent.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	err = w.applyAndFinish(ctx, &item, owner)
	cancel()
	if err == nil {
		return nil
	}
	item.Class = billingErrorClass(err)
	item.LastError = safeBillingError(err)
	if item.Class == "permanent" || (item.Class != "unavailable" && item.NonConnectionSince != nil && time.Since(*item.NonConnectionSince) >= 24*time.Hour) {
		item.State = BillingRetryDead
		w.report("ALERT: billing replay dead letter", err)
	}
	priorAttempts := max(0, item.Attempts-1)
	delay := min(5*time.Second<<min(priorAttempts, 7), 10*time.Minute)
	updateCtx, cancelUpdate := context.WithTimeout(parent, 2*time.Second)
	defer cancelUpdate()
	return w.Queue.Reschedule(updateCtx, item, owner, delay+time.Duration(rand.Int64N(int64(time.Second))))
}

func (w *UsageBillingRetryWorker) applyAndFinish(ctx context.Context, item *BillingRetryItem, owner string) (err error) {
	defer w.recoverPanic(fmt.Sprintf("replay id=%d", item.ID), &err)
	if item.Version != billingRetryVersion {
		item.LastError = fmt.Sprintf("unsupported billing payload version %d", item.Version)
		item.Class = "version"
		return w.Queue.Reschedule(ctx, *item, owner, 10*time.Minute)
	}
	var payload BillingRetryPayload
	err = json.Unmarshal(item.Payload, &payload)
	if err == nil && (payload.Command.RequestFingerprint == "" || payload.Command.RequestFingerprint != item.Fingerprint ||
		payload.Command.RequestID != item.RequestID || payload.Command.APIKeyID != item.APIKeyID ||
		payload.Command.UserID != item.UserID || payload.Command.AccountID != item.AccountID || payload.Post.UserID != item.UserID || payload.Post.APIKeyID != item.APIKeyID || payload.Post.AccountID != item.AccountID) {
		err = errors.New("invalid billing retry identity")
	}
	if err == nil {
		// Retry the original command first: an administrator may have restored
		// the subject since the previous lease. Dedup covers unknown commits,
		// including a prior attempt with a degraded copy of this command.
		var result *UsageBillingApplyResult
		result, err = w.raw.ApplyWithUsageLog(ctx, &payload.Command, &payload.Log)
		if err != nil && degradeBillingCommand(&payload.Command, err) {
			item.Degraded = "user"
			if errors.Is(err, ErrSubscriptionNotFound) {
				item.Degraded = "subscription"
			}
			slog.Warn("degraded usage billing replay", "id", item.ID, "degraded", item.Degraded)
			result, err = w.raw.ApplyWithUsageLog(ctx, &payload.Command, &payload.Log)
		}
		if err == nil {
			if result == nil || !result.UsageLogPersisted {
				err = errors.New("usage log persistence unconfirmed")
			} else {
				err = w.finalizeDelayed(ctx, &payload)
			}
		}
	}
	if errors.Is(err, ErrUsageBillingArchived) {
		slog.Warn("billing replay found archived charge", "id", item.ID)
		if w.cache != nil {
			err = w.cache.InvalidateUserBalance(ctx, item.UserID)
		} else {
			err = nil
		}
	}
	if err == nil {
		return w.Queue.Finish(ctx, item.ID, owner)
	}
	return err
}

func (w *UsageBillingRetryWorker) finalizeDelayed(ctx context.Context, payload *BillingRetryPayload) error {
	c := w.cache
	if c == nil {
		return nil
	}
	post := payload.Post
	var errs []error
	if !post.Simple {
		errs = append(errs, c.InvalidateUserBalance(ctx, post.UserID))
		if post.GroupID != nil && post.Subscription {
			errs = append(errs, c.InvalidateSubscription(ctx, post.UserID, *post.GroupID))
		}
	}
	errs = append(errs, c.InvalidateAPIKeyRateLimit(ctx, post.APIKeyID))
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if post.Simple || post.Subscription || post.Platform == "" || post.ActualCost <= 0 || !c.HasUserPlatformQuotaLimit(ctx, post.UserID, post.Platform) {
		return nil
	}
	// Applied=false proves the money transaction committed. Both an atomic log
	// and a repaired log can exist before the normal quota increment, which
	// has no per-request acknowledgement. Without a recovery receipt prefer
	// one possible extra quota increment to missing it after a lost commit ACK.
	return w.Queue.FinalizePlatform(ctx, payload.Command, func(txCtx context.Context) error {
		cache, ok := c.cache.(interface {
			IncrementRetryPlatformQuota(context.Context, UsageBillingCommand, string, float64, time.Duration, bool) (bool, error)
		})
		if !ok {
			return errors.New("billing retry platform cache unavailable")
		}
		flusher := c.cfg.Database.UserPlatformQuotaFlusherEnabled
		ttl := time.Duration(c.cfg.Billing.UserPlatformQuotaCacheTTLSeconds) * time.Second
		updated, err := cache.IncrementRetryPlatformQuota(txCtx, payload.Command, post.Platform, post.ActualCost, ttl, flusher)
		if err != nil {
			return err
		}
		if updated && flusher {
			return nil
		}
		// An absent cache entry cannot feed the dirty-set flusher.
		return c.userPlatformQuotaRepo.IncrementUsageWithReset(txCtx, post.UserID, post.Platform, post.ActualCost, time.Now().UTC())
	})
}
