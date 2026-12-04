//go:build integration

package repository

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRiskCenterAPIAndAudit(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com"})
	a := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", Role: service.RoleAdmin})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID, Key: "sk-test-" + uuid.NewString(), Name: "test key"})
	cfg := service.DefaultRefusalPenaltyConfig()
	settings := NewSettingRepository(client)
	original, err := settings.GetValue(ctx, service.SettingKeyRefusalPenaltyConfig)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.Exec("UPDATE settings SET value=$1 WHERE key=$2", original, service.SettingKeyRefusalPenaltyConfig)
		for _, query := range []string{"DELETE FROM refusal_user_state WHERE user_id=$1", "DELETE FROM refusal_penalties WHERE user_id=$1", "DELETE FROM refusal_events WHERE user_id=$1", "DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, _ = integrationDB.Exec(query, u.ID)
		}
		_, _ = integrationDB.Exec("DELETE FROM audit_logs WHERE actor_user_id=$1", a.ID)
		_, _ = integrationDB.Exec("DELETE FROM users WHERE id=$1", a.ID)
	})
	store := newRefusalPenaltyRepository(integrationDB)
	s := service.NewRefusalPenaltyService(store, settings, nil)
	initial, err := s.Metrics(ctx)
	require.NoError(t, err)
	require.NoError(t, store.Observe(ctx, service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, RequestID: uuid.NewString(), ScopeType: "all", Platform: "anthropic", Category: "unknown", Explanation: strings.Repeat("é", 520)}, cfg))
	after, err := s.Metrics(ctx)
	require.NoError(t, err)
	require.Equal(t, initial.ByCategory["unknown"].Refusals+1, after.ByCategory["unknown"].Refusals)
	require.Equal(t, initial.ByCategory["unknown"].Blocks+1, after.ByCategory["unknown"].Blocks)
	require.Equal(t, initial.ActiveBlocks+1, after.ActiveBlocks)
	router := gin.New()
	audit := service.NewAuditLogService(NewAuditLogRepository(integrationDB), nil)
	audit.Start()
	t.Cleanup(audit.Stop)
	group := router.Group("/api/v1/admin")
	group.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: a.ID})
		c.Set(string(middleware.ContextKeyUserRole), "admin")
	}, gin.HandlerFunc(middleware.NewAuditLogMiddleware(audit)))
	admin.RiskCenterHandler{Service: s}.Register(group)
	req := func(method, path, body string, status int) gjson.Result {
		t.Helper()
		w := httptest.NewRecorder()
		request := httptest.NewRequest(method, "/api/v1/admin/risk-center"+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, request)
		require.Equal(t, status, w.Code, w.Body.String())
		if status == 200 {
			require.Equal(t, int64(0), gjson.Get(w.Body.String(), "code").Int())
		}
		return gjson.Get(w.Body.String(), "data")
	}
	require.Equal(t, "channel", req("GET", "/config", "", 200).Get("block_scope").String())
	cfg.BlockScope = "platform"
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.Equal(t, "platform", req("PUT", "/config", string(raw), 200).Get("block_scope").String())
	req("PUT", "/config", "{}", 400)
	uid := fmt.Sprint(u.ID)
	events := req("GET", "/events?category=unknown&page=1&page_size=1&user_id="+uid, "", 200)
	require.Equal(t, int64(1), events.Get("total").Int())
	require.Equal(t, int64(1), events.Get("pages").Int())
	e := events.Get("items.0")
	require.Equal(t, key.Name, e.Get("api_key_name").String())
	require.Equal(t, 512, len([]rune(e.Get("explanation").String())))
	require.Equal(t, int64(0), req("GET", "/events?category=bio&user_id="+uid, "", 200).Get("total").Int())
	req("GET", "/events?from=invalid", "", 400)
	penalties := req("GET", "/penalties?state=active&kind=block&user_id="+uid, "", 200)
	p := penalties.Get("items.0")
	require.Equal(t, "active", p.Get("status").String())
	require.Equal(t, u.Email, p.Get("user_email").String())
	require.Equal(t, "unknown", p.Get("trigger_category").String())
	profilePath := "/users/" + uid + "/profile"
	profile := req("GET", profilePath, "", 200)
	require.Equal(t, int64(1), profile.Get("current_strikes").Int())
	require.Equal(t, int64(10), profile.Get("next_action.duration_minutes").Int())
	require.Equal(t, "[]", profile.Get("content_moderation.recent_flagged").Raw)
	for _, period := range []string{"24h", "7d"} {
		v := req("GET", "/overview?range="+period, "", 200)
		require.Equal(t, period, v.Get("range").String())
		require.GreaterOrEqual(t, v.Get("refusals_total").Int(), int64(1))
		require.True(t, v.Get("trend.0.bucket_start").Exists())
		require.True(t, v.Get("top_users.0.active_penalty").Exists())
	}
	lift := "/penalties/" + p.Get("id").String() + "/lift"
	lifted := req("POST", lift, `{"note":""}`, 200)
	require.Equal(t, "lifted", lifted.Get("status").String())
	require.Equal(t, a.Email, lifted.Get("lifted_by_email").String())
	req("POST", lift, `{"note":"retry"}`, 409)
	require.Equal(t, int64(1), req("GET", profilePath, "", 200).Get("current_strikes").Int())
	// A second strike suspends API requests while the account remains active.
	cfg.DisableAfterStrikes = 1
	require.NoError(t, store.Observe(ctx, service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, RequestID: uuid.NewString(), ScopeType: "all", Category: "cyber"}, cfg))
	disable := req("GET", "/penalties?state=active&kind=disable&user_id="+uid, "", 200).Get("items.0")
	require.Equal(t, "disable", disable.Get("kind").String())
	metrics, err := s.Metrics(ctx)
	require.NoError(t, err)
	require.Equal(t, initial.ByCategory["cyber"].Disables+1, metrics.ByCategory["cyber"].Disables)
	require.Equal(t, initial.ActiveDisables+1, metrics.ActiveDisables)
	released := req("POST", "/penalties/"+disable.Get("id").String()+"/lift", `{"note":" \u0000revi\u0000ewed\u0000 "}`, 200)
	require.Equal(t, "active", req("GET", profilePath, "", 200).Get("user.status").String())
	require.Equal(t, "lifted", released.Get("status").String())
	require.Equal(t, "reviewed", released.Get("lift_note").String())
	require.Equal(t, int64(2), released.Get("strike_no").Int(), "the penalty retains its historical strike")
	penaltyFields := []string{"id", "user_id", "user_email", "username", "kind", "scope_type", "scope_id", "scope_name",
		"strike_no", "starts_at", "ends_at", "lifted_at", "lifted_by", "lifted_by_email", "lift_note", "status",
		"trigger_event_id", "trigger_category"}
	fields := released.Map()
	require.Len(t, fields, len(penaltyFields))
	for _, name := range penaltyFields {
		require.Contains(t, fields, name)
	}
	var resetTogether bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT strikes=0 AND count_after IS NOT NULL AND count_after=strike_reset_at AND disabled_by_penalty_id IS NULL
		FROM refusal_user_state WHERE user_id=$1`, u.ID).Scan(&resetTogether))
	require.True(t, resetTogether)
	require.Equal(t, int64(0), req("GET", profilePath, "", 200).Get("current_strikes").Int())
	require.NoError(t, store.Observe(ctx, service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, RequestID: uuid.NewString(), ScopeType: "all", Category: "cyber"}, cfg))
	next := req("GET", "/events?user_id="+uid, "", 200).Get("items.0")
	require.Equal(t, int64(1), next.Get("strike_no").Int())
	require.Equal(t, "block", next.Get("action").String())
	resetPath := "/users/" + uid + "/reset-strikes"
	req("POST", resetPath, "", 200)
	req("POST", resetPath, `{}`, 200)
	req("POST", resetPath, `{"note":""}`, 200)
	reset := req("POST", resetPath, `{"note":"reviewed\u0000 user"}`, 200)
	require.Equal(t, int64(0), reset.Get("current_strikes").Int())
	_, err = time.Parse(time.RFC3339, reset.Get("strike_reset_at").String())
	require.NoError(t, err)
	require.Equal(t, int64(0), req("GET", profilePath, "", 200).Get("current_strikes").Int())
	cfg.DisableEnabled = false
	for _, body := range []string{"", `{}`} {
		require.NoError(t, store.Observe(ctx, service.RefusalEventInput{UserID: u.ID, APIKeyID: key.ID, RequestID: uuid.NewString(), ScopeType: "all"}, cfg))
		penalty := req("GET", "/penalties?state=active&user_id="+uid, "", 200).Get("items.0")
		require.Equal(t, "lifted", req("POST", "/penalties/"+penalty.Get("id").String()+"/lift", body, 200).Get("status").String())
	}
	require.Eventually(t, func() bool {
		var n int
		err := integrationDB.QueryRow("SELECT count(DISTINCT action) FROM audit_logs WHERE actor_user_id=$1 AND status_code=200 AND action IN ('admin.risk_center.config.update','admin.risk_center.penalty.lift','admin.risk_center.strikes.reset')", a.ID).Scan(&n)
		if err != nil || n != 3 {
			return false
		}
		err = integrationDB.QueryRow(`SELECT count(*) FROM audit_logs WHERE actor_user_id=$1 AND action='admin.risk_center.penalty.lift' AND status_code=200 AND
			((extra->>'penalty_kind'='disable' AND extra->>'strikes_reset'='true') OR (extra->>'penalty_kind'='block' AND extra->>'strikes_reset'='false'))`, a.ID).Scan(&n)
		if err != nil || n != 4 {
			return false
		}
		err = integrationDB.QueryRow(`SELECT count(*) FROM audit_logs WHERE actor_user_id=$1 AND status_code=200
            AND action='admin.risk_center.penalty.lift' AND request_body IN ('','{}','{"note":""}')`, a.ID).Scan(&n)
		if err != nil || n != 3 {
			return false
		}
		err = integrationDB.QueryRow(`SELECT count(*) FROM audit_logs WHERE actor_user_id=$1 AND status_code=200
            AND action='admin.risk_center.strikes.reset' AND COALESCE(request_body,'') IN ('','{}','{"note":""}')`, a.ID).Scan(&n)
		return err == nil && n == 3
	}, 5*time.Second, 50*time.Millisecond)
}
