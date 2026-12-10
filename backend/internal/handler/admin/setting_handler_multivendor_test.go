//go:build unit

package admin

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

var mutationKeys = []string{
	"thinking_budget_retry_enabled",
	"openai_rejected_field_retry_enabled",
	"openai_encrypted_reasoning_retry_enabled",
	"gemini_signature_cleanup_enabled",
	"gemini_signature_retry_enabled",
	"gemini_identity_patch_enabled",
}

func TestSettingHandler_MultiProviderSparseUpdates(t *testing.T) {
	repo := &claudeCustomizationHandlerRepo{values: map[string]string{}}
	h := NewSettingHandler(service.NewSettingService(repo, nil), nil, nil, nil, nil, nil, nil)
	update := map[string]any{"preset": "custom"}
	for _, key := range mutationKeys {
		update[key] = true
	}
	rec := claudeCustomizationRequest(t, http.MethodPut, update, nil, h.UpdateClaudeCustomization)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, preset := range []string{"magic", "official", "custom"} {
		rec = claudeCustomizationRequest(t, http.MethodPost, map[string]any{"preset": preset}, nil, h.ApplyClaudeCustomizationPreset)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rec = claudeCustomizationRequest(t, http.MethodPut, map[string]any{"preset": "custom", "metadata_passthrough": false}, nil, h.UpdateClaudeCustomization)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, key := range mutationKeys {
			require.True(t, gjson.Get(rec.Body.String(), "data.global."+key).Bool(), key)
		}
	}
	update = map[string]any{}
	for _, key := range mutationKeys {
		update[key] = false
	}
	rec = claudeCustomizationRequest(t, http.MethodPut, update, nil, h.UpdateClaudeCustomization)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, key := range mutationKeys {
		require.False(t, gjson.Get(rec.Body.String(), "data.global."+key).Bool(), key)
	}
}

func TestSettingHandler_MultiProviderRejectsInvalidBooleans(t *testing.T) {
	for _, key := range mutationKeys {
		for _, invalid := range []any{nil, "true", 1} {
			repo := &claudeCustomizationHandlerRepo{values: map[string]string{}}
			h := NewSettingHandler(service.NewSettingService(repo, nil), nil, nil, nil, nil, nil, nil)
			rec := claudeCustomizationRequest(t, http.MethodPut, map[string]any{key: invalid}, nil, h.UpdateClaudeCustomization)
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s=%v %s", key, invalid, rec.Body.String())
			require.Empty(t, repo.values)
		}
	}
}

func TestSettingHandler_MultiProviderPreservesUneditedAlignmentFields(t *testing.T) {
	for _, empty := range []any{"", "  ", nil} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			repo := &claudeCustomizationHandlerRepo{values: map[string]string{
				service.SettingKeyClaudeCustomization: `{"preset":"custom","cache_control_limit_mode":"passthrough","context_management_missing_beta":"reject"}`,
			}}
			h := NewSettingHandler(service.NewSettingService(repo, nil), nil, nil, nil, nil, nil, nil)
			rec := claudeCustomizationRequest(t, http.MethodPut, map[string]any{
				"cache_control_limit_mode": empty, "context_management_missing_beta": empty,
				"openai_rejected_field_retry_enabled": true,
			}, nil, h.UpdateClaudeCustomization)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, "passthrough", gjson.Get(rec.Body.String(), "data.global.cache_control_limit_mode").String())
			require.Equal(t, "reject", gjson.Get(rec.Body.String(), "data.global.context_management_missing_beta").String())
			require.True(t, gjson.Get(rec.Body.String(), "data.global.openai_rejected_field_retry_enabled").Bool())
		})
	}
}
