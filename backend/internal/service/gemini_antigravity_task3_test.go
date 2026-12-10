//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAntigravityGatewayGemini_IdentityPatchGatingAndPrecision(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name                 string
		optInIdentity        bool
		legacyEnableIdentity string // "true", "false", or ""
		expectIdentityPatch  bool
	}{
		{
			name:                 "default: off by default",
			optInIdentity:        false,
			legacyEnableIdentity: "true",
			expectIdentityPatch:  false,
		},
		{
			name:                 "explicit opt-in enabled with legacy true",
			optInIdentity:        true,
			legacyEnableIdentity: "true",
			expectIdentityPatch:  true,
		},
		{
			name:                 "opt-in enabled but legacy explicitly disabled",
			optInIdentity:        true,
			legacyEnableIdentity: "false",
			expectIdentityPatch:  false,
		},
		{
			name:                 "opt-in disabled and legacy explicitly disabled",
			optInIdentity:        false,
			legacyEnableIdentity: "false",
			expectIdentityPatch:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customization := DefaultClaudeCustomizationSettings()
			customization.Preset = ClaudePresetCustom
			customization.GeminiIdentityPatchEnabled = tt.optInIdentity
			customBytes, err := json.Marshal(customization)
			require.NoError(t, err)

			repoValues := map[string]string{
				SettingKeyClaudeCustomization: string(customBytes),
			}
			if tt.legacyEnableIdentity != "" {
				repoValues[SettingKeyEnableIdentityPatch] = tt.legacyEnableIdentity
			}

			settings := &antigravitySettingRepoStub{values: repoValues}
			settingSvc := NewSettingService(settings, &config.Config{})

			var capturedBody []byte
			upstream := &queuedHTTPUpstreamStub{
				responses: []*http.Response{
					{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}}` + "\n\n")),
					},
				},
				onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
					if req.Body != nil {
						b, _ := io.ReadAll(req.Body)
						capturedBody = b
						req.Body = io.NopCloser(bytes.NewReader(b))
					}
				},
			}

			tokenProvider := NewAntigravityTokenProvider(
				nil,
				&antigravityCompatTokenCache{token: "fresh-oauth-token"},
				nil,
			)

			svc := NewAntigravityGatewayService(
				nil,
				nil,
				nil,
				tokenProvider,
				nil,
				upstream,
				settingSvc,
				nil,
			)

			// Request with large integer 9007199254740993 and user args
			body := []byte(`{
				"contents": [
					{
						"role": "user",
						"parts": [
							{"text": "my amount", "number": 9007199254740993}
						]
					}
				]
			}`)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent", strings.NewReader(string(body)))

			account := &Account{
				ID:          100,
				Name:        "test-antigravity",
				Platform:    PlatformAntigravity,
				Type:        AccountTypeOAuth,
				Credentials: map[string]any{"project_id": "test-project"},
			}

			result, err := svc.ForwardGemini(context.Background(), c, account, "gemini-2.5-flash", "streamGenerateContent", true, body, false)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, http.StatusOK, w.Code)

			require.NotEmpty(t, capturedBody)
			capturedStr := string(capturedBody)

			// 1. Verify numeric precision is preserved in v1internal request
			require.Contains(t, capturedStr, "9007199254740993")
			require.NotContains(t, capturedStr, "9007199254740992")

			// 2. Verify identity patch presence according to gating
			if tt.expectIdentityPatch {
				require.Contains(t, capturedStr, "You are Antigravity")
			} else {
				require.NotContains(t, capturedStr, "You are Antigravity")
			}
		})
	}
}

func TestAntigravityGatewayGemini_SignatureRetryGating(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name             string
		optInRetry       bool
		rectifierSetting string
		expectRetry      bool
	}{
		{
			name:             "default: retry disabled",
			optInRetry:       false,
			rectifierSetting: `{"enabled":true,"thinking_signature_enabled":true}`,
			expectRetry:      false,
		},
		{
			name:             "opt-in retry enabled with rectifier enabled",
			optInRetry:       true,
			rectifierSetting: `{"enabled":true,"thinking_signature_enabled":true}`,
			expectRetry:      true,
		},
		{
			name:             "opt-in retry enabled but rectifier master disabled",
			optInRetry:       true,
			rectifierSetting: `{"enabled":false,"thinking_signature_enabled":true}`,
			expectRetry:      false,
		},
		{
			name:             "opt-in retry enabled but thinking signature sub-switch disabled",
			optInRetry:       true,
			rectifierSetting: `{"enabled":true,"thinking_signature_enabled":false}`,
			expectRetry:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customization := DefaultClaudeCustomizationSettings()
			customization.Preset = ClaudePresetCustom
			customization.GeminiSignatureRetryEnabled = tt.optInRetry
			customBytes, err := json.Marshal(customization)
			require.NoError(t, err)

			repoValues := map[string]string{
				SettingKeyClaudeCustomization: string(customBytes),
				SettingKeyRectifierSettings:   tt.rectifierSetting,
			}
			settings := &antigravitySettingRepoStub{values: repoValues}
			settingSvc := NewSettingService(settings, &config.Config{})

			retryAttempted := false
			upstream := &queuedHTTPUpstreamStub{
				responses: []*http.Response{
					{
						StatusCode: http.StatusBadRequest,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"Corrupted thought signature."}}`)),
					},
					{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"retry-ok"}]}}]}}` + "\n\n")),
					},
				},
				onCall: func(req *http.Request, stub *queuedHTTPUpstreamStub) {
					// stub.callCount is incremented before onCall, so first call has callCount == 1, second call has callCount == 2
					if stub.callCount > 1 {
						retryAttempted = true
					}
				},
			}

			tokenProvider := NewAntigravityTokenProvider(
				nil,
				&antigravityCompatTokenCache{token: "fresh-oauth-token"},
				nil,
			)

			svc := NewAntigravityGatewayService(
				nil,
				nil,
				nil,
				tokenProvider,
				nil,
				upstream,
				settingSvc,
				nil,
			)

			body := []byte(`{
				"contents": [
					{
						"role": "model",
						"parts": [
							{"text": "thinking", "thought": true, "thoughtSignature": "bad_sig"}
						]
					}
				]
			}`)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent", strings.NewReader(string(body)))

			account := &Account{
				ID:          101,
				Name:        "test-antigravity",
				Platform:    PlatformAntigravity,
				Type:        AccountTypeOAuth,
				Credentials: map[string]any{"project_id": "test-project"},
			}

			result, err := svc.ForwardGemini(context.Background(), c, account, "gemini-2.5-flash", "streamGenerateContent", true, body, false)
			if tt.expectRetry {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, http.StatusOK, w.Code)
			} else {
				require.Error(t, err)
				require.Nil(t, result)
				require.Equal(t, http.StatusBadRequest, w.Code)
			}

			require.Equal(t, tt.expectRetry, retryAttempted)
		})
	}
}
