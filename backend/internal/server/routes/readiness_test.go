package routes

import (
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestReadinessReturns503DuringDrainHealthRemains200(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterCommonRoutes(r)
	tracker := lifecycle.NewTracker()
	RegisterReadinessRoutes(r, tracker)

	ready := httptest.NewRecorder()
	r.ServeHTTP(ready, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 200, ready.Code)

	tracker.BeginDrain()
	ready = httptest.NewRecorder()
	r.ServeHTTP(ready, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 503, ready.Code)
	health := httptest.NewRecorder()
	r.ServeHTTP(health, httptest.NewRequest("GET", "/health", nil))
	require.Equal(t, 200, health.Code)
}
