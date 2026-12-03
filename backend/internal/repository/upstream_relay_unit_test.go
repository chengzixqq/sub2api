//go:build unit

package repository

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestFingerprintTransportValidatesConfiguredTunnel(t *testing.T) {
	for _, scheme := range []string{"http", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			proxy := &url.URL{Scheme: scheme, Host: "192.0.2.33:8080"}
			tr, err := buildUpstreamTransportWithTLSFingerprint(poolSettings{networkPolicy: netguard.PublicOnly}, proxy, &tlsfingerprint.Profile{})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "https://proxy-resolved.invalid/resource", nil)
			outerProxy, err := tr.Proxy(req)
			require.NoError(t, err)
			require.Nil(t, outerProxy, "DialTLSContext establishes the tunnel")
			req.URL.Scheme = "http"
			outerProxy, err = tr.Proxy(req)
			require.NoError(t, err)
			require.Equal(t, proxy, outerProxy)
			req.URL.Scheme, req.URL.Host = "https", "metadata.google.internal"
			_, err = tr.Proxy(req)
			require.ErrorIs(t, err, netguard.ErrBlocked)

			privateProxy := &url.URL{Scheme: scheme, Host: "127.0.0.1:8080"}
			tr, err = buildUpstreamTransportWithTLSFingerprint(poolSettings{networkPolicy: netguard.PublicOnly}, privateProxy, &tlsfingerprint.Profile{})
			require.NoError(t, err)
			req.URL.Host = "proxy-resolved.invalid"
			_, err = tr.Proxy(req)
			require.ErrorIs(t, err, netguard.ErrBlocked)
		})
	}
}

func TestLoadedOwnerRelayWithUnavailableWorkspaceDB(t *testing.T) {
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true // default
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	_ = db.Close()

	for _, platform := range []string{service.PlatformOpenAI, service.PlatformGemini, service.PlatformAntigravity, service.PlatformGrok} {
		t.Run(platform, func(t *testing.T) {
			var response string
			switch platform {
			case service.PlatformOpenAI:
				response = `{"id":"resp_test","model":"gpt-5","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`
			case service.PlatformGemini:
				response = `{"candidates":[{"content":{"parts":[{"text":"relay-reply"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`
			case service.PlatformAntigravity:
				response = `{"type":"message","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
			case service.PlatformGrok:
				response = "voice"
			}
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer target.Close()
			up := ProvideHTTPUpstream(cfg, db)
			account := &service.Account{ID: 47, WorkspaceID: domain.DefaultWorkspaceID, Platform: platform, Type: service.AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"base_url": target.URL, "api_key": "test"}, Extra: map[string]any{"openai_passthrough": true}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", nil)
			switch platform {
			case service.PlatformOpenAI, service.PlatformGrok:
				s := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, up, nil, nil, nil, nil, nil, nil, nil, nil, nil)
				if platform == service.PlatformOpenAI {
					_, err := s.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5","input":"hi","stream":false}`))
					require.NoError(t, err)
				} else {
					_, err := s.ForwardGrokVoice(t.Context(), c, account, "tts", []byte(`{"text":"hi"}`), "application/json")
					require.NoError(t, err)
				}
			case service.PlatformGemini:
				s := service.NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, up, nil, cfg)
				_, err := s.Forward(t.Context(), c, account, []byte(`{"model":"gemini-test","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`))
				require.NoError(t, err)
				require.Contains(t, rec.Body.String(), "relay-reply")
				return
			case service.PlatformAntigravity:
				s := service.NewAntigravityGatewayService(nil, nil, nil, nil, nil, up, service.NewSettingService(nil, cfg), nil)
				_, err := s.ForwardUpstream(t.Context(), c, account, []byte(`{"model":"claude-test","messages":[]}`))
				require.NoError(t, err)
			}
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), response)
		})
	}
}

// The loopback proxy acknowledges the literal target without requiring a
// particular overlay network on CI hosts.
func TestLoadedOwnerCanUseTailscaleRelay(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Relay-Target", req.URL.Hostname())
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	up := ProvideHTTPUpstream(nil, nil)
	ctx := netguard.WithWorkspaceID(t.Context(), 47, domain.DefaultWorkspaceID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://100.64.10.20/v1/models", nil)
	require.NoError(t, err)
	resp, err := up.Do(req, proxy.URL, 47, 1)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "100.64.10.20", resp.Header.Get("X-Relay-Target"))
}
