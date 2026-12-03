//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAttemptSettlementRespectsResolvedPricingMode(t *testing.T) {
	for _, family := range []string{"claude", "openai"} {
		for _, mode := range []BillingMode{BillingModeToken, BillingModePerRequest} {
			t.Run(family+"/"+string(mode), func(t *testing.T) {
				logs := &openAIRecordUsageLogRepoStub{inserted: true}
				ledger := &openAIRecordUsageBillingRepoStub{}
				prices, key := advisorTestService()
				key.ID, key.UserID = 11, 22
				key.User = &User{ID: 22}
				key.Group.RateMultiplier = 1
				key.Group.ModelPricing = []ChannelModelPricing{{Models: []string{"claude-sonnet-4"}, BillingMode: mode, PerRequestPrice: billingAmount(.25), InputPrice: billingAmount(.001), OutputPrice: billingAmount(.002)}}
				account := &Account{ID: 33, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
				claude := newGatewayRecordUsageServiceWithBillingRepoForTest(logs, ledger, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
				claude.billingService, claude.resolver = prices.billingService, prices.resolver
				openai := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
				openai.billingService, openai.resolver = prices.billingService, prices.resolver
				record := func(id string, attempt bool) {
					var provenance *string
					if attempt {
						p := string(BillingProvenanceFailedUpstream)
						provenance = &p
					}
					if family == "claude" {
						require.NoError(t, claude.RecordUsage(t.Context(), &RecordUsageInput{BillingProvenance: provenance, APIKey: key, User: key.User, Account: account, Result: &ForwardResult{RequestID: id, Model: "claude-sonnet-4", Usage: ClaudeUsage{InputTokens: 100, OutputTokens: 10}}}))
					} else {
						require.NoError(t, openai.RecordUsage(t.Context(), &OpenAIRecordUsageInput{BillingProvenance: provenance, APIKey: key, User: key.User, Account: account, Result: &OpenAIForwardResult{RequestID: id, Model: "claude-sonnet-4", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 10}}}))
					}
				}
				counter := settlementCounts[string(BillingProvenanceFailedUpstream)]
				before := counter.Value()
				record(FailureBillingAttemptID("client:pricing", 1), true)
				wantAttempts := 1
				if mode != BillingModeToken {
					wantAttempts = 0
				}
				require.Equal(t, before+uint64(wantAttempts), counter.Value())
				require.Equal(t, wantAttempts, ledger.calls)
				require.Equal(t, wantAttempts, logs.calls)
				record("final", false)
				require.Equal(t, wantAttempts+1, logs.calls)
				require.Equal(t, wantAttempts+1, ledger.calls)
				record("attempt:provider-id", false)
				require.Equal(t, wantAttempts+2, logs.calls)
				require.Equal(t, wantAttempts+2, ledger.calls)
				require.Equal(t, before+uint64(wantAttempts), counter.Value())
				if mode == BillingModePerRequest {
					require.InDelta(t, .25, ledger.lastCmd.BalanceCost, 1e-12)
				}
			})
		}
	}
}
