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

func TestClaude55RejectedThinkingMode(t *testing.T) {
	cases := []struct {
		models []string
		modes  []string
	}{
		{
			models: []string{"claude-opus-5-5", "anthropic/claude-opus-5.5", "us.anthropic.claude-opus-5-5", "claude-opus-5-5-thinking", "claude-opus-5-5-20261109"},
			modes:  []string{"disabled", "enabled"},
		},
		{
			models: []string{"claude-sonnet-5-5", "anthropic/claude-sonnet-5.5", "us.anthropic.claude-sonnet-5-5", "claude-sonnet-5-5-thinking", "claude-sonnet-5-5-20261109"},
			modes:  []string{"disabled", "enabled"},
		},
		{
			models: []string{"claude-haiku-5-5", "anthropic/claude-haiku-5.5", "us.anthropic.claude-haiku-5-5", "claude-haiku-5-5-thinking", "claude-haiku-5-5-20261109"},
			modes:  []string{"enabled"},
		},
		{
			models: []string{"claude-fable-5-2", "anthropic/claude-fable-5-2", "global.anthropic.claude-fable-5-2", "claude-fable-5-2-thinking", "claude-fable-5-2-20261109"},
			modes:  []string{"disabled", "enabled"},
		},
		{
			models: []string{"claude-mythos-5-2", "anthropic/claude-mythos-5-2", "global.anthropic.claude-mythos-5-2", "claude-mythos-5-2-thinking", "claude-mythos-5-2-20261109"},
			modes:  []string{"disabled", "enabled"},
		},
	}
	for _, tc := range cases {
		for _, model := range tc.models {
			for _, mode := range tc.modes {
				t.Run(model+"/"+mode, func(t *testing.T) {
					body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":256,"thinking":{"type":%q},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hello"}]}`, model, mode))
					wantMode := "received thinking.type=" + mode

					t.Run("validation", func(t *testing.T) {
						err := validateClaude55Request(body, model)
						require.ErrorContains(t, err, wantMode)
						require.ErrorContains(t, err, "requires adaptive thinking")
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
							require.ErrorContains(t, err, wantMode)
							message := gjson.GetBytes(rec.Body.Bytes(), "error.message").String()
							require.Equal(t, err.Error(), message)
							require.Contains(t, message, wantMode)
							require.Contains(t, message, "requires adaptive thinking")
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
