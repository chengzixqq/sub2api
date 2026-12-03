//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
)

func TestTrackWebSocketClosesWithGoingAwayOnShutdown(t *testing.T) {
	tracker := lifecycle.NewTracker()
	tracked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx, done := trackWebSocket(r.Context(), tracker, conn, "test")
		close(tracked)
		defer done()
		<-ctx.Done()
	}))
	defer server.Close()

	client, _, err := coderws.Dial(context.Background(), "ws"+server.URL[len("http"):], nil)
	require.NoError(t, err)
	defer client.CloseNow()
	<-tracked

	tracker.BeginDrain()
	require.Equal(t, 1, tracker.CancelWebSockets(lifecycle.ErrServerShutdown))
	_, _, err = client.Read(context.Background())
	require.Equal(t, coderws.StatusGoingAway, coderws.CloseStatus(err))
	require.NoError(t, tracker.Wait(context.Background()))
}

func TestOpenAILiveSidebandDoesNotSendFailureCloseDuringShutdown(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(lifecycle.ErrServerShutdown)

	require.False(t, shouldSendOpenAILiveSidebandFailureClose(ctx))
	require.True(t, shouldSendOpenAILiveSidebandFailureClose(context.Background()))
}
