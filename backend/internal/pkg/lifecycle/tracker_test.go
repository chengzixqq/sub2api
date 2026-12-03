package lifecycle

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestTrackerTracksHTTPAndSkipsProbes(t *testing.T) {
	tr := NewTracker()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(tr.Middleware())
	r.GET("/work", func(c *gin.Context) { require.Equal(t, int64(1), tr.Snapshot().HTTP) })
	r.GET("/health", func(c *gin.Context) { require.Zero(t, tr.Snapshot().HTTP) })
	r.GET("/readyz", func(c *gin.Context) { require.Zero(t, tr.Snapshot().HTTP) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/work", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/health", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, int64(0), tr.Snapshot().HTTP)
}

func TestTrackerWaitDeadlineAndCancelWebSockets(t *testing.T) {
	tr := NewTracker()
	ctx, done := tr.TrackWebSocket(context.Background(), "grok")
	tr.BeginDrain()
	require.True(t, tr.Draining())
	ctxWait, cancelWait := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelWait()
	require.ErrorIs(t, tr.Wait(ctxWait), context.DeadlineExceeded)
	done()
	require.NoError(t, tr.Wait(context.Background()))
	_ = ctx
}

func TestTrackerCancelWebSocketsUsesCauseAndDoneIsIdempotent(t *testing.T) {
	tr := NewTracker()
	ctx, done := tr.TrackWebSocket(context.Background(), "responses")
	cause := errors.New("server shutdown")
	require.Equal(t, 1, tr.CancelWebSockets(cause))
	require.ErrorIs(t, context.Cause(ctx), cause)
	done()
	done()
	require.Equal(t, int64(0), tr.Snapshot().WebSockets)
}

func TestTrackerCancelsWebSocketsStartedAfterShutdownCancellation(t *testing.T) {
	tr := NewTracker()
	tr.BeginDrain()
	cause := errors.New("server shutdown")
	require.Zero(t, tr.CancelWebSockets(cause))

	ctx, done := tr.TrackWebSocket(context.Background(), "responses")
	defer done()

	require.ErrorIs(t, context.Cause(ctx), cause)
}

func TestTrackerGoWaitsAndRecoversPanic(t *testing.T) {
	tr := NewTracker()
	var ran atomic.Bool
	tr.Go("cleanup", func(context.Context) { ran.Store(true); panic("boom") })
	require.NoError(t, tr.Wait(context.Background()))
	require.True(t, ran.Load())
	require.Equal(t, int64(0), tr.Snapshot().Goroutines)
}

func TestBeginDrainCancelsOnlyNonBillingWebSocketsIncludingLateUpgrades(t *testing.T) {
	tr := NewTracker()
	ops, doneOps := tr.TrackWebSocket(t.Context(), "admin_ops_qps")
	defer doneOps()
	billing, doneBilling := tr.TrackWebSocket(t.Context(), "openai_responses")
	defer doneBilling()

	tr.BeginDrain()
	require.ErrorIs(t, context.Cause(ops), ErrServerShutdown)
	require.NoError(t, billing.Err())
	late, doneLate := tr.TrackWebSocket(t.Context(), "admin_ops_qps")
	defer doneLate()
	require.ErrorIs(t, context.Cause(late), ErrServerShutdown)
	doneBilling()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.NoError(t, tr.WaitBillingWebSockets(ctx), "monitoring handlers may still be sending their close frames")
	require.Equal(t, int64(2), tr.Snapshot().WebSockets)
}

func TestTrackerWaitTimesOut(t *testing.T) {
	tr := NewTracker()
	_, done := tr.TrackWebSocket(context.Background(), "slow")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, tr.Wait(ctx), context.DeadlineExceeded)
	done()
}
