package handler

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Preserve the configured overflow policy for ordinary usage reports.
func (h *GatewayHandler) submitForwardUsageRecordTask(ctx context.Context, result *service.ForwardResult, task service.UsageRecordTask) {
	if result.IsClaudeRefusal() {
		h.submitMandatoryUsageRecordTask(ctx, task)
		return
	}
	h.submitUsageRecordTask(ctx, task)
}
