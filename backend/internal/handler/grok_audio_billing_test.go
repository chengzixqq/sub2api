//go:build unit

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
)

func TestIsExpectedGrokRealtimeClose(t *testing.T) {
	for _, status := range []coderws.StatusCode{
		coderws.StatusNormalClosure,
		coderws.StatusGoingAway,
		coderws.StatusNoStatusRcvd,
		coderws.StatusAbnormalClosure,
	} {
		if !isExpectedGrokRealtimeClose(coderws.CloseError{Code: status}) {
			t.Fatalf("status %v should be treated as an expected session close", status)
		}
	}
	if isExpectedGrokRealtimeClose(coderws.CloseError{Code: coderws.StatusPolicyViolation}) {
		t.Fatal("policy violations must not be treated as billable normal closes")
	}
}

func TestGrokRealtimeBillingResultRequiresObservedAudio(t *testing.T) {
	if grokRealtimeBillingResult("grok-voice-latest", time.Second, false) != nil {
		t.Fatal("a session without observed audio must not be billed")
	}
	if grokRealtimeBillingResult("grok-voice-latest", 0, true) != nil {
		t.Fatal("zero-duration sessions must not be billed")
	}
}

func TestGrokRealtimeBillingResultUsesForcedUniqueID(t *testing.T) {
	first := grokRealtimeBillingResult("grok-voice-latest", 90*time.Second, true)
	second := grokRealtimeBillingResult("grok-voice-latest", 90*time.Second, true)
	if first == nil || second == nil {
		t.Fatal("observed audio sessions should be billable")
	}
	if first.RequestID == "" {
		t.Fatalf("unexpected billing request ID %q", first.RequestID)
	}
	if first.RequestID == second.RequestID {
		t.Fatal("independent realtime connections must not share a billing request ID")
	}
	if first.AudioUsage == nil || first.AudioUsage.Mode != "realtime" || first.AudioUsage.DurationOrUnits != 1.5 {
		t.Fatalf("unexpected audio usage: %#v", first.AudioUsage)
	}
}

func TestGrokRealtimeUnexpectedProxyCloseStillBillsObservedAudio(t *testing.T) {
	proxyErr := errors.New("upstream realtime websocket failed")
	result, shouldClose := grokRealtimeProxyOutcome(context.Background(), "grok-voice-latest", time.Minute, true, proxyErr)
	if result == nil {
		t.Fatal("observed audio must be billable even when the proxy ends unexpectedly")
	}
	if !shouldClose {
		t.Fatal("an unexpected proxy failure should still close the client connection")
	}

	result, shouldClose = grokRealtimeProxyOutcome(context.Background(), "grok-voice-latest", time.Minute, false, proxyErr)
	if result != nil {
		t.Fatal("a session without observed audio must not be billed")
	}
	if !shouldClose {
		t.Fatal("an unexpected proxy failure should close the client connection")
	}
}

func TestGrokRealtimeShutdownBillsAudioWithoutReplacingGoingAwayClose(t *testing.T) {
	shutdownCtx, cancel := context.WithCancelCause(context.Background())
	cancel(lifecycle.ErrServerShutdown)

	result, shouldClose := grokRealtimeProxyOutcome(
		shutdownCtx,
		"grok-voice-latest",
		time.Minute,
		true,
		errors.New("upstream realtime websocket failed"),
	)
	if result == nil {
		t.Fatal("observed audio must remain billable during shutdown")
	}
	if shouldClose {
		t.Fatal("shutdown must preserve the existing GoingAway close frame")
	}
}

func TestGrokRealtimeShutdownClosesGoingAwayAndBillsObservedAudio(t *testing.T) {
	type shutdownResult struct {
		result      *service.OpenAIForwardResult
		shouldClose bool
	}

	tracker := lifecycle.NewTracker()
	started := make(chan struct{})
	results := make(chan shutdownResult, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}

		ctx, done := trackWebSocket(r.Context(), tracker, conn, "grok_realtime")
		defer done()
		close(started)
		<-ctx.Done()

		result, shouldClose := grokRealtimeProxyOutcome(
			ctx,
			"grok-voice-latest",
			time.Minute,
			true,
			errors.New("upstream realtime websocket stopped"),
		)
		results <- shutdownResult{result: result, shouldClose: shouldClose}
	}))
	defer server.Close()

	client, _, err := coderws.Dial(context.Background(), "ws"+server.URL[len("http"):], nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer client.CloseNow()
	<-started

	tracker.BeginDrain()
	if canceled := tracker.CancelWebSockets(lifecycle.ErrServerShutdown); canceled != 1 {
		t.Fatalf("canceled WebSocket sessions = %d, want 1", canceled)
	}
	_, _, closeErr := client.Read(context.Background())
	if got := coderws.CloseStatus(closeErr); got != coderws.StatusGoingAway {
		t.Fatalf("WebSocket close status = %d, want %d", got, coderws.StatusGoingAway)
	}

	select {
	case got := <-results:
		if got.result == nil {
			t.Fatal("observed audio was not billed during shutdown")
		}
		if got.shouldClose {
			t.Fatal("shutdown outcome requested an internal-error close after GoingAway")
		}
		if got.result.AudioUsage == nil || got.result.AudioUsage.Mode != "realtime" {
			t.Fatalf("unexpected audio usage: %#v", got.result.AudioUsage)
		}
	case <-time.After(time.Second):
		t.Fatal("Grok realtime shutdown did not finish billing")
	}
}
