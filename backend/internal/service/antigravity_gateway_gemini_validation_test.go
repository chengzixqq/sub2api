package service

import (
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestForwardGeminiRejectsInvalidObjectBeforeUpstream(t *testing.T) {
	for _, setting := range []struct {
		name          string
		customization string
		legacy        string
	}{
		{name: "default", customization: `{}`, legacy: "true"},
		{name: "identity_enabled", customization: `{"gemini_identity_patch_enabled":true}`, legacy: "true"},
		{name: "legacy_disabled", customization: `{"gemini_identity_patch_enabled":true}`, legacy: "false"},
	} {
		for _, action := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
			for _, raw := range []string{"null", "[]", `"text"`, "{}{}"} {
				t.Run(setting.name+"/"+action+"/"+raw, func(t *testing.T) {
					upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
					svc := newAntigravityCompatService(config.GatewayConfig{}, upstream)
					svc.settingService = NewSettingService(&antigravitySettingRepoStub{values: map[string]string{
						SettingKeyClaudeCustomization: setting.customization,
						SettingKeyEnableIdentityPatch: setting.legacy,
					}}, &config.Config{})
					body := []byte(raw)
					c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-3.1-pro-high:"+action, body)
					result, err := svc.ForwardGemini(t.Context(), c, newAntigravityCompatAccount(AccountTypeOAuth),
						"gemini-3.1-pro-high", action, action == "streamGenerateContent", body, false)
					require.Error(t, err)
					require.Nil(t, result)
					require.Equal(t, http.StatusBadRequest, recorder.Code)
					require.Empty(t, upstream.requestBodies)
				})
			}
		}
	}
}
