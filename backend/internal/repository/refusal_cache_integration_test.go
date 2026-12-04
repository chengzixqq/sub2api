//go:build integration

package repository

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRefusalCacheLossAndOutage(t *testing.T) {
	for _, kind := range []string{"block", "disable"} {
		t.Run(kind, func(t *testing.T) { testRefusalCacheLossAndOutage(t, kind) })
	}
}

func testRefusalCacheLossAndOutage(t *testing.T, kind string) {
	t.Helper()
	ctx := t.Context()
	client := testEntClient(t)
	u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com"})
	t.Cleanup(func() {
		_, _ = integrationDB.Exec("DELETE FROM refusal_penalties WHERE user_id=$1", u.ID)
		_, _ = integrationDB.Exec("DELETE FROM users WHERE id=$1", u.ID)
	})
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO refusal_penalties(user_id,kind,scope_type,strike_no,starts_at,ends_at) VALUES ($1,$2,'all',1,NOW(),NOW()+interval '5 minutes')`, u.ID, kind)
	require.NoError(t, err)
	r := newRefusalPenaltyRepository(integrationDB)
	c := newRefusalBlockCache(integrationDB, integrationRedis, NewLeaderLockCache(integrationRedis))
	r.cache = c
	key := "risk:blocks:v2:user:" + strconv.FormatInt(u.ID, 10)
	oldKey := "risk:blocks:user:" + strconv.FormatInt(u.ID, 10)
	require.NoError(t, integrationRedis.Set(ctx, "risk:blocks:ready", warmCacheReady, time.Minute).Err())
	require.NoError(t, integrationRedis.Set(ctx, "risk:blocks:generation", "old", time.Minute).Err())
	require.NoError(t, integrationRedis.Set(ctx, oldKey, `{"Generation":"old","Blocks":[]}`, time.Minute).Err())
	t.Cleanup(func() { _ = integrationRedis.Del(ctx, oldKey, "risk:blocks:ready", "risk:blocks:generation").Err() })
	// An old ready marker cannot make the versioned namespace authoritative.
	require.NoError(t, integrationRedis.Del(ctx, c.warm.key, refusalGeneration, key).Err())
	b, err := r.ActiveBlocks(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, b, 1)
	require.Equal(t, kind, b[0].Kind)
	require.Eventually(t, func() bool {
		return integrationRedis.Get(ctx, c.warm.key).Val() == warmCacheReady && integrationRedis.Exists(ctx, key).Val() == 1
	}, 4*time.Second, 20*time.Millisecond)
	ttl := integrationRedis.TTL(ctx, key).Val()
	require.InDelta(t, 300, ttl.Seconds(), 3)
	// A ready cache remains authoritative for a fresh instance even when
	// PostgreSQL is down. Its second read is served by the process cache.
	closedDB, err := sql.Open("postgres", "")
	require.NoError(t, err)
	require.NoError(t, closedDB.Close())
	peerRedis := redis.NewClient(integrationRedis.Options())
	peer := newRefusalPenaltyRepository(closedDB)
	peer.cache = newRefusalBlockCache(closedDB, peerRedis, nil)
	b, err = peer.ActiveBlocks(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, b, 1)
	require.Equal(t, kind, b[0].Kind)
	require.NoError(t, peerRedis.Close())
	b, err = peer.ActiveBlocks(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, b, 1)
	require.Equal(t, kind, b[0].Kind)
	// When both sources fail, the service lets the request through and
	// records the lookup failure without polluting its negative cache.
	peer.cache.local.Flush()
	penaltyService := service.NewRefusalPenaltyService(peer, nil, nil)
	require.True(t, penaltyService.BlockUntil(ctx, &service.APIKey{UserID: u.ID}, "anthropic").IsZero())
	snapshot, err := penaltyService.Metrics(ctx)
	require.Error(t, err)
	require.Equal(t, uint64(1), snapshot.FailOpen)
	// A fresh instance reads through PostgreSQL when Redis is unreachable.
	down := redis.NewClient(integrationRedis.Options())
	require.NoError(t, down.Close())
	r.cache = newRefusalBlockCache(integrationDB, down, nil)
	b, err = r.ActiveBlocks(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, b, 1)
	require.Equal(t, kind, b[0].Kind)
}
