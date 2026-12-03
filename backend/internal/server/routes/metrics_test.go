package routes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/metrics"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestMetricsRouteAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		header  string
		offline bool
		want    int
	}{
		{"disabled", false, "Bearer correct", false, 404}, {"absent", true, "", false, 401},
		{"wrong", true, "Bearer wrong", false, 401}, {"unsupported scheme", true, "Basic correct", false, 401},
		{"authorized", true, "Bearer correct", false, 200}, {"unavailable", true, "Bearer correct", true, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			calls := 0
			RegisterMetricsRoute(r, config.MetricsConfig{Enabled: tc.enabled, BearerToken: "correct"}, func(context.Context) (service.BillingHealthSnapshot, error) {
				calls++
				if tc.offline {
					return service.BillingHealthSnapshot{}, errors.New("internal details")
				}
				return service.BillingHealthSnapshot{Metrics: metrics.Snapshot{{Name: "queue_size", Type: "gauge", Value: 12}}}, nil
			})
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			req.Header.Set("Authorization", tc.header)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, tc.want, w.Code)
			if tc.want == 200 {
				require.Equal(t, "# TYPE queue_size gauge\nqueue_size 12\n", w.Body.String())
				require.Contains(t, w.Header().Get("Content-Type"), "version=0.0.4")
			}
			if tc.want == 401 || tc.want == 404 {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			require.NotContains(t, w.Body.String(), "internal details")
		})
	}
}

func TestMetricsExportsAvailableSourcesDuringDatabaseOutage(t *testing.T) {
	r := gin.New()
	RegisterMetricsRoute(r, config.MetricsConfig{Enabled: true, BearerToken: "fixture"}, func(context.Context) (service.BillingHealthSnapshot, error) {
		partial := service.BillingHealthSnapshot{Metrics: metrics.Snapshot{{Name: "sub2api_collector_up", Type: "gauge", Labels: metrics.Labels{"source": "retry_queue"}, Value: 0}}}
		return partial, errors.New("private database message")
	})
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `sub2api_collector_up{source="retry_queue"} 0`)
	require.NotContains(t, w.Body.String(), "private database message")
}
