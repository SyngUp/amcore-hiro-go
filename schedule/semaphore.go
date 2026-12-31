// Package schedule coordinates priority, concurrency, pacing, and shared
// work across API, wrapper, and CDN clients.
package schedule

import (
	"container/heap"
	"context"
	"math"
	"sync"
)

// BackgroundPriority is the lowest priority rank for background sync tasks so
// they never outrank interactive API requests (untagged) or active download
// jobs when shared pools are contended.
const BackgroundPriority int64 = math.MaxInt64 - 1

type priorityKey struct{}
type subpriorityKey struct{}
type priorityPromoterKey struct{}

// WithPriority tags ctx so contended RequestGate permits are granted to lower
// priority values first (and untagged interactive contexts outrank all tagged jobs).
func WithPriority(ctx context.Context, priority int64) context.Context {
	return context.WithValue(ctx, priorityKey{}, priority)
}

// WithSubpriority attaches a tie-breaker beneath WithPriority (e.g. track index
// within a download job). Lower values win when primary priorities match.
func WithSubpriority(ctx context.Context, subpriority int64) context.Context {
	return context.WithValue(ctx, subpriorityKey{}, subpriority)
}

// PriorityFromContext returns the priority attached via WithPriority, if any.
func PriorityFromContext(ctx context.Context) (int64, bool) {
	p, ok := ctx.Value(priorityKey{}).(int64)
	return p, ok
}

// SubpriorityFromContext returns the subpriority attached via WithSubpriority, if any.
func SubpriorityFromContext(ctx context.Context) (int64, bool) {
	sp, ok := ctx.Value(subpriorityKey{}).(int64)
	return sp, ok
}

type contextRank struct {
	tagged      bool
	priority    int64
	subpriority int64
}

func (a contextRank) higherThan(b contextRank) bool {
	if a.tagged != b.tagged {
		return !a.tagged
	}
	if a.priority != b.priority {
		return a.priority < b.priority
	}
	return a.subpriority < b.subpriority
}

func rawContextPriority(ctx context.Context) contextRank {
	if ctx == nil {
		return contextRank{}
	}
	p, ok := PriorityFromContext(ctx)
	if !ok {
		return contextRank{}
	}
	sp, _ := SubpriorityFromContext(ctx)
	return contextRank{tagged: true, priority: p, subpriority: sp}
}

// PriorityPromoter allows an in-flight singleflight operation queued inside
// [Semaphore] / [RequestGate] to dynamically raise its priority when a
// higher-priority caller coalesces onto it (e.g. a decrypt-ready PrepareKeys
// call joining an earlier low-priority PrefetchKeys flight).
type PriorityPromoter struct {
	parent    *PriorityPromoter
	mu        sync.Mutex
	rank      contextRank
	promoted  bool
	nextID    uint64
	listeners map[uint64]func(contextRank)
}

// NewPriorityPromoter wraps parent with a mutable priority cell initialized
// from parent's current priority. Calling PromoteFromContext on the returned
// promoter upgrades any Semaphore waiters waiting on the derived context.
func NewPriorityPromoter(parent context.Context) (*PriorityPromoter, context.Context) {
	p := &PriorityPromoter{
		parent: promoterFromContext(parent),
		rank:   rawContextPriority(parent),
	}
	return p, context.WithValue(parent, priorityPromoterKey{}, p)
}

// InheritPriority copies priority, subpriority, and any parent PriorityPromoter
// from src onto dst without retaining src's cancellation or unrelated values.
func InheritPriority(dst, src context.Context) context.Context {
	if dst == nil {
		dst = context.Background()
	}
	if src == nil {
		return dst
	}
	if p, ok := PriorityFromContext(src); ok {
		dst = WithPriority(dst, p)
	}
	if sp, ok := SubpriorityFromContext(src); ok {
		dst = WithSubpriority(dst, sp)
	}
	if promoter := promoterFromContext(src); promoter != nil {
		dst = context.WithValue(dst, priorityPromoterKey{}, promoter)
	}
	return dst
}

func promoterFromContext(ctx context.Context) *PriorityPromoter {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(priorityPromoterKey{}).(*PriorityPromoter)
	return p
}

// An explicit subpriority on a derived context (e.g. a prefetch lane) is
// authoritative until a higher-priority caller actually joins the flight.
func (p *PriorityPromoter) rankLocked(base contextRank) contextRank {
	if p.promoted && p.rank.higherThan(base) {
		return p.rank
	}
	return base
}

func (p *PriorityPromoter) addListener(base contextRank, fn func(contextRank)) (uint64, contextRank) {
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	if p.listeners == nil {
		p.listeners = make(map[uint64]func(contextRank), 2)
	}
	p.listeners[id] = fn
	r := p.rankLocked(base)
	p.mu.Unlock()
	return id, r
}

func (p *PriorityPromoter) removeListener(id uint64) {
	p.mu.Lock()
	delete(p.listeners, id)
	p.mu.Unlock()
}

// PromoteFromContext raises p's rank if ctx carries a strictly higher priority
// (lower priority/subpriority tuple) and notifies any queued Semaphore waiters.
func (p *PriorityPromoter) PromoteFromContext(ctx context.Context) {
	if p == nil {
		return
	}
	next := rawContextPriority(ctx)
	for parent := promoterFromContext(ctx); parent != nil; parent = parent.parent {
		parent.mu.Lock()
		next = parent.rankLocked(next)
		parent.mu.Unlock()
	}
	p.mu.Lock()
	if !next.higherThan(p.rank) {
		p.mu.Unlock()
		return
	}
	p.rank = next
	p.promoted = true
	var cbs []func(contextRank)
	if len(p.listeners) > 0 {
		cbs = make([]func(contextRank), 0, len(p.listeners))
		for _, fn := range p.listeners {
			cbs = append(cbs, fn)
		}
	}
	p.mu.Unlock()
	for _, fn := range cbs {
		fn(next)
	}
}

// Semaphore is a context-aware priority concurrency semaphore. Contended
// permits are awarded by primary priority, subpriority, then FIFO arrival.
type Semaphore struct {
	mu      sync.Mutex
	limit   int
	inUse   int
	arrival uint64
	waiters waiterHeap
	pacer   *gatePacer // optional, only for RequestGate
}

type semaphoreWaiter struct {
	ready    chan struct{}
	rank     contextRank
	arrival  uint64
	index    int
	host     string
	canceled <-chan struct{}
	retry    bool // wake without a permit to recheck cancellation or cooldown
}

type waiterHeap []*semaphoreWaiter

func (h waiterHeap) Len() int { return len(h) }

func (h waiterHeap) Less(i, j int) bool {
	return h[i].before(h[j])
}

func (w *semaphoreWaiter) before(other *semaphoreWaiter) bool {
	if w.rank != other.rank {
		return w.rank.higherThan(other.rank)
	}
	return w.arrival < other.arrival
}

func (h waiterHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *waiterHeap) Push(x any) {
	w := x.(*semaphoreWaiter)
	w.index = len(*h)
	*h = append(*h, w)
}

func (h *waiterHeap) Pop() any {
	old := *h
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*h = old[:n-1]
	return w
}

// NewSemaphore creates a Semaphore allowing up to limit concurrent holders.
// Non-positive limits default to 1.
func NewSemaphore(limit int) *Semaphore {
	if limit <= 0 {
		limit = 1
	}
	return &Semaphore{limit: limit}
}

// Limit returns the maximum number of concurrent permits allowed by s.
func (s *Semaphore) Limit() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := s.limit
	s.mu.Unlock()
	return n
}

// SetLimit dynamically updates the maximum number of concurrent permits
// allowed by s. Non-positive limits default to 1. Increasing the limit wakes
// queued waiters in priority order; decreasing it holds back new acquisitions
// until in-flight holders drop below the new limit.
func (s *Semaphore) SetLimit(limit int) {
	if s == nil {
		return
	}
	if limit <= 0 {
		limit = 1
	}
	s.mu.Lock()
	s.limit = limit
	s.grantLocked()
	s.mu.Unlock()
}

// Load returns the current number of active permits plus queued waiters.
func (s *Semaphore) Load() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := s.inUse + s.waiters.Len()
	s.mu.Unlock()
	return n
}

// TryAcquire immediately takes one permit when capacity is free and no waiter
// is already queued ahead of it. Otherwise it returns (nil, false) without
// blocking.
func (s *Semaphore) TryAcquire() (func(), bool) {
	s.mu.Lock()
	if s.inUse < s.limit && s.waiters.Len() == 0 {
		s.inUse++
		s.mu.Unlock()
		return s.releaseFunc(), true
	}
	s.mu.Unlock()
	return nil, false
}

// Acquire waits for a permit and returns an idempotent release function.
func (s *Semaphore) Acquire(ctx context.Context) (func(), error) {
	return s.acquire(ctx, "", false)
}

func (s *Semaphore) acquire(ctx context.Context, host string, paced bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	q := &s.waiters
	if paced {
		q = &s.pacer.waiters
	}
	if s.inUse < s.limit && q.Len() == 0 && (!paced || s.pacer.admitLocked(s)) {
		s.inUse++
		s.mu.Unlock()
		return s.releaseFunc(), nil
	}
	w := &semaphoreWaiter{
		ready:   make(chan struct{}),
		host:    host,
		rank:    rawContextPriority(ctx),
		arrival: s.arrival,
	}
	if paced {
		w.canceled = ctx.Done()
	}
	s.arrival++
	// Subscribe before exposing the waiter to releaseLocked. Promoters invoke
	// callbacks without their mutex held, so a concurrent promotion cannot
	// deadlock registration or slip between insertion and subscription.
	for p := promoterFromContext(ctx); p != nil; p = p.parent {
		id, rank := p.addListener(w.rank, func(r contextRank) {
			s.mu.Lock()
			if w.index >= 0 && r.higherThan(w.rank) {
				w.rank = r
				heap.Fix(q, w.index)
			}
			s.mu.Unlock()
		})
		defer p.removeListener(id)
		w.rank = rank
	}
	heap.Push(q, w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		if w.retry {
			return nil, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			s.mu.Lock()
			s.releaseLocked()
			s.mu.Unlock()
			return nil, err
		}
		return s.releaseFunc(), nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.index >= 0 {
			heap.Remove(q, w.index)
			if paced {
				s.pacer.stopIfIdleLocked()
			}
			s.mu.Unlock()
			return nil, ctx.Err()
		}
		if !w.retry {
			s.releaseLocked()
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *Semaphore) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.inUse == 0 {
				panic("schedule.Semaphore: release without acquire")
			}
			s.releaseLocked()
		})
	}
}

func (s *Semaphore) releaseLocked() {
	s.inUse--
	s.grantLocked()
}

func (s *Semaphore) grantLocked() {
	for s.inUse < s.limit {
		q := &s.waiters
		if p := s.pacer; p != nil && p.waiters.Len() > 0 && (q.Len() == 0 || p.waiters[0].before((*q)[0])) {
			w := p.waiters[0]
			if p.unavailable(w) {
				heap.Pop(&p.waiters)
				p.stopIfIdleLocked()
				w.retry = true
				close(w.ready)
				continue
			}
			if p.admitLocked(s) {
				q = &p.waiters
			}
		}
		if q.Len() == 0 {
			return
		}
		w := heap.Pop(q).(*semaphoreWaiter)
		s.inUse++
		close(w.ready)
	}
}
