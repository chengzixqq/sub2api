package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type spoolFileCount struct {
	info    os.FileInfo
	records int64
}
type spoolRecordInventory struct {
	mu    sync.Mutex
	files map[string]spoolFileCount
}

type billingSpoolStats struct {
	bytes        int64
	records      int64
	invalidFiles int
}

// Count physical JSONL records, including quarantined records and claims.
// Cache unchanged files. Reading and cancellation never hold the spool's
// writer/importer lock, and a large or malformed line needs no large buffer.
func (s *billingSpool) recordStats(ctx context.Context) (billingSpoolStats, error) {
	inv := &s.inventory
	inv.mu.Lock()
	defer inv.mu.Unlock()
	var stats billingSpoolStats
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return stats, err
	}
	next := make(map[string]spoolFileCount)
	for _, entry := range files {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		name := entry.Name()
		if !entry.Type().IsRegular() || name == ".lock" {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return stats, err
		}
		base, _, _ := strings.Cut(name, ".replaying-")
		invalid := strings.HasSuffix(name, ".invalid")
		if strings.HasSuffix(base, ".jsonl") || invalid {
			item, ok := inv.files[name]
			if !ok || !os.SameFile(item.info, info) || item.info.Size() != info.Size() || !item.info.ModTime().Equal(info.ModTime()) {
				item, err = readSpoolCount(ctx, filepath.Join(s.dir, name))
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return stats, err
				}
			}
			next[name] = item
			info = item.info
			stats.records += item.records
			if invalid {
				stats.invalidFiles++
			}
		}
		stats.bytes += info.Size()
	}
	inv.files = next
	return stats, nil
}

func readSpoolCount(ctx context.Context, path string) (spoolFileCount, error) {
	f, err := os.Open(path)
	if err != nil {
		return spoolFileCount{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return spoolFileCount{}, err
	}
	item := spoolFileCount{info: info}
	reader := io.LimitReader(f, info.Size())
	var buf [32 << 10]byte
	var last byte
	for {
		if err := ctx.Err(); err != nil {
			return spoolFileCount{}, err
		}
		n, err := reader.Read(buf[:])
		if n > 0 {
			item.records += int64(bytes.Count(buf[:n], []byte{'\n'}))
			last = buf[n-1]
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return spoolFileCount{}, err
		}
	}
	if info.Size() > 0 && last != '\n' {
		item.records++
	}
	return item, nil
}

// Read local inventory before waiting on the database. The existing retry
// health API combines source errors, while collectors can omit only failed
// sources and still report a growing spool during a database outage.
func (w *UsageBillingRetryWorker) readHealth(ctx context.Context) (BillingRetryHealth, error, error) {
	var spool billingSpoolStats
	var spoolErr error
	if w.spool != nil {
		spool, spoolErr = w.spool.recordStats(ctx)
	}
	h, queueErr := w.Queue.Stats(ctx)
	h.SpoolBytes, h.SpoolInvalidFiles, h.SpoolRecords = spool.bytes, spool.invalidFiles, spool.records
	w.mu.Lock()
	h.BufferLen = len(w.buffer)
	if w.lastError != "" {
		h.LastError = w.lastError
		h.LastErrorClass = w.lastErrorClass
	}
	w.mu.Unlock()
	return h, queueErr, spoolErr
}
