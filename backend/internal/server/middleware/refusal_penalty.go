package middleware

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type refusalBlockChecker interface {
	BlockUntil(context.Context, *service.APIKey, string) time.Time
}

func RefusalPenalty(check refusalBlockChecker) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.FullPath()
		if check == nil || (c.Request.Method == http.MethodGet && (strings.HasSuffix(path, "/models") || strings.HasSuffix(path, "/models/:model") || strings.HasSuffix(path, "/usage") || strings.HasSuffix(path, "/sub2api/billing"))) {
			c.Next()
			return
		}
		key, ok := GetAPIKeyFromContext(c)
		if !ok {
			c.Next()
			return
		}
		platform := service.QuotaPlatform(c.Request.Context(), key)
		if platform == "" {
			platform = service.RefusalRequestPlatform(path)
			if isResponsesWebSocketRoute(c) {
				platform = service.PlatformOpenAI
			}
		}
		wait := time.Until(check.BlockUntil(c.Request.Context(), key, platform))
		if wait <= 0 {
			c.Next()
			return
		}
		message := fmt.Sprintf("Access is temporarily restricted due to repeated policy refusals. Try again in %d minutes.", int(math.Ceil(wait.Minutes())))
		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
		c.Abort()
		switch {
		case UsesAnthropicGatewayErrors(c):
			c.JSON(403, gin.H{"type": "error", "error": gin.H{"type": "permission_error", "message": message}})
		case strings.Contains(path, "/v1beta/"):
			GoogleErrorWriter(c, 403, message)
		default:
			c.JSON(403, gin.H{"error": gin.H{"type": "permission_error", "code": "permission_denied", "message": message}})
		}
	}
}
