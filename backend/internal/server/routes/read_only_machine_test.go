//go:build unit

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type readOnlyRouteSettings struct {
	service.SettingRepository
	enabled bool
}

func (s readOnlyRouteSettings) GetValue(context.Context, string) (string, error) {
	return strconv.FormatBool(s.enabled), nil
}

type readOnlyRouteAdmin struct{ service.AdminService }

const readOnlyMatrixKey = "sk-example-long-key-for-masking"

func (readOnlyRouteAdmin) AdminGetAPIKey(context.Context, int64) (*service.APIKey, error) {
	return &service.APIKey{ID: 1, Key: readOnlyMatrixKey}, nil
}

func (readOnlyRouteAdmin) ListProxies(context.Context, int, int, string, string, string, string, string) ([]service.Proxy, int64, error) {
	return []service.Proxy{{ID: 1, Password: "example-proxy-password"}}, 1, nil
}

func (readOnlyRouteAdmin) ListRedeemCodes(context.Context, int, int, service.RedeemCodeListFilter, string, string) ([]service.RedeemCode, int64, error) {
	return []service.RedeemCode{{ID: 1, Code: "example-redeem-code"}}, 1, nil
}

func TestAdminReadOnlyMachineCredentialMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, enabled := range []bool{false, true} {
		t.Run("step_up_"+strconv.FormatBool(enabled), func(t *testing.T) {
			for _, tc := range []struct {
				name, method, denial string
				readOnly             bool
			}{
				{"jwt", service.AuditAuthMethodJWT, "STEP_UP_TOTP_NOT_ENABLED", false},
				{"sat_read", service.AuditAuthMethodAdminAccessToken, "STEP_UP_ADMIN_API_KEY_FORBIDDEN", true},
				{"sat_write", service.AuditAuthMethodAdminAccessToken, "STEP_UP_ADMIN_API_KEY_FORBIDDEN", false},
				{"admin_key", service.AuditAuthMethodAdminAPIKey, "STEP_UP_ADMIN_API_KEY_FORBIDDEN", false},
				{"mcp_read", service.AuditAuthMethodMCPOAuth, "STEP_UP_MCP_OAUTH_FORBIDDEN", true},
				{"mcp_write", service.AuditAuthMethodMCPOAuth, "STEP_UP_MCP_OAUTH_FORBIDDEN", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := gin.New()
					admin := r.Group("/admin", func(c *gin.Context) {
						c.Set("auth_method", tc.method)
						c.Request = c.Request.WithContext(adminaccess.WithReadOnlyMachineCredential(c.Request.Context(), tc.readOnly))
						c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1})
					})
					settings := service.NewSettingService(readOnlyRouteSettings{enabled: enabled}, nil)
					user := service.NewUserService(&scopedRouteUsers{}, nil, nil, nil)
					stepUp := middleware.NewStepUpAuthMiddleware(nil, user, settings)
					stub := readOnlyRouteAdmin{}
					h := &handler.Handlers{Admin: &handler.AdminHandlers{
						APIKey: adminhandler.NewAdminAPIKeyHandler(stub, nil),
						Proxy:  adminhandler.NewProxyHandler(stub),
						Redeem: adminhandler.NewRedeemHandler(stub, nil),
					}}
					registerProxyRoutes(admin, h, stepUp)
					registerRedeemCodeRoutes(admin, h, stepUp)
					registerAdminAPIKeyRoutes(admin, h, stepUp)

					for path, secret := range map[string]string{
						"/admin/proxies/data":        "example-proxy-password",
						"/admin/redeem-codes/export": "example-redeem-code",
					} {
						t.Run(path, func(t *testing.T) {
							w := httptest.NewRecorder()
							r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
							if enabled || tc.readOnly {
								require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
								require.Contains(t, w.Body.String(), tc.denial)
								require.NotContains(t, w.Body.String(), secret)
							} else {
								require.Equal(t, http.StatusOK, w.Code, w.Body.String())
								require.Contains(t, w.Body.String(), secret)
							}
						})
					}

					for _, query := range []string{"", "?key_view=full"} {
						w := httptest.NewRecorder()
						r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api-keys/1"+query, nil))
						require.Equal(t, http.StatusOK, w.Code, w.Body.String())
						if tc.readOnly {
							require.NotContains(t, w.Body.String(), readOnlyMatrixKey)
							require.Contains(t, w.Body.String(), "key_masked")
						} else {
							require.Contains(t, w.Body.String(), readOnlyMatrixKey)
						}
					}
				})
			}
		})
	}
}
