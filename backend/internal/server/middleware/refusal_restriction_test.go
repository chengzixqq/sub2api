package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type refusalDisableUserRepo struct {
	service.UserRepository
	until time.Time
	err   error
	reads int
}

func (r *refusalDisableUserRepo) RefusalDisableUntil(context.Context, int64) (time.Time, error) {
	r.reads++
	return r.until, r.err
}

func TestRefusalDisabledAPIKeyAuth(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1beta/models"} {
		for _, tc := range []struct {
			name, status string
			until        time.Time
			err          error
			marked       bool
			reads        int
		}{
			{"penalty", service.StatusDisabled, time.Now().Add(10 * time.Minute), nil, true, 1},
			{"other_disable", service.StatusDisabled, time.Time{}, nil, false, 1},
			{"expired", service.StatusDisabled, time.Now().Add(-time.Minute), nil, false, 1},
			{"lookup_error", service.StatusDisabled, time.Time{}, errors.New("unavailable"), false, 1},
			{"healthy", service.StatusActive, time.Now().Add(time.Hour), nil, false, 0},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				users := &refusalDisableUserRepo{until: tc.until, err: tc.err}
				key := &service.APIKey{ID: 1, UserID: 1, Status: service.StatusActive, User: &service.User{ID: 1, Status: tc.status}}
				keys := fakeAPIKeyRepo{getByKey: func(context.Context, string) (*service.APIKey, error) { return key, nil }}
				cfg := &config.Config{RunMode: config.RunModeSimple}
				svc := service.NewAPIKeyService(keys, users, nil, nil, nil, nil, cfg)
				r := gin.New()
				if path == "/v1beta/models" {
					r.Use(APIKeyAuthGoogle(svc, cfg))
				} else {
					r.Use(gin.HandlerFunc(NewAPIKeyAuthMiddleware(svc, nil, cfg)))
				}
				r.POST(path, func(c *gin.Context) { c.Status(200) })
				req := httptest.NewRequest("POST", path, nil)
				req.Header.Set("x-api-key", "sk-fictional")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				require.Equal(t, tc.reads, users.reads)
				if tc.status == service.StatusActive {
					require.Equal(t, 200, w.Code)
				} else {
					require.Equal(t, 401, w.Code)
				}
				if !tc.marked {
					require.Empty(t, w.Header().Get("X-Sub2API-Restriction"))
					require.Empty(t, w.Header().Get("Retry-After"))
					return
				}
				require.Equal(t, "refusal_penalty_disabled", w.Header().Get("X-Sub2API-Restriction"))
				require.NotEmpty(t, w.Header().Get("Retry-After"))
				var body struct {
					Error map[string]any `json:"error"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				if path == "/v1beta/models" {
					require.Equal(t, float64(401), body.Error["code"])
					details, ok := body.Error["details"].([]any)
					require.True(t, ok)
					require.Len(t, details, 1)
					detail, ok := details[0].(map[string]any)
					require.True(t, ok)
					require.Equal(t, "refusal_penalty_disabled", detail["reason"])
				} else {
					require.Equal(t, "refusal_penalty_disabled", body.Error["code"])
				}
				require.Equal(t, "User account is not active", body.Error["message"])
			})
		}
	}
}

func TestRefusalDisabledAuthPreservesAnthropicMetadata(t *testing.T) {
	users := &refusalDisableUserRepo{until: time.Now().Add(time.Hour)}
	key := &service.APIKey{ID: 1, UserID: 1, Status: service.StatusActive, User: &service.User{ID: 1, Status: service.StatusDisabled}}
	keys := fakeAPIKeyRepo{getByKey: func(context.Context, string) (*service.APIKey, error) { return key, nil }}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	svc := service.NewAPIKeyService(keys, users, nil, nil, nil, nil, cfg)
	settings := service.NewSettingService(&refusalSettingsCounter{raw: `{"request_id_mode":"fill"}`}, cfg)
	settings.AnyAlignmentReject(t.Context(), service.ClaudeFieldUnknownBetaHeader)
	r := gin.New()
	var authCode string
	var opsBody []byte
	r.Use(func(c *gin.Context) {
		c.Next()
		authCode = c.GetString(string(ContextKeyOpsAPIKeyAuthErrorCode))
		opsBody, _ = service.OpsOriginalResponseBody(c)
	}, gin.HandlerFunc(NewAPIKeyAuthMiddlewareWithSettings(svc, nil, cfg, settings)))
	r.POST("/v1/messages", func(c *gin.Context) { c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("x-api-key", "sk-fictional")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Equal(t, "USER_INACTIVE", authCode)
	require.JSONEq(t, `{"code":"USER_INACTIVE","message":"User account is not active","reason":"USER_INACTIVE"}`, string(opsBody))
	id := w.Header().Get("Request-Id")
	require.NotEmpty(t, id)
	var body struct {
		RequestID string `json:"request_id"`
		Error     struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, id, body.RequestID)
	require.Equal(t, "refusal_penalty_disabled", body.Error.Code)
}

type refusalDownstreamAccounts struct {
	service.AccountRepository
	disabled int
	until    time.Time
}

func (r *refusalDownstreamAccounts) SetError(context.Context, int64, string) error {
	r.disabled++
	return nil
}
func (r *refusalDownstreamAccounts) SetTempUnschedulable(_ context.Context, _ int64, until time.Time, _ string) error {
	r.until = until
	return nil
}

func TestRefusalMiddlewareResponseDownstreamCooldown(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1beta/models/*modelAction"} {
		t.Run(path, func(t *testing.T) {
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: 1, UserID: 1}) }, RefusalPenalty(blockedRefusalUser{}))
			r.POST(path, func(c *gin.Context) { c.Status(200) })
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("POST", path, nil))
			repo := &refusalDownstreamAccounts{}
			svc := service.NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
			account := &service.Account{ID: 1, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey}
			require.True(t, svc.HandleUpstreamError(context.Background(), account, w.Code, w.Header(), w.Body.Bytes()))
			require.Zero(t, repo.disabled)
			require.WithinDuration(t, time.Now().Add(65*time.Second), repo.until, time.Second)
		})
	}
}

type unrestrictedRefusalUser struct{}

func (unrestrictedRefusalUser) Restriction(context.Context, *service.APIKey, string) service.RefusalBlock {
	return service.RefusalBlock{}
}

func TestRefusalMiddlewareUnrestricted(t *testing.T) {
	for _, checker := range []refusalBlockChecker{nil, unrestrictedRefusalUser{}} {
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: 1, UserID: 1}) }, RefusalPenalty(checker))
		r.POST("/v1/messages", func(c *gin.Context) { c.Status(http.StatusOK) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", nil))
		require.Equal(t, 200, w.Code)
		require.Empty(t, w.Header().Get("X-Sub2API-Restriction"))
		require.Empty(t, w.Header().Get("Retry-After"))
	}
}
