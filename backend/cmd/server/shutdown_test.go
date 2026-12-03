package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestGracefulShutdownDrainsAdminQPSWebSocket(t *testing.T) {
	// The real handler and router share the process tracker. Drain a child
	// process so subsequent tests still start with a ready tracker.
	const child = "SUB2API_TEST_OPS_WS_SHUTDOWN"
	if os.Getenv(child) != "1" {
		executable, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestGracefulShutdownDrainsAdminQPSWebSocket$", "-test.timeout=15s")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	router := gin.New()
	router.Use(lifecycle.Middleware())
	const path = "/api/v1/admin/ops/ws/qps"
	router.GET(path, admin.NewOpsHandler(&service.OpsService{}).QPSWSHandler)
	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path, http.Header{"Origin": {server.URL}})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	var steps []string
	record := func(name string) func(context.Context) error {
		return func(context.Context) error { steps = append(steps, name); return nil }
	}
	app := &Application{Server: server.Config, Shutdown: &shutdownComponents{
		flushBillingRetryBuffer: record("retry"),
		drainUsageLogs:          record("logs"),
		closeInfrastructure:     record("infra"),
	}}
	cfg := &config.Config{}
	cfg.Server.Shutdown = config.ShutdownConfig{TimeoutSeconds: 4, WSGraceSeconds: 3, CleanupTimeoutSeconds: 2}
	start := time.Now()
	require.NoError(t, runGracefulShutdown(app, cfg, make(chan os.Signal)))
	require.Less(t, time.Since(start), 2*time.Second, "monitoring consumed the billing WebSocket grace")
	require.Equal(t, []string{"retry", "logs", "infra"}, steps)
	require.Zero(t, lifecycle.Default().Snapshot().HTTP)
	require.Zero(t, lifecycle.Default().Snapshot().WebSockets)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway), "%v", err)
}

func TestGracefulShutdownLetsImageTaskFinishWithinDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := lifecycle.NewTracker()
		var finished bool
		tr.Go("async_image_task", func(ctx context.Context) {
			select {
			case <-time.After(500 * time.Millisecond):
				finished = true
			case <-ctx.Done():
			}
		})
		cfg := &config.Config{}
		cfg.Server.Shutdown = config.ShutdownConfig{TimeoutSeconds: 1, CleanupTimeoutSeconds: 1}
		require.NoError(t, runGracefulShutdownWithTracker(&Application{}, cfg, make(chan os.Signal), tr))
		require.True(t, finished)
	})
}

func TestGracefulShutdownCancelsOverdueImageTaskAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := lifecycle.NewTracker()
		start := time.Now()
		var elapsed time.Duration
		var cause error
		tr.Go("async_image_task", func(ctx context.Context) {
			<-ctx.Done()
			elapsed = time.Since(start)
			cause = context.Cause(ctx)
		})
		cfg := &config.Config{}
		cfg.Server.Shutdown = config.ShutdownConfig{TimeoutSeconds: 2, CleanupTimeoutSeconds: 1}
		err := runGracefulShutdownWithTracker(&Application{}, cfg, make(chan os.Signal), tr)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, cause, lifecycle.ErrServerShutdown)
		require.Equal(t, 2*time.Second, elapsed)
	})
}

func TestForcedShutdownReservesTimeForPersistence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := lifecycle.NewTracker()
		start := time.Now()
		// Still submitting after 120s of drain and the entire 7.5s force window.
		tr.Go("straggler", func() { time.Sleep(135 * time.Second) })
		defer func() { require.NoError(t, tr.Wait(context.Background())) }()
		var steps []string
		step := func(name string, duration time.Duration) func(context.Context) error {
			return func(ctx context.Context) error {
				steps = append(steps, name)
				time.Sleep(duration)
				return ctx.Err()
			}
		}
		app := &Application{Shutdown: &shutdownComponents{
			stopUsageRecordWorkerPool: step("usage workers", 0),
			stopBillingRetryWorker:    step("stop retry", 0),
			flushBillingRetryBuffer:   step("flush", 2900*time.Millisecond),
			drainUsageLogs:            step("drain", 2900*time.Millisecond),
			stopApplicationServices:   step("services", 0),
			closeInfrastructure:       step("infra", time.Second),
		}}
		err := runGracefulShutdownWithTracker(app, nil, make(chan os.Signal), tr)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, []string{"flush", "drain", "infra"}, steps)
		require.LessOrEqual(t, time.Since(start), 150*time.Second)
	})
}

func TestBillingShutdownStepsRunInDependencyOrder(t *testing.T) {
	var got []string
	step := func(name string) func(context.Context) error {
		return func(context.Context) error {
			got = append(got, name)
			return nil
		}
	}
	components := shutdownComponents{
		stopUsageRecordWorkerPool: step("usage workers"),
		stopUsageBillingLanes:     step("billing lanes"),
		stopBillingRetryWorker:    step("billing retry worker"),
		flushBillingRetryBuffer:   step("billing retry buffer/spool"),
		drainUsageLogs:            step("usage-log batch writer"),
		stopDeferredService:       step("deferred service"),
		stopQuotaFlusher:          step("quota flusher"),
		stopBillingCacheService:   step("billing cache"),
		stopApplicationServices:   step("remaining application services"),
		stopTimingWheel:           step("timing wheel"),
		closeInfrastructure:       step("redis and database cleanup"),
	}

	require.NoError(t, runShutdownSteps(t.Context(), billingShutdownSteps(components)))

	require.Equal(t, []string{
		"usage workers",
		"billing lanes",
		"billing retry worker",
		"billing retry buffer/spool",
		"usage-log batch writer",
		"deferred service",
		"quota flusher",
		"billing cache",
		"remaining application services",
		"timing wheel",
		"redis and database cleanup",
	}, got)
}

func TestForcedShutdownAcknowledgedDrainLeavesTimeForUsageWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := lifecycle.NewTracker()
		tr.Go("late acknowledgement", func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(7400 * time.Millisecond) // Almost the full force window.
		})
		noop := func(context.Context) error { return nil }
		components := provideShutdownComponents(nil, nil, nil, shutdownUsageLogs{}, nil, nil, nil, &cleanupPlan{
			stopApplicationServices: noop, stopTimingWheel: noop, closeInfrastructure: noop,
		})
		var workerWindow time.Duration
		components.stopUsageRecordWorkerPool = func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			workerWindow = time.Until(deadline)
			return nil
		}
		err := runGracefulShutdownWithTracker(&Application{Shutdown: components}, nil, make(chan os.Signal), tr)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.GreaterOrEqual(t, workerWindow, 15*time.Second)
	})
}

func TestBillingShutdownContinuesAfterComponentError(t *testing.T) {
	var got []string
	components := shutdownComponents{
		stopBillingRetryWorker: func(context.Context) error {
			got = append(got, "stop retry")
			return context.DeadlineExceeded
		},
		stopTimingWheel: func(context.Context) error {
			got = append(got, "timing wheel")
			return nil
		},
		closeInfrastructure: func(context.Context) error { got = append(got, "infra"); return nil },
	}

	err := runShutdownSteps(context.Background(), billingShutdownSteps(components))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, []string{"stop retry", "timing wheel", "infra"}, got)
}

func TestBillingShutdownSkipsInfrastructureCleanupWhenDurabilityStepFails(t *testing.T) {
	var got []string
	step := func(name string) func(context.Context) error {
		return func(context.Context) error {
			got = append(got, name)
			return nil
		}
	}
	components := shutdownComponents{
		stopUsageRecordWorkerPool: step("usage workers"),
		stopUsageBillingLanes:     step("billing lanes"),
		stopBillingRetryWorker:    step("billing retry worker"),
		flushBillingRetryBuffer: func(context.Context) error {
			got = append(got, "billing retry buffer/spool")
			return nil
		},
		drainUsageLogs: func(context.Context) error {
			got = append(got, "usage-log batch writer")
			return context.DeadlineExceeded
		},
		stopDeferredService:     step("deferred service"),
		stopQuotaFlusher:        step("quota flusher"),
		stopBillingCacheService: step("billing cache"),
		stopApplicationServices: step("remaining application services"),
		stopTimingWheel:         step("timing wheel"),
		closeInfrastructure:     step("redis and database cleanup"),
	}

	err := runShutdownSteps(context.Background(), billingShutdownSteps(components))

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, []string{
		"usage workers",
		"billing lanes",
		"billing retry worker",
		"billing retry buffer/spool",
		"usage-log batch writer",
		"deferred service",
		"quota flusher",
		"billing cache",
		"remaining application services",
		"timing wheel",
	}, got)
}

func TestBillingShutdownClosesInfrastructureAfterDurableSpill(t *testing.T) {
	var closed bool
	components := shutdownComponents{
		flushBillingRetryBuffer: func(context.Context) error { return service.ErrBillingRetrySpilled },
		closeInfrastructure:     func(context.Context) error { closed = true; return nil },
	}
	err := runShutdownSteps(t.Context(), billingShutdownSteps(components))
	require.ErrorIs(t, err, service.ErrBillingRetrySpilled)
	require.True(t, closed)
}

func TestShutdownPersistenceStepsHaveIndependentDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type attempt struct {
			name   string
			window time.Duration
		}
		attempted := make(chan attempt, 5)
		report := func(ctx context.Context, name string) {
			deadline, _ := ctx.Deadline()
			attempted <- attempt{name, time.Until(deadline)}
		}
		components := shutdownComponents{
			stopUsageRecordWorkerPool: func(context.Context) error { return nil },
			stopUsageBillingLanes: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
			stopBillingRetryWorker: func(ctx context.Context) error { report(ctx, "stop retry"); return nil },
			flushBillingRetryBuffer: func(ctx context.Context) error {
				report(ctx, "flush")
				<-ctx.Done()
				return ctx.Err()
			},
			drainUsageLogs: func(ctx context.Context) error {
				report(ctx, "drain")
				return ctx.Err()
			},
			stopTimingWheel:     func(ctx context.Context) error { report(ctx, "wheel"); return nil },
			closeInfrastructure: func(ctx context.Context) error { report(ctx, "infra"); return nil },
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		err := runShutdownSteps(ctx, billingShutdownSteps(components))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Len(t, attempted, 2)
		for _, want := range []string{"flush", "drain"} {
			got := <-attempted
			require.Equal(t, want, got.name)
			require.GreaterOrEqual(t, got.window, 3*time.Second)
		}
	})
}

func TestShutdownDoesNotRepeatCleanupAfterPersistenceFailure(t *testing.T) {
	var closed bool
	app := &Application{
		Cleanup: func() { closed = true },
		Shutdown: &shutdownComponents{
			flushBillingRetryBuffer: func(context.Context) error { return context.DeadlineExceeded },
			closeInfrastructure:     func(context.Context) error { closed = true; return nil },
		},
	}
	err := runGracefulShutdownWithTracker(app, nil, make(chan os.Signal), lifecycle.NewTracker())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, closed)
}

func TestShutdownWaitsForTimedOutProducerBeforeClosingInfrastructure(t *testing.T) {
	for _, producer := range []string{"usage workers", "billing lanes"} {
		t.Run(producer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var steps []string
				record := func(name string) func(context.Context) error {
					return func(context.Context) error { steps = append(steps, name); return nil }
				}
				var finished atomic.Bool
				stop := func(context.Context) error {
					time.Sleep(27 * time.Second)
					finished.Store(true)
					return nil
				}
				var closedAfterProducer bool
				c := shutdownComponents{
					stopUsageRecordWorkerPool: record("usage workers"),
					stopUsageBillingLanes:     record("billing lanes"),
					stopBillingRetryWorker:    record("stop retry"),
					flushBillingRetryBuffer:   record("flush"),
					drainUsageLogs:            record("drain"),
					stopApplicationServices:   record("services"),
					closeInfrastructure: func(context.Context) error {
						steps = append(steps, "close")
						closedAfterProducer = finished.Load()
						return nil
					},
				}
				wantSteps := []string{"flush", "drain", "close"}
				if producer == "usage workers" {
					c.stopUsageRecordWorkerPool = stop
				} else {
					c.stopUsageBillingLanes = stop
					wantSteps = append([]string{"usage workers"}, wantSteps...)
				}
				err := runGracefulShutdownWithTracker(&Application{Shutdown: &c}, nil, make(chan os.Signal), lifecycle.NewTracker())
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, wantSteps, steps)
				require.True(t, closedAfterProducer)
			})
		})
	}
}

func TestShutdownBoundsWaitForProducerAfterInfrastructureClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		release := make(chan struct{})
		defer close(release)
		var closedAt time.Duration
		c := shutdownComponents{
			stopUsageRecordWorkerPool: func(context.Context) error { <-release; return nil },
			flushBillingRetryBuffer:   func(ctx context.Context) error { return ctx.Err() },
			drainUsageLogs:            func(ctx context.Context) error { return ctx.Err() },
			closeInfrastructure:       func(context.Context) error { closedAt = time.Since(start); return nil },
		}
		err := runGracefulShutdownWithTracker(&Application{Shutdown: &c}, nil, make(chan os.Signal), lifecycle.NewTracker())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 28*time.Second, closedAt)
		require.Equal(t, 30*time.Second, time.Since(start))
	})
}

func TestGracefulShutdownWaitsForHandlerBillingAfterHTTPTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tracker := lifecycle.NewTracker()
	billingDone := make(chan struct{})
	requestStarted := make(chan struct{})
	router := gin.New()
	router.Use(tracker.Middleware())
	router.GET("/slow", func(c *gin.Context) {
		close(requestStarted)
		<-c.Request.Context().Done()
		close(billingDone)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{Handler: router}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		response, requestErr := http.Get("http://" + listener.Addr().String() + "/slow")
		if requestErr == nil {
			_ = response.Body.Close()
		}
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("request handler did not start")
	}

	var billingHookSawCompletedRequest bool
	components := &shutdownComponents{
		stopUsageRecordWorkerPool: func(context.Context) error {
			select {
			case <-billingDone:
				billingHookSawCompletedRequest = true
			default:
			}
			return nil
		},
	}
	app := &Application{
		Server:   server,
		Shutdown: components,
	}
	cfg := &config.Config{}
	cfg.Server.Shutdown.TimeoutSeconds = 1
	cfg.Server.Shutdown.WSGraceSeconds = 0
	cfg.Server.Shutdown.CleanupTimeoutSeconds = 1

	require.ErrorIs(t, runGracefulShutdownWithTracker(app, cfg, make(chan os.Signal, 2), tracker), context.DeadlineExceeded)

	require.True(t, billingHookSawCompletedRequest, "billing components must stay available until timed-out handlers finish")
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("HTTP request did not finish after shutdown")
	}
	select {
	case <-billingDone:
	case <-time.After(time.Second):
		t.Fatal("handler billing did not finish after connection close")
	}
}

func TestGracefulShutdownDetachesLiveObserverBeforeWaiting(t *testing.T) {
	tracker := lifecycle.NewTracker()
	started := make(chan struct{})
	release := make(chan struct{})
	cancelCause := make(chan error, 1)
	tracker.Go("openai_live_observer", func(ctx context.Context) {
		close(started)
		select {
		case <-ctx.Done():
			cancelCause <- context.Cause(ctx)
		case <-release:
		}
	})
	<-started

	cfg := &config.Config{}
	cfg.Server.Shutdown.TimeoutSeconds = 1
	cfg.Server.Shutdown.WSGraceSeconds = 0
	cfg.Server.Shutdown.CleanupTimeoutSeconds = 1
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- runGracefulShutdownWithTracker(&Application{Shutdown: &shutdownComponents{}}, cfg, make(chan os.Signal, 2), tracker)
	}()

	select {
	case err := <-shutdownDone:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		close(release)
		<-shutdownDone
		t.Fatal("shutdown waited on detached work without cancelling its context")
	}

	select {
	case cause := <-cancelCause:
		require.ErrorIs(t, cause, lifecycle.ErrServerShutdown)
	default:
		t.Fatal("shutdown completed without cancelling detached work")
	}
}

func TestGracefulShutdownBoundsWaitForUnfinishedTrackedWork(t *testing.T) {
	tracker := lifecycle.NewTracker()
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	tracker.Go("stubborn_task", func(context.Context) {
		<-release
	})

	var stopped atomic.Bool
	components := &shutdownComponents{
		stopUsageRecordWorkerPool: func(context.Context) error {
			stopped.Store(true)
			return nil
		},
	}
	cfg := &config.Config{}
	cfg.Server.Shutdown.TimeoutSeconds = 1
	cfg.Server.Shutdown.WSGraceSeconds = 0
	cfg.Server.Shutdown.CleanupTimeoutSeconds = 1

	shutdownDone := make(chan error, 1)
	startedAt := time.Now()
	go func() {
		shutdownDone <- runGracefulShutdownWithTracker(&Application{Shutdown: components}, cfg, make(chan os.Signal, 2), tracker)
	}()

	select {
	case err := <-shutdownDone:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(startedAt), 2500*time.Millisecond)
	case <-time.After(2500 * time.Millisecond):
		releaseOnce.Do(func() { close(release) })
		<-shutdownDone
		t.Fatal("shutdown waited indefinitely for tracked work after its total and cleanup timeouts")
	}

	releaseOnce.Do(func() { close(release) })
	require.False(t, stopped.Load(), "billing components must remain open while tracked work is unfinished")
	require.NoError(t, tracker.Wait(context.Background()))
}
