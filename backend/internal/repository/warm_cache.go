package repository

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	warmCacheReady            = "ready"
	warmCacheBackfillInterval = 10 * time.Minute
)

var errWarmCacheInterrupted = errors.New("cache rebuild superseded")

var renewWarmCache = redis.NewScript(`
	if redis.call('GET', KEYS[1]) ~= ARGV[1] then
		return ''
	end
	if redis.call('PTTL', KEYS[1]) <= tonumber(ARGV[2]) / 2 then
		redis.call('PEXPIRE', KEYS[1], ARGV[2])
	end
	if redis.call('EXISTS', KEYS[2]) == 0 then
		return 'backfill'
	end
	return ARGV[1]
`)

var publishWarmCache = redis.NewScript(`
	if redis.call('GET', KEYS[1]) ~= ARGV[1] then
		return 0
	end
	redis.call('SET', KEYS[2], '1', 'PX', ARGV[4])
	redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
	return 1
`)

type warmCache struct {
	rdb       *redis.Client
	key       string
	lease     time.Duration
	dirty     atomic.Uint64
	repaired  atomic.Uint64
	running   atomic.Bool
	nextRetry atomic.Int64
}

// marker queues the readiness read alongside the data reads.
func (w *warmCache) marker(ctx context.Context, pipe redis.Pipeliner) *redis.StringCmd {
	return pipe.Get(ctx, w.key)
}

// readWarmCache treats a miss as authoritative only when the cache is ready.
// Cold cache values can still carry restrictions during rebuild or rollout.
func readWarmCache[T any](w *warmCache, cached T, marker *redis.StringCmd, cacheErr error, load func() (T, error), merge func(T, T) T, rebuild func(context.Context) error) (T, error) {
	state, err := marker.Result()
	if cacheErr == nil && err == nil && state == warmCacheReady && w.dirty.Load() == w.repaired.Load() {
		return cached, nil
	}
	if cacheErr != nil || (err != nil && !errors.Is(err, redis.Nil)) {
		// A reconnect can recover a Redis snapshot that still has a marker.
		repaired := w.repaired.Load()
		w.dirty.CompareAndSwap(repaired, repaired+1)
	}
	w.requestRebuild(rebuild)
	durable, err := load()
	if err == nil && cacheErr == nil {
		durable = merge(durable, cached)
	}
	return durable, err
}

func (w *warmCache) invalidate(ctx context.Context) {
	// Keep bypassing this cache locally if Redis cannot clear the shared marker.
	w.dirty.Add(1)
	if err := w.rdb.Del(ctx, w.key).Err(); err != nil {
		slog.Warn("Failed to invalidate cache readiness", "key", w.key, "error", err)
	}
}

func (w *warmCache) requestRebuild(rebuild func(context.Context) error) {
	if time.Now().UnixNano() < w.nextRetry.Load() || !w.running.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer w.running.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := rebuild(ctx); err != nil && !errors.Is(err, errWarmCacheInterrupted) {
			slog.Warn("Cache rebuild failed", "key", w.key, "error", err)
		}
		w.nextRetry.Store(time.Now().Add(time.Second).UnixNano())
	}()
}

// rebuild is called with the leader lock held. A healthy cache is backfilled
// in place on a Redis-tracked schedule shared by successive leaders. A rebuild
// ticket fences cold or dirty publication against concurrent invalidation.
func (w *warmCache) rebuild(ctx context.Context, populate func(context.Context, redis.Pipeliner) error) error {
	backfilledKey := w.key + ":backfilled"
	keys := []string{w.key, backfilledKey}
	dirty := w.dirty.Load()
	if dirty == w.repaired.Load() {
		state, err := renewWarmCache.Run(ctx, w.rdb, keys, warmCacheReady, w.lease.Milliseconds()).Text()
		if err != nil {
			w.dirty.CompareAndSwap(dirty, dirty+1)
			return err
		}
		switch state {
		case warmCacheReady:
			return nil
		case "backfill":
			if err := populate(ctx, w.rdb.Pipeline()); err != nil {
				return err
			}
			return w.rdb.Set(ctx, backfilledKey, "1", warmCacheBackfillInterval).Err()
		}
	}

	ticket := uuid.NewString()
	if err := w.rdb.Set(ctx, w.key, ticket, time.Minute).Err(); err != nil {
		return err
	}
	if err := populate(ctx, w.rdb.Pipeline()); err != nil {
		return err
	}
	published, err := publishWarmCache.Run(ctx, w.rdb, keys, ticket, warmCacheReady, w.lease.Milliseconds(), warmCacheBackfillInterval.Milliseconds()).Bool()
	if err != nil {
		return err
	}
	if !published {
		return errWarmCacheInterrupted
	}
	w.repaired.Store(dirty)
	return nil
}
