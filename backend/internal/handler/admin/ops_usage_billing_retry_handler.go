package admin

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type billingRetryHandler func(*gin.Context, *service.UsageBillingRetryWorker)

func (h *OpsHandler) withBillingRetry(handler billingRetryHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		worker := service.ActiveUsageBillingRetry()
		if worker == nil || h == nil || h.opsService == nil {
			response.Error(c, http.StatusServiceUnavailable, "Billing retry service unavailable")
			return
		}
		if err := h.opsService.RequireMonitoringEnabled(c.Request.Context()); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		handler(c, worker)
	}
}

func (h *OpsHandler) RegisterBillingRetryRoutes(group *gin.RouterGroup) {
	group.GET("/health", h.withBillingRetry(func(c *gin.Context, worker *service.UsageBillingRetryWorker) {
		health, err := worker.Health(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"message": "Billing retry statistics unavailable", "data": health})
			return
		}
		response.Success(c, health)
	}))
	group.GET("/items", h.withBillingRetry(func(c *gin.Context, worker *service.UsageBillingRetryWorker) {
		states := map[string]int{"pending": 0, "dead": 1, "discarded": 2, "0": 0, "1": 1, "2": 2}
		state, ok := states[c.DefaultQuery("state", "pending")]
		if !ok {
			response.BadRequest(c, "Invalid retry state")
			return
		}
		page, size := response.ParsePagination(c)
		items, err := worker.Queue.List(c.Request.Context(), state, size, (page-1)*size)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		response.Success(c, items)
	}))
	group.POST("/items/:id/retry", h.withBillingRetry(resolveBillingRetry(true)))
	group.POST("/items/:id/discard", h.withBillingRetry(resolveBillingRetry(false)))
}

func resolveBillingRetry(retry bool) billingRetryHandler {
	return func(c *gin.Context, worker *service.UsageBillingRetryWorker) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if id <= 0 || err != nil {
			response.BadRequest(c, "Invalid retry item id")
			return
		}
		var note struct {
			Note string `json:"note"`
		}
		if !retry {
			if err := c.ShouldBindJSON(&note); err != nil || strings.TrimSpace(note.Note) == "" || len(note.Note) > 2048 {
				response.BadRequest(c, "A discard note of up to 2048 bytes is required")
				return
			}
		}
		subject, ok := middleware.GetAuthSubjectFromContext(c)
		if !ok || subject.UserID <= 0 {
			response.Error(c, http.StatusUnauthorized, "Missing administrator identity")
			return
		}
		actor := strconv.FormatInt(subject.UserID, 10)
		err = worker.Queue.Resolve(c.Request.Context(), id, retry, actor, strings.TrimSpace(note.Note))
		if errors.Is(err, sql.ErrNoRows) {
			response.Error(c, http.StatusConflict, "Item absent, leased or already resolved")
			return
		}
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		middleware.SetAuditAction(c, "usage_billing_retry.resolve")
		middleware.SetAuditExtra(c, map[string]any{"event_id": id, "retryable": retry})
		slog.Info("usage billing retry resolution", "id", id, "actor", actor, "retry", retry)
		response.Success(c, gin.H{"id": id})
	}
}
