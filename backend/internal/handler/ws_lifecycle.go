package handler

import (
	"context"
	"errors"
	"sync"

	coderws "github.com/coder/websocket"

	"github.com/Wei-Shaw/sub2api/internal/pkg/lifecycle"
)

func trackWebSocket(
	parent context.Context,
	tracker *lifecycle.Tracker,
	conn *coderws.Conn,
	kind string,
) (context.Context, func()) {
	if tracker == nil {
		tracker = lifecycle.Default()
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, done := tracker.TrackWebSocket(parent, kind)
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		<-ctx.Done()
		if !errors.Is(context.Cause(ctx), lifecycle.ErrServerShutdown) {
			return
		}
		_ = conn.Close(coderws.StatusGoingAway, "server shutting down")
	}()

	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			done()
			<-closeDone
		})
	}
}

func shouldSendOpenAILiveSidebandFailureClose(ctx context.Context) bool {
	return ctx == nil || !errors.Is(context.Cause(ctx), lifecycle.ErrServerShutdown)
}
