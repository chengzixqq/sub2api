package service

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const maxBillingSpoolBytes = 256 << 20

// The import accounted for every line but saved a failed enqueue for the next tick.
var errBillingSpoolDeferred = errors.New("billing spool record retained for retry")

type billingSpool struct {
	inventory             spoolRecordInventory
	dir, instance, active string
	lock                  *flock.Flock
	mu                    sync.Mutex
	dirty                 atomic.Bool
}

func newBillingSpool(dir, instance string) (*billingSpool, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &billingSpool{dir: dir, instance: instance, active: filepath.Join(dir, instance+".jsonl"), lock: flock.New(filepath.Join(dir, ".lock"), flock.SetPermissions(0600))}
	if err := s.locked(func() error { return nil }); err != nil {
		return nil, err
	}
	return s, nil
}

// Serialize the shared byte budget, opening active paths, and ownership changes.
// Database I/O never holds the lock. A writer opens its active path anew after a rename.
func (s *billingSpool) locked(fn func() error) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lock.Lock(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.lock.Unlock()) }()
	return fn()
}

func (s *billingSpool) stats() (int64, int, error) {
	var size int64
	var invalidFiles int
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, 0, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || entry.Name() == ".lock" {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		size += info.Size()
		if strings.HasSuffix(entry.Name(), ".invalid") {
			invalidFiles++
		}
	}
	return size, invalidFiles, nil
}

func (s *billingSpool) append(entry BillingRetryEntry) error {
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	return s.locked(func() error {
		size, _, err := s.stats()
		if err != nil {
			return err
		}
		if size+int64(len(line)) > maxBillingSpoolBytes {
			return errors.New("billing spool byte limit reached")
		}
		f, err := os.OpenFile(s.active, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		n, err := f.Write(line)
		if err != nil && n > 0 {
			if info, e := f.Stat(); e == nil {
				err = errors.Join(err, f.Truncate(info.Size()-int64(n)))
			}
		}
		s.dirty.Store(true)
		return errors.Join(err, f.Close())
	})
}

func syncBillingFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (s *billingSpool) sync() error {
	if !s.dirty.Load() {
		return nil
	}
	return s.locked(func() error {
		if !s.dirty.Load() {
			return nil
		}
		err := syncBillingFile(s.active)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		} // The claimant synced it before rename.
		if err == nil {
			s.dirty.Store(false)
		}
		return err
	})
}

func (s *billingSpool) claim(path string) (string, error) {
	var claimed string
	err := s.locked(func() error {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		base, _, replaying := strings.Cut(filepath.Base(path), ".replaying-")
		if strings.HasSuffix(info.Name(), ".invalid") || !strings.HasSuffix(base, ".jsonl") || replaying && time.Since(info.ModTime()) <= 10*time.Minute {
			return nil
		}
		if err := syncBillingFile(path); err != nil {
			return err
		}
		now := time.Now()
		if err := os.Chtimes(path, now, now); err != nil {
			return err
		}
		dest := filepath.Join(s.dir, uuid.NewString()+".jsonl.replaying-"+s.instance)
		if err := os.Rename(path, dest); err != nil {
			return err
		}
		claimed = dest
		return nil
	})
	return claimed, err
}

// Use a stable filename so retrying a partially imported file cannot fill the
// shared budget with copies of the same line. Publish only synced files.
func (s *billingSpool) retainLine(line []byte, suffix string) error {
	if s == nil {
		return errors.New("billing spool directory unavailable")
	}
	dest := filepath.Join(s.dir, fmt.Sprintf("%s-%x%s", s.instance, sha256.Sum256(line), suffix))
	return s.locked(func() error {
		if _, err := os.Stat(dest); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		size, _, err := s.stats()
		if err != nil {
			return err
		}
		if size+int64(len(line)) > maxBillingSpoolBytes {
			return errors.New("billing spool byte limit reached")
		}
		f, err := os.CreateTemp(s.dir, ".retaining-*")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(f.Name()) }()
		_, err = f.Write(line)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return err
		}
		return os.Rename(f.Name(), dest)
	})
}

func (w *UsageBillingRetryWorker) enqueueSpoolRecord(ctx context.Context, entry BillingRetryEntry) (err error) {
	defer func() {
		if err != nil {
			err = retryDeliveryError{err}
		}
	}()
	defer w.recoverPanic("spool enqueue", &err)
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = w.insertRetry(writeCtx, entry)
	return err
}

type retryDeliveryError struct{ error }

func (e retryDeliveryError) Unwrap() error { return e.error }

// A failed import may join a queue error with a spool read, rename or
// close error. Only delivery failures can be satisfied by a successful spill.
func onlyRetryDeliveryErrors(err error) bool {
	switch e := err.(type) {
	case retryDeliveryError:
		return true
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			if !onlyRetryDeliveryErrors(cause) {
				return false
			}
		}
		return true
	default:
		return err == errBillingSpoolDeferred
	}
}

// Other integrity errors can reflect schema drift, so keep those records retryable.
func isBillingEnqueuePoison(err error) bool {
	var pg *pq.Error
	return errors.As(err, &pg) && len(pg.Code) == 5 && (pg.Code.Class() == "22" || pg.Code == "23514")
}

func (w *UsageBillingRetryWorker) importFile(ctx context.Context, path string) (err error) {
	s := w.spool
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	var retainErr error
	deferred := false
	retainInvalid := false
	defer func() {
		err = errors.Join(err, retainErr, f.Close())
		switch {
		case err != nil:
			// A distinct filename preserves newer appends.
			dest := filepath.Join(s.dir, s.instance+"-"+uuid.NewString()+".jsonl")
			err = errors.Join(err, os.Rename(path, dest))
		case retainInvalid:
			// Keep the original if a separate quarantine copy did not fit.
			err = os.Rename(path, path+".invalid")
		default:
			err = os.Remove(path)
		}
		// Back off even when the panic record was durably split into its own file.
		if err == nil && deferred {
			err = errBillingSpoolDeferred
		}
	}()
	// Recover before cleanup decides whether the claimed input can be deleted.
	defer w.recoverPanic("spool import", &err)
	r := bufio.NewReader(f)
	lastTouch := time.Now()
	for {
		line, e := r.ReadBytes('\n')
		if len(line) == 0 && e == io.EOF {
			return nil
		}
		if e != nil && e != io.EOF {
			return e
		}
		var entry BillingRetryEntry
		if time.Since(lastTouch) > time.Minute {
			lastTouch = time.Now()
			if e := os.Chtimes(path, lastTouch, lastTouch); e != nil {
				return e
			}
		}
		e = json.Unmarshal(line, &entry)
		if e == nil && len(entry.Payload) == 0 {
			e = errors.New("missing billing spool payload")
		}
		if e == nil {
			e = w.enqueueSpoolRecord(ctx, entry)
			switch {
			case e == nil:
				continue
			case errors.Is(e, errBillingRetryPanic):
				deferred = true
				if saveErr := s.retainLine(line, ".jsonl"); saveErr != nil {
					// Keep the full input if we cannot durably split the failed line.
					retainErr = saveErr
				}
				continue
			case !isBillingEnqueuePoison(e):
				return e
			}
		}
		w.report("ALERT: invalid billing spool record", e)
		if !retainInvalid {
			if e := s.retainLine(line, ".invalid"); e != nil {
				w.report("ALERT: retaining original billing spool for inspection", e)
				retainInvalid = true
			}
		}
	}
}

func (w *UsageBillingRetryWorker) flush(ctx context.Context, all bool) error {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	return w.flushLocked(ctx, all)
}

func (w *UsageBillingRetryWorker) flushLocked(ctx context.Context, all bool) (err error) {
	defer w.recoverPanic("flush", &err)
	w.mu.Lock()
	count := len(w.buffer)
	w.mu.Unlock()
	spoolErr := w.importSpool(ctx, all)
	importFailed := spoolErr != nil && !errors.Is(spoolErr, errBillingSpoolDeferred)
	var bufferErr error
	for i := 0; i < count; i++ {
		w.mu.Lock()
		head := w.buffer[0]
		w.mu.Unlock()
		keep := false
		// The memory copy also covers a directory becoming unreadable after append.
		if !head.onDisk || importFailed {
			err := w.enqueueSpoolRecord(ctx, head.entry)
			if isBillingEnqueuePoison(err) {
				w.report("ALERT: invalid buffered billing retry", err)
				var line []byte
				line, err = json.Marshal(head.entry)
				if err == nil {
					err = w.spool.retainLine(append(line, '\n'), ".invalid")
				}
				if err != nil {
					w.report("ALERT: retaining invalid billing retry in memory", err)
				}
			} else if err != nil && !errors.Is(err, errBillingRetryPanic) {
				return errors.Join(spoolErr, bufferErr, err)
			}
			if err != nil {
				keep = true
				bufferErr = err
			}
		}
		w.mu.Lock()
		w.buffer[0] = bufferedBillingRetry{}
		w.buffer = w.buffer[1:]
		if keep {
			w.buffer = append(w.buffer, head)
		}
		w.mu.Unlock()
	}
	return errors.Join(spoolErr, bufferErr)
}

func (w *UsageBillingRetryWorker) importSpool(ctx context.Context, all bool) error {
	var retryErr error
	if w.spool != nil {
		files, err := os.ReadDir(w.spool.dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			if !all && !strings.HasPrefix(file.Name(), w.instance) {
				continue
			}
			claimed, err := w.spool.claim(filepath.Join(w.spool.dir, file.Name()))
			if err != nil {
				return err
			}
			if claimed != "" {
				if err := w.importFile(ctx, claimed); errors.Is(err, errBillingSpoolDeferred) {
					retryErr = err
				} else if err != nil {
					return err
				}
			}
		}
	}
	return retryErr
}

func (w *UsageBillingRetryWorker) flushLoop(ctx context.Context) {
	defer w.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	delay := time.Second
	var lastScan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			all := time.Since(lastScan) >= time.Minute
			if all {
				lastScan = time.Now()
			}
			if err := w.flush(ctx, all); err != nil {
				if ctx.Err() == nil {
					w.report("billing spool flush failed", err)
				}
				timer.Reset(delay)
				delay = min(2*delay, 30*time.Second)
			} else {
				delay = time.Second
				timer.Reset(delay)
			}
		}
	}
}

func (w *UsageBillingRetryWorker) syncLoop(ctx context.Context) {
	defer w.wg.Done()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.syncSpool(); err != nil {
				w.report("ALERT: sync billing spool failed", err)
			}
		}
	}
}

func (w *UsageBillingRetryWorker) syncSpool() (err error) {
	defer w.recoverPanic("spool sync", &err)
	return w.spool.sync()
}
