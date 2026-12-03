//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestReportedAttemptAndSuccessPersistDistinctCharges(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, uuid.NewString())
	client := testEntClient(t)
	f := newBatchBillingFixture(t, client, 10)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", f.userID)
		require.NoError(t, err)
	})
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 0.75
	usageRepo := NewUsageLogRepository(client, integrationDB)
	billingRepo := NewUsageBillingRepository(client, integrationDB)
	svc := service.NewGatewayService(nil, nil, usageRepo, billingRepo, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	base := service.FailureBillingAttemptBase(ctx)
	id := service.FailureBillingAttemptID(base, 1)
	provenance := string(service.BillingProvenanceFailedUpstream)
	for range 2 {
		for i, account := range []int64{f.accountP, f.accountQ} {
			in := service.RecordUsageInput{User: &service.User{ID: f.userID}, APIKey: &service.APIKey{ID: f.keyA, UserID: f.userID},
				Account: &service.Account{ID: account, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey},
				Result:  &service.ForwardResult{Model: "claude-sonnet-4", RequestID: "upstream-final", Usage: service.ClaudeUsage{InputTokens: 1000, OutputTokens: 200}}}
			if i == 0 {
				in.Result.RequestID = id
				in.Result.Usage.OutputTokens = 30
				in.BillingProvenance = &provenance
			}
			require.NoError(t, svc.RecordUsage(ctx, &in))
		}
	}
	var logs, attempts, success, dedup int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE request_id=$2 AND account_id=$3 AND output_tokens=30 AND billing_provenance='failed_upstream'),count(*) FILTER(WHERE request_id=$4 AND account_id=$5 AND output_tokens=200) FROM usage_logs WHERE api_key_id=$1 AND actual_cost>0 AND rate_multiplier=0.75`, f.keyA, id, f.accountP, base, f.accountQ).Scan(&logs, &attempts, &success))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1 AND request_id IN ($2,$3)", f.keyA, id, base).Scan(&dedup))
	require.Equal(t, [4]int{2, 1, 1, 2}, [4]int{logs, attempts, success, dedup})
	t.Logf("usage_logs=%d earlier=%d successful=%d dedup=%d after replay", logs, attempts, success, dedup)
}

func TestPerRequestFailoverPersistsOneCharge(t *testing.T) {
	ctx := context.WithValue(t.Context(), ctxkey.ClientRequestID, uuid.NewString())
	client := testEntClient(t)
	f := newBatchBillingFixture(t, client, 10)
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", f.userID)
		require.NoError(t, err)
	})
	price := .25
	group := mustCreateGroup(t, client, &service.Group{Name: "per-request-" + uuid.NewString(), Platform: service.PlatformAnthropic, RateMultiplier: 1})
	group.ModelPricing = []service.ChannelModelPricing{{Models: []string{"claude-sonnet-4"}, BillingMode: service.BillingModePerRequest, PerRequestPrice: &price}}
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	bs := service.NewBillingService(cfg, nil)
	resolver := service.NewModelPricingResolver(nil, bs)
	svc := service.NewGatewayService(nil, nil, NewUsageLogRepository(client, integrationDB), NewUsageBillingRepository(client, integrationDB), nil, nil, nil, nil, cfg, nil, nil, bs, nil, nil, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, resolver, nil, nil, nil, nil)
	base := service.FailureBillingAttemptBase(ctx)
	for range 2 {
		for i, account := range []int64{f.accountP, f.accountQ} {
			id := "upstream-final"
			var provenance *string
			if i == 0 {
				id = service.FailureBillingAttemptID(base, 1)
				p := string(service.BillingProvenanceFailedUpstream)
				provenance = &p
			}
			require.NoError(t, svc.RecordUsage(ctx, &service.RecordUsageInput{BillingProvenance: provenance, User: &service.User{ID: f.userID}, APIKey: &service.APIKey{ID: f.keyA, UserID: f.userID, GroupID: &group.ID, Group: group}, Account: &service.Account{ID: account, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey}, Result: &service.ForwardResult{Model: "claude-sonnet-4", RequestID: id, Usage: service.ClaudeUsage{InputTokens: 1000, OutputTokens: 200}}}))
		}
	}
	var logs, dedup int
	var cost, balance float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(actual_cost),0) FROM usage_logs WHERE api_key_id=$1", f.keyA).Scan(&logs, &cost))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1", f.keyA).Scan(&dedup))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance FROM users WHERE id=$1", f.userID).Scan(&balance))
	require.Equal(t, 1, logs)
	require.Equal(t, 1, dedup)
	require.InDelta(t, price, cost, 1e-12)
	require.InDelta(t, 10-price, balance, 1e-12)
	t.Logf("usage_logs=%d dedup=%d actual_cost=%.2f balance=%.2f after replay", logs, dedup, cost, balance)
}
