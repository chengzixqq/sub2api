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

type blockedRefusalUser struct{ kind string }

func (b blockedRefusalUser) Restriction(context.Context, *service.APIKey, string) service.RefusalBlock {
	return service.RefusalBlock{Kind: b.kind, EndsAt: time.Now().Add(65 * time.Second)}
}

func TestRefusalProtocol(t *testing.T) {
	for _, kind := range []string{"block", "disable"} {
		code, marker := "refusal_penalty_active", "refusal_penalty"
		message := "Access is temporarily restricted due to repeated policy refusals. Try again in 2 minutes."
		if kind == "disable" {
			code, marker = "refusal_penalty_disabled", "refusal_penalty_disabled"
			message = "API access is suspended due to repeated policy refusals. Try again in 2 minutes."
		}
		for _, tc := range []struct {
			method, path, field, want string
			status                    int
		}{
			{"POST", "/v1/messages", "type", "permission_error", 403},
			{"POST", "/v1/chat/completions", "code", code, 403},
			{"POST", "/v1/responses", "code", code, 403},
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
			}, RefusalPenalty(blockedRefusalUser{kind: kind}))
			g.Handle(tc.method, tc.path, func(c *gin.Context) { c.Status(200) })
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			require.Equal(t, tc.status, w.Code, tc.path)
			require.Equal(t, tc.status == 403, limited, tc.path)
			if tc.status == 403 {
				require.Equal(t, service.OpsClientBusinessLimitedReasonLocalPolicyDenied, reason)
				require.Equal(t, "65", w.Header().Get("Retry-After"))
				require.Equal(t, marker, w.Header().Get("X-Sub2API-Restriction"))
				var body struct {
					Error map[string]any `json:"error"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				require.Equal(t, tc.want, body.Error[tc.field])
				if tc.field == "status" {
					details, ok := body.Error["details"].([]any)
					require.True(t, ok)
					require.Len(t, details, 1)
					detail, ok := details[0].(map[string]any)
					require.True(t, ok)
					require.Equal(t, code, detail["reason"])
				} else {
					require.Equal(t, code, body.Error["code"])
				}
				require.Equal(t, message, body.Error["message"])
			} else {
				require.Empty(t, w.Header().Get("X-Sub2API-Restriction"))
				require.Empty(t, w.Header().Get("Retry-After"))
			}
		}
	}

}

type refusalSettingsCounter struct {
	service.SettingRepository
	raw   string
	reads int
}

func (s *refusalSettingsCounter) GetValue(context.Context, string) (string, error) {
	s.reads++
	return s.raw, nil
}

type refusalBlocksCounter struct {
	service.RefusalPenaltyStore
	reads int
}

func (s *refusalBlocksCounter) ActiveBlocks(context.Context, int64) ([]service.RefusalBlock, error) {
	s.reads++
	return []service.RefusalBlock{{ScopeType: "all", EndsAt: time.Now().Add(time.Hour)}}, nil
}

func TestRefusalMiddlewareGroupSelectionUsesCachedConfig(t *testing.T) {
	cfg := service.DefaultRefusalPenaltyConfig()
	cfg.GroupMode, cfg.GroupIDs = "include", []int64{1}
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	settings := &refusalSettingsCounter{raw: string(raw)}
	blocks := &refusalBlocksCounter{}
	checker := service.NewRefusalPenaltyService(blocks, settings, nil)
	var groupID int64
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: 1, UserID: 1, GroupID: &groupID})
		c.Next()
	}, RefusalPenalty(checker))
	router.POST("/v1/messages", func(c *gin.Context) { c.Status(200) })
	for _, tc := range []struct {
		group  int64
		status int
	}{{1, 403}, {2, 200}, {1, 403}} {
		groupID = tc.group
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", nil))
		require.Equal(t, tc.status, w.Code)
	}
	require.Equal(t, 1, settings.reads)
	require.Equal(t, 3, blocks.reads)
}
