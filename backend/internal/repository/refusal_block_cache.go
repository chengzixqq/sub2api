package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	cache "github.com/patrickmn/go-cache"
	"github.com/redis/go-redis/v9"
)

const refusalGeneration = "risk:blocks:v2:generation"

type refusalBlockCache struct {
	db    *sql.DB
	rdb   *redis.Client
	locks service.LeaderLockCache
	warm  warmCache
	local *cache.Cache
}

func newRefusalBlockCache(db *sql.DB, rdb *redis.Client, locks service.LeaderLockCache) *refusalBlockCache {
	return &refusalBlockCache{db: db, rdb: rdb, locks: locks, warm: warmCache{rdb: rdb, key: "risk:blocks:v2:ready", lease: time.Minute}, local: cache.New(5*time.Second, time.Minute)}
}

func ProvideRefusalPenaltyStore(db *sql.DB, rdb *redis.Client, locks service.LeaderLockCache, wheel *service.TimingWheelService, auth service.APIKeyAuthCacheInvalidator) service.RefusalPenaltyStore {
	r := newRefusalPenaltyRepository(db)
	r.cache = newRefusalBlockCache(db, rdb, locks)
	r.auth = auth
	wheel.ScheduleRecurring("risk:blocks:v2:warm", 15*time.Second, func() { r.cache.warm.requestRebuild(r.cache.rebuild) })
	wheel.ScheduleRecurring("risk:disables:recover", time.Minute, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err := service.RunCacheLeaderJob(ctx, locks, db, "risk:disables:recover", func() error { return r.recoverExpired(ctx) }); err != nil {
			slog.Warn("Recover expired refusal disables", "error", err)
		}
	})
	return r
}

func loadRefusalBlocks(ctx context.Context, db sqlExecutor, user int64) ([]service.RefusalBlock, error) {
	rows, err := db.QueryContext(ctx, `SELECT kind,scope_type,scope_id,COALESCE(scope_platform,''),ends_at FROM refusal_penalties
 WHERE user_id=$1 AND kind IN ('block','disable') AND lifted_at IS NULL AND overridden_at IS NULL AND ends_at>NOW() ORDER BY ends_at`, user)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var blocks []service.RefusalBlock
	for rows.Next() {
		var b service.RefusalBlock
		if err = rows.Scan(&b.Kind, &b.ScopeType, &b.ScopeID, &b.Platform, &b.EndsAt); err != nil {
			return nil, err
		}
		blocks = append(blocks, b)
	}
	return blocks, rows.Err()
}

type refusalCachedBlocks struct {
	Generation string
	Blocks     []service.RefusalBlock
}

func (r *refusalPenaltyRepository) ActiveBlocks(ctx context.Context, user int64) ([]service.RefusalBlock, error) {
	c := r.cache
	if c == nil {
		return loadRefusalBlocks(ctx, r.db, user)
	}
	key := "risk:blocks:v2:user:" + strconv.FormatInt(user, 10)
	if v, ok := c.local.Get(key); ok {
		if blocks, ok := v.([]service.RefusalBlock); ok {
			return blocks, nil
		}
	}
	pipe := c.rdb.TxPipeline()
	marker := c.warm.marker(ctx, pipe)
	gen := pipe.Get(ctx, refusalGeneration)
	data := pipe.Get(ctx, key)
	_, err := pipe.Exec(ctx)
	if errors.Is(err, redis.Nil) {
		err = nil
	}
	var cached refusalCachedBlocks
	if data.Err() == nil && err == nil {
		err = json.Unmarshal([]byte(data.Val()), &cached)
	}
	if data.Err() != nil && !errors.Is(data.Err(), redis.Nil) {
		err = data.Err()
	}
	if gen.Err() != nil {
		err = gen.Err()
	}
	if cached.Generation != gen.Val() {
		cached.Blocks = nil
	}
	blocks, err := readWarmCache(&c.warm, cached.Blocks, marker, err, func() ([]service.RefusalBlock, error) { return loadRefusalBlocks(ctx, r.db, user) }, func(durable, _ []service.RefusalBlock) []service.RefusalBlock { return durable }, c.rebuild)
	if err == nil {
		c.local.SetDefault(key, blocks)
	}
	return blocks, err
}

func (c *refusalBlockCache) changed(ctx context.Context, user int64) {
	c.local.Delete("risk:blocks:v2:user:" + strconv.FormatInt(user, 10))
	if err := c.refresh(ctx, user); err != nil {
		slog.Warn("Publish refusal block cache", "error", err)
		c.warm.invalidate(ctx)
		c.warm.requestRebuild(c.rebuild)
	}
}

// Rebuilds change generation before loading durable rows. A concurrent
// refresher from the old generation must never replace the new snapshot.
var publishRefusalBlocks = redis.NewScript(`
 if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
 if ARGV[2] == '' then return redis.call('DEL', KEYS[2]) end
 return redis.call('SET', KEYS[2], ARGV[2], 'PXAT', ARGV[3])
`)

// Hold a shared user lock while publishing the committed snapshot. Concurrent
// lifts, observations and rebuilds cannot publish pre-mutation data afterward.
func (c *refusalBlockCache) refresh(ctx context.Context, user int64) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SELECT id FROM users WHERE id=$1 FOR SHARE", user); err != nil {
		return err
	}
	gen, err := c.rdb.Get(ctx, refusalGeneration).Result()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	if err != nil {
		return err
	}
	blocks, err := loadRefusalBlocks(ctx, tx, user)
	if err != nil {
		return err
	}
	key := "risk:blocks:v2:user:" + strconv.FormatInt(user, 10)
	var raw []byte
	var expiry int64
	if len(blocks) > 0 {
		raw, err = json.Marshal(refusalCachedBlocks{gen, blocks})
		if err != nil {
			return err
		}
		expiry = blocks[len(blocks)-1].EndsAt.UnixMilli()
	}
	return publishRefusalBlocks.Run(ctx, c.rdb, []string{refusalGeneration, key}, gen, string(raw), expiry).Err()
}

func (c *refusalBlockCache) rebuild(ctx context.Context) error {
	return service.RunCacheLeaderJob(ctx, c.locks, c.db, "risk:blocks:v2:rebuild", func() error {
		return c.warm.rebuild(ctx, func(ctx context.Context, _ redis.Pipeliner) error {
			if err := c.rdb.Set(ctx, refusalGeneration, uuid.NewString(), 0).Err(); err != nil {
				return err
			}
			rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT user_id FROM refusal_penalties WHERE kind IN ('block','disable') AND lifted_at IS NULL AND overridden_at IS NULL AND ends_at>NOW()`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			var users []int64
			for rows.Next() {
				var id int64
				if err = rows.Scan(&id); err != nil {
					return err
				}
				users = append(users, id)
			}
			if err = rows.Err(); err != nil {
				return err
			}
			for _, u := range users {
				if err = c.refresh(ctx, u); err != nil {
					return fmt.Errorf("rebuild refusal blocks: %w", err)
				}
			}
			return nil
		})
	})
}
