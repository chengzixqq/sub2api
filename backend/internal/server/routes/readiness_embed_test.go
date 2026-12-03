//go:build embed

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/web"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type readinessSettings struct{}

func (readinessSettings) GetPublicSettingsForInjection(context.Context) (any, error) {
	return struct{}{}, nil
}

func TestEmbeddedFrontendReadinessDuringDrain(t *testing.T) {
	frontend, err := web.NewFrontendServer(readinessSettings{})
	require.NoError(t, err)
	for name, middleware := range map[string]gin.HandlerFunc{
		"settings": frontend.Middleware(),
		"legacy":   web.ServeEmbeddedFrontend(),
	} {
		t.Run(name, func(t *testing.T) {
			tracker := lifecycle.NewTracker()
			router := gin.New()
			router.Use(tracker.Middleware(), middleware)
			RegisterCommonRoutes(router)
			RegisterReadinessRoutes(router, tracker)

			tracker.BeginDrain()
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(method, "/readyz", nil))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			}
			health := httptest.NewRecorder()
			router.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/health", nil))
			require.Equal(t, http.StatusOK, health.Code)
		})
	}
}
