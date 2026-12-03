package service

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

type retryQueueStub struct {
	BillingRetryQueue
	fail     error
	entries  []BillingRetryEntry
	updated  *BillingRetryItem
	finished bool
	delay    time.Duration
}

func (q *retryQueueStub) Enqueue(_ context.Context, e BillingRetryEntry) (bool, error) {
	if q.fail != nil {
		return false, q.fail
	}
	q.entries = append(q.entries, e)
	return true, nil
}
func (q *retryQueueStub) Stats(context.Context) (BillingRetryHealth, error) {
	return BillingRetryHealth{}, nil
}
func (q *retryQueueStub) Finish(context.Context, int64, string) error { q.finished = true; return nil }
func (q *retryQueueStub) Reschedule(_ context.Context, item BillingRetryItem, _ string, delay time.Duration) error {
	q.updated = &item
	q.delay = delay
	return nil
}

type retryApplyStub struct {
	UsageBillingRepository
	first     error
	atomicErr error
	cmds      []UsageBillingCommand
	logs      []UsageLog
	result    *UsageBillingApplyResult
}

func (r *retryApplyStub) Apply(_ context.Context, cmd *UsageBillingCommand) (*UsageBillingApplyResult, error) {
	r.cmds = append(r.cmds, *cmd)
	return nil, r.first
}
func (r *retryApplyStub) ApplyWithUsageLog(_ context.Context, cmd *UsageBillingCommand, row *UsageLog) (*UsageBillingApplyResult, error) {
	r.cmds = append(r.cmds, *cmd)
	r.logs = append(r.logs, *row)
	return r.result, r.atomicErr
}

func TestBillingRetryGatewayFailurePaths(t *testing.T) {
	for _, tc := range []struct {
		name             string
		strict, follower bool
		cause            error
		queued           bool
		class            string
	}{
		{"inline", false, false, &pq.Error{Code: "40001"}, false, "inline"},
		{"deferred", false, false, driver.ErrBadConn, true, "unavailable"},
		{"permanent", false, false, ErrUsageBillingRequestConflict, true, "permanent"},
		{"degrade", false, false, ErrUserNotFound, true, "degrade"},
		{"unknown", false, false, errors.New("unknown"), true, "unknown"},
		{"probe_leader", true, false, driver.ErrBadConn, true, "unavailable"},
		{"probe_follower", true, true, driver.ErrBadConn, false, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &retryQueueStub{}
			r := &retryApplyStub{first: tc.cause, result: &UsageBillingApplyResult{Applied: true, UsageLogPersisted: true}}
			if tc.strict {
				r.atomicErr = tc.cause
			}
			w := &UsageBillingRetryWorker{Queue: q, raw: r}
			old := activeBillingRetry.Swap(w)
			t.Cleanup(func() { activeBillingRetry.Store(old) })
			rows := &openAIRecordUsageLogRepoStub{}
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(rows, r, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			failure := billingFailures[tc.class]
			before := failure.Value()
			inlineBefore := retrySuccess["inline"].Value()
			err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: tc.name, Model: "gpt-5.1", Usage: OpenAIUsage{InputTokens: 10, OutputTokens: 4}}, User: &User{ID: 1}, Account: &Account{ID: 2}, APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 3, false), RequireUsageLogPersistence: tc.strict, ProbeCoalesced: tc.follower})
			require.Equal(t, before+1, failure.Value())
			if tc.name == "inline" {
				require.Equal(t, inlineBefore+1, retrySuccess["inline"].Value())
			}
			require.Zero(t, rows.calls)
			if tc.queued {
				require.ErrorIs(t, err, ErrUsageBillingDeferred)
				require.Len(t, q.entries, 1)
				require.Equal(t, tc.class, q.entries[0].Class)
				require.Len(t, r.cmds, 1)
				var payload BillingRetryPayload
				require.NoError(t, json.Unmarshal(q.entries[0].Payload, &payload))
				require.Equal(t, r.cmds[0], payload.Command)
				require.Positive(t, payload.Log.ActualCost)
			} else if tc.follower {
				require.ErrorIs(t, err, tc.cause)
				require.Empty(t, q.entries)
			} else {
				require.NoError(t, err)
				require.Empty(t, q.entries)
				require.Len(t, r.cmds, 2)
				require.Equal(t, r.cmds[0], r.cmds[1])
				require.Positive(t, r.logs[0].ActualCost)
			}
		})
	}
}

func TestBillingRetryWorkerOutcomes(t *testing.T) {
	old := time.Now().Add(-25 * time.Hour)
	payload := BillingRetryPayload{Command: UsageBillingCommand{RequestID: "r", RequestFingerprint: "original", APIKeyID: 1}, Post: BillingRetryPost{APIKeyID: 1}}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		version int
		result  *UsageBillingApplyResult
		err     error
		since   *time.Time
		want    string
	}{
		{"committed", 1, &UsageBillingApplyResult{Applied: true, UsageLogPersisted: true}, nil, nil, "delete"},
		{"duplicate", 1, &UsageBillingApplyResult{UsageLogPersisted: true}, nil, nil, "delete"},
		{"missing row", 1, &UsageBillingApplyResult{}, nil, nil, "pending"},
		{"archive", 1, nil, ErrUsageBillingArchived, nil, "delete"},
		{"conflict", 1, nil, ErrUsageBillingRequestConflict, nil, "dead"},
		{"connection after a day", 1, nil, driver.ErrBadConn, &old, "pending"},
		{"unknown after a day", 1, nil, errors.New("schema"), &old, "dead"},
		{"unknown just started", 1, nil, errors.New("schema"), nil, "pending"},
		{"future", 2, nil, nil, &old, "version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &retryQueueStub{}
			r := &retryApplyStub{atomicErr: tc.err, result: tc.result}
			w := &UsageBillingRetryWorker{Queue: q, raw: r}
			before := retrySuccess["queue"].Value()
			deadBefore := deadLetters.Value()
			err := w.replay(context.Background(), BillingRetryItem{RequestID: "r", Fingerprint: "original", APIKeyID: 1, Payload: raw, Version: tc.version, NonConnectionSince: tc.since}, "claim")
			require.NoError(t, err)
			if tc.want == "dead" {
				require.Equal(t, deadBefore+1, deadLetters.Value())
			}
			switch tc.want {
			case "delete":
				require.Equal(t, before+1, retrySuccess["queue"].Value())
				require.True(t, q.finished)
				require.Nil(t, q.updated)
			case "pending", "dead":
				require.False(t, q.finished)
				require.NotNil(t, q.updated)
				require.Equal(t, tc.want == "dead", q.updated.State == BillingRetryDead)
				require.Positive(t, q.delay)
			case "version":
				require.Empty(t, r.cmds)
				require.Equal(t, 10*time.Minute, q.delay)
				require.Equal(t, BillingRetryPending, q.updated.State)
			}
		})
	}
}

func TestBillingRetrySpoolClaimAndFlush(t *testing.T) {
	dir := t.TempDir()
	q := &retryQueueStub{fail: driver.ErrBadConn}
	w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(dir))
	other := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(dir))
	payload := BillingRetryPayload{Command: UsageBillingCommand{RequestID: "r", RequestFingerprint: "original"}, Log: UsageLog{ActualCost: 1}}
	ok, err := w.enqueue(payload, driver.ErrBadConn)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, w.buffer, 1)
	info, err := os.Stat(w.spool.active)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	type result struct {
		path string
		err  error
	}
	claims := make(chan result, 2)
	for _, s := range []*billingSpool{w.spool, other.spool} {
		go func() { p, e := s.claim(w.spool.active); claims <- result{p, e} }()
	}
	var path string
	for range 2 {
		res := <-claims
		require.NoError(t, res.err)
		if res.path != "" {
			require.Empty(t, path)
			path = res.path
		}
	}
	require.NotEmpty(t, path)
	res, err := other.spool.claim(path)
	require.NoError(t, err)
	require.Empty(t, res)
	ago := time.Now().Add(-11 * time.Minute)
	require.NoError(t, os.Chtimes(path, ago, ago))
	q.fail = nil
	require.NoError(t, other.flush(context.Background(), true))
	require.Len(t, q.entries, 1)
	require.JSONEq(t, string(w.buffer[0].entry.Payload), string(q.entries[0].Payload))
	require.NoError(t, w.flush(context.Background(), true))
	require.Empty(t, w.buffer)
	files, err := filepath.Glob(filepath.Join(w.spool.dir, "*.jsonl*"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestBillingRetryFlushOrSpillPersistsUndeliveredBuffer(t *testing.T) {
	dir := t.TempDir()
	q := &retryQueueStub{fail: driver.ErrBadConn}
	w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(dir))
	entry := BillingRetryEntry{
		RequestID: "shutdown-buffered",
		Payload:   json.RawMessage(`{"request_id":"shutdown-buffered"}`),
		CreatedAt: time.Now(),
	}
	w.buffer = append(w.buffer, bufferedBillingRetry{entry: entry})

	flushErr := w.FlushOrSpill(context.Background())
	require.ErrorIs(t, flushErr, driver.ErrBadConn)
	require.ErrorIs(t, flushErr, ErrBillingRetrySpilled)
	require.Len(t, w.buffer, 1)
	require.True(t, w.buffer[0].onDisk)
	spoolData, err := os.ReadFile(w.spool.active)
	require.NoError(t, err)
	require.Contains(t, string(spoolData), entry.RequestID)

	q.fail = nil
	restarted := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(dir))
	require.NoError(t, restarted.flush(context.Background(), true))
	require.Len(t, q.entries, 1)
	require.Equal(t, entry.RequestID, q.entries[0].RequestID)
}

type blockedRetryEnqueue struct {
	BillingRetryQueue
	started chan struct{}
	release chan struct{}
}

func (q *blockedRetryEnqueue) Enqueue(ctx context.Context, _ BillingRetryEntry) (bool, error) {
	select {
	case q.started <- struct{}{}:
	default:
	}
	select {
	case <-q.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func TestBillingRetryShutdownSpillsDuringActiveFlush(t *testing.T) {
	q := &blockedRetryEnqueue{started: make(chan struct{}, 1), release: make(chan struct{})}
	w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(t.TempDir()))
	w.buffer = append(w.buffer, bufferedBillingRetry{entry: BillingRetryEntry{RequestID: "active"}})
	backgroundDone := make(chan error, 1)
	go func() { backgroundDone <- w.flush(t.Context(), false) }()
	defer func() {
		close(q.release)
		require.NoError(t, <-backgroundDone)
	}()
	select {
	case <-q.started:
	case <-time.After(time.Second):
		t.Fatal("background delivery did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.NoError(t, w.FlushOrSpill(ctx))
	data, err := os.ReadFile(w.spool.active)
	require.NoError(t, err)
	require.Contains(t, string(data), `"request_id":"active"`)
}

func TestBillingRetrySpillBufferedReturnsWhenSpoolWriteFails(t *testing.T) {
	w := NewUsageBillingRetryWorker(&retryQueueStub{}, nil, nil, BillingSpoolDirectory(t.TempDir()))
	require.NoError(t, os.Mkdir(w.spool.active, 0700))
	w.buffer = append(w.buffer, bufferedBillingRetry{entry: BillingRetryEntry{RequestID: "spool-write-failure"}})

	result := make(chan error, 1)
	go func() { result <- w.spillBuffered() }()

	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(250 * time.Millisecond):
		t.Fatal("spool write failure blocked while reporting the error")
	}
}

func TestBillingRetryFailedSpillReportsPersistenceFailure(t *testing.T) {
	w := NewUsageBillingRetryWorker(&retryQueueStub{fail: driver.ErrBadConn}, nil, nil, BillingSpoolDirectory(t.TempDir()))
	w.buffer = append(w.buffer, bufferedBillingRetry{entry: BillingRetryEntry{RequestID: "unpersisted"}})
	require.NoError(t, os.Mkdir(w.spool.active, 0700))
	err := w.FlushOrSpill(t.Context())
	require.ErrorIs(t, err, driver.ErrBadConn)
	require.NotErrorIs(t, err, ErrBillingRetrySpilled)
	var diskErr *os.PathError
	require.ErrorAs(t, err, &diskErr)
}

func TestBillingRetrySpoolCapKeepsMemoryFallback(t *testing.T) {
	q := &retryQueueStub{fail: driver.ErrBadConn}
	w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(t.TempDir()))
	blocker := filepath.Join(w.spool.dir, "retained.jsonl.invalid")
	f, err := os.Create(blocker)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(maxBillingSpoolBytes))
	require.NoError(t, f.Close())
	ok, err := w.enqueue(BillingRetryPayload{Command: UsageBillingCommand{RequestID: "capped"}}, driver.ErrBadConn)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, w.buffer, 1)
	require.False(t, w.buffer[0].onDisk)
	q.fail = nil
	require.NoError(t, w.flush(context.Background(), true))
	require.Empty(t, w.buffer)
	require.Len(t, q.entries, 1)
	require.Equal(t, "capped", q.entries[0].RequestID)
}

func TestBillingRetrySpoolRetainsIncompleteTail(t *testing.T) {
	q := &retryQueueStub{fail: driver.ErrBadConn}
	w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(t.TempDir()))
	_, err := w.enqueue(BillingRetryPayload{Command: UsageBillingCommand{RequestID: "complete"}}, driver.ErrBadConn)
	require.NoError(t, err)
	file, err := os.OpenFile(w.spool.active, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString("{")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	// Another process starts with no memory copy and claims the interrupted file.
	next := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(filepath.Dir(w.spool.dir)))
	q.fail = nil
	require.NoError(t, next.flush(context.Background(), true))
	require.Contains(t, next.lastError, "ALERT")
	require.Len(t, q.entries, 1)
	require.Equal(t, "complete", q.entries[0].RequestID)
	quarantined, err := filepath.Glob(filepath.Join(w.spool.dir, "*.invalid"))
	require.NoError(t, err)
	require.Len(t, quarantined, 1)
	require.NoError(t, next.flush(context.Background(), true))
	require.Len(t, q.entries, 1)
}

func TestBillingRetryRestoredSubjectUsesOriginalCharge(t *testing.T) {
	q := &retryQueueStub{}
	r := &retryApplyStub{result: &UsageBillingApplyResult{Applied: true, UsageLogPersisted: true}}
	payload := BillingRetryPayload{Command: UsageBillingCommand{RequestID: "restored", RequestFingerprint: "original", BalanceCost: 2}}
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	w := &UsageBillingRetryWorker{raw: r, Queue: q}
	err = w.replay(context.Background(), BillingRetryItem{Version: 1, RequestID: "restored", Fingerprint: "original", Degraded: "user", Payload: data}, "owner")
	require.NoError(t, err)
	require.True(t, q.finished)
	require.Len(t, r.cmds, 1)
	require.Equal(t, payload.Command, r.cmds[0])
}

type replayBatchQueue struct {
	BillingRetryQueue
	items    []BillingRetryItem
	finished chan int64
	backoff  chan BillingRetryItem
}

func (q *replayBatchQueue) Claim(context.Context, string, int, time.Duration) ([]BillingRetryItem, error) {
	return q.items, nil
}
func (q *replayBatchQueue) Finish(ctx context.Context, id int64, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	q.finished <- id
	return nil
}
func (q *replayBatchQueue) Reschedule(ctx context.Context, item BillingRetryItem, _ string, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return errors.New("missing backoff")
	}
	q.backoff <- item
	return nil
}

type replayFaultRepo struct {
	UsageBillingWithUsageLogRepository
	fault func(context.Context) error
}

func (r replayFaultRepo) ApplyWithUsageLog(ctx context.Context, cmd *UsageBillingCommand, _ *UsageLog) (*UsageBillingApplyResult, error) {
	if cmd.RequestID == "fault" {
		return nil, r.fault(ctx)
	}
	return &UsageBillingApplyResult{Applied: true, UsageLogPersisted: true}, nil
}

func TestBillingRetryBatchIsolatesItemFailure(t *testing.T) {
	for _, tc := range []struct {
		name, class string
		fault       func(context.Context) error
	}{
		{"timeout", "unavailable", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		{"panic", "unknown", func(context.Context) error { panic("private driver message") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &replayBatchQueue{finished: make(chan int64, 2), backoff: make(chan BillingRetryItem, 2)}
			for i, key := range []string{"fault", "healthy"} {
				payload, err := json.Marshal(BillingRetryPayload{Command: UsageBillingCommand{RequestID: key, RequestFingerprint: key}})
				require.NoError(t, err)
				q.items = append(q.items, BillingRetryItem{ID: int64(i + 1), RequestID: key, Fingerprint: key, Version: 1, Payload: payload})
			}
			w := &UsageBillingRetryWorker{Queue: q, raw: replayFaultRepo{fault: tc.fault}}
			ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer func() {
					if recover() != nil {
						done <- errors.New("panic escaped ProcessBatch")
					}
				}()
				done <- w.ProcessBatch(ctx)
			}()
			require.Eventually(t, func() bool { return len(q.finished) == 1 }, 3*time.Second, 10*time.Millisecond, "healthy item waited behind failed item")
			require.EqualValues(t, 2, <-q.finished)
			require.NoError(t, <-done)
			require.Len(t, q.backoff, 1)
			item := <-q.backoff
			require.EqualValues(t, 1, item.ID)
			require.Equal(t, tc.class, item.Class)
			require.Equal(t, BillingRetryPending, item.State)
			if tc.name == "panic" {
				require.Equal(t, "panic in billing retry", item.LastError)
				require.Contains(t, w.lastError, "ALERT")
				require.NotContains(t, w.lastError, "private driver message")
			}
		})
	}
}

type spoolFaultQueue struct {
	retryQueueStub
	fault func() error
}

func (q *spoolFaultQueue) Enqueue(ctx context.Context, e BillingRetryEntry) (bool, error) {
	if e.RequestID == "bad" && q.fault != nil {
		return false, q.fault()
	}
	return q.retryQueueStub.Enqueue(ctx, e)
}

func TestBillingRetrySpoolIsolatesEnqueueFailure(t *testing.T) {
	for _, source := range []string{"file", "memory", "mirrored"} {
		for _, fault := range []string{"22P05", "23514", "panic"} {
			t.Run(source+"/"+fault, func(t *testing.T) {
				q := &spoolFaultQueue{fault: func() error {
					if fault == "panic" {
						panic("sensitive input")
					}
					return &pq.Error{Code: pq.ErrorCode(fault)}
				}}
				w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(t.TempDir()))
				for _, key := range []string{"bad", "good"} {
					e := BillingRetryEntry{RequestID: key, Payload: json.RawMessage(`{"value":"test"}`)}
					if source != "memory" {
						require.NoError(t, w.spool.append(e))
					}
					if source != "file" {
						w.buffer = append(w.buffer, bufferedBillingRetry{entry: e, onDisk: source == "mirrored"})
					}
				}
				var err error
				require.NotPanics(t, func() { err = w.flush(context.Background(), true) })
				require.NotEmpty(t, q.entries)
				require.Equal(t, "good", q.entries[0].RequestID)
				require.Contains(t, w.lastError, "ALERT")
				if fault == "panic" {
					require.Error(t, err)
					q.fault = nil
					require.NoError(t, w.flush(context.Background(), true))
					require.Contains(t, q.entries, BillingRetryEntry{RequestID: "bad", Payload: json.RawMessage(`{"value":"test"}`)})
					require.Len(t, q.entries, 2, "only the failed record should need another attempt")
				} else {
					require.NoError(t, err)
					files, err := filepath.Glob(filepath.Join(w.spool.dir, "*.invalid"))
					require.NoError(t, err)
					require.Len(t, files, 1)
					data, err := os.ReadFile(files[0])
					require.NoError(t, err)
					require.Contains(t, string(data), `"request_id":"bad"`)
					require.NotContains(t, string(data), `"request_id":"good"`)
					require.Empty(t, w.buffer)
					require.NoError(t, w.flush(context.Background(), true))
					require.Len(t, q.entries, 1)
				}
			})
		}
	}
}

func TestBillingRetrySpoolRetriesEnqueueIntegrityErrors(t *testing.T) {
	for _, source := range []string{"file", "memory", "mirrored"} {
		for _, code := range []pq.ErrorCode{"23502", "23503"} {
			t.Run(source+"/"+string(code), func(t *testing.T) {
				enqueueErr := &pq.Error{Code: code}
				q := &spoolFaultQueue{fault: func() error { return enqueueErr }}
				w := NewUsageBillingRetryWorker(q, nil, nil, BillingSpoolDirectory(t.TempDir()))
				entry := BillingRetryEntry{RequestID: "bad", Payload: json.RawMessage(`{"value":"retry"}`)}
				if source != "memory" {
					require.NoError(t, w.spool.append(entry))
				}
				if source != "file" {
					w.buffer = append(w.buffer, bufferedBillingRetry{entry: entry, onDisk: source == "mirrored"})
				}

				err := w.flush(context.Background(), true)
				files, globErr := filepath.Glob(filepath.Join(w.spool.dir, "*.invalid"))
				require.NoError(t, globErr)
				require.Empty(t, files)
				require.ErrorIs(t, err, enqueueErr)
				require.Empty(t, q.entries)

				q.fault = nil
				require.NoError(t, w.flush(context.Background(), true))
				require.Equal(t, []BillingRetryEntry{entry}, q.entries)
				require.Empty(t, w.buffer)
			})
		}
	}
}

func TestBillingRetryHealthCountsInvalidSpoolFiles(t *testing.T) {
	w := NewUsageBillingRetryWorker(&retryQueueStub{}, nil, nil, BillingSpoolDirectory(t.TempDir()))
	for _, name := range []string{"single.invalid", "old.jsonl.replaying-peer.invalid", "retry.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(w.spool.dir, name), []byte("{}\n"), 0600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(w.spool.dir, "directory.invalid"), 0700))
	w.lastError = "billing spool flush failed: SQLSTATE 23502"

	health, err := w.Health(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 9, health.SpoolBytes)
	require.EqualValues(t, 3, health.SpoolRecords)
	require.Equal(t, "billing spool flush failed: SQLSTATE 23502", health.LastError)
	data, err := json.Marshal(health)
	require.NoError(t, err)
	require.Contains(t, string(data), `"spool_invalid_files":2`)
}

func TestBillingRetryPanicLogsTypeAndStack(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	q := &spoolFaultQueue{fault: func() error { panic(errors.New("private driver message")) }}
	w := &UsageBillingRetryWorker{Queue: q}
	entry := BillingRetryEntry{RequestID: "bad", Payload: json.RawMessage(`{"value":"private payload"}`)}

	require.ErrorIs(t, w.enqueueSpoolRecord(context.Background(), entry), errBillingRetryPanic)
	var record map[string]string
	require.NoError(t, json.Unmarshal(logs.Bytes(), &record))
	require.Contains(t, record["msg"], "spool enqueue")
	require.Equal(t, "*errors.errorString", record["panic_type"])
	require.Contains(t, record["stack"], "enqueueSpoolRecord")
	require.LessOrEqual(t, len(record["stack"]), 8<<10)
	require.NotContains(t, logs.String(), "private driver message")
	require.NotContains(t, logs.String(), "private payload")
	require.Equal(t, "ALERT: panic in billing retry spool enqueue: panic in billing retry", w.lastError)
}

type panicOnceClaimQueue struct {
	BillingRetryQueue
	claimed  chan struct{}
	attempts int
}

func (q *panicOnceClaimQueue) Claim(context.Context, string, int, time.Duration) ([]BillingRetryItem, error) {
	q.attempts++
	if q.attempts == 1 {
		panic("driver panic")
	}
	if q.attempts == 2 {
		close(q.claimed)
	}
	return nil, nil
}

func TestBillingRetryWorkerContinuesAfterClaimPanic(t *testing.T) {
	q := &panicOnceClaimQueue{claimed: make(chan struct{})}
	w := &UsageBillingRetryWorker{Queue: q}
	w.Start()
	defer w.Stop()
	select {
	case <-q.claimed:
	case <-time.After(7 * time.Second):
		t.Fatal("worker did not claim again after panic")
	}
}

func TestBillingRetryBufferRetainsPoisonWithoutQuarantine(t *testing.T) {
	q := &spoolFaultQueue{fault: func() error { return &pq.Error{Code: "22P05"} }}
	w := &UsageBillingRetryWorker{Queue: q}
	for _, key := range []string{"bad", "good"} {
		w.buffer = append(w.buffer, bufferedBillingRetry{entry: BillingRetryEntry{RequestID: key, Payload: json.RawMessage(`{}`)}})
	}
	require.Error(t, w.flush(context.Background(), true))
	require.Len(t, q.entries, 1)
	require.Equal(t, "good", q.entries[0].RequestID)
	require.Len(t, w.buffer, 1)
	require.Equal(t, "bad", w.buffer[0].entry.RequestID)
}

func TestBillingRetryInlineFailureUsesNewErrorClass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		class string
		state int
	}{
		{"permanent", &pq.Error{Code: "23505"}, "permanent", BillingRetryDead},
		{"unavailable", driver.ErrBadConn, "unavailable", BillingRetryPending},
		{"unknown", errors.New("unknown"), "unknown", BillingRetryPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &retryQueueStub{}
			r := &retryApplyStub{first: &pq.Error{Code: "40001"}, atomicErr: tc.err}
			w := &UsageBillingRetryWorker{Queue: q, raw: r}
			old := activeBillingRetry.Swap(w)
			t.Cleanup(func() { activeBillingRetry.Store(old) })
			rows := &openAIRecordUsageLogRepoStub{}
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(rows, r, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: tc.name, Model: "gpt-5.1", Usage: OpenAIUsage{InputTokens: 10, OutputTokens: 4}}, User: &User{ID: 1}, Account: &Account{ID: 2}, APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 3, false)})
			require.ErrorIs(t, err, ErrUsageBillingDeferred)
			require.Len(t, r.cmds, 2)
			require.Len(t, q.entries, 1)
			require.Equal(t, tc.class, q.entries[0].Class)
			require.Equal(t, tc.state, q.entries[0].State)
		})
	}
}
