package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type shutdownUsageLogs struct{ service.UsageLogRepository }

func (shutdownUsageLogs) Drain(ctx context.Context) error { return ctx.Err() }

func newShutdownUsagePool() *service.UsageRecordWorkerPool {
	return service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{
		WorkerCount: 4, QueueSize: 16, TaskTimeout: 5 * time.Second,
	})
}

func TestGracefulShutdownDrainsQueuedUsageBeforeClosingInfrastructure(t *testing.T) {
	pool := newShutdownUsagePool()
	defer pool.Stop()
	var taskFinished atomic.Bool
	require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(context.Context) {
		time.Sleep(3500 * time.Millisecond) // Longer than the old 30s / 11 step deadline.
		taskFinished.Store(true)
	}))
	noop := func(context.Context) error { return nil }
	var closedAfterTask bool
	components := provideShutdownComponents(pool, nil, nil, shutdownUsageLogs{}, nil, nil, nil, &cleanupPlan{
		stopApplicationServices: noop,
		stopTimingWheel:         noop,
		closeInfrastructure: func(context.Context) error {
			closedAfterTask = taskFinished.Load()
			return nil
		},
	})
	err := runGracefulShutdownWithTracker(&Application{Shutdown: components}, nil, make(chan os.Signal), lifecycle.NewTracker())
	require.NoError(t, err)
	require.True(t, closedAfterTask)
}

type shutdownBillingStore struct {
	service.UsageBillingRepository
	service.BillingRetryQueue
}

func (shutdownBillingStore) Apply(context.Context, *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	return nil, driver.ErrBadConn
}

func (shutdownBillingStore) Enqueue(context.Context, service.BillingRetryEntry) (bool, error) {
	return false, driver.ErrBadConn
}

func (shutdownBillingStore) Claim(context.Context, string, int, time.Duration) ([]service.BillingRetryItem, error) {
	return nil, nil
}

func TestShutdownProducerTimeoutSpoolsLateBillingFailure(t *testing.T) {
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Server.Shutdown = config.ShutdownConfig{TimeoutSeconds: 4, CleanupTimeoutSeconds: 4}
	store := shutdownBillingStore{}
	dir := t.TempDir()
	retry := service.NewUsageBillingRetryWorker(store, nil, nil, service.BillingSpoolDirectory(dir))
	retry.Start()
	stopRetry := sync.OnceFunc(func() { require.NoError(t, retry.StopGracefully(t.Context())) })
	defer stopRetry()
	billing := service.NewBillingService(cfg, nil)
	gateway := service.NewOpenAIGatewayService(
		nil, shutdownUsageLogs{}, store, nil, nil, nil, nil, cfg,
		nil, nil, billing, nil, nil, nil, nil, nil, nil,
		service.NewModelPricingResolver(nil, billing), nil, nil, nil, nil, nil,
	)
	pool := newShutdownUsagePool()
	closed := make(chan struct{})
	closeDB := sync.OnceFunc(func() { close(closed) })
	defer pool.Stop()
	defer closeDB()

	const requestID = "late-shutdown-charge"
	taskDone := make(chan error, 1)
	require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(ctx context.Context) {
		<-closed
		time.Sleep(20 * time.Millisecond) // Billing observes the closed DB after Close returns.
		taskDone <- gateway.RecordUsage(ctx, &service.OpenAIRecordUsageInput{
			Result: &service.OpenAIForwardResult{
				RequestID: requestID, Model: "gpt-5.1",
				Usage: service.OpenAIUsage{InputTokens: 10, OutputTokens: 4},
			},
			User:                       &service.User{ID: 1},
			Account:                    &service.Account{ID: 2},
			APIKey:                     &service.APIKey{ID: 3, Group: &service.Group{ID: 1}},
			RequireUsageLogPersistence: true,
		})
	}))
	var steps []string
	components := provideShutdownComponents(pool, nil, retry, shutdownUsageLogs{}, nil, nil, nil, &cleanupPlan{
		closeInfrastructure: func(context.Context) error {
			steps = append(steps, "close")
			closeDB()
			return nil
		},
	})
	components.flushBillingRetryBuffer = func(ctx context.Context) error {
		steps = append(steps, "flush")
		return retry.FlushOrSpill(ctx)
	}
	components.drainUsageLogs = func(ctx context.Context) error {
		steps = append(steps, "drain")
		return ctx.Err()
	}
	err := runGracefulShutdownWithTracker(&Application{Shutdown: components}, cfg, make(chan os.Signal), lifecycle.NewTracker())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, []string{"flush", "drain", "close"}, steps)
	require.Same(t, retry, service.ActiveUsageBillingRetry())
	select {
	case billingErr := <-taskDone:
		require.ErrorIs(t, billingErr, service.ErrUsageBillingDeferred)
	default:
		t.Fatal("shutdown returned before late billing could use the recovery hook")
	}
	// Stop the background importer before reading the replayable file.
	stopRetry()
	files, err := filepath.Glob(filepath.Join(dir, "billing-spool", "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	var entry service.BillingRetryEntry
	require.NoError(t, json.Unmarshal(data, &entry))
	require.Equal(t, requestID, entry.RequestID)
	require.Positive(t, entry.ActualCost)
}
