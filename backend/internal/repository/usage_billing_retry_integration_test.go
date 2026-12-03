//go:build integration

package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func retryFixtureEntry(t *testing.T, cmd *service.UsageBillingCommand, row *service.UsageLog) service.BillingRetryEntry {
	t.Helper()
	cmd.Normalize()
	payload := service.BillingRetryPayload{Command: *cmd, Log: *row, Post: service.BillingRetryPost{UserID: cmd.UserID, APIKeyID: cmd.APIKeyID, AccountID: cmd.AccountID, ActualCost: row.ActualCost}}
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	return service.BillingRetryEntry{RequestID: cmd.RequestID, APIKeyID: cmd.APIKeyID, UserID: cmd.UserID, AccountID: cmd.AccountID, Fingerprint: cmd.RequestFingerprint, Version: 1, State: service.BillingRetryPending, Class: "unavailable", Payload: data, CreatedAt: time.Now(), ActualCost: row.ActualCost}
}

func TestBillingRetryIntegrationMigrationAndLease(t *testing.T) {
	ctx := context.Background()
	files, err := migrations.FS.ReadDir(".")
	require.NoError(t, err)
	fsys := fstest.MapFS{}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		b, err := migrations.FS.ReadFile(f.Name())
		require.NoError(t, err)
		fsys[f.Name()] = &fstest.MapFile{Data: b}
	}
	fsys["264_x.sql"] = &fstest.MapFile{Data: []byte("SELECT 1")}
	report, err := checkMigrationPreflightFS(ctx, integrationDB, fsys)
	require.NoError(t, err)
	require.True(t, report.Valid())
	require.Equal(t, []string{"264_x.sql"}, report.Pending)
	q := NewBillingRetryQueue(integrationDB, testEntClient(t))
	cmd := &service.UsageBillingCommand{RequestID: uuid.NewString(), BalanceCost: 1}
	entry := retryFixtureEntry(t, cmd, &service.UsageLog{ActualCost: 1})
	entry.Class, entry.LastError = "permanent", "SQLSTATE 23505 duplicate person@example.test"
	inserted, err := q.Enqueue(ctx, entry)
	require.NoError(t, err)
	require.True(t, inserted)
	inserted, err = q.Enqueue(ctx, entry)
	require.NoError(t, err)
	require.False(t, inserted)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE request_id=$1", entry.RequestID)
		require.NoError(t, err)
	})
	stats, err := q.Stats(ctx)
	require.NoError(t, err)
	require.Positive(t, stats.Pending)
	require.GreaterOrEqual(t, stats.PendingUSD, 1.)
	require.Equal(t, "permanent", stats.LastErrorClass)
	require.Equal(t, entry.LastError, stats.LastError)
	listed, err := q.List(ctx, 0, 10, 0)
	require.NoError(t, err)
	require.NotEmpty(t, listed)
	require.Empty(t, listed[0].Payload)

	type claim struct {
		owner string
		rows  []service.BillingRetryItem
		err   error
	}
	start := make(chan struct{})
	ch := make(chan claim, 2)
	for _, owner := range []string{"first", "second"} {
		go func() { <-start; rows, e := q.Claim(ctx, owner, 1, time.Minute); ch <- claim{owner, rows, e} }()
	}
	close(start)
	var id int64
	var prev string
	for range 2 {
		r := <-ch
		require.NoError(t, r.err)
		if len(r.rows) > 0 {
			require.Zero(t, id)
			id = r.rows[0].ID
			prev = r.owner
		}
	}
	require.Positive(t, id)
	require.ErrorIs(t, q.Resolve(ctx, id, false, "tester", "leased"), sql.ErrNoRows)
	_, err = integrationDB.ExecContext(ctx, "UPDATE usage_billing_retry_queue SET available_at=now()-interval '1 second' WHERE id=$1", id)
	require.NoError(t, err)
	rows, err := q.Claim(ctx, "new", 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, id, rows[0].ID)
	require.ErrorIs(t, q.Finish(ctx, id, prev), sql.ErrNoRows)
	item := rows[0]
	item.State = service.BillingRetryDead
	require.NoError(t, q.Reschedule(ctx, item, "new", time.Second))
	require.NoError(t, q.Resolve(ctx, id, false, "tester", "duplicate invoice"))
	var state int
	var actor, note string
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT state,resolved_by,resolution_note FROM usage_billing_retry_queue WHERE id=$1", id).Scan(&state, &actor, &note))
	require.Equal(t, service.BillingRetryDiscarded, state)
	require.Equal(t, "tester", actor)
	require.Equal(t, "duplicate invoice", note)
	require.NoError(t, q.Resolve(ctx, id, true, "tester", ""))
	rows, err = q.Claim(ctx, "final", 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, q.Finish(ctx, id, "final"))
}

func TestBillingRetryIntegrationReplay(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"commit unknown", "deleted user", "deleted subscription", "fingerprint conflict"} {
		t.Run(mode, func(t *testing.T) {
			client := testEntClient(t)
			f := newBatchBillingFixture(t, client, 10)
			t.Cleanup(func() {
				_, err := integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", f.userID)
				require.NoError(t, err)
				_, err = integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE user_id=$1", f.userID)
				require.NoError(t, err)
			})
			step := batchBillingStep{key: 'A', account: 'P', balance: 1.250000005, keyQuota: 1.25, keyRate: 1.25, accountQuota: 2}
			if mode == "deleted subscription" {
				step.balance = 0
				step.subscription = 1.25
			}
			cmd := f.commands(uuid.NewString(), []batchBillingStep{step})[0]
			log := atomicLaneUsageLog(f, cmd)
			log.ActualCost = service.QuantizeUsageBillingAmount(1.250000005)
			log.ProviderCostRecorded = true
			raw, ok := NewUsageBillingRepository(client, integrationDB).(service.UsageBillingWithUsageLogRepository)
			require.True(t, ok)
			entry := retryFixtureEntry(t, cmd, log)
			switch mode {
			case "commit unknown":
				_, err := raw.Apply(ctx, cmd)
				require.NoError(t, err)
			case "fingerprint conflict":
				other := *cmd
				other.RequestFingerprint = "other"
				_, err := raw.Apply(ctx, &other)
				require.NoError(t, err)
			case "deleted user":
				_, err := integrationDB.Exec("UPDATE users SET deleted_at=now() WHERE id=$1", f.userID)
				require.NoError(t, err)
			case "deleted subscription":
				_, err := integrationDB.Exec("UPDATE user_subscriptions SET deleted_at=now() WHERE id=$1", f.subscriptionID)
				require.NoError(t, err)
			}
			q := NewBillingRetryQueue(integrationDB, testEntClient(t))
			inserted, err := q.Enqueue(ctx, entry)
			require.NoError(t, err)
			require.True(t, inserted)
			w := service.NewUsageBillingRetryWorker(q, raw, nil, service.BillingSpoolDirectory(t.TempDir()))
			require.NoError(t, w.ProcessBatch(ctx))
			state := readBatchBillingState(t, ctx, f)
			require.Equal(t, 1, state.dedupRows)
			require.Equal(t, "1.25000000", state.keyAUsed)
			require.Equal(t, "1.25000000", state.keyAUsage5h)
			require.Equal(t, "2", state.pUsed)
			var count int
			var cost float64
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*),coalesce(max(actual_cost),0) FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", cmd.RequestID, cmd.APIKeyID).Scan(&count, &cost))
			if mode == "fingerprint conflict" {
				dead, err := q.List(ctx, 1, 10, 0)
				require.NoError(t, err)
				require.Len(t, dead, 1)
				require.Equal(t, "permanent", dead[0].Class)
				require.Zero(t, count)
				return
			}
			require.Equal(t, 1, count)
			require.Equal(t, log.ActualCost, cost)
			if mode == "commit unknown" {
				require.Equal(t, "8.74999999", state.balance)
			} else {
				require.Equal(t, "10.00000000", state.balance)
				require.Equal(t, "0.0000000000", state.subDaily)
			}
			var pending int
			require.NoError(t, integrationDB.QueryRow("SELECT count(*) FROM usage_billing_retry_queue WHERE request_id=$1", cmd.RequestID).Scan(&pending))
			require.Zero(t, pending)
		})
	}
}

type failingFirstBillingApply struct {
	service.UsageBillingWithUsageLogRepository
	cause error
}

func (r *failingFirstBillingApply) Apply(ctx context.Context, c *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	if r.cause != nil {
		e := r.cause
		r.cause = nil
		return nil, e
	}
	return r.UsageBillingWithUsageLogRepository.Apply(ctx, c)
}

func TestBillingRetryIntegrationGateway(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"serialization", &pq.Error{Code: "40001"}}, {"connection", driver.ErrBadConn}, {"permanent", service.ErrUsageBillingRequestConflict}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := testEntClient(t)
			f := newBatchBillingFixture(t, client, 10)
			t.Cleanup(func() {
				_, err := integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", f.userID)
				require.NoError(t, err)
				_, err = integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE user_id=$1", f.userID)
				require.NoError(t, err)
			})
			raw, ok := NewUsageBillingRepository(client, integrationDB).(service.UsageBillingWithUsageLogRepository)
			require.True(t, ok)
			q := NewBillingRetryQueue(integrationDB, testEntClient(t))
			cache := NewBillingCache(testRedis(t))
			require.NoError(t, cache.SetUserBalance(ctx, f.userID, 10))
			cfg := &config.Config{}
			cfg.Default.RateMultiplier = 1.25
			billingCache := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			defer billingCache.Stop()
			worker := service.NewUsageBillingRetryWorker(q, raw, billingCache, service.BillingSpoolDirectory(t.TempDir()))
			worker.Start()
			defer worker.Stop()
			fail := &failingFirstBillingApply{raw, tc.err}
			gateway := service.NewGatewayService(nil, nil, NewUsageLogRepository(client, integrationDB), fail, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billingCache, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			req := uuid.NewString()
			accountMultiplier := 1.5
			input := &service.RecordUsageInput{Result: &service.ForwardResult{RequestID: req, Model: "claude-sonnet-4", Usage: service.ClaudeUsage{InputTokens: 10000, OutputTokens: 1000}}, User: &service.User{ID: f.userID}, APIKey: &service.APIKey{ID: f.keyA, Quota: 5, RateLimit5h: 5}, APIKeyService: &service.APIKeyService{}, Account: &service.Account{ID: f.accountP, Type: service.AccountTypeAPIKey, Extra: map[string]any{"quota_limit": 6.0}, RateMultiplier: &accountMultiplier}}
			err := gateway.RecordUsage(ctx, input)
			if tc.name == "permanent" {
				require.ErrorIs(t, err, service.ErrUsageBillingDeferred)
				balance, err := cache.GetUserBalance(ctx, f.userID)
				require.NoError(t, err)
				require.Equal(t, 10., balance)
				var state int
				require.NoError(t, integrationDB.QueryRow("SELECT state FROM usage_billing_retry_queue WHERE request_id=$1 AND api_key_id=$2", req, f.keyA).Scan(&state))
				require.Equal(t, service.BillingRetryDead, state)
				return
			}
			if tc.name == "connection" {
				require.ErrorIs(t, err, service.ErrUsageBillingDeferred)
				var n int
				require.NoError(t, integrationDB.QueryRow("SELECT count(*) FROM usage_logs WHERE user_id=$1", f.userID).Scan(&n))
				require.Zero(t, n)
				balance, e := cache.GetUserBalance(ctx, f.userID)
				require.NoError(t, e)
				require.InDelta(t, 9.94375, balance, 1e-8)
				require.NoError(t, worker.ProcessBatch(ctx))
				_, e = cache.GetUserBalance(ctx, f.userID)
				require.ErrorIs(t, e, redis.Nil)
			} else {
				require.NoError(t, err)
			}
			state := readBatchBillingState(t, ctx, f)
			require.Equal(t, "9.94375000", state.balance)
			require.Equal(t, "0.05625000", state.keyAUsed)
			require.Equal(t, "0.05625000", state.keyAUsage5h)
			require.Equal(t, "0.0675", state.pUsed)
			var n int
			var cost float64
			require.NoError(t, integrationDB.QueryRow("SELECT count(*),coalesce(max(actual_cost),0) FROM usage_logs WHERE user_id=$1", f.userID).Scan(&n, &cost))
			require.Equal(t, 1, n)
			require.Equal(t, .05625, cost)
		})
	}
}

func TestBillingRetryIntegrationPlatformReceipt(t *testing.T) {
	t.Run("new debit", func(t *testing.T) { testBillingRetryPlatformReceipt(t, false) })
	t.Run("lost commit acknowledgement", func(t *testing.T) { testBillingRetryPlatformReceipt(t, true) })
}

func testBillingRetryPlatformReceipt(t *testing.T, committed bool) {
	t.Helper()
	ctx := context.Background()
	client := testEntClient(t)
	f := newBatchBillingFixture(t, client, 10)
	q := NewBillingRetryQueue(integrationDB, client)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", f.userID)
		require.NoError(t, err)
		_, err = integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE user_id=$1", f.userID)
		require.NoError(t, err)
	})
	platform := service.PlatformAnthropic
	quotaRepo := NewUserPlatformQuotaRepository(client)
	mustSeedQuotaRow(t, ctx, quotaRepo, f.userID, platform)
	limit := 1000.
	cache := NewBillingCache(testRedis(t))
	require.NoError(t, cache.SetUserPlatformQuotaCache(ctx, f.userID, platform, &service.UserPlatformQuotaCacheEntry{SchemaVersion: 1, DailyLimitUSD: &limit}, time.Hour))
	cfg := &config.Config{}
	cfg.Billing.UserPlatformQuotaCacheTTLSeconds = 3600
	billingCache := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, NewUserPlatformQuotaServiceAdapter(quotaRepo))
	defer billingCache.Stop()
	raw, ok := NewUsageBillingRepository(client, integrationDB).(service.UsageBillingWithUsageLogRepository)
	require.True(t, ok)
	w := service.NewUsageBillingRetryWorker(q, raw, billingCache, service.BillingSpoolDirectory(t.TempDir()))
	cmd := f.commands(uuid.NewString(), []batchBillingStep{{balance: 1}})[0]
	log := atomicLaneUsageLog(f, cmd)
	entry := retryFixtureEntry(t, cmd, log)
	var payload service.BillingRetryPayload
	require.NoError(t, json.Unmarshal(entry.Payload, &payload))
	payload.Post.Platform = platform
	var err error
	entry.Payload, err = json.Marshal(payload)
	require.NoError(t, err)
	// The debit and log committed, but their acknowledgement was lost before
	// any quota update. Replays must recover that counter exactly once.
	if committed {
		_, err = raw.ApplyWithUsageLog(ctx, cmd, log)
		require.NoError(t, err)
	}
	for range 2 {
		inserted, err := q.Enqueue(ctx, entry)
		require.NoError(t, err)
		require.True(t, inserted)
		require.NoError(t, w.ProcessBatch(ctx))
	}
	var amount float64
	require.NoError(t, integrationDB.QueryRow("SELECT daily_usage_usd FROM user_platform_quotas WHERE user_id=$1 AND platform=$2", f.userID, platform).Scan(&amount))
	require.Equal(t, 1., amount)
	cached, ok, err := cache.GetUserPlatformQuotaCache(ctx, f.userID, platform)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1., cached.DailyUsageUSD)
	require.Equal(t, "9.00000000", readBatchBillingState(t, ctx, f).balance)
	// The retention job keeps a receipt while replay can find or repair its log.
	cutoff := time.Now().AddDate(-10, 0, 0)
	_, err = integrationDB.Exec("UPDATE usage_billing_retry_platform_receipts SET created_at=$3 WHERE request_id=$1 AND api_key_id=$2", cmd.RequestID, cmd.APIKeyID, cutoff.Add(-time.Hour))
	require.NoError(t, err)
	agg := &dashboardAggregationRepository{sql: integrationDB}
	require.NoError(t, agg.CleanupUsageBillingDedup(ctx, cutoff))
	countReceipts := func() int {
		var n int
		require.NoError(t, integrationDB.QueryRow("SELECT count(*) FROM usage_billing_retry_platform_receipts WHERE request_id=$1 AND api_key_id=$2", cmd.RequestID, cmd.APIKeyID).Scan(&n))
		return n
	}
	require.Equal(t, 1, countReceipts())
	_, err = integrationDB.Exec("DELETE FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", cmd.RequestID, cmd.APIKeyID)
	require.NoError(t, err)
	require.NoError(t, agg.CleanupUsageBillingDedup(ctx, cutoff))
	require.Equal(t, 1, countReceipts())
	_, err = integrationDB.Exec("UPDATE usage_billing_dedup SET created_at=$3 WHERE request_id=$1 AND api_key_id=$2", cmd.RequestID, cmd.APIKeyID, cutoff.Add(-time.Hour))
	require.NoError(t, err)
	require.NoError(t, agg.CleanupUsageBillingDedup(ctx, cutoff))
	require.Zero(t, countReceipts())
}

func TestBillingRetryMigrationLocks(t *testing.T) {
	data, err := migrations.FS.ReadFile("fork_0001_usage_billing_retry_queue.sql")
	require.NoError(t, err)

	t.Run("in-flight usage writer", func(t *testing.T) {
		writer := testTx(t)
		_, err := writer.Exec("LOCK TABLE usage_logs IN ROW EXCLUSIVE MODE")
		require.NoError(t, err)

		ddl := testTx(t)
		_, err = ddl.Exec("CREATE SCHEMA retry_migration_test; SET LOCAL search_path=retry_migration_test, public")
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, err = ddl.ExecContext(ctx, string(data))
		require.NoError(t, err)
		var timeout string
		require.NoError(t, ddl.QueryRow("SHOW lock_timeout").Scan(&timeout))
		require.Equal(t, "5s", timeout)
	})

	t.Run("conflicting retry queue lock", func(t *testing.T) {
		writer := testTx(t)
		_, err := writer.Exec("LOCK TABLE usage_billing_retry_queue IN ACCESS EXCLUSIVE MODE")
		require.NoError(t, err)
		ddl := testTx(t)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		start := time.Now()
		_, err = ddl.ExecContext(ctx, string(data))
		var pg *pq.Error
		require.ErrorAs(t, err, &pg)
		require.Equal(t, pq.ErrorCode("55P03"), pg.Code)
		t.Logf("conflicting lock returned %s after %v", pg.Code, time.Since(start))
	})
}

func TestBillingRetryIntegrationLockedDebit(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	q := NewBillingRetryQueue(integrationDB, client)
	raw, ok := NewUsageBillingRepository(client, integrationDB).(service.UsageBillingWithUsageLogRepository)
	require.True(t, ok)
	w := service.NewUsageBillingRetryWorker(q, raw, nil, service.BillingSpoolDirectory(t.TempDir()))
	var ids []int64
	for range 2 {
		f := newBatchBillingFixture(t, client, 10)
		ids = append(ids, f.userID)
		t.Cleanup(func() {
			_, err := integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", f.userID)
			require.NoError(t, err)
			_, err = integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE user_id=$1", f.userID)
			require.NoError(t, err)
		})
		cmd := f.commands(uuid.NewString(), []batchBillingStep{{balance: 1}})[0]
		_, err := q.Enqueue(ctx, retryFixtureEntry(t, cmd, atomicLaneUsageLog(f, cmd)))
		require.NoError(t, err)
	}

	lock := testTx(t)
	_, err := lock.Exec("SELECT id FROM users WHERE id=$1 FOR UPDATE", ids[0])
	require.NoError(t, err)
	batchCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.ProcessBatch(batchCtx) }()
	require.Eventually(t, func() bool {
		var balance float64
		return integrationDB.QueryRow("SELECT balance FROM users WHERE id=$1", ids[1]).Scan(&balance) == nil && balance == 9
	}, 4*time.Second, 20*time.Millisecond)
	require.NoError(t, <-done)
	var released bool
	require.NoError(t, integrationDB.QueryRow(`
		SELECT state=0 AND attempts=1 AND claimed_by IS NULL AND available_at > now()
		FROM usage_billing_retry_queue WHERE user_id=$1`, ids[0]).Scan(&released))
	require.True(t, released)
	require.NoError(t, lock.Rollback())
	_, err = integrationDB.Exec("UPDATE usage_billing_retry_queue SET available_at=now() WHERE user_id=$1", ids[0])
	require.NoError(t, err)
	require.NoError(t, w.ProcessBatch(ctx))
	var balance float64
	require.NoError(t, integrationDB.QueryRow("SELECT balance FROM users WHERE id=$1", ids[0]).Scan(&balance))
	require.EqualValues(t, 9, balance)
}

func TestBillingRetryIntegrationSpoolRejectsJSONBNul(t *testing.T) {
	q := NewBillingRetryQueue(integrationDB, testEntClient(t))
	dir := t.TempDir()
	w := service.NewUsageBillingRetryWorker(q, nil, nil, service.BillingSpoolDirectory(dir))
	bad := service.BillingRetryEntry{RequestID: uuid.NewString(), State: service.BillingRetryDead, Payload: json.RawMessage(`{"text":"\u0000"}`), CreatedAt: time.Now()}
	good := bad
	good.RequestID, good.Payload = uuid.NewString(), json.RawMessage(`{}`)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE request_id IN ($1,$2)", bad.RequestID, good.RequestID)
		require.NoError(t, err)
	})
	path := filepath.Join(dir, "billing-spool", "interrupted.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	enc := json.NewEncoder(f)
	require.NoError(t, enc.Encode(bad))
	require.NoError(t, enc.Encode(good))
	require.NoError(t, f.Close())
	w.Start()
	defer w.Stop()
	require.Eventually(t, func() bool {
		var n int
		return integrationDB.QueryRow("SELECT count(*) FROM usage_billing_retry_queue WHERE request_id=$1", good.RequestID).Scan(&n) == nil && n == 1
	}, 5*time.Second, 20*time.Millisecond)
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.invalid"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Contains(t, string(data), bad.RequestID)
	require.NotContains(t, string(data), good.RequestID)
	health, err := w.Health(context.Background())
	require.NoError(t, err)
	require.Contains(t, health.LastError, "SQLSTATE 22P05")
	require.Equal(t, 1, health.SpoolInvalidFiles)
}

func TestBillingRetryIntegrationSpoolRetriesSchemaDrift(t *testing.T) {
	ctx := context.Background()
	q := NewBillingRetryQueue(integrationDB, testEntClient(t))
	entry := service.BillingRetryEntry{RequestID: uuid.NewString(), State: service.BillingRetryDead, Payload: json.RawMessage(`{}`), CreatedAt: time.Now()}
	t.Cleanup(func() {
		_, err := integrationDB.Exec("ALTER TABLE usage_billing_retry_queue DROP COLUMN IF EXISTS test_required")
		require.NoError(t, err)
		_, err = integrationDB.Exec("DELETE FROM usage_billing_retry_queue WHERE request_id=$1", entry.RequestID)
		require.NoError(t, err)
	})
	_, err := integrationDB.Exec("ALTER TABLE usage_billing_retry_queue ADD COLUMN test_required integer NOT NULL DEFAULT 1")
	require.NoError(t, err)
	_, err = integrationDB.Exec("ALTER TABLE usage_billing_retry_queue ALTER COLUMN test_required DROP DEFAULT")
	require.NoError(t, err)
	_, err = q.Enqueue(ctx, entry)
	var pg *pq.Error
	require.ErrorAs(t, err, &pg)
	require.Equal(t, pq.ErrorCode("23502"), pg.Code)

	dir := t.TempDir()
	w := service.NewUsageBillingRetryWorker(q, nil, nil, service.BillingSpoolDirectory(dir))
	path := filepath.Join(dir, "billing-spool", "interrupted.jsonl")
	data, err := json.Marshal(entry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(data, '\n'), 0600))
	w.Start()
	defer w.Stop()
	require.Eventually(t, func() bool {
		health, err := w.Health(ctx)
		return err == nil && health.LastError == "billing spool flush failed: SQLSTATE 23502"
	}, 5*time.Second, 20*time.Millisecond)
	health, err := w.Health(ctx)
	require.NoError(t, err)
	require.Zero(t, health.SpoolInvalidFiles)
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	retained, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Contains(t, string(retained), entry.RequestID)

	_, err = integrationDB.Exec("ALTER TABLE usage_billing_retry_queue DROP COLUMN test_required")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var count int
		return integrationDB.QueryRow("SELECT count(*) FROM usage_billing_retry_queue WHERE request_id=$1", entry.RequestID).Scan(&count) == nil && count == 1
	}, 5*time.Second, 20*time.Millisecond)
}
