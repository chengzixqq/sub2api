package routes

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/gin-gonic/gin"
)

// RegisterReadinessRoutes exposes readiness separately from liveness. During
// shutdown it reports 503 so a load balancer stops sending new traffic while
// /health remains a liveness check.
func RegisterReadinessRoutes(r *gin.Engine, tracker *lifecycle.Tracker) {
	handler := func(c *gin.Context) {
		if tracker == nil {
			c.JSON(http.StatusOK, gin.H{"status": "ready"})
			return
		}
		tracker.ReadyHandler(c)
	}
	r.GET("/readyz", handler)
	r.HEAD("/readyz", handler)
}
