//go:build unit

package middleware

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRiskCenterScopedKeyWriteAudit(t *testing.T) {
	settings := service.NewSettingService(nil, nil)
	settings.SetScopedAdminKeyRepository(&adminAuthKeyRepo{})
	key, item, err := settings.CreateScopedAdminKey(t.Context(), service.ScopedAdminKeyInput{
		Name: "Risk writer", Enabled: true,
		Policy: adminaccess.Policy{GlobalPermissions: []string{"risk.write"}},
	}, 9)
	require.NoError(t, err)
	users := service.NewUserService(&stubUserRepo{getByID: func(context.Context, int64) (*service.User, error) {
		return &service.User{ID: 9, Role: service.RoleAdmin, Status: service.StatusActive}, nil
	}}, nil, nil, nil)
	repo := &auditCaptureRepository{}
	audit := service.NewAuditLogService(repo, nil)
	audit.Start()
	t.Cleanup(audit.Stop)
	router := gin.New()
	router.Use(gin.HandlerFunc(NewAdminAuthMiddleware(nil, users, settings, audit, nil)), gin.HandlerFunc(NewAuditLogMiddleware(audit)))
	cases := []struct{ method, route, path, action string }{
		{"PUT", "/config", "/config", "admin.risk_center.config.update"},
		{"POST", "/penalties/:id/lift", "/penalties/1/lift", "admin.risk_center.penalty.lift"},
		{"POST", "/users/:id/reset-strikes", "/users/2/reset-strikes", "admin.risk_center.strikes.reset"},
	}
	for _, tc := range cases {
		router.Handle(tc.method, "/api/v1/admin/risk-center"+tc.route, func(c *gin.Context) { c.Status(200) })
	}
	router.GET("/api/v1/admin/risk-center/config", func(c *gin.Context) { t.Fatal("write permission allowed a read") })
	for _, tc := range cases {
		request := httptest.NewRequest(tc.method, "/api/v1/admin/risk-center"+tc.path, strings.NewReader(`{"note":"reviewed user"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("x-api-key", key)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	request := httptest.NewRequest("GET", "/api/v1/admin/risk-center/config", nil)
	request.Header.Set("x-api-key", key)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, request)
	require.Equal(t, 403, w.Code)
	audit.Stop()
	repo.mu.Lock()
	defer repo.mu.Unlock()
	byAction := make(map[string]*service.AuditLog)
	for _, entry := range repo.logs {
		byAction[entry.Action] = entry
	}
	for _, tc := range cases {
		entry := byAction[tc.action]
		require.NotNil(t, entry, tc.action)
		require.Contains(t, entry.RequestBody, "reviewed user")
		require.Equal(t, service.AuditAuthMethodAdminAPIKey, entry.AuthMethod)
		require.Equal(t, int64(9), *entry.ActorUserID)
		require.Equal(t, item.ID, entry.Extra["admin_key_id"])
	}
}
