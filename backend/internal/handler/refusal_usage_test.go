package handler

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRefusalSubmissionSurvivesOverflow(t *testing.T) {
	p := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{WorkerCount: 1, QueueSize: 1, TaskTimeout: time.Second, OverflowPolicy: "drop"})
	defer p.Stop()
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	p.Submit(func(context.Context) { close(entered); <-release })
	<-entered
	p.Submit(func(context.Context) {})
	calls := 0
	record := func(context.Context) { calls++ }
	(&GatewayHandler{usageRecordWorkerPool: p}).submitForwardUsageRecordTask(t.Context(), &service.ForwardResult{Usage: service.ClaudeUsage{StopReason: "refusal"}}, record)
	(&OpenAIGatewayHandler{usageRecordWorkerPool: p}).submitOpenAIUsageRecordTask(t.Context(), &service.OpenAIForwardResult{Usage: service.OpenAIUsage{StopDetails: &service.ClaudeStopDetails{Type: "refusal"}}}, record)
	require.Equal(t, 2, calls)
}
