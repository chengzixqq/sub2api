//go:build unit

package service

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestKimiK31RecordUsageBilling(t *testing.T) {
	const pro, highspeed, alias = "k3.1-pro", "k3.1-pro-highspeed", "public-kimi"
	catalog := &PricingService{cfg: &config.Config{}}
	require.NoError(t, catalog.loadPricingData(filepath.Join("..", "..", "resources", "model-pricing", "model_prices_and_context_window.json")))

	price := func(model string, input, output float64) ChannelModelPricing {
		return ChannelModelPricing{
			Platform: PlatformKimi, Models: []string{model}, BillingMode: BillingModeToken,
			InputPrice: testPtrFloat64(input / 1e6), OutputPrice: testPtrFloat64(output / 1e6),
		}
	}
	channelPrice := []ChannelModelPricing{price(pro, 3, 12)}
	aliasPrice := []ChannelModelPricing{price(alias, 2, 6)}
	for _, tc := range []struct {
		name, requested, upstream, source string
		channel, group                    []ChannelModelPricing
		wantInputPerM, wantOutputPerM     float64
		withoutCatalog                    bool
	}{
		{"pro catalog", pro, pro, BillingModelSourceUpstream, nil, nil, 2, 10, false},
		{"pro without catalog", alias, pro, BillingModelSourceUpstream, nil, aliasPrice, 2, 10, true},
		{"highspeed without catalog", highspeed, highspeed, BillingModelSourceUpstream, nil, nil, 4, 20, true},
		{"highspeed catalog", highspeed, highspeed, BillingModelSourceUpstream, nil, nil, 4, 20, false},
		{"alias billed as upstream", alias, pro, BillingModelSourceUpstream, nil, aliasPrice, 2, 10, false},
		{"alias billed as requested", alias, pro, BillingModelSourceRequested, nil, aliasPrice, 2, 6, false},
		{"channel overrides catalog", pro, pro, BillingModelSourceUpstream, channelPrice, nil, 3, 12, false},
		{"group overrides channel", pro, pro, BillingModelSourceUpstream, channelPrice, []ChannelModelPricing{price(pro, 5, 14)}, 5, 14, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &Group{ID: 100, Platform: PlatformKimi, ModelPricing: tc.group, RateMultiplier: 1}
			logs := &openAIRecordUsageLogRepoStub{inserted: true}
			users := &openAIRecordUsageUserRepoStub{}
			svc := newOpenAIRecordUsageServiceForTest(logs, users, &openAIRecordUsageSubRepoStub{}, nil)
			pricing := catalog
			if tc.withoutCatalog {
				pricing = nil
			}
			svc.billingService, svc.resolver = newTokenCostTestEnv(t, group.Platform, tc.channel, pricing)
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_kimi", tc.upstream)}
			svc.httpUpstream = upstream
			account := rawGPT56ResponsesAPIKeyAccount(tc.requested, tc.upstream)
			account.Platform = PlatformKimi
			account.Credentials["api_protocol"] = APIProtocolResponses
			body := []byte(fmt.Sprintf(`{"model":%q,"input":"hello","stream":false}`, tc.requested))
			c := adaptiveProtocolTestContext("/v1/responses", body)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			result, err := svc.Forward(t.Context(), c, account, body)
			require.NoError(t, err)
			require.Equal(t, tc.upstream, gjson.GetBytes(upstream.lastBody, "model").String())

			require.NoError(t, svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
				Result: result, APIKey: &APIKey{ID: 10, GroupID: &group.ID, Group: group},
				User: &User{ID: 20}, Account: account,
				ChannelUsageFields: ChannelUsageFields{
					OriginalModel: tc.requested, ChannelMappedModel: tc.requested, BillingModelSource: tc.source,
				},
			}))
			// The upstream response reports five input tokens and two output tokens.
			input, output := 5*tc.wantInputPerM/1e6, 2*tc.wantOutputPerM/1e6
			require.NotNil(t, logs.lastLog)
			require.Equal(t, tc.requested, logs.lastLog.RequestedModel)
			require.InDelta(t, input, logs.lastLog.InputCost, 1e-12)
			require.InDelta(t, output, logs.lastLog.OutputCost, 1e-12)
			require.InDelta(t, input+output, logs.lastLog.ActualCost, 1e-12)
			require.Equal(t, 1, users.deductCalls)
			require.InDelta(t, input+output, users.lastAmount, 1e-12)
		})
	}
}

func TestDeepSeekMessagesRecordUsageBillsForwardedEffort(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	for _, protocol := range []string{APIProtocolResponses, APIProtocolChatCompletions} {
		for _, tc := range []struct {
			name, requested, ceiling, overLimit, forwarded string
			wantCost                                       float64
		}{
			{"omitted defaults to high", "", "high", ReasoningEffortOverLimitDeny, "high", 0.018},
			{"low allowed", "low", "low", ReasoningEffortOverLimitDeny, "low", 0.0135},
			{"max downgraded to low", "max", "low", ReasoningEffortOverLimitDowngrade, "low", 0.0135},
			{"max denied", "max", "low", ReasoningEffortOverLimitDeny, "", 0},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				group := &Group{
					ID: 100, Platform: PlatformOpenAI, RateMultiplier: 1,
					MaxReasoningEffort: tc.ceiling, MaxReasoningEffortOverLimit: tc.overLimit,
					ModelPricing: []ChannelModelPricing{{
						Models: []string{model}, BillingMode: BillingModeToken,
						InputPrice: testPtrFloat64(0.001), OutputPrice: testPtrFloat64(0.002),
						ReasoningEffortMultipliers: map[string]float64{"low": 1.5, "high": 2, "max": 3},
					}},
				}
				logs := &openAIRecordUsageLogRepoStub{inserted: true}
				users := &openAIRecordUsageUserRepoStub{}
				svc := newOpenAIRecordUsageServiceForTest(logs, users, &openAIRecordUsageSubRepoStub{}, nil)
				svc.resolver = NewModelPricingResolver(nil, svc.billingService)
				account := rawGPT56ResponsesAPIKeyAccount(model, model)
				var resp *http.Response
				effortPath := "reasoning.effort"
				if protocol == APIProtocolChatCompletions {
					account.Extra = map[string]any{openai_compat.ExtraKeyResponsesMode: string(openai_compat.ResponsesSupportModeForceChatCompletions)}
					effortPath = "reasoning_effort"
					resp = newJSONResponse(http.StatusOK, fmt.Sprintf(`{"id":"chat_deepseek","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`, model))
				} else {
					resp = openAICompatSSECompletedResponse("resp_deepseek", model)
				}
				upstream := &httpUpstreamRecorder{resp: resp}
				svc.httpUpstream = upstream
				preference := ""
				if tc.requested != "" {
					preference = fmt.Sprintf(`,"output_config":{"effort":%q}`, tc.requested)
				}
				body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]%s}`, model, preference))
				c := adaptiveProtocolTestContext("/v1/messages", body)
				ctx := WithOpenAIReasoningEffortPolicyForMessages(t.Context(), body, group.MaxReasoningEffort, group.ReasoningEffortMappings, group.MaxReasoningEffortOverLimit)
				result, err := svc.ForwardAsAnthropic(ctx, c, account, body, "", "")
				if tc.forwarded == "" {
					require.True(t, IsReasoningEffortPolicyDenied(err), "got %v", err)
					require.Equal(t, http.StatusForbidden, c.Writer.Status())
					require.Empty(t, upstream.requests)
					require.Nil(t, result)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tc.forwarded, gjson.GetBytes(upstream.lastBody, effortPath).String())
				// The handler stamps the client's original preference before recording usage.
				result.RequestedReasoningEffort = CanonicalRequestedReasoningEffort(body, model)
				require.NoError(t, svc.RecordUsage(ctx, &OpenAIRecordUsageInput{
					Result: result, APIKey: &APIKey{ID: 10, GroupID: &group.ID, Group: group},
					User: &User{ID: 20}, Account: account,
				}))
				require.NotNil(t, logs.lastLog)
				require.Equal(t, tc.forwarded, optionalStringValue(logs.lastLog.ReasoningEffort))
				if tc.requested != "" {
					require.Equal(t, tc.requested, optionalStringValue(logs.lastLog.RequestedReasoningEffort))
				}
				require.InDelta(t, tc.wantCost, logs.lastLog.ActualCost, 1e-12)
				require.Equal(t, 1, users.deductCalls)
				require.InDelta(t, tc.wantCost, users.lastAmount, 1e-12)
			})
		}
	}
}
