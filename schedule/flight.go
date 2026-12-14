package schedule

import (
	"context"
	"sync"
)

// FlightGroup coalesces concurrent calls for the same key while isolating
// upstream cancellation until every active waiter has canceled its context.
// The zero value is ready to use.
type FlightGroup[K comparable, V any] struct {
	mu      sync.Mutex
	entries map[K]*flightCall[V]
	running int
	idle    chan struct{}
}

type flightCall[V any] struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	promoter *PriorityPromoter
	val      V
	err      error
}

// NewFlightGroup constructs a new waiter-isolated singleflight group.
func NewFlightGroup[K comparable, V any]() *FlightGroup[K, V] {
	return &FlightGroup[K, V]{
		entries: make(map[K]*flightCall[V]),
	}
}

// Do executes fn once for concurrent callers sharing key. A single waiter
// canceling ctx returns ctx.Err() without canceling the shared upstream call;
// the shared call is canceled only when the last waiter exits. A higher-priority
// caller promotes the shared work in any contended semaphore.
func (g *FlightGroup[K, V]) Do(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	g.mu.Lock()
	return g.doLocked(ctx, key, fn, nil)
}

// doLocked takes ownership of g.mu. Cache uses the same lock to make the
// lookup and flight registration atomic and to publish only the current flight.
func (g *FlightGroup[K, V]) doLocked(ctx context.Context, key K, fn func(context.Context) (V, error), publish func(V)) (V, error) {
	if g.entries == nil {
		g.entries = make(map[K]*flightCall[V])
	}
	if call, ok := g.entries[key]; ok {
		call.waiters++
		g.mu.Unlock()
		call.promoter.PromoteFromContext(ctx)
		return g.wait(ctx, key, call)
	}
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	promoter, callCtx := NewPriorityPromoter(callCtx)
	call := &flightCall[V]{
		promoter: promoter,
		done:     make(chan struct{}),
		cancel:   cancel,
		waiters:  1,
	}
	g.entries[key] = call
	if g.running == 0 {
		g.idle = make(chan struct{})
	}
	g.running++
	g.mu.Unlock()

	go func() {
		defer cancel()
		defer func() {
			g.mu.Lock()
			g.running--
			if g.running == 0 {
				close(g.idle)
			}
			g.mu.Unlock()
		}()
		val, err := fn(callCtx)
		g.mu.Lock()
		call.val = val
		call.err = err
		if g.entries[key] == call {
			delete(g.entries, key)
			if err == nil && publish != nil {
				publish(val)
			}
		}
		close(call.done)
		g.mu.Unlock()
	}()

	return g.wait(ctx, key, call)
}

func (g *FlightGroup[K, V]) wait(ctx context.Context, key K, call *flightCall[V]) (V, error) {
	var zero V
	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if g.entries[key] == call {
				delete(g.entries, key)
			}
			call.cancel()
		}
		g.mu.Unlock()
		return zero, ctx.Err()
	}
}

// Wait blocks until all spawned flight functions have returned.
func (g *FlightGroup[K, V]) Wait() {
	for {
		g.mu.Lock()
		running, idle := g.running, g.idle
		g.mu.Unlock()
		if running == 0 {
			return
		}
		<-idle
	}
}
