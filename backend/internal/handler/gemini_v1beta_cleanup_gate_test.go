//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type memorySettingRepoHandler struct {
	values map[string]string
}

func (m *memorySettingRepoHandler) Get(ctx context.Context, key string) (*service.Setting, error) {
	val, ok := m.values[key]
	if !ok {
		return nil, service.ErrSettingNotFound
	}
	return &service.Setting{Key: key, Value: val}, nil
}

func (m *memorySettingRepoHandler) GetValue(ctx context.Context, key string) (string, error) {
	val, ok := m.values[key]
	if !ok {
		return "", service.ErrSettingNotFound
	}
	return val, nil
}

func (m *memorySettingRepoHandler) Set(ctx context.Context, key, value string) error {
	m.values[key] = value
	return nil
}

func (m *memorySettingRepoHandler) Delete(ctx context.Context, key string) error {
	delete(m.values, key)
	return nil
}

func (m *memorySettingRepoHandler) GetAll(ctx context.Context) (map[string]string, error) {
	return m.values, nil
}

func (m *memorySettingRepoHandler) SetAll(ctx context.Context, settings map[string]string) error {
	for k, v := range settings {
		m.values[k] = v
	}
	return nil
}

func (m *memorySettingRepoHandler) GetMultiple(ctx context.Context, keys []string) (map[string]string, error) {
	res := make(map[string]string)
	for _, k := range keys {
		if v, ok := m.values[k]; ok {
			res[k] = v
		}
	}
	return res, nil
}

func (m *memorySettingRepoHandler) SetMultiple(ctx context.Context, settings map[string]string) error {
	for k, v := range settings {
		m.values[k] = v
	}
	return nil
}

func TestGeminiStickySessionAccountSwitch_CleanupGating(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name              string
		optInCleanup      bool
		rectifierSetting  string
		expectCleanedOnSw bool
	}{
		{
			name:              "default: cleanup disabled",
			optInCleanup:      false,
			rectifierSetting:  `{"enabled":true,"thinking_signature_enabled":true}`,
			expectCleanedOnSw: false,
		},
		{
			name:              "explicit opt-in enabled with rectifier enabled",
			optInCleanup:      true,
			rectifierSetting:  `{"enabled":true,"thinking_signature_enabled":true}`,
			expectCleanedOnSw: true,
		},
		{
			name:              "opt-in enabled but rectifier disabled",
			optInCleanup:      true,
			rectifierSetting:  `{"enabled":false,"thinking_signature_enabled":true}`,
			expectCleanedOnSw: false,
		},
		{
			name:              "opt-in enabled but thinking signature sub-switch disabled",
			optInCleanup:      true,
			rectifierSetting:  `{"enabled":true,"thinking_signature_enabled":false}`,
			expectCleanedOnSw: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customization := service.DefaultClaudeCustomizationSettings()
			customization.Preset = service.ClaudePresetCustom
			customization.GeminiSignatureCleanupEnabled = tt.optInCleanup
			customBytes, err := json.Marshal(customization)
			require.NoError(t, err)

			repo := &memorySettingRepoHandler{
				values: map[string]string{
					service.SettingKeyClaudeCustomization: string(customBytes),
					service.SettingKeyRectifierSettings:   tt.rectifierSetting,
				},
			}
			settingSvc := service.NewSettingService(repo, &config.Config{})

			env := newCachedBillingEnv(t, 500, 900)
			upstream := &boundRetryUpstream{}
			env.h.settingService = settingSvc
			env.h.geminiCompatService = service.NewGeminiMessagesCompatService(env.accountRepo,
				nil, nil, nil, nil, nil, upstream, nil, &config.Config{})
			body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"thoughtSignature":"old-protocol-signature","functionCall":{"name":"save","args":{"thoughtSignature":"user-signature","amount":9007199254740993}}}]}]}`
			require.NotEmpty(t, service.GenerateGeminiContentSessionHash(env.apiKey.ID, "gemini-2.5-pro", []byte(body)))

			rec := env.serve(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", body,
				gin.Params{{Key: "modelAction", Value: "/gemini-2.5-pro:generateContent"}}, env.h.GeminiV1BetaModels)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			bodies := upstream.requestBodies()
			require.Len(t, bodies, 1)
			require.Contains(t, bodies[0], `"thoughtSignature":"user-signature"`)
			require.Contains(t, bodies[0], "9007199254740993")
			if tt.expectCleanedOnSw {
				require.Contains(t, bodies[0], `"thoughtSignature":"skip_thought_signature_validator"`)
				require.NotContains(t, bodies[0], "old-protocol-signature")
			} else {
				require.Contains(t, bodies[0], `"thoughtSignature":"old-protocol-signature"`)
			}
		})
	}
}
