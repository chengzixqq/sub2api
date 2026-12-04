package middleware

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/googleapi"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type refusalBlockChecker interface {
	Restriction(context.Context, *service.APIKey, string) service.RefusalBlock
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
		restriction := check.Restriction(c.Request.Context(), key, platform)
		wait := time.Until(restriction.EndsAt)
		if wait <= 0 {
			c.Next()
			return
		}
		message := fmt.Sprintf("Access is temporarily restricted due to repeated policy refusals. Try again in %d minutes.", int(math.Ceil(wait.Minutes())))
		marker, code := service.RefusalRestrictionActive, service.RefusalPenaltyActiveCode
		if restriction.Kind == "disable" {
			marker, code = service.RefusalRestrictionDisabled, service.RefusalPenaltyDisabledCode
			message = fmt.Sprintf("API access is suspended due to repeated policy refusals. Try again in %d minutes.", int(math.Ceil(wait.Minutes())))
		}
		writeRefusalRestriction(c, http.StatusForbidden, marker, code, message, wait)
	}
}

func writeRefusalRestriction(c *gin.Context, status int, marker, code, message string, wait time.Duration) {
	c.Header(service.RefusalRestrictionHeader, marker)
	c.Header("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
	service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
	c.Abort()
	switch {
	case UsesAnthropicGatewayErrors(c):
		c.JSON(status, gin.H{
			"type":  "error",
			"error": gin.H{"type": AnthropicErrorType(status), "code": code, "message": message},
		})
	case strings.Contains(c.FullPath(), "/v1beta/"):
		c.JSON(status, gin.H{"error": gin.H{
			"code":    status,
			"message": message,
			"status":  googleapi.HTTPStatusToGoogleStatus(status),
			"details": []gin.H{{
				"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": code,
				"domain": "sub2api",
			}},
		}})
	default:
		c.JSON(status, gin.H{"error": gin.H{"type": AnthropicErrorType(status), "code": code, "message": message}})
	}
}

func abortIfRefusalDisabled(c *gin.Context, svc *service.APIKeyService, user *service.User, settings *service.SettingService) bool {
	wait := time.Until(svc.RefusalDisableUntil(c.Request.Context(), user))
	if wait <= 0 {
		return false
	}
	const message = "User account is not active"
	if UsesAnthropicGatewayErrors(c) {
		c.Header(service.RefusalRestrictionHeader, service.RefusalRestrictionDisabled)
		c.Header("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
		c.Set(string(ContextKeyOpsAPIKeyAuthErrorCode), "USER_INACTIVE")
		service.PreserveOpsErrorResponse(c, NewErrorResponse("USER_INACTIVE", service.OpsOriginalErrorMessage(c, message)), "")
		id := settings.FillAnthropicAuthRequestID(c)
		service.WriteAnthropicError(c, http.StatusUnauthorized, AnthropicStatusOpsType(http.StatusUnauthorized), AnthropicErrorType(http.StatusUnauthorized), service.RefusalPenaltyDisabledCode, message, id, false)
		c.Abort()
		return true
	}
	writeRefusalRestriction(c, http.StatusUnauthorized, service.RefusalRestrictionDisabled, service.RefusalPenaltyDisabledCode, message, wait)
	return true
}
