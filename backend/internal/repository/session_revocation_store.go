package repository

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const (
	sessionRevocationWarmKey = "auth:revocations:ready"
	// Missing renewals make reads fall back to Postgres.
	sessionRevocationWarmLease = time.Minute
)

type sessionRevocationStore struct {
	rdb   *redis.Client
	db    *sql.DB
	locks service.LeaderLockCache
	warm  warmCache
}

var _ service.SessionRevocationStore = (*sessionRevocationStore)(nil)

// ProvideSessionRevocationStore wires durable revocations and hourly expiry.
func ProvideSessionRevocationStore(db *sql.DB, rdb *redis.Client, locks service.LeaderLockCache, timingWheel *service.TimingWheelService) service.SessionRevocationStore {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if config, err := rdb.ConfigGet(ctx, "maxmemory-policy").Result(); err == nil {
		if policy := config["maxmemory-policy"]; policy != "" && policy != "noeviction" {
			slog.Warn("Redis eviction policy can evict session revocations", "maxmemory-policy", policy)
		}
	}
	store := newSessionRevocationStore(db, rdb, locks)
	timingWheel.ScheduleRecurring("auth:revocations:maintain", sessionRevocationWarmLease/4, func() {
		store.warm.requestRebuild(store.rebuild)
	})
	timingWheel.ScheduleRecurring("auth:revocations:cleanup", time.Hour, store.cleanup)
	return store
}

func newSessionRevocationStore(db *sql.DB, rdb *redis.Client, locks service.LeaderLockCache) *sessionRevocationStore {
	return &sessionRevocationStore{
		rdb:   rdb,
		db:    db,
		locks: locks,
		warm:  warmCache{rdb: rdb, key: sessionRevocationWarmKey, lease: sessionRevocationWarmLease},
	}
}

func (s *sessionRevocationStore) RevokeSession(ctx context.Context, sid string, userID int64, ttl time.Duration) error {
	requestedExpiry := time.Now().Add(ttl)
	var expiry time.Time
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO auth_session_revocations (session_id, user_id, expires_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (session_id) DO UPDATE SET
			expires_at = GREATEST(auth_session_revocations.expires_at, EXCLUDED.expires_at)
		RETURNING expires_at`, sid, userID, requestedExpiry).Scan(&expiry)
	if err != nil {
		expiry = requestedExpiry
	}
	s.cacheWrite(ctx, revokedSessionKey(sid), "1", 0, expiry)
	return err
}

func (s *sessionRevocationStore) SetUserTokensValidAfter(ctx context.Context, userID int64, at time.Time, except string, ttl time.Duration) error {
	requestedExpiry := time.Now().Add(ttl)
	var ms int64
	var savedExcept string
	var expiry time.Time
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO auth_user_token_cutoffs (user_id, valid_after_ms, except_session_id, expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id) DO UPDATE SET
			valid_after_ms = GREATEST(auth_user_token_cutoffs.valid_after_ms, EXCLUDED.valid_after_ms),
			except_session_id = CASE
				WHEN auth_user_token_cutoffs.valid_after_ms > EXCLUDED.valid_after_ms THEN auth_user_token_cutoffs.except_session_id
				WHEN auth_user_token_cutoffs.valid_after_ms = EXCLUDED.valid_after_ms
					AND auth_user_token_cutoffs.except_session_id <> EXCLUDED.except_session_id THEN ''
				ELSE EXCLUDED.except_session_id
			END,
			expires_at = GREATEST(auth_user_token_cutoffs.expires_at, EXCLUDED.expires_at)
		RETURNING valid_after_ms, except_session_id, expires_at`, userID, at.UnixMilli(), except, requestedExpiry).Scan(&ms, &savedExcept, &expiry)
	if err != nil {
		ms, savedExcept, expiry = at.UnixMilli(), except, requestedExpiry
	}
	s.cacheWrite(ctx, userTokensValidAfterKey(userID), encodeUserTokenCutoff(ms, savedExcept), ms, expiry)
	return err
}

// Redis updates may arrive in a different order from Postgres commits. Keep
// the greatest cutoff (ties with different exceptions revoke all), and never
// shorten a revocation's lifetime. The same merge preserves pre-upgrade keys.
var mergeRevocationScript = redis.NewScript(`
	local key, value, cutoff, expiry = KEYS[1], ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3])
	local old = redis.call('GET', key)
	if old then
		if cutoff > 0 then
			local oldCutoff = tonumber(string.match(old, '^%d+'))
			if oldCutoff and oldCutoff > cutoff then
				value = old
			elseif oldCutoff == cutoff and old ~= value then
				value = ARGV[2]
			end
		end
		expiry = math.max(expiry, redis.call('PEXPIRETIME', key))
	end
	return redis.call('SET', key, value, 'PXAT', expiry)
`)

func (s *sessionRevocationStore) cacheWrite(ctx context.Context, key, value string, cutoff int64, expiry time.Time) {
	// Give Redis its own deadline even if the database write timed out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := mergeRevocationScript.Run(ctx, s.rdb, []string{key}, value, cutoff, expiry.UnixMilli()).Err(); err != nil {
		slog.Warn("Failed to cache session revocation", "error", err)
		invalidateCtx, cancelInvalidate := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancelInvalidate()
		s.warm.invalidate(invalidateCtx)
		s.warm.requestRebuild(s.rebuild)
	}
}

func (s *sessionRevocationStore) GetSessionRevocation(ctx context.Context, sid string, userID int64) (service.SessionRevocation, error) {
	pipe := s.rdb.TxPipeline()
	marker := s.warm.marker(ctx, pipe)
	cached, cacheErr := readSessionRevocation(ctx, pipe, sid, userID)
	return readWarmCache(&s.warm, cached, marker, cacheErr, func() (service.SessionRevocation, error) {
		recordRevocationFallback(marker, cacheErr)
		return s.getDurable(ctx, sid, userID)
	}, mergeSessionRevocations, s.rebuild)
}

func (s *sessionRevocationStore) getDurable(ctx context.Context, sid string, userID int64) (service.SessionRevocation, error) {
	var rev service.SessionRevocation
	var ms sql.NullInt64
	var except sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM auth_session_revocations
			WHERE session_id = $1 AND expires_at > NOW()
		), c.valid_after_ms, c.except_session_id
		FROM (SELECT 1) AS token
		LEFT JOIN auth_user_token_cutoffs c ON c.user_id = $2 AND c.expires_at > NOW()`, sid, userID).
		Scan(&rev.Revoked, &ms, &except)
	if ms.Valid {
		rev.ValidAfter = time.UnixMilli(ms.Int64)
		rev.ExceptSessionID = except.String
	}
	return rev, err
}

func mergeSessionRevocations(durable, cached service.SessionRevocation) service.SessionRevocation {
	durable.Revoked = durable.Revoked || cached.Revoked
	if cached.ValidAfter.After(durable.ValidAfter) {
		durable.ValidAfter = cached.ValidAfter
		durable.ExceptSessionID = cached.ExceptSessionID
	} else if cached.ValidAfter.Equal(durable.ValidAfter) && cached.ExceptSessionID != durable.ExceptSessionID {
		durable.ExceptSessionID = ""
	}
	return durable
}

func (s *sessionRevocationStore) rebuild(ctx context.Context) error {
	return service.RunCacheLeaderJob(ctx, s.locks, s.db, sessionRevocationWarmKey, func() error {
		return s.warm.rebuild(ctx, s.populate)
	})
}

func (s *sessionRevocationStore) populate(ctx context.Context, pipe redis.Pipeliner) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT session_id, 0, 0, '', expires_at
		FROM auth_session_revocations WHERE expires_at > NOW()
		UNION ALL
		SELECT '', user_id, valid_after_ms, except_session_id, expires_at
		FROM auth_user_token_cutoffs WHERE expires_at > NOW()`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sid, except string
		var userID, ms int64
		var expiry time.Time
		if err := rows.Scan(&sid, &userID, &ms, &except, &expiry); err != nil {
			return err
		}
		key, value := revokedSessionKey(sid), "1"
		if sid == "" {
			key, value = userTokensValidAfterKey(userID), encodeUserTokenCutoff(ms, except)
		}
		mergeRevocationScript.Eval(ctx, pipe, []string{key}, value, ms, expiry.UnixMilli())
		if pipe.Len() == 500 {
			if _, err := pipe.Exec(ctx); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = pipe.Exec(ctx)
	return err
}

func (s *sessionRevocationStore) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := service.RunCacheLeaderJob(ctx, s.locks, s.db, "auth:revocations:cleanup", func() error {
		return s.deleteExpired(ctx)
	})
	if err != nil {
		slog.Warn("Session revocation cleanup failed", "error", err)
	}
}

func (s *sessionRevocationStore) deleteExpired(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		WITH expired_sessions AS (
			DELETE FROM auth_session_revocations WHERE expires_at <= NOW()
		)
		DELETE FROM auth_user_token_cutoffs WHERE expires_at <= NOW()`)
	return err
}
