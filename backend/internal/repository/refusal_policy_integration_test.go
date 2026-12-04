//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type refusalPolicySettings struct {
	service.SettingRepository
	raw string
}

func (s refusalPolicySettings) GetValue(context.Context, string) (string, error) {
	return s.raw, nil
}

func TestRefusalUserPoliciesObserveAndProfile(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	other, otherKey := newRefusalTestUser(t)
	cfg := service.DefaultRefusalPenaltyConfig()
	rule := cfg.DefaultRule()
	rule.BlockScope, rule.BlockMode = "all", "fixed"
	rule.BlockDurationsMinutes = []int{3}
	rule.CountWindowMinutes = 1
	rule.DisableEnabled = false
	rule.DisableAfterStrikes = 1
	cfg.UserPolicies = []service.RefusalUserPolicy{{ID: "fictional_policy", Name: "Example", UserIDs: []int64{u.ID}, RefusalPenaltyRule: rule}}
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	r := newRefusalPenaltyRepository(integrationDB)
	s := service.NewRefusalPenaltyService(r, refusalPolicySettings{raw: string(raw)}, nil)
	for _, k := range []*service.APIKey{key, otherKey} {
		_, err = integrationDB.ExecContext(ctx, `INSERT INTO refusal_events(user_id,api_key_id,request_id,counted,created_at)
            VALUES ($1,$2,'older',TRUE,NOW()-interval '2 minutes')`, k.UserID, k.ID)
		require.NoError(t, err)
		s.Observe(ctx, k, &service.Account{ID: 101}, "refusal", nil, "current", "model", "anthropic", "/v1/messages", "", "", time.Time{})
		var strike, minutes int
		var scope string
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strike_no,scope_type,extract(epoch FROM ends_at-starts_at)::int/60
            FROM refusal_penalties WHERE user_id=$1`, k.UserID).Scan(&strike, &scope, &minutes))
		if k.UserID == u.ID {
			require.Equal(t, 1, strike)
			require.Equal(t, "all", scope)
			require.Equal(t, 3, minutes)
		} else {
			require.Equal(t, 2, strike)
			require.Equal(t, "platform", scope)
			require.Equal(t, 10, minutes)
		}
		profile, err := r.RefusalProfile(ctx, k.UserID, cfg)
		require.NoError(t, err)
		require.Equal(t, int64(strike), gjson.GetBytes(profile, "current_strikes").Int())
		require.Equal(t, cfg.PolicyForUser(k.UserID).BlockScope, gjson.GetBytes(profile, "policy.block_scope").String())
		if k.UserID == u.ID {
			require.Equal(t, "user", gjson.GetBytes(profile, "policy.source").String())
			require.Equal(t, "fictional_policy", gjson.GetBytes(profile, "policy.id").String())
			require.Equal(t, int64(1), gjson.GetBytes(profile, "window_minutes").Int())
		} else {
			require.Equal(t, "default", gjson.GetBytes(profile, "policy.source").String())
			require.Equal(t, "null", gjson.GetBytes(profile, "policy.id").Raw)
		}
	}
	// Repeated strikes keep the fixed duration and honor the disabled toggle.
	_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-interval '1 second' WHERE user_id=$1`, u.ID)
	require.NoError(t, err)
	s.Observe(ctx, key, &service.Account{ID: 101}, "refusal", nil, "second", "model", "anthropic", "/v1/messages", "", "", time.Time{})
	var action string
	var strike int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT action,strike_no FROM refusal_events WHERE user_id=$1 AND request_id='second'`, u.ID).Scan(&action, &strike))
	require.Equal(t, "block", action)
	require.Equal(t, 2, strike)
	cfg.UserPolicies = nil
	profile, err := r.RefusalProfile(ctx, u.ID, cfg)
	require.NoError(t, err)
	require.Equal(t, int64(3), gjson.GetBytes(profile, "current_strikes").Int(), "current rules reinterpret shared history")
	cfg.ExemptUserIDs = []int64{other.ID}
	profile, err = r.RefusalProfile(ctx, other.ID, cfg)
	require.NoError(t, err)
	require.Equal(t, "exempt", gjson.GetBytes(profile, "policy.source").String())
}

func TestRefusalAPIDisableExpiresAndResetsOnLift(t *testing.T) {
	ctx := t.Context()
	u, key := newRefusalTestUser(t)
	r := newRefusalPenaltyRepository(integrationDB)
	auth := &refusalAuthInvalidator{}
	r.auth = auth
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.BlockScope, cfg.DisableAfterStrikes, cfg.DisableMinutes = "all", 1, 1
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO mcp_oauth_grants
        (id,client_id,client_name,user_id,token_version,resource,scope,created_at,expires_at)
        VALUES ($1,'fictional-client','Example client',$2,1,'https://example.com/mcp','user',NOW(),NOW()+interval '1 hour')`, fmt.Sprintf("fictional-grant-%d", u.ID), u.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO refusal_events(user_id,api_key_id,request_id,counted,created_at)
        VALUES ($1,$2,'older',TRUE,NOW()-interval '2 minutes')`, u.ID, key.ID)
	require.NoError(t, err)
	ev := service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, RequestID: "disable", ScopeType: "all", Platform: "anthropic"}
	require.NoError(t, r.Observe(ctx, ev, cfg))
	var id int64
	var valid bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT p.id,u.status='active' AND s.disabled_by_penalty_id IS NULL
        AND s.strikes=2 AND s.count_after=p.ends_at AND s.strike_reset_at=p.ends_at
        FROM refusal_penalties p JOIN users u ON u.id=p.user_id JOIN refusal_user_state s ON s.user_id=u.id
        WHERE u.id=$1 AND p.kind='disable' AND p.scope_type='all'`, u.ID).Scan(&id, &valid))
	require.True(t, valid, "JWT authentication still sees an active account")
	require.Empty(t, auth.users)
	var grantActive bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT revoked_at IS NULL FROM mcp_oauth_grants WHERE user_id=$1`, u.ID).Scan(&grantActive))
	require.True(t, grantActive)
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	s := service.NewRefusalPenaltyService(r, refusalPolicySettings{raw: string(raw)}, nil)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), key)
	}, middleware.RefusalPenalty(s))
	router.POST("/v1/messages", func(c *gin.Context) { c.Status(200) })
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", nil))
	require.Equal(t, 403, w.Code)
	require.Equal(t, "refusal_penalty_disabled", w.Header().Get("X-Sub2API-Restriction"))
	require.Equal(t, "refusal_penalty_disabled", gjson.Get(w.Body.String(), "error.code").String())
	ev.RequestID = "during"
	require.NoError(t, r.Observe(ctx, ev, cfg))
	var reason string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT not_counted_reason FROM refusal_events WHERE user_id=$1 AND request_id='during'`, u.ID).Scan(&reason))
	require.Equal(t, "penalty_active", reason)
	// Move the suspension and its events into the past together.
	_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_events SET created_at=NOW()-interval '2 minutes' WHERE user_id=$1`, u.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `WITH expired AS (
        UPDATE refusal_penalties SET ends_at=NOW()-interval '1 second' WHERE id=$2 RETURNING ends_at)
        UPDATE refusal_user_state SET count_after=expired.ends_at,strike_reset_at=expired.ends_at FROM expired WHERE user_id=$1`, u.ID, id)
	require.NoError(t, err)
	ev.RequestID = "after-expiry"
	require.NoError(t, r.Observe(ctx, ev, cfg))
	var strike int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strike_no FROM refusal_events WHERE user_id=$1 AND request_id=$2`, u.ID, ev.RequestID).Scan(&strike))
	require.Equal(t, 1, strike)
	_, err = integrationDB.ExecContext(ctx, `UPDATE refusal_penalties SET ends_at=NOW()-interval '1 second' WHERE user_id=$1 AND kind='block'`, u.ID)
	require.NoError(t, err)
	ev.RequestID = "next-disable"
	require.NoError(t, r.Observe(ctx, ev, cfg))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT id FROM refusal_penalties WHERE user_id=$1 AND kind='disable' ORDER BY id DESC LIMIT 1`, u.ID).Scan(&id))
	result, err := r.LiftRefusalPenalty(ctx, id, u.ID, "")
	require.NoError(t, err)
	require.True(t, result.StrikesReset)
	require.Empty(t, auth.users)
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strikes=0 AND count_after=strike_reset_at FROM refusal_user_state WHERE user_id=$1`, u.ID).Scan(&valid))
	require.True(t, valid)
	ev.RequestID = fmt.Sprintf("after-lift-%d", id)
	require.NoError(t, r.Observe(ctx, ev, cfg))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strike_no FROM refusal_events WHERE user_id=$1 AND request_id=$2`, u.ID, ev.RequestID).Scan(&strike))
	require.Equal(t, 1, strike)
}

func TestRefusalRecoveryLeavesUnownedDisabledUsers(t *testing.T) {
	u, _ := newRefusalTestUser(t)
	_, err := integrationDB.ExecContext(t.Context(), `UPDATE users SET status='disabled' WHERE id=$1`, u.ID)
	require.NoError(t, err)
	require.NoError(t, newRefusalPenaltyRepository(integrationDB).recoverExpired(t.Context()))
	var status string
	require.NoError(t, integrationDB.QueryRowContext(t.Context(), `SELECT status FROM users WHERE id=$1`, u.ID).Scan(&status))
	require.Equal(t, "disabled", status)
}
