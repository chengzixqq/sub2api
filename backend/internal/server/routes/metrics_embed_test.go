//go:build embed

package routes

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/web"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedFrontendBypassesMetrics(t *testing.T) {
	frontend, err := web.NewFrontendServer(readinessSettings{})
	require.NoError(t, err)
	for name, m := range map[string]gin.HandlerFunc{"settings": frontend.Middleware(), "legacy": web.ServeEmbeddedFrontend()} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				enabled bool
				token   string
				want    int
			}{{false, "", 404}, {true, "", 401}, {true, "fixture", 200}} {
				r := gin.New()
				r.Use(m)
				RegisterMetricsRoute(r, config.MetricsConfig{Enabled: tc.enabled, BearerToken: "fixture"}, func(context.Context) (service.BillingHealthSnapshot, error) {
					return service.BillingHealthSnapshot{Metrics: metrics.Snapshot{{Name: "requests_total", Type: "counter", Value: 1}}}, nil
				})
				req := httptest.NewRequest("GET", "/metrics", nil)
				if tc.token != "" {
					req.Header.Set("Authorization", "Bearer "+tc.token)
				}
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				require.Equal(t, tc.want, w.Code)
				require.NotContains(t, w.Header().Get("Content-Type"), "text/html")
				if tc.want == 200 {
					require.Contains(t, w.Body.String(), "requests_total 1\n")
				}
			}
		})
	}
}
