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
		name string
		body string
		want string
	}{
		{name: "removes NUL and trims", body: `{"note":"\u0000  审\u0000核  \u0000"}`, want: "审核"},
		{name: "rejects empty after cleaning", body: `{"note":" \u0000\t "}`},
		{name: "accepts 500 cleaned characters", body: `{"note":"\u0000` + strings.Repeat("界", 500) + `"}`, want: strings.Repeat("界", 500)},
		{name: "rejects 501 cleaned characters", body: `{"note":"\u0000` + strings.Repeat("界", 501) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			note, ok := riskNote(c)
			require.Equal(t, tc.want, note)
			require.Equal(t, tc.want != "", ok)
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
	for _, field := range []string{"group_mode", "group_ids"} {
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
