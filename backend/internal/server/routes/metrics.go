package routes

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// RegisterMetricsRoute installs the scrape endpoint outside the gateway and
// admin groups. Authenticate before touching the database or spool.
func RegisterMetricsRoute(r *gin.Engine, cfg config.MetricsConfig, collect func(context.Context) (service.BillingHealthSnapshot, error)) {
	if !cfg.Enabled {
		return
	}
	expected := sha256.Sum256([]byte(cfg.BearerToken))
	r.GET("/metrics", func(c *gin.Context) {
		scheme, token, ok := strings.Cut(c.GetHeader("Authorization"), " ")
		actual := sha256.Sum256([]byte(token))
		if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			c.Header("WWW-Authenticate", `Bearer realm="metrics"`)
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		h, err := collect(c.Request.Context())
		if err != nil && len(h.Metrics) == 0 {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		c.Data(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", []byte(h.Metrics.Prometheus()))
	})
}
