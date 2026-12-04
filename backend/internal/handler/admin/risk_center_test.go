//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRiskNoteSanitizesBeforeValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    string
		invalid bool
	}{
		{name: "removes NUL and trims", body: `{"note":"\u0000  审\u0000核  \u0000"}`, want: "审核"},
		{name: "accepts empty after cleaning", body: `{"note":" \u0000\t "}`},
		{name: "accepts 500 cleaned characters", body: `{"note":"\u0000` + strings.Repeat("界", 500) + `"}`, want: strings.Repeat("界", 500)},
		{name: "empty body", body: ``},
		{name: "empty object", body: `{}`},
		{name: "empty note", body: `{"note":""}`},
		{name: "invalid JSON", body: `{`, invalid: true},
		{name: "rejects 501 cleaned characters", invalid: true, body: `{"note":"\u0000` + strings.Repeat("界", 501) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			note, ok := riskNote(c)
			require.Equal(t, tc.want, note)
			require.Equal(t, !tc.invalid, ok)
			if !ok {
				require.Equal(t, http.StatusBadRequest, w.Code)
			}
		})
	}
}

type riskSettingsStub struct{ service.SettingRepository }

func (riskSettingsStub) Set(context.Context, string, string) error { return nil }

type riskGroupsStub struct{}

func (riskGroupsStub) GetRiskGroup(_ context.Context, id int64) (*service.Group, error) {
	if id != 1 {
		return nil, service.ErrGroupNotFound
	}
	return &service.Group{ID: id}, nil
}

func TestRiskConfigPutGroupValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := service.NewRefusalPenaltyService(nil, riskSettingsStub{}, nil)
	router := gin.New()
	RiskCenterHandler{Service: s, Groups: riskGroupsStub{}}.Register(router.Group("/admin"))
	for _, tc := range []struct {
		name   string
		mode   string
		ids    []int64
		status int
	}{
		{"valid", "include", []int64{1}, 200},
		{"all clears groups", "all", []int64{2}, 200},
		{"missing", "include", []int64{2}, 400},
		{"duplicate", "exclude", []int64{1, 1}, 400},
		{"empty", "include", []int64{}, 400},
		{"too many", "include", make([]int64, 501), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := service.DefaultRefusalPenaltyConfig()
			cfg.GroupMode, cfg.GroupIDs = tc.mode, tc.ids
			raw, err := json.Marshal(cfg)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/admin/risk-center/config", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.name == "all clears groups" {
				require.Contains(t, w.Body.String(), `"group_ids":[]`)
			}
			if tc.status == 400 {
				require.Contains(t, w.Body.String(), "group_ids")
			}
		})
	}
}

func TestRiskConfigPutRequiresGroupFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := service.NewRefusalPenaltyService(nil, riskSettingsStub{}, nil)
	router := gin.New()
	RiskCenterHandler{Service: s, Groups: riskGroupsStub{}}.Register(router.Group("/admin"))
	// A page loaded before the group fields existed must not silently reset the group scope.
	for _, field := range []string{"group_mode", "group_ids", "block_mode", "disable_enabled", "disable_minutes", "count_window_minutes", "user_policies"} {
		t.Run(field, func(t *testing.T) {
			raw, err := json.Marshal(service.DefaultRefusalPenaltyConfig())
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))
			delete(body, field)
			raw, err = json.Marshal(body)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/admin/risk-center/config", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), field+" is required")
		})
	}
}

func TestRiskConfigPutRequiresPolicyFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := service.NewRefusalPenaltyService(nil, riskSettingsStub{}, nil)
	router := gin.New()
	RiskCenterHandler{Service: s}.Register(router.Group("/admin"))
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.UserPolicies = []service.RefusalUserPolicy{{ID: "fictional", UserIDs: []int64{101}, RefusalPenaltyRule: cfg.DefaultRule()}}
	for _, field := range []string{"id", "user_ids", "block_scope", "block_mode", "block_durations_minutes", "disable_enabled", "disable_after_strikes", "disable_minutes", "count_window_minutes"} {
		t.Run(field, func(t *testing.T) {
			raw, err := json.Marshal(cfg)
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))
			delete(body["user_policies"].([]any)[0].(map[string]any), field)
			raw, err = json.Marshal(body)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/admin/risk-center/config", bytes.NewReader(raw)))
			require.Equal(t, 400, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), field+" is required")
		})
	}
	// Legacy hour fields are optional on new writes.
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	delete(body, "disable_hours")
	delete(body, "count_window_hours")
	delete(body["user_policies"].([]any)[0].(map[string]any), "name")
	raw, err = json.Marshal(body)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/admin/risk-center/config", bytes.NewReader(raw)))
	require.Equal(t, 200, w.Code, w.Body.String())
}
