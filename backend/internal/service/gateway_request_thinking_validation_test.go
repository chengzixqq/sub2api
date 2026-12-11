package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeOpus55DisabledIncludesUpstreamError(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"disabled"}}`)
	err := validateClaude55Request(body, "claude-opus-5-5")
	require.ErrorContains(t, err, `"thinking.type.disabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`)
}

func TestClaude55RejectedThinkingMode(t *testing.T) {
	cases := []struct {
		models       []string
		modes        []string
		modelName    string
		alternatives []string
	}{
		{
			models:       []string{"claude-opus-5-5", "anthropic/claude-opus-5.5", "us.anthropic.claude-opus-5-5", "claude-opus-5-5-thinking", "claude-opus-5-5-20261109"},
			modes:        []string{"disabled", "enabled"},
			alternatives: []string{"thinking.type.adaptive", "output_config.effort"},
		},
		{
			models:       []string{"claude-sonnet-5-5", "anthropic/claude-sonnet-5.5", "us.anthropic.claude-sonnet-5-5", "claude-sonnet-5-5-thinking", "claude-sonnet-5-5-20261109"},
			modes:        []string{"disabled", "enabled"},
			modelName:    "claude-sonnet-5-5",
			alternatives: []string{"thinking.type.adaptive", "thinking.type.between_tools"},
		},
		{
			models:       []string{"claude-haiku-5-5", "anthropic/claude-haiku-5.5", "us.anthropic.claude-haiku-5-5", "claude-haiku-5-5-thinking", "claude-haiku-5-5-20261109"},
			modes:        []string{"enabled"},
			modelName:    "claude-haiku-5-5",
			alternatives: []string{"thinking.type.adaptive", "output_config.effort"},
		},
		{
			models:       []string{"claude-fable-5-2", "anthropic/claude-fable-5-2", "global.anthropic.claude-fable-5-2", "claude-fable-5-2-thinking", "claude-fable-5-2-20261109"},
			modes:        []string{"disabled", "enabled"},
			alternatives: []string{"thinking.type.adaptive", "output_config.effort"},
		},
		{
			models:       []string{"claude-mythos-5-2", "anthropic/claude-mythos-5-2", "global.anthropic.claude-mythos-5-2", "claude-mythos-5-2-thinking", "claude-mythos-5-2-20261109"},
			modes:        []string{"disabled", "enabled"},
			alternatives: []string{"thinking.type.adaptive", "output_config.effort"},
		},
	}
	for _, tc := range cases {
		for _, model := range tc.models {
			for _, mode := range tc.modes {
				t.Run(model+"/"+mode, func(t *testing.T) {
					body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":256,"thinking":{"type":%q},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hello"}]}`, model, mode))
					wantRejection := fmt.Sprintf(`"thinking.type.%s" is not supported for this model.`, mode)
					wantModel := model
					if tc.modelName != "" {
						wantModel = tc.modelName
					}

					t.Run("validation", func(t *testing.T) {
						err := validateClaude55Request(body, model)
						require.ErrorContains(t, err, wantRejection)
						require.ErrorContains(t, err, wantModel)
						require.ErrorContains(t, err, "Omit thinking")
						for _, alternative := range tc.alternatives {
							require.ErrorContains(t, err, alternative)
						}
					})

					for _, endpoint := range []string{"messages", "chat/completions"} {
						t.Run(endpoint, func(t *testing.T) {
							upstream := &anthropicHTTPUpstreamRecorder{}
							svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
							account := newAnthropicAPIKeyAccountForTest()
							rec := httptest.NewRecorder()
							c, _ := gin.CreateTestContext(rec)
							c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, strings.NewReader(string(body)))

							var err error
							if endpoint == "messages" {
								parsed, parseErr := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
								require.NoError(t, parseErr)
								_, err = svc.Forward(c.Request.Context(), c, account, parsed)
							} else {
								_, err = svc.ForwardAsChatCompletions(c.Request.Context(), c, account, body, nil)
							}

							require.Error(t, err)
							require.Equal(t, http.StatusBadRequest, rec.Code)
							require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
							require.Nil(t, upstream.lastReq, "invalid thinking mode must be rejected before calling upstream")
							require.ErrorContains(t, err, wantRejection)
							message := gjson.GetBytes(rec.Body.Bytes(), "error.message").String()
							require.Equal(t, err.Error(), message)
							require.Contains(t, message, wantRejection)
							require.Contains(t, message, wantModel)
							require.Contains(t, message, "Omit thinking")
							for _, alternative := range tc.alternatives {
								require.Contains(t, message, alternative)
							}
						})
					}
				})
			}
		}
	}
}

func TestValidateClaude55Request_AcceptsExistingThinkingModes(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "anthropic/claude-opus-5.5", "claude-sonnet-5-5", "anthropic/claude-sonnet-5.5", "claude-haiku-5-5", "anthropic/claude-haiku-5.5", "claude-fable-5-2", "anthropic/claude-fable-5-2", "claude-mythos-5-2", "anthropic/claude-mythos-5-2"} {
		for _, thinking := range []string{"", `,"thinking":{"type":"adaptive"}`} {
			t.Run(model+"/"+thinking, func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":256,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hello"}]%s}`, model, thinking))
				require.NoError(t, validateClaude55Request(body, model))
			})
		}
	}
}

func TestValidateClaude55Request_Haiku55DisabledEfforts(t *testing.T) {
	for _, model := range []string{"claude-haiku-5-5", "anthropic/claude-haiku-5.5", "us.anthropic.claude-haiku-5-5", "claude-haiku-5-5-thinking", "claude-haiku-5-5-20261109"} {
		for _, effort := range []string{"", "low", "medium", "high"} {
			t.Run(model+"/"+effort, func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":256,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hello"}]}`, model))
				if effort != "" {
					body = []byte(fmt.Sprintf(`{"model":%q,"max_tokens":256,"thinking":{"type":"disabled"},"output_config":{"effort":%q},"messages":[{"role":"user","content":"hello"}]}`, model, effort))
				}
				require.NoError(t, validateClaude55Request(body, model))
			})
		}
	}
}

func TestValidateClaude55RequestSamplingDefaults(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2", "claude-mythos-5-2"} {
		for _, tc := range []struct {
			body    string
			wantErr string
		}{
			{body: `{}`},
			{body: `{"temperature":1}`},
			{body: `{"top_p":0.99}`},
			{body: `{"temperature":0.5}`, wantErr: "non-default temperature"},
			{body: `{"top_p":0.995}`, wantErr: "non-default top_p"},
			{body: `{"top_p":1}`, wantErr: "non-default top_p"},
			{body: `{"top_k":1}`, wantErr: "does not support top_k"},
			{body: `{"temperature":1,"top_p":0.99}`, wantErr: "does not allow temperature and top_p together"},
		} {
			t.Run(model+"/"+tc.body, func(t *testing.T) {
				body := []byte(tc.body)
				err := validateClaude55Request(body, model)
				if tc.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
				require.Equal(t, tc.body, string(body))
			})
		}
	}
}
