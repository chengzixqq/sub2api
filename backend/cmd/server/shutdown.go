package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Reserve time at the end of cleanup for queue/spool delivery, usage-log writes
// and closing both connections. The five intervening service stops reserve 5s
// together. A step that finishes early leaves its time for later steps.
const (
	flushRetryReserve      = 3 * time.Second
	drainUsageLogsReserve  = 3 * time.Second
	deferredServiceReserve = 500 * time.Millisecond
	quotaFlusherReserve    = time.Second
	billingCacheReserve    = time.Second
	applicationReserve     = 2 * time.Second
	timingWheelReserve     = 500 * time.Millisecond
	infrastructureReserve  = 2 * time.Second
	minProducerWindow      = 15 * time.Second
)

type shutdownPhase int

const (
	shutdownUsageProducer shutdownPhase = iota
	shutdownRetryWorker
	shutdownPersistence
	shutdownService
	shutdownInfrastructure
)

type shutdownStep struct {
	name    string
	fn      func(context.Context) error
	phase   shutdownPhase
	reserve time.Duration
}

func (s shutdownStep) neededForPersistence() bool {
	return s.phase == shutdownPersistence || s.phase == shutdownInfrastructure
}

type cleanupPlan struct {
	stopApplicationServices func(context.Context) error
	stopTimingWheel         func(context.Context) error
	closeInfrastructure     func(context.Context) error
	cleanup                 func()
}

type shutdownComponents struct {
	stopUsageRecordWorkerPool func(context.Context) error
	stopUsageBillingLanes     func(context.Context) error
	stopBillingRetryWorker    func(context.Context) error
	flushBillingRetryBuffer   func(context.Context) error
	drainUsageLogs            func(context.Context) error
	stopDeferredService       func(context.Context) error
	stopQuotaFlusher          func(context.Context) error
	stopBillingCacheService   func(context.Context) error
	stopApplicationServices   func(context.Context) error
	stopTimingWheel           func(context.Context) error
	closeInfrastructure       func(context.Context) error
}

func provideShutdownComponents(
	usageRecordWorkerPool *service.UsageRecordWorkerPool,
	usageBillingLanes *service.UsageBillingLaneCombiner,
	billingRetry *service.UsageBillingRetryWorker,
	usageLogs service.UsageLogRepository,
	deferred *service.DeferredService,
	quotaFlusher *service.UserPlatformQuotaUsageFlusher,
	billingCache *service.BillingCacheService,
	cleanup *cleanupPlan,
) *shutdownComponents {
	components := &shutdownComponents{
		stopUsageRecordWorkerPool: func(context.Context) error {
			if usageRecordWorkerPool != nil {
				usageRecordWorkerPool.Stop()
			}
			return nil
		},
		stopUsageBillingLanes: func(context.Context) error {
			if usageBillingLanes != nil {
				usageBillingLanes.Stop()
			}
			return nil
		},
		stopBillingRetryWorker: func(ctx context.Context) error {
			return billingRetry.StopGracefully(ctx)
		},
		flushBillingRetryBuffer: func(ctx context.Context) error {
			return billingRetry.FlushOrSpill(ctx)
		},
		stopDeferredService: func(context.Context) error {
			if deferred != nil {
				deferred.Stop()
			}
			return nil
		},
		stopQuotaFlusher: func(context.Context) error {
			if quotaFlusher != nil {
				quotaFlusher.Stop()
			}
			return nil
		},
		stopBillingCacheService: func(context.Context) error {
			if billingCache != nil {
				billingCache.Stop()
			}
			return nil
		},
	}
	if cleanup != nil {
		components.stopApplicationServices = cleanup.stopApplicationServices
		components.stopTimingWheel = cleanup.stopTimingWheel
		components.closeInfrastructure = cleanup.closeInfrastructure
	}
	if drainer, ok := usageLogs.(interface{ Drain(context.Context) error }); ok {
		components.drainUsageLogs = drainer.Drain
	}
	return components
}

func billingShutdownSteps(components shutdownComponents) []shutdownStep {
	return []shutdownStep{
		{"usage workers", components.stopUsageRecordWorkerPool, shutdownUsageProducer, 0},
		{"billing lanes", components.stopUsageBillingLanes, shutdownUsageProducer, 0},
		{"billing retry worker", components.stopBillingRetryWorker, shutdownRetryWorker, 0},
		{"billing retry buffer/spool", components.flushBillingRetryBuffer, shutdownPersistence, flushRetryReserve},
		{"usage-log batch writer", components.drainUsageLogs, shutdownPersistence, drainUsageLogsReserve},
		{"deferred service", components.stopDeferredService, shutdownService, deferredServiceReserve},
		{"quota flusher", components.stopQuotaFlusher, shutdownService, quotaFlusherReserve},
		{"billing cache", components.stopBillingCacheService, shutdownService, billingCacheReserve},
		{"remaining application services", components.stopApplicationServices, shutdownService, applicationReserve},
		{"timing wheel", components.stopTimingWheel, shutdownService, timingWheelReserve},
		{"Redis and database cleanup", components.closeInfrastructure, shutdownInfrastructure, infrastructureReserve},
	}
}

// With the default 30s cleanup, producers share one 17s deadline in dependency
// order. After a long force acknowledgement, preserve 15s for them if possible.
// In shorter configured windows, keep two thirds for producers and scale down
// the tail reservations proportionally. No phase extends the cleanup deadline.
func reserveShutdownTail(ctx context.Context, steps []shutdownStep) time.Duration {
	var total time.Duration
	for _, step := range steps {
		total += step.reserve
	}
	deadline, bounded := ctx.Deadline()
	if !bounded || total == 0 {
		return total
	}
	available := max(time.Until(deadline), 0)
	if steps[0].reserve == 0 { // The leading producer stops share the unreserved window.
		available -= min(minProducerWindow, available*2/3)
	}
	if total <= available {
		return total
	}
	scale := float64(available) / float64(total)
	var scaledTotal time.Duration
	for i := range steps {
		steps[i].reserve = time.Duration(float64(steps[i].reserve) * scale)
		scaledTotal += steps[i].reserve
	}
	return scaledTotal
}

func shutdownContext(ctx context.Context, reservedAfter time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-reservedAfter))
	}
	return context.WithCancel(ctx)
}

func waitForShutdownProducer(ctx context.Context, done <-chan struct{}, reservedAfter time.Duration) {
	if done == nil {
		return
	}
	waitCtx, cancel := shutdownContext(ctx, reservedAfter)
	defer cancel()
	select {
	case <-done:
	case <-waitCtx.Done():
	}
}

func runShutdownSteps(ctx context.Context, steps []shutdownStep) error {
	steps = slices.DeleteFunc(steps, func(step shutdownStep) bool { return step.fn == nil })
	reservedAfter := reserveShutdownTail(ctx, steps)
	var failures []error
	var unfinishedProducer <-chan struct{}
	persistenceOnly := false
	persistenceFailed := false
	for _, step := range steps {
		reservedAfter -= step.reserve
		if persistenceOnly && !step.neededForPersistence() {
			continue
		}
		if step.phase == shutdownInfrastructure {
			if persistenceFailed {
				log.Printf("[Shutdown] %s skipped because persistence failed", step.name)
				continue
			}
			// Rejoin the original Stop while the database is still writable.
			waitForShutdownProducer(ctx, unfinishedProducer, step.reserve)
		}
		stepCtx, cancel := shutdownContext(ctx, reservedAfter)
		pending, err := runShutdownStep(stepCtx, step.fn)
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", step.name, err))
			log.Printf("[Shutdown] %s failed: %v", step.name, err)
			switch step.phase {
			case shutdownUsageProducer:
				// If usage workers or lanes are still writing, stopping the
				// retry worker would remove their recovery hook.
				persistenceOnly = true
				unfinishedProducer = pending
			case shutdownPersistence:
				if !errors.Is(err, service.ErrBillingRetrySpilled) {
					persistenceFailed = true
				}
			}
			continue
		}
		log.Printf("[Shutdown] %s completed", step.name)
	}
	// A write may only fail once the connections close. Give its recovery hook
	// the unused close time to write the spool before main exits the process.
	waitForShutdownProducer(ctx, unfinishedProducer, 0)
	return errors.Join(failures...)
}

// Several legacy Stop methods wait without accepting a context. Return their
// completion signal on timeout so cleanup can rejoin the same call later.
func runShutdownStep(ctx context.Context, fn func(context.Context) error) (<-chan struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	var err error
	go func() {
		err = fn(ctx)
		close(done)
	}()
	select {
	case <-done:
		return nil, err
	case <-ctx.Done():
		return done, ctx.Err()
	}
}

func runGracefulShutdown(app *Application, cfg *config.Config, signals <-chan os.Signal) error {
	return runGracefulShutdownWithTracker(app, cfg, signals, lifecycle.Default())
}

func runGracefulShutdownWithTracker(app *Application, cfg *config.Config, signals <-chan os.Signal, tracker *lifecycle.Tracker) error {
	stopOnSecondSignal := make(chan struct{})
	go func() {
		select {
		case <-signals:
			log.Printf("[Shutdown] second signal received, exiting immediately")
			os.Exit(1)
		case <-stopOnSecondSignal:
		}
	}()
	defer close(stopOnSecondSignal)

	timeout := 120 * time.Second
	wsGrace := 30 * time.Second
	readinessDelay := time.Duration(0)
	cleanupTimeout := 30 * time.Second
	if cfg != nil {
		if cfg.Server.Shutdown.TimeoutSeconds > 0 {
			timeout = time.Duration(cfg.Server.Shutdown.TimeoutSeconds) * time.Second
		}
		if cfg.Server.Shutdown.WSGraceSeconds >= 0 {
			wsGrace = time.Duration(cfg.Server.Shutdown.WSGraceSeconds) * time.Second
		}
		if cfg.Server.Shutdown.ReadinessDelaySeconds > 0 {
			readinessDelay = time.Duration(cfg.Server.Shutdown.ReadinessDelaySeconds) * time.Second
		}
		if cfg.Server.Shutdown.CleanupTimeoutSeconds > 0 {
			cleanupTimeout = time.Duration(cfg.Server.Shutdown.CleanupTimeoutSeconds) * time.Second
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), timeout)
	defer cancelShutdown()
	if tracker == nil {
		tracker = lifecycle.Default()
	}
	tracker.BeginDrain()
	log.Printf("[Shutdown] readiness set to draining")
	if readinessDelay > 0 {
		timer := time.NewTimer(readinessDelay)
		select {
		case <-timer.C:
		case <-shutdownCtx.Done():
			log.Printf("[Shutdown] total timeout reached during readiness delay: %v", shutdownCtx.Err())
		}
		timer.Stop()
	}

	serverDone := make(chan error, 1)
	listenersClosed := make(chan struct{})
	if app != nil && app.Server != nil {
		app.Server.RegisterOnShutdown(sync.OnceFunc(func() { close(listenersClosed) }))
		go func() { serverDone <- app.Server.Shutdown(shutdownCtx) }()
	} else {
		close(listenersClosed)
		serverDone <- nil
	}
	select {
	case <-listenersClosed:
	case <-shutdownCtx.Done():
	}

	if wsGrace > 0 {
		wsCtx, cancelWSGrace := context.WithTimeout(shutdownCtx, wsGrace)
		if err := tracker.WaitBillingWebSockets(wsCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[Shutdown] waiting for WebSocket sessions: %v", err)
		}
		cancelWSGrace()
	}
	if remaining := tracker.CancelWebSockets(lifecycle.ErrServerShutdown); remaining > 0 {
		log.Printf("[Shutdown] requested %d WebSocket sessions to close", remaining)
	}
	// HTTP may already be idle while detached image generation is still billing.
	// Both get the full drain window before their contexts are cancelled.
	var httpErr error
	select {
	case httpErr = <-serverDone:
	case <-shutdownCtx.Done():
		httpErr = shutdownCtx.Err()
	}
	drainErr := errors.Join(httpErr, tracker.Wait(shutdownCtx))
	cleanupStart := time.Now()
	if drainDeadline, _ := shutdownCtx.Deadline(); drainDeadline.Before(cleanupStart) {
		cleanupStart = drainDeadline
	}
	cleanupCtx, cancelCleanup := context.WithDeadline(context.Background(), cleanupStart.Add(cleanupTimeout))
	defer cancelCleanup()

	var forcedErr error
	if drainErr != nil {
		log.Printf("[Shutdown] forcing drain: %v, in_flight=%+v", drainErr, tracker.Snapshot())
		// Bound force-close and its acknowledgements together. At least three
		// quarters of cleanup_timeout remains available for ordered cleanup.
		forceCtx, cancelForce := context.WithTimeout(cleanupCtx, cleanupTimeout/4)
		tracker.CancelWebSockets(lifecycle.ErrServerShutdown)
		tracker.CancelGoroutines(lifecycle.ErrServerShutdown)
		if app != nil && app.Server != nil {
			_, err := runShutdownStep(forceCtx, func(context.Context) error { return app.Server.Close() })
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				forcedErr = fmt.Errorf("force-closing HTTP connections: %w", err)
			}
		}
		forcedErr = errors.Join(forcedErr, tracker.Wait(forceCtx))
		cancelForce()
	}

	var cleanupErr error
	if app != nil && app.Shutdown != nil {
		steps := billingShutdownSteps(*app.Shutdown)
		if forcedErr != nil {
			log.Printf("[Shutdown] forced drain incomplete: %v, in_flight=%+v; attempting persistence", forcedErr, tracker.Snapshot())
			// Stopping producers while tracked handlers are still submitting
			// work can discard usage. Persist what they have submitted so far.
			steps = slices.DeleteFunc(steps, func(step shutdownStep) bool {
				return !step.neededForPersistence()
			})
		}
		cleanupErr = runShutdownSteps(cleanupCtx, steps)
	} else if app != nil && app.Cleanup != nil {
		_, cleanupErr = runShutdownStep(cleanupCtx, func(context.Context) error { app.Cleanup(); return nil })
	}
	return errors.Join(drainErr, forcedErr, cleanupErr)
}
