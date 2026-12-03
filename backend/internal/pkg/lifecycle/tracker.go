// Package lifecycle contains process lifecycle accounting shared by the HTTP
// server and work that intentionally outlives an HTTP request.
package lifecycle

import (
	"context"
	"errors"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/gin-gonic/gin"
)

var defaultTracker = NewTracker()

// ErrServerShutdown is the cause attached to WebSocket contexts cancelled by
// the graceful shutdown coordinator.
var ErrServerShutdown = errors.New("server shutting down")

// Monitoring connections and Live observers can detach as soon as readiness
// changes. User streams and detached billing work keep their drain window.
const (
	AdminOpsQPS        = "admin_ops_qps"
	OpenAILiveObserver = "openai_live_observer"
)

func detachesOnDrain(kind string) bool {
	return kind == AdminOpsQPS || kind == OpenAILiveObserver
}

// Snapshot is a point-in-time view of work known to the tracker.
type Snapshot struct {
	HTTP           int64            `json:"http"`
	WebSockets     int64            `json:"websockets"`
	Goroutines     int64            `json:"goroutines"`
	WebSocketKinds map[string]int64 `json:"websocket_kinds,omitempty"`
	GoroutineKinds map[string]int64 `json:"goroutine_kinds,omitempty"`
}

type webSocket struct {
	cancel context.CancelCauseFunc
	kind   string
}

type trackedGoroutine struct {
	cancel context.CancelCauseFunc
	kind   string
}

// Tracker counts work that must finish before process resources are closed.
// A Tracker is intentionally constructible so tests do not share global state.
type Tracker struct {
	draining atomic.Bool
	http     atomic.Int64
	ws       atomic.Int64
	goCount  atomic.Int64

	workMu   sync.Mutex
	work     int64
	workDone chan struct{}

	wsMu           sync.Mutex
	websockets     map[*webSocket]struct{}
	billingWSCount int
	billingWSDone  chan struct{}
	wsCancel       error

	goKindsMu sync.Mutex
	goKinds   map[string]int64
	goCancel  error
	goWork    map[*trackedGoroutine]struct{}
}

func NewTracker() *Tracker {
	workDone := make(chan struct{})
	close(workDone)
	wsDone := make(chan struct{})
	close(wsDone)
	return &Tracker{
		workDone:      workDone,
		websockets:    make(map[*webSocket]struct{}),
		billingWSDone: wsDone,
		goKinds:       make(map[string]int64),
		goWork:        make(map[*trackedGoroutine]struct{}),
	}
}

func Default() *Tracker { return defaultTracker }

func (t *Tracker) BeginDrain() {
	t.draining.Store(true)
	t.wsMu.Lock()
	for ws := range t.websockets {
		if detachesOnDrain(ws.kind) {
			ws.cancel(ErrServerShutdown)
		}
	}
	t.wsMu.Unlock()
	t.goKindsMu.Lock()
	for work := range t.goWork {
		if detachesOnDrain(work.kind) {
			work.cancel(ErrServerShutdown)
		}
	}
	t.goKindsMu.Unlock()
}

func (t *Tracker) Draining() bool { return t != nil && t.draining.Load() }

// Middleware counts requests except health probes, which must remain useful
// during a drain and therefore cannot themselves keep the process alive.
func (t *Tracker) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if t == nil || c.Request.URL.Path == "/health" || c.Request.URL.Path == "/readyz" || c.Request.URL.Path == "/metrics" {
			c.Next()
			return
		}
		t.beginWork()
		t.http.Add(1)
		defer func() {
			t.http.Add(-1)
			t.endWork()
		}()
		c.Next()
	}
}

func Middleware() gin.HandlerFunc { return defaultTracker.Middleware() }

// TrackWebSocket attaches a cancellation cause to a long-lived WebSocket.
// done is safe to call more than once.
func (t *Tracker) TrackWebSocket(parent context.Context, kind string) (context.Context, func()) {
	if t == nil {
		return parent, func() {}
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	ws := &webSocket{cancel: cancel, kind: kind}
	detachOnDrain := detachesOnDrain(kind)
	t.beginWork()
	t.wsMu.Lock()
	if !detachOnDrain {
		if t.billingWSCount == 0 {
			t.billingWSDone = make(chan struct{})
		}
		t.billingWSCount++
	}
	t.websockets[ws] = struct{}{}
	cancelCause := t.wsCancel
	if cancelCause == nil && detachOnDrain && t.Draining() {
		cancelCause = ErrServerShutdown
	}
	t.wsMu.Unlock()
	t.ws.Add(1)
	if cancelCause != nil {
		cancel(cancelCause)
	}
	var once sync.Once
	done := func() {
		once.Do(func() {
			t.wsMu.Lock()
			delete(t.websockets, ws)
			if !detachOnDrain {
				t.billingWSCount--
				if t.billingWSCount == 0 {
					close(t.billingWSDone)
				}
			}
			t.wsMu.Unlock()
			t.ws.Add(-1)
			t.endWork()
			cancel(nil)
		})
	}
	return ctx, done
}

func TrackWebSocket(parent context.Context, kind string) (context.Context, func()) {
	return defaultTracker.TrackWebSocket(parent, kind)
}

// Go tracks detached work and recovers panics so a failed cleanup task cannot
// strand the process wait state. fn may be func(context.Context) or func().
func (t *Tracker) Go(kind string, fn any) {
	if t == nil || fn == nil {
		return
	}
	t.beginWork()
	t.goCount.Add(1)
	ctx, cancel := context.WithCancelCause(context.Background())
	work := &trackedGoroutine{cancel: cancel, kind: kind}
	t.goKindsMu.Lock()
	t.goKinds[kind]++
	if _, contextAware := fn.(func(context.Context)); contextAware {
		t.goWork[work] = struct{}{}
	}
	cancelCause := t.goCancel
	if cancelCause == nil && detachesOnDrain(kind) && t.Draining() {
		cancelCause = ErrServerShutdown
	}
	t.goKindsMu.Unlock()
	if cancelCause != nil {
		cancel(cancelCause)
	}
	go func() {
		defer func() {
			if recover() != nil {
				log.Printf("[lifecycle] detached goroutine %q panicked\n%s", kind, debug.Stack())
			}
			cancel(nil)
			t.goCount.Add(-1)
			t.goKindsMu.Lock()
			delete(t.goWork, work)
			t.goKinds[kind]--
			if t.goKinds[kind] == 0 {
				delete(t.goKinds, kind)
			}
			t.goKindsMu.Unlock()
			t.endWork()
		}()
		switch f := fn.(type) {
		case func(context.Context):
			f(ctx)
		case func():
			f()
		}
	}()
}

func Go(kind string, fn any) { defaultTracker.Go(kind, fn) }

// CancelGoroutines asks context-aware detached work to finish. Functions
// registered without a context continue normally and remain part of Wait.
func (t *Tracker) CancelGoroutines(cause error) int {
	if t == nil {
		return 0
	}
	if cause == nil {
		cause = context.Canceled
	}
	t.goKindsMu.Lock()
	if t.goCancel == nil {
		t.goCancel = cause
	}
	cancelCause := t.goCancel
	work := make([]*trackedGoroutine, 0, len(t.goWork))
	for item := range t.goWork {
		work = append(work, item)
	}
	t.goKindsMu.Unlock()
	for _, item := range work {
		item.cancel(cancelCause)
	}
	return len(work)
}

func (t *Tracker) CancelWebSockets(cause error) int {
	if t == nil {
		return 0
	}
	if cause == nil {
		cause = context.Canceled
	}
	t.wsMu.Lock()
	if t.wsCancel == nil {
		t.wsCancel = cause
	}
	items := make([]*webSocket, 0, len(t.websockets))
	for ws := range t.websockets {
		items = append(items, ws)
	}
	t.wsMu.Unlock()
	for _, ws := range items {
		ws.cancel(t.wsCancel)
	}
	return len(items)
}

func CancelWebSockets(cause error) int { return defaultTracker.CancelWebSockets(cause) }

func (t *Tracker) Wait(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.workMu.Lock()
	done := t.workDone
	t.workMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func Wait(ctx context.Context) error { return defaultTracker.Wait(ctx) }

// WaitBillingWebSockets grants the WebSocket grace window only to user streams.
// Wait still covers the full lifetime of every registered handler.
func (t *Tracker) WaitBillingWebSockets(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.wsMu.Lock()
	done := t.billingWSDone
	t.wsMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *Tracker) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{}
	}
	t.goKindsMu.Lock()
	goKinds := make(map[string]int64, len(t.goKinds))
	for kind, count := range t.goKinds {
		goKinds[kind] = count
	}
	t.goKindsMu.Unlock()
	t.wsMu.Lock()
	wsKinds := make(map[string]int64)
	for ws := range t.websockets {
		wsKinds[ws.kind]++
	}
	t.wsMu.Unlock()
	return Snapshot{
		HTTP:           t.http.Load(),
		WebSockets:     t.ws.Load(),
		Goroutines:     t.goCount.Load(),
		WebSocketKinds: wsKinds,
		GoroutineKinds: goKinds,
	}
}

// ReadyHandler is used by the server's /readyz route.
func (t *Tracker) ReadyHandler(c *gin.Context) {
	draining := t.Draining()
	status := http.StatusOK
	state := "ready"
	if draining {
		status = http.StatusServiceUnavailable
		state = "draining"
	}
	c.JSON(status, gin.H{"status": state, "in_flight": t.Snapshot()})
}

func (t *Tracker) beginWork() {
	t.workMu.Lock()
	if t.work == 0 {
		t.workDone = make(chan struct{})
	}
	t.work++
	t.workMu.Unlock()
}

func (t *Tracker) endWork() {
	t.workMu.Lock()
	t.work--
	if t.work == 0 {
		close(t.workDone)
	}
	t.workMu.Unlock()
}
