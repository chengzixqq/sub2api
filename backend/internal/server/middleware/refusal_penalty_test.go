package middleware

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type blockedRefusalUser struct{}

func (blockedRefusalUser) BlockUntil(context.Context, *service.APIKey, string) time.Time {
	return time.Now().Add(65 * time.Second)
}

func TestRefusalProtocol(t *testing.T) {
	for _, tc := range []struct {
		method, path, field, want string
		status                    int
	}{
		{"POST", "/v1/messages", "type", "permission_error", 403},
		{"POST", "/v1/chat/completions", "code", "permission_denied", 403},
		{"POST", "/v1/responses", "code", "permission_denied", 403},
		{"POST", "/v1beta/models/*modelAction", "status", "PERMISSION_DENIED", 403},
		{"GET", "/v1/models", "", "", 200}, {"GET", "/v1/usage", "", "", 200},
	} {
		g := gin.New()
		var limited bool
		var reason string
		g.Use(func(c *gin.Context) {
			c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: 1, UserID: 2})
			c.Next()
			limited = service.HasOpsClientBusinessLimited(c)
			reason = service.OpsClientBusinessLimitedReason(c)
		}, RefusalPenalty(blockedRefusalUser{}))
		g.Handle(tc.method, tc.path, func(c *gin.Context) { c.Status(200) })
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		require.Equal(t, tc.status, w.Code, tc.path)
		require.Equal(t, tc.status == 403, limited, tc.path)
		if tc.status == 403 {
			require.Equal(t, service.OpsClientBusinessLimitedReasonLocalPolicyDenied, reason)
			require.Equal(t, "65", w.Header().Get("Retry-After"))
			var body struct {
				Error map[string]any `json:"error"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.Equal(t, tc.want, body.Error[tc.field])
			require.Equal(t, "Access is temporarily restricted due to repeated policy refusals. Try again in 2 minutes.", body.Error["message"])
		}
	}
}
