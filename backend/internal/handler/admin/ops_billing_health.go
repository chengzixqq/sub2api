package admin

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

// BillingHealth returns the same metric series used by /metrics along with
// the existing retry queue health summary. The admin group enforces ops.read.
func (h *OpsHandler) BillingHealth(c *gin.Context) {
	if h == nil || h.opsService == nil {
		response.Error(c, http.StatusServiceUnavailable, "Ops service unavailable")
		return
	}
	if err := h.opsService.RequireMonitoringEnabled(c.Request.Context()); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	snapshot, err := h.opsService.BillingHealth(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": "Billing health statistics unavailable", "data": snapshot})
		return
	}
	response.Success(c, snapshot)
}
