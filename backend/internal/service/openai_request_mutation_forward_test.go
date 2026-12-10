//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIRequestMutationForward_RejectedFieldsRequireOptIn(t *testing.T) {
	for _, route := range []string{"http", "passthrough", "ws_http"} {
		for _, field := range []string{"max_output_tokens", "truncation"} {
			for _, setting := range openAIRequestMutationForwardSettings() {
				t.Run(route+"/"+field+"/"+setting.name, func(t *testing.T) {
					body := []byte(`{"model":"gpt-5.5","stream":false,"max_output_tokens":2000,"truncation":"disabled","input":[{"type":"message","role":"user","content":"keep this history"}]}`)
					upstream := &httpUpstreamRecorder{responses: []*http.Response{
						newOpenAIRejectedFieldTestResponse(http.StatusBadRequest, fmt.Sprintf(`{"error":{"code":"unsupported_parameter","message":"Unsupported parameter: %s","param":"%s"}}`, field, field)),
						newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"id":"resp_preserved","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`),
					}}
					svc := &OpenAIGatewayService{
						cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream,
						settingService: setting.service(),
					}
					account := newOpenAIRejectedFieldTestAccount()
					c := newOpenAIRejectedFieldTestContext(body)
					var result *OpenAIForwardResult
					var err error
					if route == "ws_http" {
						upstream.responses[1] = newOpenAIRejectedFieldTestResponse(http.StatusOK, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_preserved\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
						upstream.responses[1].Header.Set("Content-Type", "text/event-stream")
						result, err = svc.proxyOpenAIWSHTTPBridgeTurn(
							context.Background(), c, account, "test-token", body, len(body),
							"gpt-5.5", "", "", "", "", 1, func([]byte) error { return nil },
						)
					} else {
						if route == "passthrough" {
							account.Extra["openai_passthrough"] = true
						}
						result, err = svc.Forward(context.Background(), c, account, body)
					}

					if setting.rejectedFieldEnabled {
						require.NoError(t, err)
						require.NotNil(t, result)
						require.Len(t, upstream.bodies, 2)
						require.False(t, gjson.GetBytes(upstream.bodies[1], field).Exists())
					} else {
						require.Error(t, err)
						require.Nil(t, result)
						require.Len(t, upstream.bodies, 1)
					}
					require.Equal(t, int64(2000), gjson.GetBytes(upstream.bodies[0], "max_output_tokens").Int())
					require.Equal(t, "disabled", gjson.GetBytes(upstream.bodies[0], "truncation").String())
					for _, sent := range upstream.bodies {
						require.Equal(t, "keep this history", gjson.GetBytes(sent, "input.0.content").String())
						if field == "max_output_tokens" {
							require.Equal(t, "disabled", gjson.GetBytes(sent, "truncation").String())
						} else {
							require.Equal(t, int64(2000), gjson.GetBytes(sent, "max_output_tokens").Int())
						}
					}
				})
			}
		}
	}
}

func TestOpenAIRequestMutationForward_EncryptedReasoningRequiresOptIn(t *testing.T) {
	for _, setting := range openAIRequestMutationForwardSettings() {
		t.Run(setting.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.5","stream":false,"store":true,"input":[{"type":"reasoning","encrypted_content":"gAAA","summary":[{"type":"summary_text","text":"keep this summary"}]},{"type":"message","role":"user","content":"continue"}]}`)
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				newOpenAIRejectedFieldTestResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`),
				newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"id":"resp_recovered","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`),
			}}
			svc := &OpenAIGatewayService{
				cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream,
				settingService: setting.service(),
			}
			result, err := svc.Forward(context.Background(), newOpenAIRejectedFieldTestContext(body), newOpenAIRejectedFieldTestAccount(), body)

			if setting.encryptedReasoningEnabled {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Len(t, upstream.bodies, 2)
				require.False(t, gjson.GetBytes(upstream.bodies[1], "input.0.encrypted_content").Exists())
			} else {
				require.Error(t, err)
				require.Nil(t, result)
				require.Len(t, upstream.bodies, 1)
			}
			require.Equal(t, "gAAA", gjson.GetBytes(upstream.bodies[0], "input.0.encrypted_content").String())
			for _, sent := range upstream.bodies {
				require.Equal(t, "keep this summary", gjson.GetBytes(sent, "input.0.summary.0.text").String())
				require.Equal(t, "continue", gjson.GetBytes(sent, "input.1.content").String())
			}
		})
	}
}

type openAIRequestMutationForwardSetting struct {
	name                      string
	value                     string
	repositoryError           bool
	rejectedFieldEnabled      bool
	encryptedReasoningEnabled bool
}

func openAIRequestMutationForwardSettings() []openAIRequestMutationForwardSetting {
	return []openAIRequestMutationForwardSetting{
		{name: "default"},
		{name: "explicit off", value: `{"openai_rejected_field_retry_enabled":false,"openai_encrypted_reasoning_retry_enabled":false}`},
		{name: "rejected fields only", value: `{"openai_rejected_field_retry_enabled":true}`, rejectedFieldEnabled: true},
		{name: "encrypted reasoning only", value: `{"openai_encrypted_reasoning_retry_enabled":true}`, encryptedReasoningEnabled: true},
		{name: "both enabled", value: `{"openai_rejected_field_retry_enabled":true,"openai_encrypted_reasoning_retry_enabled":true}`, rejectedFieldEnabled: true, encryptedReasoningEnabled: true},
		{name: "settings unavailable", repositoryError: true},
		{name: "malformed settings", value: `{"openai_rejected_field_retry_enabled":true,`},
	}
}

func (s openAIRequestMutationForwardSetting) service() *SettingService {
	if s.repositoryError {
		return NewSettingService(&openAIRequestMutationSettingRepo{err: errors.New("settings unavailable")}, nil)
	}
	if s.value == "" {
		return nil
	}
	return NewSettingService(&fallbackPolicySettingRepo{values: map[string]string{
		SettingKeyClaudeCustomization: s.value,
	}}, nil)
}
