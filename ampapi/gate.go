package ampapi

import (
	"container/heap"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// MaxCooldown caps the process-wide or per-host pause a single HTTP 429 Retry-After
// header can impose, preventing one malformed or oversized upstream header from
// stalling all API traffic for minutes.
const MaxCooldown = 60 * time.Second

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
	priority    int64
	subpriority int64
}

func (a contextRank) higherThan(b contextRank) bool {
	if a.priority != b.priority {
		return a.priority < b.priority
	}
	return a.subpriority < b.subpriority
}

func contextPriority(ctx context.Context) contextRank {
	if p := promoterFromContext(ctx); p != nil {
		return p.currentRank()
	}
	return rawContextPriority(ctx)
}

func rawContextPriority(ctx context.Context) contextRank {
	if ctx == nil {
		return contextRank{priority: math.MinInt64, subpriority: math.MinInt64}
	}
	p, ok := PriorityFromContext(ctx)
	if !ok {
		return contextRank{priority: math.MinInt64, subpriority: math.MinInt64}
	}
	sp, _ := SubpriorityFromContext(ctx)
	return contextRank{priority: p, subpriority: sp}
}

// PriorityPromoter allows an in-flight singleflight operation queued inside
// [Semaphore] / [RequestGate] to dynamically raise its priority when a
// higher-priority caller coalesces onto it (e.g. a decrypt-ready PrepareKeys
// call joining an earlier low-priority PrefetchKeys flight).
type PriorityPromoter struct {
	mu        sync.Mutex
	rank      contextRank
	nextID    uint64
	listeners map[uint64]func(contextRank)
}

// NewPriorityPromoter wraps parent with a mutable priority cell initialized
// from parent's current priority. Calling PromoteFromContext on the returned
// promoter upgrades any Semaphore waiters waiting on the derived context.
func NewPriorityPromoter(parent context.Context) (*PriorityPromoter, context.Context) {
	p := &PriorityPromoter{
		rank: rawContextPriority(parent),
	}
	return p, context.WithValue(parent, priorityPromoterKey{}, p)
}

func promoterFromContext(ctx context.Context) *PriorityPromoter {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(priorityPromoterKey{}).(*PriorityPromoter)
	return p
}

func (p *PriorityPromoter) currentRank() contextRank {
	p.mu.Lock()
	r := p.rank
	p.mu.Unlock()
	return r
}

func (p *PriorityPromoter) addListener(fn func(contextRank)) (uint64, contextRank) {
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	if p.listeners == nil {
		p.listeners = make(map[uint64]func(contextRank), 2)
	}
	p.listeners[id] = fn
	r := p.rank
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
	p.mu.Lock()
	if !next.higherThan(p.rank) {
		p.mu.Unlock()
		return
	}
	p.rank = next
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
}

type semaphoreWaiter struct {
	ready       chan struct{}
	priority    int64
	subpriority int64
	arrival     uint64
	index       int
}

type waiterHeap []*semaphoreWaiter

func (h waiterHeap) Len() int { return len(h) }

func (h waiterHeap) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority < h[j].priority
	}
	if h[i].subpriority != h[j].subpriority {
		return h[i].subpriority < h[j].subpriority
	}
	return h[i].arrival < h[j].arrival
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
	return s.limit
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.inUse < s.limit && s.waiters.Len() == 0 {
		s.inUse++
		s.mu.Unlock()
		return s.releaseFunc(), nil
	}
	rank := contextPriority(ctx)
	w := &semaphoreWaiter{
		ready:       make(chan struct{}),
		priority:    rank.priority,
		subpriority: rank.subpriority,
		arrival:     s.arrival,
	}
	s.arrival++
	heap.Push(&s.waiters, w)
	s.mu.Unlock()

	if promoter := promoterFromContext(ctx); promoter != nil {
		applyRank := func(r contextRank) {
			s.mu.Lock()
			if w.index >= 0 {
				cur := contextRank{priority: w.priority, subpriority: w.subpriority}
				if r.higherThan(cur) {
					w.priority = r.priority
					w.subpriority = r.subpriority
					heap.Fix(&s.waiters, w.index)
				}
			}
			s.mu.Unlock()
		}
		lid, curRank := promoter.addListener(applyRank)
		defer promoter.removeListener(lid)
		if curRank.higherThan(rank) {
			applyRank(curRank)
		}
	}

	select {
	case <-w.ready:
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
			heap.Remove(&s.waiters, w.index)
			s.mu.Unlock()
			return nil, ctx.Err()
		}
		s.releaseLocked()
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
				panic("ampapi.Semaphore: release without acquire")
			}
			s.releaseLocked()
		})
	}
}

func (s *Semaphore) releaseLocked() {
	s.inUse--
	if s.waiters.Len() == 0 {
		return
	}
	w := heap.Pop(&s.waiters).(*semaphoreWaiter)
	s.inUse++
	close(w.ready)
}

// RequestGate combines a shared priority concurrency limit, a priority-ordered
// token-bucket pacer for rate-limited API endpoints, optional AIMD adaptive
// rate tuning, and cooldowns (global and host-scoped) triggered by HTTP 429.
// It is safe for concurrent use.
type RequestGate struct {
	concurrency *Semaphore
	rateSem     *Semaphore
	limiter     *rate.Limiter
	active      atomic.Int64

	cooldownMu    sync.Mutex
	cooldownUntil time.Time
	hostCooldowns map[string]time.Time

	adaptMu      sync.Mutex
	adaptEnabled bool
	minRPS       float64
	maxRPS       float64
	curRPS       float64
	ewmaRTT      time.Duration
	okStreak     int
	slowStreak   int
}

// NewRequestGate returns a gate admitting maxParallel concurrent requests and,
// for rate-limited ones, requestsPerSecond with burst. Non-positive values default to 1.
func NewRequestGate(maxParallel, requestsPerSecond, burst int) *RequestGate {
	if requestsPerSecond <= 0 {
		requestsPerSecond = 1
	}
	if burst <= 0 {
		burst = 1
	}
	return &RequestGate{
		concurrency:   NewSemaphore(maxParallel),
		rateSem:       NewSemaphore(1),
		limiter:       rate.NewLimiter(rate.Limit(requestsPerSecond), burst),
		hostCooldowns: make(map[string]time.Time),
		curRPS:        float64(requestsPerSecond),
	}
}

// EnableAdaptiveRate turns on lightweight AIMD (Additive Increase /
// Multiplicative Decrease) pacing between minRPS and maxRPS. Sustained healthy
// responses via [ObserveSuccess] gradually raise the rate up to maxRPS, while
// HTTP 429 penalties or sustained RTT spikes back off multiplicatively.
func (g *RequestGate) EnableAdaptiveRate(minRPS, maxRPS float64) {
	if g == nil || g.limiter == nil {
		return
	}
	if minRPS < 1 {
		minRPS = 1
	}
	if maxRPS < minRPS {
		maxRPS = minRPS
	}
	g.adaptMu.Lock()
	g.adaptEnabled = true
	g.minRPS = minRPS
	g.maxRPS = maxRPS
	if g.curRPS < minRPS {
		g.curRPS = minRPS
	}
	if g.curRPS > maxRPS {
		g.curRPS = maxRPS
	}
	g.limiter.SetLimit(rate.Limit(g.curRPS))
	g.adaptMu.Unlock()
}

// CurrentRate returns the gate's active requests-per-second limit.
func (g *RequestGate) CurrentRate() float64 {
	if g == nil || g.limiter == nil {
		return 0
	}
	return float64(g.limiter.Limit())
}

// ObserveSuccess records a successful upstream response latency for AIMD
// adaptive rate control. No-op when adaptive rate is not enabled.
func (g *RequestGate) ObserveSuccess(rtt time.Duration) {
	if g == nil || rtt <= 0 {
		return
	}
	g.adaptMu.Lock()
	defer g.adaptMu.Unlock()
	if !g.adaptEnabled {
		return
	}
	if g.ewmaRTT == 0 {
		g.ewmaRTT = rtt
	} else {
		slowThreshold := g.ewmaRTT * 5 / 2
		if slowThreshold < 1500*time.Millisecond {
			slowThreshold = 1500 * time.Millisecond
		}
		if rtt > slowThreshold {
			g.slowStreak++
			g.okStreak = 0
			if g.slowStreak >= 3 && g.curRPS > g.minRPS {
				g.curRPS = max(g.minRPS, g.curRPS*0.75)
				g.limiter.SetLimit(rate.Limit(g.curRPS))
				g.slowStreak = 0
			}
			return
		}
		g.ewmaRTT = (g.ewmaRTT*4 + rtt) / 5
	}
	g.slowStreak = 0
	g.okStreak++
	if g.okStreak >= 8 && g.curRPS < g.maxRPS {
		g.curRPS = min(g.maxRPS, g.curRPS+0.5)
		g.limiter.SetLimit(rate.Limit(g.curRPS))
		g.okStreak = 0
	}
}

func (g *RequestGate) backoffOn429() {
	if g == nil {
		return
	}
	g.adaptMu.Lock()
	if g.adaptEnabled && g.curRPS > g.minRPS {
		g.curRPS = max(g.minRPS, g.curRPS*0.5)
		g.limiter.SetLimit(rate.Limit(g.curRPS))
		g.okStreak = 0
		g.slowStreak = 0
	}
	g.adaptMu.Unlock()
}

// InFlight returns the number of active plus queued requests at this gate.
func (g *RequestGate) InFlight() int {
	if g == nil {
		return 0
	}
	return int(g.active.Load())
}

// MaxParallel returns the configured maximum concurrent requests for this gate.
func (g *RequestGate) MaxParallel() int {
	if g == nil || g.concurrency == nil {
		return 0
	}
	return g.concurrency.Limit()
}

// Saturated reports whether another rate-limited request on this gate would
// currently block waiting for a concurrency slot, a token-bucket slot, or an
// active 429 cooldown.
func (g *RequestGate) Saturated() bool {
	if g == nil {
		return false
	}
	if g.CooldownRemaining("") > 0 {
		return true
	}
	if maxPar := g.MaxParallel(); maxPar > 0 && g.InFlight() >= maxPar {
		return true
	}
	if g.limiter != nil && g.limiter.Tokens() < 1.0 {
		return true
	}
	return false
}

// Acquire waits for any active 429 cooldown, a concurrency permit, and (when
// rateLimited is true) a token-bucket slot without starving non-rate-limited
// callers behind token-bucket sleeps.
func (g *RequestGate) Acquire(ctx context.Context, rateLimited bool) (func(), error) {
	return g.acquireHost(ctx, "", rateLimited)
}

func (g *RequestGate) acquireHost(ctx context.Context, host string, rateLimited bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.active.Add(1)
	released := false
	wrapRelease := func(inner func()) func() {
		var once sync.Once
		return func() {
			once.Do(func() {
				if inner != nil {
					inner()
				}
				g.active.Add(-1)
			})
		}
	}
	defer func() {
		if !released {
			g.active.Add(-1)
		}
	}()

	if rateLimited {
		// Serialize rate-limited token pacing through a priority-ordered
		// single-slot semaphore so only the highest-priority waiter checks and
		// waits on the token bucket at a time (eliminating Reserve->Cancel
		// thundering herds), without pre-consuming tokens behind concurrency or
		// holding concurrency slots away from non-rate-limited callers during
		// token sleeps.
		releaseRate, err := g.rateSem.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		defer releaseRate()

		for {
			if err := g.waitCooldown(ctx, host); err != nil {
				return nil, err
			}
			releaseConc, err := g.concurrency.Acquire(ctx)
			if err != nil {
				return nil, err
			}
			if g.coolingDown(host) {
				releaseConc()
				continue
			}
			res := g.limiter.Reserve()
			if !res.OK() {
				releaseConc()
				return nil, errors.New("ampapi: request rate limiter cannot admit request")
			}
			if delay := res.Delay(); delay > 0 {
				res.Cancel()
				releaseConc()
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
				continue
			}
			if g.coolingDown(host) {
				res.Cancel()
				releaseConc()
				continue
			}
			released = true
			return wrapRelease(releaseConc), nil
		}
	}

	for {
		if err := g.waitCooldown(ctx, host); err != nil {
			return nil, err
		}
		releaseConc, err := g.concurrency.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		if g.coolingDown(host) {
			releaseConc()
			continue
		}
		released = true
		return wrapRelease(releaseConc), nil
	}
}

func requestHost(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
}

// Do executes req through client while holding a gate permit until resp.Body is closed.
func (g *RequestGate) Do(ctx context.Context, client *http.Client, req *http.Request, rateLimited bool) (*http.Response, error) {
	release, err := g.acquireHost(ctx, requestHost(req), rateLimited)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		release()
		return nil, err
	}
	if resp.Body == nil {
		release()
		return resp, nil
	}
	resp.Body = &releaseOnClose{ReadCloser: resp.Body, release: release}
	return resp, nil
}

// DoWith429Retry executes req like Do, penalizing requests to that upstream
// host via the gate's host-scoped cooldown on HTTP 429 and automatically
// retrying once if the request body can be rewound via req.GetBody (or has no body).
func (g *RequestGate) DoWith429Retry(
	ctx context.Context,
	client *http.Client,
	req *http.Request,
	rateLimited bool,
	retryDelay func(http.Header) time.Duration,
) (*http.Response, error) {
	return g.doWithCooldown(ctx, client, req, rateLimited, retryDelay, true)
}

func (g *RequestGate) doWithCooldown(ctx context.Context, client *http.Client, req *http.Request, rateLimited bool, retryDelay func(http.Header) time.Duration, retry bool) (*http.Response, error) {
	if retryDelay == nil {
		retryDelay = DefaultRetryDelay
	}
	for attempt := 0; ; attempt++ {
		resp, err := g.Do(ctx, client, req, rateLimited)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}
		g.PenalizeHost(requestHost(req), retryDelay(resp.Header))
		if !retry || attempt == 1 {
			return resp, nil
		}
		next, ok := rewindRequest(req)
		if !ok {
			return resp, nil
		}
		if resp.Body != nil {
			_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
			_ = resp.Body.Close()
		}
		req = next
	}
}

func rewindRequest(req *http.Request) (*http.Request, bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return req, true
	}
	if req.GetBody == nil {
		return nil, false
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	next := req.Clone(req.Context())
	next.Body = body
	return next, true
}

// DefaultRetryDelay parses Retry-After (delta-seconds or HTTP-date). When
// omitted or unparseable, it returns 1s + [0, 250ms) jitter.
func DefaultRetryDelay(header http.Header) time.Duration {
	if raw := strings.TrimSpace(header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds >= 0 {
			return time.Duration(seconds) * time.Second
		}
		if at, err := http.ParseTime(raw); err == nil {
			if delay := time.Until(at); delay > 0 {
				return delay
			}
			return 0
		}
	}
	return time.Second + rand.N(250*time.Millisecond)
}

// Penalize extends the shared cooldown by delay, clamped to MaxCooldown.
func (g *RequestGate) Penalize(delay time.Duration) {
	if delay <= 0 {
		return
	}
	g.backoffOn429()
	if delay > MaxCooldown {
		slog.Default().Warn("upstream retry delay exceeds cooldown cap; clamping",
			"component", "ampapi", "requested", delay, "applied", MaxCooldown)
		delay = MaxCooldown
	}
	until := time.Now().Add(delay)
	g.cooldownMu.Lock()
	if until.After(g.cooldownUntil) {
		g.cooldownUntil = until
	}
	g.cooldownMu.Unlock()
}

// PenalizeHost extends the cooldown for host by delay, clamped to MaxCooldown,
// so a 429 from one Apple upstream (e.g. amp-api) does not stall unrelated
// hosts (e.g. artwork CDN or play.*). An empty host falls back to Penalize.
func (g *RequestGate) PenalizeHost(host string, delay time.Duration) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		g.Penalize(delay)
		return
	}
	if delay <= 0 {
		return
	}
	g.backoffOn429()
	if delay > MaxCooldown {
		slog.Default().Warn("upstream retry delay exceeds cooldown cap; clamping",
			"component", "ampapi", "host", host, "requested", delay, "applied", MaxCooldown)
		delay = MaxCooldown
	}
	now := time.Now()
	until := now.Add(delay)
	g.cooldownMu.Lock()
	if g.hostCooldowns == nil {
		g.hostCooldowns = make(map[string]time.Time)
	}
	if len(g.hostCooldowns) > 16 {
		for k, exp := range g.hostCooldowns {
			if !now.Before(exp) {
				delete(g.hostCooldowns, k)
			}
		}
	}
	if until.After(g.hostCooldowns[host]) {
		g.hostCooldowns[host] = until
	}
	g.cooldownMu.Unlock()
}

// CooldownRemaining reports the remaining cooldown duration for host (or the
// global cooldown when host is empty).
func (g *RequestGate) CooldownRemaining(host string) time.Duration {
	return time.Until(g.cooldownDeadline(strings.ToLower(strings.TrimSpace(host))))
}

func (g *RequestGate) cooldownDeadline(host string) time.Time {
	g.cooldownMu.Lock()
	until := g.cooldownUntil
	if host != "" && len(g.hostCooldowns) > 0 {
		if hostUntil := g.hostCooldowns[host]; hostUntil.After(until) {
			until = hostUntil
		}
	}
	g.cooldownMu.Unlock()
	return until
}

func (g *RequestGate) waitCooldown(ctx context.Context, host string) error {
	for {
		delay := time.Until(g.cooldownDeadline(host))
		if delay <= 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (g *RequestGate) coolingDown(host string) bool {
	return time.Now().Before(g.cooldownDeadline(host))
}

type releaseOnClose struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *releaseOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
