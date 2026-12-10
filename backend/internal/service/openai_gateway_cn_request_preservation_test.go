package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestForwardNativeCNResponsesPreservesExplicitContinuationAndStore(t *testing.T) {
	for _, platform := range []string{PlatformDeepseek, PlatformKimi, PlatformMiniMax} {
		for _, protocol := range []string{APIProtocolResponses, APIProtocolAdaptive} {
			for _, store := range []string{"true", "false", "null"} {
				t.Run(platform+"/"+protocol+"/store_"+store, func(t *testing.T) {
					body := []byte(`{"model":"test-model","stream":false,"store":` + store + `,"max_output_tokens":2000,"previous_response_id":"resp_prior_history","input":"current increment"}`)
					account := &Account{
						ID: 42, Platform: platform, Type: AccountTypeAPIKey,
						Credentials: map[string]any{"api_key": "sk-test", "api_protocol": protocol},
					}
					upstream := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK,
						`{"id":"resp_next","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
					svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: upstream}
					result, err := svc.Forward(context.Background(), newDeepSeekChatFallbackContext(t, body), account, body)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Len(t, upstream.bodies, 1)
					require.Equal(t, int64(2000), gjson.GetBytes(upstream.lastBody, "max_output_tokens").Int())
					require.Equal(t, "resp_prior_history", gjson.GetBytes(upstream.lastBody, "previous_response_id").String())
					require.Equal(t, store, gjson.GetBytes(upstream.lastBody, "store").Raw)
					require.Equal(t, "current increment", gjson.GetBytes(upstream.lastBody, "input").String())
				})
			}
		}
	}
}

func TestNormalizeNativeCNResponsesDefaultsStoreOnlyWhenOmitted(t *testing.T) {
	account := &Account{Platform: PlatformDeepseek, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_protocol": APIProtocolResponses}}
	body := []byte(`{"model":"deepseek-flash","input":"hello"}`)
	got := normalizeDeepSeekResponsesRequestBody(account, body)
	require.Equal(t, "false", gjson.GetBytes(got, "store").Raw)
	require.Equal(t, "hello", gjson.GetBytes(got, "input").String())
}

func TestForwardNativeResponsesPreservesExplicitLimitsAndCacheSettings(t *testing.T) {
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek, PlatformKimi, PlatformMiniMax, PlatformOpenCodeGo, PlatformCommandCode} {
		for _, limitField := range []string{"max_output_tokens", "max_completion_tokens", "max_tokens"} {
			t.Run(platform+"/"+limitField, func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":"gpt-5.6-luna","stream":false,%q:2000,"prompt_cache_retention":"24h","safety_identifier":"user-explicit","prompt_cache_options":{"ttl":"30m"},"input":"hello"}`, limitField))
				account := &Account{
					ID: 42, Platform: platform, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-test", "api_protocol": APIProtocolResponses},
				}
				upstream := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK,
					`{"id":"resp_next","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
				svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: upstream}
				result, err := svc.Forward(context.Background(), newDeepSeekChatFallbackContext(t, body), account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Len(t, upstream.bodies, 1)
				require.Equal(t, int64(2000), gjson.GetBytes(upstream.lastBody, "max_output_tokens").Int())
				require.False(t, gjson.GetBytes(upstream.lastBody, "max_tokens").Exists())
				require.False(t, gjson.GetBytes(upstream.lastBody, "max_completion_tokens").Exists())
				require.Equal(t, "24h", gjson.GetBytes(upstream.lastBody, "prompt_cache_retention").String())
				require.Equal(t, "user-explicit", gjson.GetBytes(upstream.lastBody, "safety_identifier").String())
				require.JSONEq(t, `{"ttl":"30m"}`, gjson.GetBytes(upstream.lastBody, "prompt_cache_options").Raw)
				require.Equal(t, "hello", gjson.GetBytes(upstream.lastBody, "input").String())
			})
		}
	}
}

func TestForwardNativeResponsesPreservesExplicitVerbosity(t *testing.T) {
	for _, requestedModel := range []string{"gpt-5.2", "mapped-gpt"} {
		t.Run(requestedModel, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"text":{"verbosity":"low","format":{"type":"text"}},"input":"hello"}`, requestedModel))
			account := &Account{
				ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key": "sk-test", "api_protocol": APIProtocolResponses,
					"model_mapping": map[string]any{"mapped-gpt": "gpt-5.2"},
				},
			}
			upstream := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK,
				`{"id":"resp_next","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
			svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: upstream}
			result, err := svc.Forward(context.Background(), newDeepSeekChatFallbackContext(t, body), account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.bodies, 1)
			require.Equal(t, "gpt-5.2", gjson.GetBytes(upstream.lastBody, "model").String())
			require.JSONEq(t, `{"verbosity":"low","format":{"type":"text"}}`, gjson.GetBytes(upstream.lastBody, "text").Raw)
		})
	}
}
