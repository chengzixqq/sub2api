//go:build integration

package repository

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRefusalTestUser(t *testing.T) (*service.User, *service.APIKey) {
	t.Helper()
	client := testEntClient(t)
	u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID, Key: "sk-test-" + uuid.NewString(), Name: "refusal"})
	t.Cleanup(func() {
		for _, query := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, err := integrationDB.Exec(query, u.ID)
			require.NoError(t, err)
		}
	})
	return u, key
}

func TestRefusalObservationPersistsNormalizedMetadata(t *testing.T) {
	for _, tc := range []struct{ name, agent, model, explanation, wantAgent string }{
		{"agent", "curl/8\xff", "claude", "example", "curl/8"},
		{"explanation", "curl/8", "claude", "ex\x00ample", "curl/8"},
		{"model", "curl/8", "cl\xffaude", "example", "curl/8"},
		{"byte limit", strings.Repeat("a", 511) + "界", "claude", "example", strings.Repeat("a", 511)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			u, key := newRefusalTestUser(t)
			s := service.NewRefusalPenaltyService(newRefusalPenaltyRepository(integrationDB), NewSettingRepository(testEntClient(t)), nil)
			s.Observe(ctx, key, &service.Account{ID: 1}, "refusal", &service.ClaudeStopDetails{Category: "cyber", Explanation: tc.explanation}, "valid-id", tc.model, "anthropic", "/v1/messages", "127.0.0.1", tc.agent, time.Time{})
			var agent, model, explanation string
			var strikes int
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT e.user_agent,e.model,e.explanation,p.strike_no FROM refusal_events e JOIN refusal_penalties p ON p.id=e.penalty_id WHERE e.user_id=$1 AND e.counted AND p.kind='block'`, u.ID).Scan(&agent, &model, &explanation, &strikes))
			require.Equal(t, tc.wantAgent, agent)
			require.Equal(t, "claude", model)
			require.Equal(t, "example", explanation)
			require.Equal(t, 1, strikes)
		})
	}
}

func TestRefusalObservationRetriesMinimalEvent(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	_, err := integrationDB.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE refusal_events ADD CONSTRAINT test_refusal_optional_text CHECK (user_id <> %d OR user_agent = '') NOT VALID`, u.ID))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("ALTER TABLE refusal_events DROP CONSTRAINT test_refusal_optional_text")
		require.NoError(t, err)
	})
	s := service.NewRefusalPenaltyService(newRefusalPenaltyRepository(integrationDB), NewSettingRepository(testEntClient(t)), nil)
	before, err := s.Metrics(ctx)
	require.NoError(t, err)
	for range 2 {
		s.Observe(ctx, key, &service.Account{ID: 1}, "refusal", &service.ClaudeStopDetails{Category: "bio", Explanation: "detail"}, "same-id", "model", "anthropic", "/v1/messages", "127.0.0.1", "agent", time.Time{})
	}
	var events int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM refusal_events e JOIN refusal_penalties p ON p.id=e.penalty_id
		WHERE e.user_id=$1 AND e.counted AND e.request_id='same-id' AND e.category='bio' AND p.kind='block' AND p.strike_no=1 AND p.scope_platform='anthropic'
		AND e.explanation IS NULL AND e.model='' AND e.inbound_endpoint='' AND e.client_ip='' AND e.user_agent=''`, u.ID).Scan(&events))
	require.Equal(t, 1, events)
	m, err := s.Metrics(ctx)
	require.NoError(t, err)
	require.Equal(t, before.ByCategory["bio"].Refusals+1, m.ByCategory["bio"].Refusals)
	require.Equal(t, before.ByCategory["bio"].Blocks+1, m.ByCategory["bio"].Blocks)
	require.Equal(t, before.ActiveBlocks+1, m.ActiveBlocks)
	require.Equal(t, uint64(2), m.ObserveRetries)
	require.Zero(t, m.ObserveFailures)
	// A missing user fails both transactions and is visible to collectors.
	s.Observe(ctx, &service.APIKey{UserID: math.MaxInt64, ID: key.ID}, &service.Account{ID: 1}, "refusal", nil, "missing-user", "", "", "", "", "", time.Time{})
	m, err = s.Metrics(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(3), m.ObserveRetries)
	require.Equal(t, uint64(1), m.ObserveFailures)
}

func disableRefusalTestUser(t *testing.T, r *refusalPenaltyRepository, u *service.User, key *service.APIKey) int64 {
	t.Helper()
	ctx := t.Context()
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.DisableAfterStrikes = 1
	ev := service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, Category: "cyber", ScopeType: "all", RequestID: "block"}
	require.NoError(t, r.Observe(ctx, ev, cfg))
	_, err := integrationDB.ExecContext(ctx, "UPDATE refusal_penalties SET ends_at=NOW()-interval '1 minute' WHERE user_id=$1", u.ID)
	require.NoError(t, err)
	ev.RequestID = "disable"
	require.NoError(t, r.Observe(ctx, ev, cfg))
	var id int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT id FROM refusal_penalties WHERE user_id=$1 AND kind='disable'`, u.ID).Scan(&id))
	// Model an ownership-bearing disable written by the previous version.
	makeLegacyRefusalDisable(t, u.ID, id)
	return id
}

func makeLegacyRefusalDisable(t *testing.T, user, penalty int64) {
	t.Helper()
	_, err := integrationDB.ExecContext(t.Context(), `UPDATE users SET status='disabled' WHERE id=$1`, user)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(t.Context(), `UPDATE refusal_user_state SET disabled_by_penalty_id=$2,count_after=NULL WHERE user_id=$1`, user, penalty)
	require.NoError(t, err)
}

func TestRefusalAdminReactivationResetsStrikes(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	r := newRefusalPenaltyRepository(integrationDB)
	id := disableRefusalTestUser(t, r, u, key)
	u.Status = service.StatusActive
	require.NoError(t, NewUserRepository(testEntClient(t), integrationDB).Update(ctx, u, service.UserUpdateFields{Status: true}))
	var reset bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT s.strikes=0 AND s.disabled_by_penalty_id IS NULL AND s.count_after IS NOT NULL
		AND s.strike_reset_at=s.count_after AND p.overridden_at IS NOT NULL FROM refusal_user_state s JOIN refusal_penalties p ON p.id=$2 WHERE s.user_id=$1`, u.ID, id).Scan(&reset))
	require.True(t, reset)
	require.NoError(t, r.Observe(ctx, service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, Category: "cyber", ScopeType: "all", RequestID: "next"}, service.DefaultRefusalPenaltyConfig()))
	var strike int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT strike_no FROM refusal_events WHERE user_id=$1 AND request_id='next' AND action='block'", u.ID).Scan(&strike))
	require.Equal(t, 1, strike)
}

func TestRefusalBatchDisableRetainsOwnershipAfterExpiry(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	r := newRefusalPenaltyRepository(integrationDB)
	id := disableRefusalTestUser(t, r, u, key)
	users, ok := NewUserRepository(testEntClient(t), integrationDB).(service.UserEmailBlacklistRepository)
	require.True(t, ok)
	affected, err := users.BatchDisableUsers(ctx, []int64{u.ID})
	require.NoError(t, err)
	require.Empty(t, affected)
	_, err = integrationDB.ExecContext(ctx, "UPDATE refusal_penalties SET ends_at=NOW()-interval '1 minute' WHERE id=$1", id)
	require.NoError(t, err)
	require.NoError(t, r.recoverExpired(ctx))
	var status string
	var overridden bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT u.status,p.overridden_at IS NOT NULL AND s.disabled_by_penalty_id IS NULL AND s.strikes=0
		AND s.count_after IS NOT NULL AND s.count_after=s.strike_reset_at
		FROM users u JOIN refusal_user_state s ON s.user_id=u.id JOIN refusal_penalties p ON p.id=$2 WHERE u.id=$1`, u.ID, id).Scan(&status, &overridden))
	require.Equal(t, "disabled", status)
	require.True(t, overridden)
}

func TestRefusalDisableTakeoverResetsStrikes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		takeover     string
		priorStrikes int
		wantStrike   int
	}{
		{name: "blacklist", takeover: "blacklist", priorStrikes: 6, wantStrike: 1},
		{name: "admin", takeover: "admin", priorStrikes: 6, wantStrike: 1},
		{name: "content moderation", takeover: "moderation", priorStrikes: 6, wantStrike: 1},
		{name: "blacklist without owned disable", takeover: "blacklist", priorStrikes: 3, wantStrike: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			u, key := newRefusalTestUser(t)
			users := NewUserRepository(testEntClient(t), integrationDB)
			r := newRefusalPenaltyRepository(integrationDB)
			cfg := service.DefaultRefusalPenaltyConfig()
			event := service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, Category: "unknown", ScopeType: "all"}
			for i := range tc.priorStrikes {
				event.RequestID = fmt.Sprintf("refusal-%d", i+1)
				require.NoError(t, r.Observe(ctx, event, cfg))
				_, err := integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-interval '1 minute'
					WHERE user_id=$1 AND kind='block' AND ends_at>NOW()`, u.ID)
				require.NoError(t, err)
			}
			if tc.priorStrikes == 6 {
				var id int64
				require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT id FROM refusal_penalties WHERE user_id=$1 AND kind='disable'`, u.ID).Scan(&id))
				makeLegacyRefusalDisable(t, u.ID, id)
			}
			var owned bool
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT disabled_by_penalty_id IS NOT NULL
				FROM refusal_user_state WHERE user_id=$1`, u.ID).Scan(&owned))
			require.Equal(t, tc.wantStrike == 1, owned)

			switch tc.takeover {
			case "blacklist":
				batch, ok := users.(service.UserEmailBlacklistRepository)
				require.True(t, ok)
				_, err := batch.BatchDisableUsers(ctx, []int64{u.ID})
				require.NoError(t, err)
			case "admin":
				u.Status = service.StatusDisabled
				require.NoError(t, users.Update(ctx, u, service.UserUpdateFields{Status: true}))
			case "moderation":
				applyRefusalTestModerationBan(t, users, u.ID)
			}
			current, err := users.GetByID(ctx, u.ID)
			require.NoError(t, err)
			require.Equal(t, service.StatusDisabled, current.Status)
			if owned {
				var reset bool
				require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strikes=0 AND disabled_by_penalty_id IS NULL
					AND count_after IS NOT NULL AND count_after=strike_reset_at FROM refusal_user_state WHERE user_id=$1`, u.ID).Scan(&reset))
				assert.True(t, reset, "takeover should reset strikes while the user is still disabled")
			}

			require.NoError(t, r.recoverExpired(ctx))
			current, err = users.GetByID(ctx, u.ID)
			require.NoError(t, err)
			require.Equal(t, service.StatusDisabled, current.Status)
			u.Status = service.StatusActive
			require.NoError(t, users.Update(ctx, u, service.UserUpdateFields{Status: true}))
			event.RequestID = "after-release"
			require.NoError(t, r.Observe(ctx, event, cfg))
			var strike int
			var action string
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strike_no, action FROM refusal_events
				WHERE user_id=$1 AND request_id=$2`, u.ID, event.RequestID).Scan(&strike, &action))
			assert.Equal(t, tc.wantStrike, strike)
			assert.Equal(t, "block", action)
		})
	}
}

type refusalModerationTestSettings struct{ service.SettingRepository }

func (refusalModerationTestSettings) GetValue(context.Context, string) (string, error) {
	return "", service.ErrSettingNotFound
}

func (refusalModerationTestSettings) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{
		service.SettingKeyRiskControlEnabled:      "true",
		service.SettingKeyContentModerationConfig: `{"enabled":true,"keyword_blocking_mode":"keyword_only","blocked_keywords":["test keyword"],"auto_ban_enabled":true,"ban_threshold":1,"worker_count":1}`,
	}, nil
}

func applyRefusalTestModerationBan(t *testing.T, users service.UserRepository, userID int64) {
	t.Helper()
	ctx := t.Context()
	t.Cleanup(func() {
		_, err := integrationDB.Exec(`DELETE FROM content_moderation_logs WHERE user_id=$1`, userID)
		require.NoError(t, err)
	})
	moderation := service.NewContentModerationService(refusalModerationTestSettings{}, NewContentModerationRepository(integrationDB), nil, nil, users, nil, nil, nil)
	decision, err := moderation.Check(ctx, service.ContentModerationCheckInput{
		UserID: userID, RequestID: "moderation-ban", Protocol: service.ContentModerationProtocolAnthropicMessages,
		Body: []byte(`{"messages":[{"role":"user","content":"test keyword"}]}`),
	})
	require.NoError(t, err)
	require.True(t, decision.Blocked)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var banned bool
		err := integrationDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM content_moderation_logs
			WHERE user_id=$1 AND request_id='moderation-ban' AND auto_banned)`, userID).Scan(&banned)
		if assert.NoError(collect, err) {
			assert.True(collect, banned)
		}
	}, 5*time.Second, 10*time.Millisecond)
}

func TestRefusalRecoveryContinuesAfterRowFailure(t *testing.T) {
	ctx := t.Context()
	r := newRefusalPenaltyRepository(integrationDB)
	bad, badKey := newRefusalTestUser(t)
	good, goodKey := newRefusalTestUser(t)
	first := disableRefusalTestUser(t, r, bad, badKey)
	second := disableRefusalTestUser(t, r, good, goodKey)
	_, err := integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-CASE WHEN id=$1 THEN interval '2 hours' ELSE interval '1 hour' END WHERE id IN ($1,$2)`, first, second)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, fmt.Sprintf("ALTER TABLE refusal_user_state ADD CONSTRAINT test_refusal_recovery CHECK (user_id<>%d OR disabled_by_penalty_id IS NOT NULL) NOT VALID", bad.ID))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("ALTER TABLE refusal_user_state DROP CONSTRAINT test_refusal_recovery")
		require.NoError(t, err)
	})
	require.NoError(t, r.recoverExpired(ctx))
	var badStatus, goodStatus string
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT a.status,b.status FROM users a,users b WHERE a.id=$1 AND b.id=$2", bad.ID, good.ID).Scan(&badStatus, &goodStatus))
	require.Equal(t, "disabled", badStatus)
	require.Equal(t, "active", goodStatus)
	m, err := r.RefusalCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), m.RecoveryFailures)
}

func TestRefusalMigrationUsesLocalLockTimeout(t *testing.T) {
	ctx := t.Context()
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `CREATE SCHEMA test_refusal_lock_timeout;
		SET LOCAL search_path TO test_refusal_lock_timeout;
		SET LOCAL lock_timeout TO '0';
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT, updated_at TIMESTAMPTZ)`)
	require.NoError(t, err)
	migration, err := migrations.FS.ReadFile("fork_0003_refusal_penalty.sql")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	var timeout string
	require.NoError(t, tx.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&timeout))
	require.Equal(t, "5s", timeout)
}

func TestRefusalObservationPreservesDistinctRequestIDs(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	s := service.NewRefusalPenaltyService(newRefusalPenaltyRepository(integrationDB), NewSettingRepository(testEntClient(t)), nil)
	prefix := strings.Repeat("id", 200)
	for _, id := range []string{prefix + "a", prefix + "b", prefix + "b", "id\x00", "id\xff", "id\xff"} {
		s.Observe(ctx, key, &service.Account{ID: 1}, "refusal", &service.ClaudeStopDetails{Category: "bi\x00o"}, id, "model", "ant\xffhropic", "/v1/mes\x00sages", "12\xff7.0.0.1", "agent", time.Time{})
	}
	var events, maxID int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*),coalesce(max(octet_length(request_id)),0) FROM refusal_events WHERE user_id=$1 AND category='bio' AND platform='anthropic' AND inbound_endpoint='/v1/messages' AND client_ip='127.0.0.1'`, u.ID).Scan(&events, &maxID))
	require.Equal(t, 4, events)
	require.LessOrEqual(t, maxID, 256)
}

func TestRefusalBatchDisableWaitsForRecovery(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	id := disableRefusalTestUser(t, newRefusalPenaltyRepository(integrationDB), u, key)
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "UPDATE refusal_penalties SET ends_at=NOW()-interval '1 minute' WHERE id=$1", id)
	require.NoError(t, err)
	restored, err := restoreOwnedDisable(ctx, tx, u.ID, id, true)
	require.NoError(t, err)
	require.True(t, restored)
	var locker int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&locker))

	users, ok := NewUserRepository(testEntClient(t), integrationDB).(service.UserEmailBlacklistRepository)
	require.True(t, ok)
	type result struct {
		disabled []int64
		err      error
	}
	done := make(chan result, 1)
	go func() {
		ids, err := users.BatchDisableUsers(ctx, []int64{u.ID})
		done <- result{ids, err}
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := integrationDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, locker).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, tx.Commit())
	batch := <-done
	require.NoError(t, batch.err)
	require.Equal(t, []int64{u.ID}, batch.disabled)
	var status string
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT status FROM users WHERE id=$1", u.ID).Scan(&status))
	require.Equal(t, service.StatusDisabled, status)
}
