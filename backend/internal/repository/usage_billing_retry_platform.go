package repository

import (
	"context"
	"strconv"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The request receipt outlives a resolved queue item, including a second import of
// the same spool file. The receipt commits with any synchronous quota update.
func (r *billingRetryRepository) FinalizePlatform(ctx context.Context, cmd service.UsageBillingCommand, apply func(context.Context) error) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Client().ExecContext(ctx, `
 INSERT INTO usage_billing_retry_platform_receipts (request_id, api_key_id)
 VALUES ($1, $2)
 ON CONFLICT DO NOTHING`, cmd.RequestID, cmd.APIKeyID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if err := apply(dbent.NewTxContext(ctx, tx)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Remember the Lua result across a retry of the enclosing PostgreSQL transaction.
// After commit, the durable receipt prevents any further Redis increments.
const retryPlatformUsageScript = `
local previous = redis.call("GET", KEYS[3])
if previous then return tonumber(previous) end
local function increment()
` + updateUserPlatformQuotaUsageScript + `
end
local applied = increment()
redis.call("SET", KEYS[3], applied, "EX", ARGV[6])
return applied
`

func (c *billingCache) IncrementRetryPlatformQuota(ctx context.Context, cmd service.UsageBillingCommand, platform string, cost float64, ttl time.Duration, markDirty bool) (bool, error) {
	member := ""
	if markDirty {
		member = userPlatformQuotaDirtyMember(cmd.UserID, platform)
	}
	receipt := "billing:retry:platform:" + strconv.FormatInt(cmd.APIKeyID, 10) + ":" + cmd.RequestID
	n, err := c.rdb.Eval(ctx, retryPlatformUsageScript, []string{userPlatformQuotaCacheKey(cmd.UserID, platform), userPlatformQuotaDirtySetKey(), receipt},
		strconv.FormatFloat(cost, 'f', -1, 64), int(ttl.Seconds()), service.UserPlatformQuotaCacheSchemaV1, member, userPlatformQuotaDirtyTTLSeconds, int((30 * 24 * time.Hour).Seconds())).Int()
	return n == 1, err
}
