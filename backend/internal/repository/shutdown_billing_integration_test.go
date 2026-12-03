//go:build integration

package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestShutdownDrainsSlowSSEBillingBeforeDatabaseCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := testEntClient(t)
	fixture := newBatchBillingFixture(t, client, 10)
	require.NoError(t, integrationRedis.Ping(ctx).Err())
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM usage_logs WHERE user_id = $1", fixture.userID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(), "DELETE FROM usage_billing_retry_queue WHERE user_id = $1", fixture.userID)
		require.NoError(t, err)
	})

	billingRepo := NewUsageBillingRepository(client, integrationDB)
	raw, ok := billingRepo.(service.UsageBillingWithUsageLogRepository)
	require.True(t, ok)
	lanes := service.NewUsageBillingLaneCombiner(billingRepo)
	usageLogs := NewUsageLogRepository(client, integrationDB)
	cache := NewBillingCache(testRedis(t))
	require.NoError(t, cache.SetUserBalance(ctx, fixture.userID, 10))
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1.25
	billingCache := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	workerPool := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{
		WorkerCount:    1,
		QueueSize:      8,
		TaskTimeout:    5 * time.Second,
		OverflowPolicy: config.UsageRecordOverflowPolicyDrop,
	})
	retryWorker := service.NewUsageBillingRetryWorker(
		NewBillingRetryQueue(integrationDB, client),
		raw,
		billingCache,
		service.BillingSpoolDirectory(t.TempDir()),
	)
	retryWorker.Start()
	gateway := service.NewGatewayService(
		nil, nil, usageLogs, lanes, nil, nil, nil, nil, cfg, nil, nil,
		service.NewBillingService(cfg, nil), nil, billingCache, nil, nil,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)

	requestID := uuid.NewString()
	accountMultiplier := 1.5
	billingInput := &service.RecordUsageInput{
		Result: &service.ForwardResult{
			RequestID: requestID,
			Model:     "claude-sonnet-4",
			Usage:     service.ClaudeUsage{InputTokens: 10000, OutputTokens: 1000},
		},
		User:          &service.User{ID: fixture.userID},
		APIKey:        &service.APIKey{ID: fixture.keyA, Quota: 5, RateLimit5h: 5},
		APIKeyService: &service.APIKeyService{},
		Account: &service.Account{
			ID: fixture.accountP, Type: service.AccountTypeAPIKey,
			Extra: map[string]any{"quota_limit": 6.0}, RateMultiplier: &accountMultiplier,
		},
	}

	gin.SetMode(gin.TestMode)
	tracker := lifecycle.NewTracker()
	router := gin.New()
	router.Use(tracker.Middleware())
	streamStarted := make(chan struct{})
	finishStream := make(chan struct{})
	var finishStreamOnce sync.Once
	finishSSE := func() {
		finishStreamOnce.Do(func() { close(finishStream) })
	}
	billingTaskResult := make(chan error, 1)
	router.GET("/slow-sse", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(c.Writer, "data: stream-open\n\n")
		c.Writer.Flush()
		close(streamStarted)
		<-finishStream
		mode := workerPool.Submit(func(taskCtx context.Context) {
			billingTaskResult <- gateway.RecordUsage(taskCtx, billingInput)
		})
		if mode.Dropped() {
			billingTaskResult <- fmt.Errorf("billing task was not submitted: %s", mode)
		}
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{Handler: router}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		finishSSE()
		_ = server.Close()
		<-serveDone
		workerPool.Stop()
		lanes.Stop()
		_ = retryWorker.StopGracefully(context.Background())
		_ = retryWorker.FlushOrSpill(context.Background())
		_ = usageLogs.(interface{ Drain(context.Context) error }).Drain(context.Background())
		billingCache.Stop()
	})

	responseDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String() + "/slow-sse")
		if requestErr != nil {
			responseDone <- requestErr
			return
		}
		responseDone <- response.Body.Close()
	}()
	select {
	case <-streamStarted:
	case <-ctx.Done():
		t.Fatal("slow SSE handler did not start")
	}

	tracker.BeginDrain()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- server.Shutdown(ctx) }()
	select {
	case err := <-shutdownDone:
		t.Fatalf("HTTP shutdown returned while the SSE handler was still active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	finishSSE()
	require.NoError(t, <-responseDone)
	require.NoError(t, <-shutdownDone)
	require.NoError(t, tracker.Wait(ctx))

	// The usage worker can still be processing after the SSE handler returns.
	// Stop it before the billing lanes and persistent stores, as shutdown does.
	workerPool.Stop()
	lanes.Stop()
	require.NoError(t, retryWorker.StopGracefully(ctx))
	require.NoError(t, retryWorker.FlushOrSpill(ctx))
	require.NoError(t, usageLogs.(interface{ Drain(context.Context) error }).Drain(ctx))
	billingCache.Stop()
	require.NoError(t, <-billingTaskResult)

	var usageRows int
	var actualCost float64
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		"SELECT count(*), coalesce(max(actual_cost), 0) FROM usage_logs WHERE request_id = $1 AND user_id = $2",
		requestID, fixture.userID,
	).Scan(&usageRows, &actualCost))
	require.Equal(t, 1, usageRows)
	require.Equal(t, .05625, actualCost)
	require.Equal(t, "9.94375000", readBatchBillingState(t, ctx, fixture).balance)
}

func TestShutdownSpoolsBillingWhenDatabaseIsUnavailableAndReplaysAfterRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := testEntClient(t)
	fixture := newBatchBillingFixture(t, client, 10)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM usage_logs WHERE user_id = $1", fixture.userID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(), "DELETE FROM usage_billing_retry_queue WHERE user_id = $1", fixture.userID)
		require.NoError(t, err)
	})

	raw, ok := NewUsageBillingRepository(client, integrationDB).(service.UsageBillingWithUsageLogRepository)
	require.True(t, ok)
	cache := NewBillingCache(testRedis(t))
	require.NoError(t, cache.SetUserBalance(ctx, fixture.userID, 10))
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1.25
	billingCache := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)

	closedDB, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	require.NoError(t, closedDB.Close())
	spoolDirectory := t.TempDir()
	shutdownWorker := service.NewUsageBillingRetryWorker(
		NewBillingRetryQueue(closedDB, client),
		raw,
		billingCache,
		service.BillingSpoolDirectory(spoolDirectory),
	)
	shutdownWorker.Start()

	failingBilling := &failingFirstBillingApply{raw, driver.ErrBadConn}
	gateway := service.NewGatewayService(
		nil, nil, NewUsageLogRepository(client, integrationDB), failingBilling,
		nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil),
		nil, billingCache, nil, nil, &service.DeferredService{}, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil,
	)
	requestID := uuid.NewString()
	accountMultiplier := 1.5
	input := &service.RecordUsageInput{
		Result:        &service.ForwardResult{RequestID: requestID, Model: "claude-sonnet-4", Usage: service.ClaudeUsage{InputTokens: 10000, OutputTokens: 1000}},
		User:          &service.User{ID: fixture.userID},
		APIKey:        &service.APIKey{ID: fixture.keyA, Quota: 5, RateLimit5h: 5},
		APIKeyService: &service.APIKeyService{},
		Account:       &service.Account{ID: fixture.accountP, Type: service.AccountTypeAPIKey, Extra: map[string]any{"quota_limit": 6.0}, RateMultiplier: &accountMultiplier},
	}
	require.ErrorIs(t, gateway.RecordUsage(ctx, input), service.ErrUsageBillingDeferred)
	require.NoError(t, shutdownWorker.StopGracefully(ctx))
	require.Error(t, shutdownWorker.FlushOrSpill(ctx))
	spoolFiles, err := os.ReadDir(filepath.Join(spoolDirectory, "billing-spool"))
	require.NoError(t, err)
	var durableSpoolFound bool
	for _, file := range spoolFiles {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".jsonl") {
			continue
		}
		info, infoErr := file.Info()
		require.NoError(t, infoErr)
		if info.Size() > 0 {
			durableSpoolFound = true
			break
		}
	}
	require.True(t, durableSpoolFound, "shutdown must persist retry payload before the database becomes available again")

	restartWorker := service.NewUsageBillingRetryWorker(
		NewBillingRetryQueue(integrationDB, client), raw, billingCache, service.BillingSpoolDirectory(spoolDirectory),
	)
	restartWorker.Start()
	require.Eventually(t, func() bool {
		var count int
		var balance string
		if integrationDB.QueryRowContext(ctx,
			"SELECT count(*) FROM usage_logs WHERE request_id = $1 AND user_id = $2", requestID, fixture.userID,
		).Scan(&count) != nil {
			return false
		}
		if integrationDB.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id = $1", fixture.userID).Scan(&balance) != nil {
			return false
		}
		return count == 1 && balance == "9.94375000"
	}, 12*time.Second, 50*time.Millisecond)
	require.NoError(t, restartWorker.StopGracefully(ctx))
	require.NoError(t, restartWorker.FlushOrSpill(ctx))

	state := readBatchBillingState(t, ctx, fixture)
	require.Equal(t, "9.94375000", state.balance)
	require.Equal(t, "0.05625000", state.keyAUsed)
	var usageRows int
	var actualCost float64
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		"SELECT count(*), coalesce(max(actual_cost), 0) FROM usage_logs WHERE request_id = $1 AND user_id = $2",
		requestID, fixture.userID,
	).Scan(&usageRows, &actualCost))
	require.Equal(t, 1, usageRows)
	require.Equal(t, .05625, actualCost)
}
