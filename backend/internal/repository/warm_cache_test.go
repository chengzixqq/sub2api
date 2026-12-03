package repository

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestWarmCacheReadySkipsDurableLookup(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := &warmCache{rdb: rdb, key: "test:ready", lease: time.Minute}
	require.NoError(t, cache.rebuild(ctx, func(context.Context, redis.Pipeliner) error {
		return nil
	}))

	pipe := rdb.TxPipeline()
	marker := cache.marker(ctx, pipe)
	revocation := pipe.Get(ctx, "test:missing")
	_, err := pipe.Exec(ctx)
	require.ErrorIs(t, err, redis.Nil)

	dbReads := 0
	revoked, err := readWarmCache(cache, revocation.Val() == "revoked", marker, nil, func() (bool, error) {
		dbReads++
		return true, nil
	}, func(a, b bool) bool { return a || b }, func(context.Context) error { return nil })
	require.NoError(t, err)
	require.False(t, revoked)
	require.Zero(t, dbReads)
}

func TestWarmCacheFlushDuringRebuildPreventsReadyMarker(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := &warmCache{rdb: rdb, key: "test:ready", lease: time.Minute}

	err := cache.rebuild(ctx, func(ctx context.Context, pipe redis.Pipeliner) error {
		pipe.Set(ctx, "test:revoked", "1", time.Minute)
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		return rdb.FlushDB(ctx).Err()
	})
	require.ErrorIs(t, err, errWarmCacheInterrupted)
	require.ErrorIs(t, rdb.Get(ctx, cache.key).Err(), redis.Nil)
}

func TestWarmCacheRenewsAcrossCyclesWithoutRebuildingOrQuerying(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	cache := &warmCache{rdb: rdb, key: "test:ready", lease: time.Minute}
	populations, dbReads := 0, 0
	populate := func(context.Context, redis.Pipeliner) error {
		populations++
		return nil
	}
	require.NoError(t, cache.rebuild(ctx, populate))
	server.FastForward(20 * time.Second)
	require.NoError(t, cache.rebuild(ctx, populate))
	require.Equal(t, 40*time.Second, server.TTL(cache.key))

	for range 4 {
		server.FastForward(35 * time.Second)
		require.NoError(t, cache.rebuild(ctx, populate))
		require.Equal(t, time.Minute, server.TTL(cache.key))
		pipe := rdb.TxPipeline()
		marker := cache.marker(ctx, pipe)
		_, err := pipe.Exec(ctx)
		require.NoError(t, err)
		_, err = readWarmCache(cache, false, marker, nil, func() (bool, error) {
			dbReads++
			return true, nil
		}, func(a, b bool) bool { return a || b }, func(context.Context) error { return nil })
		require.NoError(t, err)
	}
	require.Equal(t, 1, populations)
	require.Zero(t, dbReads)

	server.FastForward(time.Minute + time.Second)
	require.NoError(t, cache.rebuild(ctx, populate))
	require.Equal(t, 2, populations)
}

func TestWarmCacheBackfillsInPlaceAcrossLeaders(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	cache := &warmCache{rdb: rdb, key: "test:ready", lease: time.Minute}
	other := &warmCache{rdb: rdb, key: cache.key, lease: cache.lease}
	const dataKey = "test:revoked"
	dbReads := 0
	read := func() bool {
		pipe := rdb.TxPipeline()
		marker := other.marker(ctx, pipe)
		revocation := pipe.Get(ctx, dataKey)
		if _, err := pipe.Exec(ctx); err != nil {
			require.ErrorIs(t, err, redis.Nil)
		}
		revoked, err := readWarmCache(other, revocation.Val() == "1", marker, nil, func() (bool, error) {
			dbReads++
			return true, nil
		}, func(a, b bool) bool { return a || b }, func(context.Context) error { return nil })
		require.NoError(t, err)
		return revoked
	}
	populations := 0
	populate := func(ctx context.Context, pipe redis.Pipeliner) error {
		populations++
		if populations == 2 {
			require.Equal(t, warmCacheReady, rdb.Get(ctx, cache.key).Val())
			require.False(t, read())
			require.Zero(t, dbReads)
		}
		pipe.Set(ctx, dataKey, "1", time.Hour)
		_, err := pipe.Exec(ctx)
		return err
	}
	require.NoError(t, cache.rebuild(ctx, populate))
	require.NoError(t, rdb.Del(ctx, dataKey).Err())
	leaders := [...]*warmCache{cache, other}
	for i := range 39 {
		server.FastForward(15 * time.Second)
		require.NoError(t, leaders[i%len(leaders)].rebuild(ctx, populate))
	}
	require.Equal(t, 1, populations)
	server.FastForward(15 * time.Second)
	require.NoError(t, other.rebuild(ctx, populate))
	require.Equal(t, 2, populations)
	require.True(t, read())
	require.Zero(t, dbReads)
	server.FastForward(15 * time.Second)
	require.NoError(t, cache.rebuild(ctx, populate))
	require.Equal(t, 2, populations)
}

func TestWarmCacheRenewErrorMarksCacheDirty(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	cache := &warmCache{rdb: rdb, key: "test:ready", lease: time.Minute}
	require.NoError(t, rdb.LPush(ctx, cache.key, "wrong type").Err())
	require.Error(t, cache.rebuild(ctx, func(context.Context, redis.Pipeliner) error {
		t.Fatal("failed renewal must stop this maintenance cycle")
		return nil
	}))

	// Redis may come back with a previously healthy marker.
	require.NoError(t, rdb.Set(ctx, cache.key, warmCacheReady, time.Minute).Err())
	pipe := rdb.TxPipeline()
	marker := cache.marker(ctx, pipe)
	_, err := pipe.Exec(ctx)
	require.NoError(t, err)
	revoked, err := readWarmCache(cache, false, marker, nil, func() (bool, error) {
		return true, nil
	}, func(a, b bool) bool { return a || b }, func(context.Context) error { return nil })
	require.NoError(t, err)
	require.True(t, revoked)
}
