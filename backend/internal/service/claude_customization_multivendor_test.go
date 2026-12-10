//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

var mutationProviders = map[string]string{
	"thinking_budget_retry_enabled":            "claude",
	"openai_rejected_field_retry_enabled":      "openai",
	"openai_encrypted_reasoning_retry_enabled": "openai",
	"gemini_signature_cleanup_enabled":         "gemini",
	"gemini_signature_retry_enabled":           "gemini",
	"gemini_identity_patch_enabled":            "gemini",
}

func TestClaudeCustomization_MultiProviderMutationsRequireOptIn(t *testing.T) {
	for _, raw := range []string{"", `{}`, `{"preset":"official"}`, `{"preset":"custom"}`, `{"preset":"magic"}`} {
		svc := NewSettingService(&claudeCustomizationRepoStub{value: raw}, nil)
		cfg, err := svc.GetClaudeCustomizationSettings(t.Context())
		require.NoError(t, err)
		for key := range mutationProviders {
			require.Equal(t, false, policyMap(t, cfg)[key], "%s/%s", raw, key)
		}
	}
	for _, repo := range []*claudeCustomizationRepoStub{
		{getErr: errors.New("settings unavailable")},
		{value: `{"gemini_identity_patch_enabled":true,`},
	} {
		svc := NewSettingService(repo, nil)
		cfg := svc.ResolveClaudeCustomizationForRequest(t.Context(), nil, nil)
		for key := range mutationProviders {
			require.Equal(t, false, policyMap(t, cfg)[key], key)
		}
	}
}

func TestClaudeCustomization_MultiProviderSchemaAndPresets(t *testing.T) {
	fields := map[string]map[string]any{}
	for _, field := range ClaudeCustomizationFields() {
		var value map[string]any
		require.NoError(t, json.Unmarshal(policyJSON(t, field), &value))
		fields[field.Key] = value
	}
	input := policyMap(t, DefaultClaudeCustomizationSettings())
	for key, provider := range mutationProviders {
		field := fields[key]
		require.NotNil(t, field, key)
		require.Equal(t, provider, field["provider"], key)
		require.Equal(t, false, field["default"], key)
		require.Equal(t, false, field["preset_managed"], key)
		require.Equal(t, true, field["global_only"], key)
		require.Equal(t, false, field["account_overridable"], key)
		_, err := NormalizeClaudeCustomizationOverrides(map[string]any{key: true})
		require.ErrorContains(t, err, "global-only")
		input[key] = true
	}
	for _, preset := range []string{ClaudePresetMagic, ClaudePresetOfficial, ClaudePresetCustom} {
		cfg := decodePolicy(t, input)
		require.NoError(t, applyClaudePreset(&cfg, preset))
		for key := range mutationProviders {
			require.Equal(t, true, policyMap(t, cfg)[key], "%s/%s", preset, key)
		}
	}
}

func TestBudgetRectifierDisabledWhenSettingsReadFails(t *testing.T) {
	for _, repo := range []*claudeCustomizationRepoStub{
		{getErr: errors.New("settings unavailable")},
		{value: `{"enabled":true,`},
	} {
		svc := NewSettingService(repo, nil)
		require.False(t, svc.IsBudgetRectifierEnabled(context.Background()))
	}
}

func TestIdentityPatchDisabledWhenSettingsReadFails(t *testing.T) {
	var missing *SettingService
	require.False(t, missing.IsIdentityPatchEnabled(t.Context()))
	require.False(t, NewSettingService(nil, nil).IsIdentityPatchEnabled(t.Context()))
	svc := NewSettingService(&claudeCustomizationRepoStub{getErr: errors.New("settings unavailable")}, nil)
	require.False(t, svc.IsIdentityPatchEnabled(t.Context()))
	svc = NewSettingService(&claudeCustomizationRepoStub{}, nil)
	require.True(t, svc.IsIdentityPatchEnabled(t.Context()))
}
