package handler

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type pendingBillingAttempt struct {
	decision service.FailureBillingDecision
	account  *service.Account
	sink     failureSettlementSink
}

func (g *billingSettlementGuard) stashAttemptSettlement() {
	if g.account == nil || g.videoCount > 0 || g.attemptSink == nil || g.settled {
		return
	}
	in := g.failureBillingInput()
	in.UpstreamUsageOnly = true
	in.SearchCount, in.NativeSearchCount = 0, 0
	in.ReportedPartialOutput = max(in.ReportedPartialOutput, g.reportedOutputFloor)
	d := service.DecideFailureBilling(in)
	if !d.Billable {
		return
	}
	if g.deps.attemptBase == "" {
		g.deps.attemptBase = service.FailureBillingAttemptBase(context.Background())
	}
	d.RequestID = service.FailureBillingAttemptID(g.deps.attemptBase, g.attemptNo)
	// Bound memory even if configuration permits more than sixteen retries.
	if len(g.pendingAttempts) == 16 {
		g.flushAttempts()
	}
	g.pendingAttempts = append(g.pendingAttempts, pendingBillingAttempt{d, g.account, g.attemptSink})
}

func (g *billingSettlementGuard) flushAttempts() {
	for _, p := range g.pendingAttempts {
		p.sink(p.decision, p.account)
	}
	g.pendingAttempts = nil
}

func (h *OpenAIGatewayHandler) submitForwardOutcomeUsage(ctx context.Context, result *service.OpenAIForwardResult, err error, task service.UsageRecordTask) {
	if err != nil {
		h.submitMandatoryUsageRecordTask(ctx, task)
		return
	}
	h.submitOpenAIUsageRecordTask(ctx, result, task)
}
