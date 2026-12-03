package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	miniserver "github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestSessionRevocationProviderWarnsOnRedisEviction(t *testing.T) {
	for _, policy := range []string{"allkeys-lru", "noeviction", "config-denied"} {
		t.Run(policy, func(t *testing.T) {
			server := miniredis.RunT(t)
			require.NoError(t, server.Server().Register("CONFIG", func(c *miniserver.Peer, _ string, args []string) {
				if policy == "config-denied" || len(args) != 2 || args[0] != "get" || args[1] != "maxmemory-policy" {
					c.WriteError("ERR CONFIG GET denied")
					return
				}
				c.WriteStrings([]string{"maxmemory-policy", policy})
			}))
			rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
			t.Cleanup(func() { require.NoError(t, rdb.Close()) })
			wheel, err := service.NewTimingWheelService()
			require.NoError(t, err)
			t.Cleanup(wheel.Stop)

			var logs bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			defer slog.SetDefault(previousLogger)
			ProvideSessionRevocationStore(nil, rdb, nil, wheel)
			if policy == "allkeys-lru" {
				require.Contains(t, logs.String(), "maxmemory-policy=allkeys-lru")
			} else {
				require.Empty(t, logs.String())
			}
		})
	}
}

func TestSessionRevocation_DatabaseOutageStillDeletesRefreshSessions(t *testing.T) {
	for _, mode := range []string{"all", "others", "single", "replay", "binding-mismatch", "unindexed-refresh"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			server := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
			t.Cleanup(func() { require.NoError(t, rdb.Close()) })
			db, err := sql.Open("postgres", "")
			require.NoError(t, err)
			require.NoError(t, db.Close())
			store := newSessionRevocationStore(db, rdb, NewLeaderLockCache(rdb))
			require.NoError(t, rdb.Set(ctx, sessionRevocationWarmKey, warmCacheReady, time.Minute).Err())
			user := &service.User{ID: 7, Role: service.RoleAdmin, Status: service.StatusActive}
			cfg := &config.Config{JWT: config.JWTConfig{Secret: "session-outage-test-secret", ExpireHour: 1, RefreshTokenExpireDays: 1}}
			refresh := NewRefreshTokenCache(rdb)
			var settings *service.SettingService
			loginCtx := ctx
			if mode == "binding-mismatch" {
				settings = service.NewSettingService(bindingSettingRepo{values: map[string]string{
					service.SettingKeySessionBindingEnabled: "true",
				}}, cfg)
				loginCtx = bindingCtx("198.51.100.1", "", nil)
			}
			auth := service.ProvideAuthService(nil, rotationUserRepo{user: user}, nil, refresh,
				cfg, settings, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, store)
			pair, err := auth.GenerateTokenPair(loginCtx, user, "")
			require.NoError(t, err)
			claims, err := auth.ValidateToken(pair.AccessToken)
			require.NoError(t, err)
			token := pair.RefreshToken

			switch mode {
			case "all", "others":
				kept, err := auth.GenerateTokenPair(ctx, user, "")
				require.NoError(t, err)
				keptClaims, err := auth.ValidateToken(kept.AccessToken)
				require.NoError(t, err)
				time.Sleep(2 * time.Millisecond)
				if mode == "all" {
					require.ErrorIs(t, auth.RevokeAllUserTokens(ctx, user.ID), service.ErrServiceUnavailable)
					require.ErrorIs(t, auth.CheckAccessTokenRevocation(ctx, keptClaims), service.ErrTokenRevoked)
					hashes, err := refresh.GetUserTokenHashes(ctx, user.ID)
					require.NoError(t, err)
					require.Empty(t, hashes)
				} else {
					require.ErrorIs(t, auth.RevokeOtherUserSessions(ctx, user.ID, keptClaims.SessionID), service.ErrServiceUnavailable)
					require.NoError(t, auth.CheckAccessTokenRevocation(ctx, keptClaims))
					_, err = auth.RefreshTokenPair(ctx, kept.RefreshToken)
					require.NoError(t, err)
				}
				cutoff, err := store.GetSessionRevocation(ctx, "", user.ID)
				require.NoError(t, err)
				require.False(t, cutoff.ValidAfter.IsZero())
			case "single":
				require.ErrorIs(t, auth.RevokeUserSession(ctx, user.ID, claims.SessionID), service.ErrServiceUnavailable)
			case "replay":
				next, err := auth.RefreshTokenPair(ctx, token)
				require.NoError(t, err)
				latest, err := auth.RefreshTokenPair(ctx, next.RefreshToken)
				require.NoError(t, err)
				_, err = auth.RefreshTokenPair(ctx, token)
				require.ErrorIs(t, err, service.ErrServiceUnavailable)
				token = latest.RefreshToken
			case "binding-mismatch":
				require.NotEmpty(t, claims.BindingHash)
				_, err := auth.RefreshTokenPair(bindingCtx("203.0.113.1", "", nil), token)
				require.ErrorIs(t, err, service.ErrServiceUnavailable)
			case "unindexed-refresh":
				require.NoError(t, rdb.Del(ctx, tokenFamilyKey(claims.SessionID)).Err())
				require.ErrorIs(t, auth.RevokeRefreshToken(ctx, token), service.ErrServiceUnavailable)
			}

			require.ErrorIs(t, auth.CheckAccessTokenRevocation(ctx, claims), service.ErrTokenRevoked)
			// Assert deletion separately from durable/Redis access revocation.
			require.False(t, server.Exists(refreshTokenKey(fmt.Sprintf("%x", sha256.Sum256([]byte(token))))))
		})
	}
}

func TestSessionRevocationFallbackMetrics(t *testing.T) {
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	s := newSessionRevocationStore(db, rdb, NewLeaderLockCache(rdb))
	s.warm.nextRetry.Store(time.Now().Add(time.Hour).UnixNano())
	check := func(source string) {
		t.Helper()
		before := revocationFallbacks[source].Value()
		mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"revoked", "after", "except"}).AddRow(true, nil, nil))
		rev, err := s.GetSessionRevocation(t.Context(), "sid", 42)
		require.NoError(t, err)
		require.True(t, rev.Revoked)
		require.Equal(t, before+1, revocationFallbacks[source].Value())
	}
	check("marker_missing")
	require.NoError(t, rdb.Set(t.Context(), sessionRevocationWarmKey, "building", time.Minute).Err())
	check("rebuilding")
	require.NoError(t, rdb.Set(t.Context(), sessionRevocationWarmKey, warmCacheReady, time.Minute).Err())
	s.warm.dirty.Add(1)
	check("dirty")
	s.warm.repaired.Store(s.warm.dirty.Load())
	before := revocationFallbacks["dirty"].Value()
	rev, err := s.GetSessionRevocation(t.Context(), "sid", 42)
	require.NoError(t, err)
	require.False(t, rev.Revoked)
	require.Equal(t, before, revocationFallbacks["dirty"].Value())
	require.NoError(t, rdb.LPush(t.Context(), revokedSessionKey("sid"), "bad value").Err())
	check("redis_error")
	require.NoError(t, mock.ExpectationsWereMet())
}
