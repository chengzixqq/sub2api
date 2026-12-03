//go:build integration

package repository

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newRevocationIntegrationAuth(t *testing.T, store *sessionRevocationStore, refresh *redis.Client) (*service.AuthService, *service.User) {
	t.Helper()
	user := &service.User{ID: time.Now().UnixNano(), Role: service.RoleAdmin, Status: service.StatusActive}
	cfg := &config.Config{JWT: config.JWTConfig{
		Secret: "session-revocation-test-secret", AccessTokenExpireMinutes: 60, RefreshTokenExpireDays: 1,
	}}
	svc := service.ProvideAuthService(nil, rotationUserRepo{user: user}, nil, NewRefreshTokenCache(refresh),
		cfg, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, store)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM auth_session_revocations WHERE user_id = $1", user.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(), "DELETE FROM auth_user_token_cutoffs WHERE user_id = $1", user.ID)
		require.NoError(t, err)
		require.NoError(t, integrationRedis.Del(context.Background(), userTokensValidAfterKey(user.ID)).Err())
	})
	return svc, user
}

func TestDurableSessionRevocation_WritersPersistBeforeCache(t *testing.T) {
	ctx := context.Background()
	cache := testRedis(t)
	down := redis.NewClient(integrationRedis.Options())
	require.NoError(t, down.Close())
	store := newSessionRevocationStore(integrationDB, down, NewLeaderLockCache(down))
	svc, user := newRevocationIntegrationAuth(t, store, cache)

	assertSession := func(token string) {
		t.Helper()
		claims, err := svc.ValidateToken(token)
		require.NoError(t, err)
		var userID int64
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT user_id FROM auth_session_revocations WHERE session_id = $1 AND expires_at > NOW()", claims.SessionID).Scan(&userID))
		require.Equal(t, user.ID, userID)
		require.ErrorIs(t, svc.CheckAccessTokenRevocation(ctx, claims), service.ErrTokenRevoked)
	}
	assertCutoff := func(except string) {
		t.Helper()
		var gotExcept string
		var cutoff int64
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT valid_after_ms, except_session_id FROM auth_user_token_cutoffs WHERE user_id = $1 AND expires_at > NOW()", user.ID).Scan(&cutoff, &gotExcept))
		require.Greater(t, cutoff, int64(0))
		require.Equal(t, except, gotExcept)
	}

	token, err := svc.GenerateToken(ctx, user)
	require.NoError(t, err)
	require.NoError(t, svc.RevokeAccessToken(ctx, token))
	assertSession(token)

	logout, err := svc.GenerateTokenPair(ctx, user, "")
	require.NoError(t, err)
	require.NoError(t, svc.RevokeRefreshToken(ctx, logout.RefreshToken))
	assertSession(logout.AccessToken)

	old, err := svc.GenerateTokenPair(ctx, user, "")
	require.NoError(t, err)
	keep, err := svc.GenerateTokenPair(ctx, user, "")
	require.NoError(t, err)
	kept, err := svc.ValidateToken(keep.AccessToken)
	require.NoError(t, err)
	require.NoError(t, svc.RevokeOtherUserSessions(ctx, user.ID, kept.SessionID))
	assertCutoff(kept.SessionID)
	assertSession(old.AccessToken)
	require.NoError(t, svc.CheckAccessTokenRevocation(ctx, kept))

	time.Sleep(2 * time.Millisecond)
	require.NoError(t, svc.RevokeAllUserTokens(ctx, user.ID))
	assertCutoff("")
	require.ErrorIs(t, svc.CheckAccessTokenRevocation(ctx, kept), service.ErrTokenRevoked)
	// Fresh logins should be strictly newer than the cutoff.
	time.Sleep(2 * time.Millisecond)
	first, err := svc.GenerateTokenPair(ctx, user, "")
	require.NoError(t, err)
	next, err := svc.RefreshTokenPair(ctx, first.RefreshToken)
	require.NoError(t, err)
	_, err = svc.RefreshTokenPair(ctx, first.RefreshToken)
	require.ErrorIs(t, err, service.ErrRefreshTokenReused)
	assertSession(next.AccessToken)
}

func TestDurableSessionRevocation_ColdCacheAndStoreOutages(t *testing.T) {
	ctx := context.Background()
	// Only remove the keys used by this test. The harness can run against
	// a developer's dedicated test database alongside unrelated Redis keys.
	rdb := integrationRedis
	store := newSessionRevocationStore(integrationDB, rdb, NewLeaderLockCache(rdb))
	svc, user := newRevocationIntegrationAuth(t, store, testRedis(t))
	token, err := svc.GenerateToken(ctx, user)
	require.NoError(t, err)
	claims, err := svc.ValidateToken(token)
	require.NoError(t, err)
	key := revokedSessionKey(claims.SessionID)
	t.Cleanup(func() { require.NoError(t, rdb.Del(ctx, key, sessionRevocationWarmKey).Err()) })
	require.NoError(t, svc.RevokeAccessToken(ctx, token))
	require.NoError(t, rdb.Del(ctx, key, sessionRevocationWarmKey).Err())

	// The first request sees a miss and must reject the token from Postgres.
	require.ErrorIs(t, svc.CheckAccessTokenRevocation(ctx, claims), service.ErrTokenRevoked)
	require.Eventually(t, func() bool {
		return rdb.Get(ctx, sessionRevocationWarmKey).Val() == warmCacheReady && rdb.Get(ctx, key).Val() == "1" && !store.warm.running.Load()
	}, 5*time.Second, 10*time.Millisecond)

	// A closed SQL connection guarantees any fallback query would fail.
	deadDB, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	require.NoError(t, deadDB.Close())
	cacheOnly := newSessionRevocationStore(deadDB, rdb, NewLeaderLockCache(rdb))
	cachedAuth, _ := newRevocationIntegrationAuth(t, cacheOnly, testRedis(t))
	require.ErrorIs(t, cachedAuth.CheckAccessTokenRevocation(ctx, claims), service.ErrTokenRevoked)
	fresh := *claims
	fresh.SessionID = uuid.NewString()
	require.NoError(t, cachedAuth.CheckAccessTokenRevocation(ctx, &fresh))

	down := redis.NewClient(rdb.Options())
	require.NoError(t, down.Close())
	dbOnly := newSessionRevocationStore(integrationDB, down, NewLeaderLockCache(down))
	durableAuth, _ := newRevocationIntegrationAuth(t, dbOnly, testRedis(t))
	require.ErrorIs(t, durableAuth.CheckAccessTokenRevocation(ctx, claims), service.ErrTokenRevoked)
	noStore := newSessionRevocationStore(deadDB, down, NewLeaderLockCache(down))
	unavailableAuth, _ := newRevocationIntegrationAuth(t, noStore, testRedis(t))
	require.ErrorIs(t, unavailableAuth.CheckAccessTokenRevocation(ctx, claims), service.ErrServiceUnavailable)

	// A failed DB write is still reported after revoking in Redis.
	require.ErrorIs(t, cachedAuth.RevokeAccessToken(ctx, token), service.ErrServiceUnavailable)
	require.Error(t, cacheOnly.RevokeSession(ctx, fresh.SessionID, user.ID, time.Hour))
	t.Cleanup(func() { require.NoError(t, rdb.Del(ctx, revokedSessionKey(fresh.SessionID)).Err()) })
	require.ErrorIs(t, cachedAuth.CheckAccessTokenRevocation(ctx, &fresh), service.ErrTokenRevoked)
}

func TestDurableSessionRevocation_RenewsWarmMarkerWithoutDatabase(t *testing.T) {
	ctx := context.Background()
	rdb := integrationRedis
	store := newSessionRevocationStore(integrationDB, rdb, NewLeaderLockCache(rdb))
	require.NoError(t, rdb.Del(ctx, sessionRevocationWarmKey).Err())
	t.Cleanup(func() { require.NoError(t, rdb.Del(ctx, sessionRevocationWarmKey).Err()) })
	require.NoError(t, store.rebuild(ctx))

	deadDB, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	require.NoError(t, deadDB.Close())
	cacheOnly := newSessionRevocationStore(deadDB, rdb, NewLeaderLockCache(rdb))
	for range 3 {
		require.NoError(t, rdb.PExpire(ctx, sessionRevocationWarmKey, 25*time.Second).Err())
		require.NoError(t, cacheOnly.rebuild(ctx))
		ttl, err := rdb.PTTL(ctx, sessionRevocationWarmKey).Result()
		require.NoError(t, err)
		require.Greater(t, ttl, 55*time.Second)

		rev, err := cacheOnly.GetSessionRevocation(ctx, uuid.NewString(), 0)
		require.NoError(t, err)
		require.False(t, rev.Revoked)
		require.True(t, rev.ValidAfter.IsZero())
	}
}

func TestDurableSessionRevocation_BackfillRestoresMissingKeys(t *testing.T) {
	ctx := context.Background()
	rdb := integrationRedis
	store := newSessionRevocationStore(integrationDB, rdb, NewLeaderLockCache(rdb))
	svc, user := newRevocationIntegrationAuth(t, store, testRedis(t))
	generateClaims := func() *service.JWTClaims {
		t.Helper()
		token, err := svc.GenerateToken(ctx, user)
		require.NoError(t, err)
		claims, err := svc.ValidateToken(token)
		require.NoError(t, err)
		return claims
	}
	revoked, cutOff := generateClaims(), generateClaims()
	revokedKey, cutoffKey := revokedSessionKey(revoked.SessionID), userTokensValidAfterKey(user.ID)
	cacheOnlyKey := revokedSessionKey(uuid.NewString())
	backfillKey := sessionRevocationWarmKey + ":backfilled"
	t.Cleanup(func() {
		require.NoError(t, rdb.Del(ctx, sessionRevocationWarmKey, backfillKey, revokedKey, cutoffKey, cacheOnlyKey).Err())
	})
	require.NoError(t, rdb.Del(ctx, sessionRevocationWarmKey).Err())
	require.NoError(t, store.RevokeSession(ctx, revoked.SessionID, user.ID, time.Hour))
	require.NoError(t, store.SetUserTokensValidAfter(ctx, user.ID, time.UnixMilli(cutOff.IssuedAtMs+1), revoked.SessionID, time.Hour))
	require.NoError(t, store.rebuild(ctx))
	require.NoError(t, rdb.Set(ctx, cacheOnlyKey, "1", time.Hour).Err())
	require.NoError(t, rdb.Del(ctx, revokedKey, cutoffKey).Err())
	require.Equal(t, warmCacheReady, rdb.Get(ctx, sessionRevocationWarmKey).Val())
	require.NoError(t, rdb.PExpireAt(ctx, backfillKey, time.Now().Add(-time.Second)).Err())

	require.NoError(t, store.rebuild(ctx))
	require.Equal(t, warmCacheReady, rdb.Get(ctx, sessionRevocationWarmKey).Val())
	require.Equal(t, "1", rdb.Get(ctx, cacheOnlyKey).Val())
	require.ErrorIs(t, svc.CheckAccessTokenRevocation(ctx, revoked), service.ErrTokenRevoked)
	require.ErrorIs(t, svc.CheckAccessTokenRevocation(ctx, cutOff), service.ErrTokenRevoked)
}

type revocationRedisOutage struct{ down atomic.Bool }

func (h *revocationRedisOutage) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *revocationRedisOutage) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.down.Load() {
			return errors.New("test Redis outage")
		}
		return next(ctx, cmd)
	}
}
func (h *revocationRedisOutage) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.down.Load() {
			return errors.New("test Redis outage")
		}
		return next(ctx, cmds)
	}
}

func TestDurableSessionRevocation_WarmCacheRecoversAfterMissedWrite(t *testing.T) {
	ctx := context.Background()
	rdb := redis.NewClient(integrationRedis.Options())
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	outage := &revocationRedisOutage{}
	rdb.AddHook(outage)
	store := newSessionRevocationStore(integrationDB, rdb, NewLeaderLockCache(rdb))
	svc, user := newRevocationIntegrationAuth(t, store, testRedis(t))
	token, err := svc.GenerateToken(ctx, user)
	require.NoError(t, err)
	claims, err := svc.ValidateToken(token)
	require.NoError(t, err)
	key := revokedSessionKey(claims.SessionID)
	t.Cleanup(func() { require.NoError(t, rdb.Del(ctx, key, sessionRevocationWarmKey).Err()) })
	require.NoError(t, rdb.Set(ctx, sessionRevocationWarmKey, warmCacheReady, time.Minute).Err())
	outage.down.Store(true)
	require.NoError(t, svc.RevokeAccessToken(ctx, token))
	outage.down.Store(false)
	require.ErrorIs(t, svc.CheckAccessTokenRevocation(ctx, claims), service.ErrTokenRevoked)
	require.Eventually(t, func() bool {
		err := svc.CheckAccessTokenRevocation(ctx, claims)
		return errors.Is(err, service.ErrTokenRevoked) && rdb.Get(ctx, key).Val() == "1" &&
			rdb.Get(ctx, sessionRevocationWarmKey).Val() == warmCacheReady && !store.warm.running.Load()
	}, 5*time.Second, 10*time.Millisecond)
}

func TestDurableSessionRevocation_RefreshDeniedAfterFailedRedisDeletion(t *testing.T) {
	ctx := context.Background()
	refresh := testRedis(t)
	outage := &revocationRedisOutage{}
	refresh.AddHook(outage)
	store := newSessionRevocationStore(integrationDB, integrationRedis, NewLeaderLockCache(integrationRedis))
	svc, user := newRevocationIntegrationAuth(t, store, refresh)

	pair, err := svc.GenerateTokenPair(ctx, user, "")
	require.NoError(t, err)
	time.Sleep(2 * time.Millisecond)
	outage.down.Store(true)
	err = svc.RevokeAllUserTokens(ctx, user.ID)
	outage.down.Store(false)
	require.NoError(t, err)

	_, err = svc.RefreshTokenPair(ctx, pair.RefreshToken)
	require.ErrorIs(t, err, service.ErrRefreshTokenInvalid)
}

func TestDurableSessionRevocation_CleanupPreservesActiveRecords(t *testing.T) {
	ctx := context.Background()
	store := newSessionRevocationStore(integrationDB, integrationRedis, NewLeaderLockCache(integrationRedis))
	userID := time.Now().UnixNano()
	expiredSid, activeSid := uuid.NewString(), uuid.NewString()
	_, err := integrationDB.ExecContext(ctx, `
		INSERT INTO auth_session_revocations (session_id, user_id, expires_at)
		VALUES ($1, $3, NOW() - INTERVAL '1 second'), ($2, $3, NOW() + INTERVAL '1 hour')`, expiredSid, activeSid, userID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `
		INSERT INTO auth_user_token_cutoffs (user_id, valid_after_ms, expires_at)
		VALUES ($1, 1, NOW() - INTERVAL '1 second'), ($2, 1, NOW() + INTERVAL '1 hour')`, userID, userID+1)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, "DELETE FROM auth_session_revocations WHERE user_id = $1", userID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(ctx, "DELETE FROM auth_user_token_cutoffs WHERE user_id IN ($1, $2)", userID, userID+1)
		require.NoError(t, err)
	})

	require.NoError(t, store.deleteExpired(ctx))
	var activeSessions, activeCutoffs int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_session_revocations WHERE user_id = $1", userID).Scan(&activeSessions))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_user_token_cutoffs WHERE user_id IN ($1, $2)", userID, userID+1).Scan(&activeCutoffs))
	require.Equal(t, 1, activeSessions)
	require.Equal(t, 1, activeCutoffs)
	rev, err := store.getDurable(ctx, activeSid, userID+1)
	require.NoError(t, err)
	require.True(t, rev.Revoked)
	require.False(t, rev.ValidAfter.IsZero())
}
