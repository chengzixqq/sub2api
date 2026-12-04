//go:build integration

package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRefusalEventRequestKeyUniqueness(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "refusal-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-refusal-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_events WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id = $1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id = $1", user.ID)
	})
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO refusal_events (user_id, api_key_id, request_id) VALUES ($1, $2, 'same-request')`, user.ID, key.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO refusal_events (user_id, api_key_id, request_id) VALUES ($1, $2, 'same-request')`, user.ID, key.ID)
	require.Error(t, err)
}

func TestRefusalObserveConcurrentInstancesCountOnce(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "refusal-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-refusal-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_user_state WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_penalties WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_events WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id = $1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id = $1", user.ID)
	})
	first := newRefusalPenaltyRepository(integrationDB)
	second := newRefusalPenaltyRepository(integrationDB)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			repo := first
			if i%2 == 0 {
				repo = second
			}
			errs <- repo.Observe(ctx, service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, RequestID: fmt.Sprintf("request-%d", i), Category: "cyber", ScopeType: "all"}, service.DefaultRefusalPenaltyConfig())
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var events, counted, penalties int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE counted) FROM refusal_events WHERE user_id = $1`, user.ID).Scan(&events, &counted))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM refusal_penalties WHERE user_id = $1`, user.ID).Scan(&penalties))
	require.Equal(t, 20, events)
	require.Equal(t, 1, counted)
	require.Equal(t, 1, penalties)
}

func TestRefusalObserveCountsSlidingWindow(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "refusal-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-refusal-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_user_state WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_penalties WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_events WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id = $1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id = $1", user.ID)
	})
	repo := newRefusalPenaltyRepository(integrationDB)
	cfg := service.DefaultRefusalPenaltyConfig()
	for _, requestID := range []string{"first", "second"} {
		require.NoError(t, repo.Observe(ctx, service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, RequestID: requestID, Category: "cyber", ScopeType: "all"}, cfg))
		_, err := integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-INTERVAL '1 minute' WHERE user_id=$1`, user.ID)
		require.NoError(t, err)
	}
	_, err := integrationDB.ExecContext(ctx, `UPDATE refusal_events SET created_at=NOW()-INTERVAL '25 hours' WHERE user_id=$1 AND request_id='first'`, user.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_user_state SET strike_reset_at=NOW()-INTERVAL '1 hour' WHERE user_id=$1`, user.ID)
	require.NoError(t, err)
	require.NoError(t, repo.Observe(ctx, service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, RequestID: "third", Category: "cyber", ScopeType: "all"}, cfg))
	var strike int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strike_no FROM refusal_events WHERE user_id=$1 AND request_id='third'`, user.ID).Scan(&strike))
	require.Equal(t, 2, strike)
}

func TestRefusalObserveEscalationAndExemptions(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "refusal-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-refusal-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_user_state WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_penalties WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_events WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id = $1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id = $1", user.ID)
	})
	repo := newRefusalPenaltyRepository(integrationDB)
	cfg := service.DefaultRefusalPenaltyConfig()
	event := service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, Category: "cyber", ScopeType: "all"}
	cfg.Enabled = false
	event.RequestID = "disabled"
	require.NoError(t, repo.Observe(ctx, event, cfg))
	cfg.Enabled = true
	cfg.ExemptUserIDs = []int64{user.ID}
	event.RequestID = "exempt"
	require.NoError(t, repo.Observe(ctx, event, cfg))
	cfg.ExemptUserIDs = nil
	for i, minutes := range []int{5, 10, 15, 30, 60, 1440} {
		event.RequestID = fmt.Sprintf("strike-%d", i+1)
		require.NoError(t, repo.Observe(ctx, event, cfg))
		require.NoError(t, repo.Observe(ctx, event, cfg))
		var strike int
		var kind string
		var duration float64
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strike_no, kind, extract(epoch FROM ends_at-starts_at)/60 FROM refusal_penalties WHERE user_id=$1 ORDER BY id DESC LIMIT 1`, user.ID).Scan(&strike, &kind, &duration))
		require.Equal(t, i+1, strike)
		require.Equal(t, float64(minutes), duration)
		if i == 5 {
			require.Equal(t, "disable", kind)
			var status string
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status FROM users WHERE id=$1`, user.ID).Scan(&status))
			require.Equal(t, "active", status)
		} else {
			require.Equal(t, "block", kind)
			_, err := integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-INTERVAL '1 second' WHERE user_id=$1`, user.ID)
			require.NoError(t, err)
		}
	}
	var events, counted int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE counted) FROM refusal_events WHERE user_id=$1`, user.ID).Scan(&events, &counted))
	require.Equal(t, 8, events)
	require.Equal(t, 6, counted)
}

func TestRefusalObserveAdminAndDisabledCategory(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "refusal-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-refusal-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_user_state WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_penalties WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM refusal_events WHERE user_id = $1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id = $1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id = $1", user.ID)
	})
	repo := newRefusalPenaltyRepository(integrationDB)
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.Categories.Cyber = false
	event := service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, RequestID: "category", Category: "cyber", ScopeType: "all"}
	require.NoError(t, repo.Observe(ctx, event, cfg))
	_, err := integrationDB.ExecContext(ctx, `UPDATE users SET role='admin' WHERE id=$1`, user.ID)
	require.NoError(t, err)
	event.RequestID = "admin"
	event.Category = "bio"
	require.NoError(t, repo.Observe(ctx, event, cfg))
	rows, err := integrationDB.QueryContext(ctx, `SELECT not_counted_reason FROM refusal_events WHERE user_id=$1 ORDER BY id`, user.ID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var reasons []string
	for rows.Next() {
		var reason string
		require.NoError(t, rows.Scan(&reason))
		reasons = append(reasons, reason)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"category_disabled", "admin"}, reasons)
}

func TestRefusalDisableRecovery(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"expired", "unexpired", "admin", "moderation", "status_changed"} {
		t.Run(mode, func(t *testing.T) {
			client := testEntClient(t)
			u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com"})
			t.Cleanup(func() {
				for _, q := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
					_, _ = integrationDB.Exec(q, u.ID)
				}
			})
			repo := newRefusalPenaltyRepository(integrationDB)
			var id int64
			require.NoError(t, integrationDB.QueryRowContext(ctx, `INSERT INTO refusal_penalties
				(user_id,kind,scope_type,strike_no,starts_at,ends_at) VALUES ($1,'disable','all',6,NOW()-interval '25 hours',NOW()-interval '1 hour') RETURNING id`, u.ID).Scan(&id))
			_, err := integrationDB.ExecContext(ctx, "UPDATE users SET status='disabled' WHERE id=$1", u.ID)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, "INSERT INTO refusal_user_state (user_id,strikes,disabled_by_penalty_id) VALUES ($1,6,$2)", u.ID, id)
			require.NoError(t, err)
			if mode == "unexpired" {
				_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()+interval '1 hour' WHERE id=$1`, id)
				require.NoError(t, err)
			}
			switch mode {
			case "admin", "moderation":
				// The expiry worker has selected this penalty before the status
				// transaction commits. It must recheck ownership under the row lock.
				tx, err := client.Tx(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				u.Status = service.StatusDisabled
				if mode == "admin" {
					u.Status = service.StatusActive
				}
				require.NoError(t, NewUserRepository(client, integrationDB).Update(dbent.NewTxContext(ctx, tx), u, service.UserUpdateFields{Status: true}))
				done := make(chan error, 1)
				go func() { done <- repo.recoverOne(ctx, id, u.ID) }()
				require.NoError(t, tx.Commit())
				require.NoError(t, <-done)
			case "status_changed":
				_, err = integrationDB.ExecContext(ctx, "UPDATE users SET status='suspended' WHERE id=$1", u.ID)
				require.NoError(t, err)
			}
			require.NoError(t, repo.recoverExpired(ctx))
			var status string
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT status FROM users WHERE id=$1", u.ID).Scan(&status))
			switch mode {
			case "expired", "unexpired":
				require.Equal(t, "active", status)
				var reset bool
				require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT s.strikes=6 AND s.count_after=p.ends_at AND s.strike_reset_at=p.ends_at AND s.disabled_by_penalty_id IS NULL AND p.overridden_at IS NULL AND p.lifted_at IS NULL FROM refusal_user_state s JOIN refusal_penalties p ON p.id=$2 WHERE s.user_id=$1`, u.ID, id).Scan(&reset))
				require.True(t, reset)
				blocks, err := repo.ActiveBlocks(ctx, u.ID)
				require.NoError(t, err)
				if mode == "unexpired" {
					require.Len(t, blocks, 1)
					require.Equal(t, "disable", blocks[0].Kind)
				} else {
					require.Empty(t, blocks)
				}
			case "status_changed":
				require.Equal(t, "suspended", status)
			default:
				require.Equal(t, u.Status, status)
				var overridden bool
				require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT overridden_at IS NOT NULL FROM refusal_penalties WHERE id=$1", id).Scan(&overridden))
				require.True(t, overridden)
			}
		})
	}
}

func TestRefusalInFlightAndOtherChannel(t *testing.T) {
	ctx := t.Context()
	u := mustCreateUser(t, testEntClient(t), &service.User{Email: uuid.NewString() + "@example.com"})
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, _ = integrationDB.Exec(q, u.ID)
		}
	})
	a, b := int64(10), int64(11)
	repo := newRefusalPenaltyRepository(integrationDB)
	event := service.RefusalEventInput{UserID: u.ID, APIKeyID: u.ID, RequestID: "first", Category: "unknown", ScopeType: "channel", ScopeID: &a, ChannelID: &a}
	cfg := service.DefaultRefusalPenaltyConfig()
	require.NoError(t, repo.Observe(ctx, event, cfg))
	// A refusal from an already dispatched request is coalesced even on a
	// different channel. A later, independently allowed request counts.
	event.ScopeID = &b
	event.ChannelID = &b
	event.RequestID = "in-flight"
	event.RequestStarted = time.Now().Add(-time.Minute)
	require.NoError(t, repo.Observe(ctx, event, cfg))
	event.RequestID = "later"
	event.RequestStarted = time.Now()
	require.NoError(t, repo.Observe(ctx, event, cfg))
	var strike int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT strike_no FROM refusal_events WHERE user_id=$1 AND request_id='later'", u.ID).Scan(&strike))
	require.Equal(t, 2, strike)
	var counted bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT counted FROM refusal_events WHERE user_id=$1 AND request_id='in-flight'", u.ID).Scan(&counted))
	require.False(t, counted)
}

type refusalAuthInvalidator struct {
	service.APIKeyAuthCacheInvalidator
	users []int64
}

func (a *refusalAuthInvalidator) InvalidateAuthCacheByUserID(_ context.Context, user int64) {
	a.users = append(a.users, user)
}

func TestRefusalDisableAuthInvalidationAndAlertCount(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID, Key: "sk-test-" + uuid.NewString(), Name: "refusal"})
	sum := sha256.Sum256([]byte(key.Key))
	cacheKey := hex.EncodeToString(sum[:])
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, _ = integrationDB.Exec(q, u.ID)
		}
		_, _ = integrationDB.Exec("DELETE FROM auth_cache_invalidation_outbox WHERE cache_key=$1", cacheKey)
	})
	clearOutbox := func() {
		t.Helper()
		_, err := integrationDB.ExecContext(ctx, "DELETE FROM auth_cache_invalidation_outbox WHERE cache_key=$1", cacheKey)
		require.NoError(t, err)
	}
	assertOutbox := func(want int) {
		t.Helper()
		var count int
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM auth_cache_invalidation_outbox WHERE cache_key=$1", cacheKey).Scan(&count))
		require.Equal(t, want, count)
	}
	auth := &refusalAuthInvalidator{}
	r := newRefusalPenaltyRepository(integrationDB)
	r.auth = auth
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.DisableAfterStrikes = 1
	group := u.ID
	otherGroup := group + 1
	event := service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, GroupID: &group, Platform: service.PlatformAnthropic, ScopeType: "all", Category: "cyber", RequestID: "block"}
	require.NoError(t, r.Observe(ctx, event, cfg))
	_, err := integrationDB.ExecContext(ctx, "UPDATE refusal_penalties SET ends_at=NOW()-interval '1 second' WHERE user_id=$1", u.ID)
	require.NoError(t, err)
	clearOutbox()
	start := time.Now()
	event.RequestID = "disable"
	require.NoError(t, r.Observe(ctx, event, cfg))
	end := time.Now()
	assertOutbox(0)
	require.Empty(t, auth.users)
	ops := &opsRepository{db: integrationDB}
	for _, tc := range []struct {
		platform   string
		group      *int64
		start, end time.Time
		want       int64
	}{
		{"", nil, start, end, 1},
		{service.PlatformAnthropic, &group, start, end, 1},
		{service.PlatformOpenAI, &group, start, end, 0},
		{"", &otherGroup, start, end, 0},
		{"", nil, end, end.Add(time.Minute), 0},
		{"", nil, start.Add(-time.Hour), start, 0},
	} {
		count, err := ops.CountRefusalDisables(ctx, tc.start, tc.end, tc.platform, tc.group)
		require.NoError(t, err)
		require.Equal(t, tc.want, count)
	}
	// A transition restores a legacy owned status and invalidates authentication.
	var id int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT id FROM refusal_penalties WHERE user_id=$1 AND kind='disable'`, u.ID).Scan(&id))
	makeLegacyRefusalDisable(t, u.ID, id)
	clearOutbox()
	_, err = integrationDB.ExecContext(ctx, "UPDATE refusal_penalties SET ends_at=NOW()-interval '1 second' WHERE user_id=$1", u.ID)
	require.NoError(t, err)
	require.NoError(t, r.recoverExpired(ctx))
	assertOutbox(1)
	require.Equal(t, []int64{u.ID}, auth.users)
	_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_events SET created_at=NOW()-interval '2 minutes' WHERE user_id=$1`, u.ID)
	require.NoError(t, err)
	event.RequestID = "after-recovery"
	require.NoError(t, r.Observe(ctx, event, cfg))
	var strike int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT strike_no FROM refusal_events WHERE user_id=$1 AND request_id=$2", u.ID, event.RequestID).Scan(&strike))
	require.Equal(t, 1, strike)
}

func TestRefusalObserveGroupModes(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "group-test-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-test-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, _ = integrationDB.ExecContext(ctx, q, user.ID)
		}
	})
	one, two := int64(1), int64(2)
	repo := newRefusalPenaltyRepository(integrationDB)
	for i, tc := range []struct {
		mode    string
		group   *int64
		counted bool
	}{
		{"all", &one, true}, {"all", &two, true}, {"all", nil, true},
		{"include", &one, true}, {"include", &two, false}, {"include", nil, false},
		{"exclude", &one, false}, {"exclude", &two, true}, {"exclude", nil, true},
	} {
		cfg := service.DefaultRefusalPenaltyConfig()
		cfg.DisableAfterStrikes = 100
		cfg.GroupMode = tc.mode
		if tc.mode != "all" {
			cfg.GroupIDs = []int64{one}
		}
		requestID := fmt.Sprintf("group-%d", i)
		event := service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, GroupID: tc.group, RequestID: requestID, Category: "cyber", ScopeType: "all"}
		require.NoError(t, repo.Observe(ctx, event, cfg))
		var counted bool
		var reason *string
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT counted, not_counted_reason FROM refusal_events WHERE user_id=$1 AND request_id=$2`, user.ID, requestID).Scan(&counted, &reason))
		require.Equal(t, tc.counted, counted, requestID)
		if !tc.counted {
			require.Equal(t, "group_not_enabled", *reason)
		}
		_, err := integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-INTERVAL '1 second' WHERE user_id=$1`, user.ID)
		require.NoError(t, err)
	}
}

func TestRefusalObserveGroupReasonPriority(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "priority-" + uuid.NewString() + "@example.com", Role: service.RoleAdmin})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-priority-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, _ = integrationDB.ExecContext(ctx, q, user.ID)
		}
	})
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.GroupMode, cfg.GroupIDs = "include", []int64{1}
	cfg.Categories.Cyber = false
	cfg.ExemptUserIDs = []int64{user.ID}
	repo := newRefusalPenaltyRepository(integrationDB)
	event := service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, Category: "cyber", ScopeType: "all"}
	for _, tc := range []struct {
		id       string
		enabled  bool
		group    *int64
		category string
		want     string
	}{
		{"disabled", false, nil, "cyber", "feature_disabled"},
		{"group", true, nil, "cyber", "group_not_enabled"},
		{"category", true, &cfg.GroupIDs[0], "cyber", "category_disabled"},
		{"admin", true, &cfg.GroupIDs[0], "bio", "admin"},
	} {
		cfg.Enabled, event.GroupID, event.Category, event.RequestID = tc.enabled, tc.group, tc.category, tc.id
		require.NoError(t, repo.Observe(ctx, event, cfg))
		var reason string
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT not_counted_reason FROM refusal_events WHERE user_id=$1 AND request_id=$2`, user.ID, tc.id).Scan(&reason))
		require.Equal(t, tc.want, reason)
	}
	_, err := integrationDB.ExecContext(ctx, `UPDATE users SET role='user' WHERE id=$1`, user.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO refusal_penalties (user_id,kind,scope_type,strike_no,starts_at,ends_at) VALUES ($1,'block','all',1,NOW(),NOW()+interval '1 hour')`, user.ID)
	require.NoError(t, err)
	for _, tc := range []struct {
		id     string
		exempt bool
		want   string
	}{{"exempt", true, "exempt"}, {"penalty", false, "penalty_active"}} {
		cfg.ExemptUserIDs = nil
		if tc.exempt {
			cfg.ExemptUserIDs = []int64{user.ID}
		}
		event.RequestID = tc.id
		require.NoError(t, repo.Observe(ctx, event, cfg))
		var reason string
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT not_counted_reason FROM refusal_events WHERE user_id=$1 AND request_id=$2`, user.ID, tc.id).Scan(&reason))
		require.Equal(t, tc.want, reason)
	}
}

func TestRefusalObserveLegacyExemptIDs(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: "legacy-" + uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-legacy-" + uuid.NewString(), Name: "test"})
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, _ = integrationDB.ExecContext(ctx, q, user.ID)
		}
	})
	cfg := service.DefaultRefusalPenaltyConfig()
	for id := int64(1); id <= 1001; id++ {
		cfg.ExemptUserIDs = append(cfg.ExemptUserIDs, id)
	}
	cfg.ExemptUserIDs = append(cfg.ExemptUserIDs, user.ID, user.ID)
	event := service.RefusalEventInput{UserID: user.ID, APIKeyID: key.ID, RequestID: "legacy", Category: "cyber", ScopeType: "all"}
	require.NoError(t, newRefusalPenaltyRepository(integrationDB).Observe(ctx, event, cfg))
	var reason string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT not_counted_reason FROM refusal_events WHERE user_id=$1 AND request_id=$2`, user.ID, event.RequestID).Scan(&reason))
	require.Equal(t, "exempt", reason)
}
