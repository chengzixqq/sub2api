//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIRequestMutationPolicyDefaultsOffAndSettingsFailureDisablesMutations(t *testing.T) {
	var nilService *SettingService
	for name, svc := range map[string]*SettingService{
		"nil service":      nilService,
		"missing setting":  NewSettingService(&fallbackPolicySettingRepo{values: map[string]string{}}, nil),
		"repository error": NewSettingService(&openAIRequestMutationSettingRepo{err: errors.New("settings unavailable")}, nil),
		"malformed setting": NewSettingService(&fallbackPolicySettingRepo{values: map[string]string{
			SettingKeyClaudeCustomization: `{"openai_rejected_field_retry_enabled":true,`,
		}}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			policy := (&OpenAIGatewayService{settingService: svc}).openAIRequestMutationPolicy(context.Background(), nil, nil)
			require.False(t, policy.OpenAIRejectedFieldRetryEnabled)
			require.False(t, policy.OpenAIEncryptedReasoningRetryEnabled)
		})
	}
}

func TestOpenAIRequestMutationPolicyReadsExplicitOptIn(t *testing.T) {
	svc := NewSettingService(&fallbackPolicySettingRepo{values: map[string]string{
		SettingKeyClaudeCustomization: `{"openai_rejected_field_retry_enabled":true,"openai_encrypted_reasoning_retry_enabled":true}`,
	}}, nil)

	policy := (&OpenAIGatewayService{settingService: svc}).openAIRequestMutationPolicy(context.Background(), nil, nil)
	require.True(t, policy.OpenAIRejectedFieldRetryEnabled)
	require.True(t, policy.OpenAIEncryptedReasoningRetryEnabled)
}

type openAIRequestMutationSettingRepo struct {
	err error
}

func (r *openAIRequestMutationSettingRepo) Get(context.Context, string) (*Setting, error) {
	return nil, ErrSettingNotFound
}

func (r *openAIRequestMutationSettingRepo) GetValue(context.Context, string) (string, error) {
	return "", r.err
}

func (r *openAIRequestMutationSettingRepo) Set(context.Context, string, string) error { return nil }

func (r *openAIRequestMutationSettingRepo) GetMultiple(context.Context, []string) (map[string]string, error) {
	return nil, nil
}

func (r *openAIRequestMutationSettingRepo) SetMultiple(context.Context, map[string]string) error {
	return nil
}

func (r *openAIRequestMutationSettingRepo) GetAll(context.Context) (map[string]string, error) {
	return nil, nil
}

func (r *openAIRequestMutationSettingRepo) Delete(context.Context, string) error { return nil }
