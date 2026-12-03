package middleware

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/gin-gonic/gin"
)

// Scoped keys also need the operation audit, including the required review
// note, in addition to their credential-level request audit.
func riskCenterWriteAudit(c *gin.Context, action string) bool {
	principal := adminaccess.FromContext(c.Request.Context())
	if principal == nil || !strings.HasPrefix(action, "admin.risk_center.") {
		return false
	}
	SetAuditExtra(c, map[string]any{"admin_key_id": principal.KeyID, "full_access": principal.Policy.FullAccess})
	return true
}
