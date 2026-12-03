//go:build unit

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type billingRouteUsers struct{ scopedRouteUsers }

func (*billingRouteUsers) GetByID(_ context.Context, id int64) (*service.User, error) {
	role := service.RoleAdmin
	if id == 10 {
		role = service.RoleVendor
	}
	return &service.User{ID: id, Role: role, Status: service.StatusActive}, nil
}

type billingRouteWorkspace struct{ service.WorkspaceRepository }

func (billingRouteWorkspace) GetByUserID(context.Context, int64) (*service.Workspace, error) {
	return &service.Workspace{
		ID: 1, Status: domain.WorkspaceStatusActive,
		Permissions: service.WorkspacePermissions{
			AccountManage: true, GroupOps: true, GroupBilling: true,
			ProxyManage: true, MonitorView: true,
		},
	}, nil
}

type billingRouteTokens struct {
	service.AdminAccessTokenRepository
}

func (billingRouteTokens) GetByHash(context.Context, string) (*service.AdminAccessToken, error) {
	return &service.AdminAccessToken{ID: 1, UserID: 9, Scope: service.AdminAccessTokenScopeRead, ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (billingRouteTokens) TouchLastUsed(context.Context, int64, time.Time, string) error { return nil }

type billingRouteQueue struct{ service.BillingRetryQueue }

func (billingRouteQueue) Stats(context.Context) (service.BillingRetryHealth, error) {
	return service.BillingRetryHealth{Pending: 3, LastErrorClass: "permanent", LastError: "SQLSTATE 23505 person@example.test"}, nil
}
func (billingRouteQueue) Claim(context.Context, string, int, time.Duration) ([]service.BillingRetryItem, error) {
	return nil, nil
}

func TestBillingHealthRegisteredPermissions(t *testing.T) {
	w := service.NewUsageBillingRetryWorker(billingRouteQueue{}, nil, nil, service.BillingSpoolDirectory(t.TempDir()))
	w.Start()
	t.Cleanup(w.Stop)
	cfg := &config.Config{JWT: config.JWTConfig{Secret: "billing-health-test", ExpireHour: 1}}
	jwt := service.NewAuthService(nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	users := &billingRouteUsers{}
	userSvc := service.NewUserService(users, nil, nil, nil)
	const path = "/api/v1/admin/ops/billing/health"
	for _, tc := range []struct {
		name string
		want int
	}{
		{"anonymous", 401}, {"admin", 200}, {"vendor", 403}, {"scoped read", 200}, {"scoped other", 403}, {"sat read", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := service.NewSettingService(readOnlyRouteSettings{}, cfg)
			settings.SetScopedAdminKeyRepository(&scopedRouteKeys{})
			tokens := service.NewAdminAccessTokenService(billingRouteTokens{})
			auth := middleware.NewAdminAuthMiddleware(jwt, userSvc, settings, nil, tokens)
			r := gin.New()
			pass := func(c *gin.Context) { c.Next() }
			RegisterAdminRoutes(r.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{Account: &adminhandler.AccountHandler{}, Ops: adminhandler.NewOpsHandler(&service.OpsService{})}}, auth, middleware.AuditLogMiddleware(pass), middleware.StepUpAuthMiddleware(pass), nil, nil, service.NewWorkspaceService(billingRouteWorkspace{}, nil))
			req := httptest.NewRequest(http.MethodGet, path, nil)
			switch tc.name {
			case "admin", "vendor":
				id := int64(9)
				if tc.name == "vendor" {
					id = 10
				}
				u, err := users.GetByID(t.Context(), id)
				require.NoError(t, err)
				token, err := jwt.GenerateToken(t.Context(), u)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+token)
			case "sat read":
				req.Header.Set("x-api-key", "sat_health_fixture")
			case "scoped read", "scoped other":
				perm := "ops.read"
				if tc.name == "scoped other" {
					perm = "users.read"
				}
				key, _, err := settings.CreateScopedAdminKey(t.Context(), service.ScopedAdminKeyInput{Name: "health", Enabled: true, Policy: adminaccess.Policy{GlobalPermissions: []string{perm}}}, 9)
				require.NoError(t, err)
				req.Header.Set("x-api-key", key)
			}
			res := httptest.NewRecorder()
			r.ServeHTTP(res, req)
			require.Equal(t, tc.want, res.Code, res.Body.String())
			if tc.name == "vendor" {
				require.Contains(t, res.Body.String(), "This operation is not available for your workspace")
			}
			if tc.want == 200 {
				require.Contains(t, res.Body.String(), `"pending":3`)
				require.NotContains(t, res.Body.String(), "person@example.test")
				require.NotContains(t, res.Body.String(), `"last_error"`)
				require.Contains(t, res.Body.String(), `"error_class":"permanent"`)
				require.Contains(t, res.Body.String(), `"sqlstate":"23505"`)
				require.Contains(t, res.Body.String(), `"metrics":[`)
			}
		})
	}
}
