// Package requesttrace counts work started by one caller. An in-flight
// request may outlive that caller. Snapshots carry no request or account data.
package requesttrace

import (
	"context"
	"net/http"
	"sync"
	"time"
)

type key struct{}

type Timings struct {
	Ready, GateWait, Request time.Duration
	Attempts, RateLimited    int
}

type Trace struct {
	mu sync.Mutex
	t  Timings
}

func Start(ctx context.Context) (context.Context, *Trace) {
	t := new(Trace)
	return context.WithValue(ctx, key{}, t), t
}

func From(ctx context.Context) *Trace {
	t, _ := ctx.Value(key{}).(*Trace)
	return t
}

func Inherit(dst, src context.Context) context.Context {
	if t := From(src); t != nil {
		return context.WithValue(dst, key{}, t)
	}
	return dst
}

func (t *Trace) Snapshot() Timings {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.t
}

func (t *Trace) AddReady(d time.Duration) {
	t.mu.Lock()
	t.t.Ready += d
	t.mu.Unlock()
}

func (t *Trace) AddWait(d time.Duration) {
	t.mu.Lock()
	t.t.GateWait += d
	t.mu.Unlock()
}

func (t *Trace) Attempt(d time.Duration, status int) {
	t.mu.Lock()
	t.t.Request += d
	t.t.Attempts++
	if status == http.StatusTooManyRequests {
		t.t.RateLimited++
	}
	t.mu.Unlock()
}
