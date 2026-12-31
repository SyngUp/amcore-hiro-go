package schedule

import (
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/requesttrace"
	"golang.org/x/time/rate"
)

// MaxCooldown caps the process-wide or per-host pause a single HTTP 429 Retry-After
// header can impose, preventing one malformed or oversized upstream header from
// stalling all API traffic for minutes.
const MaxCooldown = 60 * time.Second

// RequestGate combines a shared priority concurrency limit, a priority-ordered
// token-bucket pacer for rate-limited API endpoints, optional AIMD adaptive
// rate tuning, and cooldowns (global and host-scoped) triggered by HTTP 429.
// It is safe for concurrent use.
type RequestGate struct {
	concurrency *Semaphore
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
	g := &RequestGate{
		concurrency:   NewSemaphore(maxParallel),
		limiter:       rate.NewLimiter(rate.Limit(requestsPerSecond), burst),
		hostCooldowns: make(map[string]time.Time),
		curRPS:        float64(requestsPerSecond),
	}
	g.concurrency.pacer = &gatePacer{gate: g}
	return g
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

// ResetAdaptiveBaseline clears the learned RTT baseline and streak counters so
// a route or proxy change immediately relearns the new path's latency without
// treating every slower healthy response as a congestion spike.
func (g *RequestGate) ResetAdaptiveBaseline() {
	if g == nil {
		return
	}
	g.adaptMu.Lock()
	g.ewmaRTT = 0
	g.slowStreak = 0
	g.okStreak = 0
	g.adaptMu.Unlock()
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
			// Gradually drift the baseline (capped at 2x per sample) so a
			// sustained higher-latency route re-anchors and recovers rather
			// than pinning curRPS at minRPS forever.
			g.ewmaRTT = (g.ewmaRTT*4 + min(rtt, g.ewmaRTT*2)) / 5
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
	for {
		// The Store's shared cooldown is part of paced admission. Keep
		// those callers in the heap so they do not race at expiry. A
		// single host's cooldown must never park another host's requests.
		if !rateLimited || host != "" {
			if err := g.waitCooldown(ctx, host); err != nil {
				g.active.Add(-1)
				return nil, err
			}
		}
		release, err := g.tryAdmit(ctx, host, rateLimited)
		if err != nil {
			g.active.Add(-1)
			return nil, err
		}
		if release != nil {
			return sync.OnceFunc(func() {
				release()
				g.active.Add(-1)
			}), nil
		}
	}
}

// Both lanes stay priority ordered until a slot is free. During a token
// wait the unpaced lane can still run. All fields are protected by the
// concurrency semaphore's mutex. At most one timer wakes the paced lane.
type gatePacer struct {
	gate    *RequestGate
	waiters waiterHeap
	timer   *time.Timer
}

// Cancellation can race the permit handoff before the waiter gets a
// chance to remove itself. Skip that waiter without spending a token.
func (p *gatePacer) unavailable(w *semaphoreWaiter) bool {
	select {
	case <-w.canceled:
		return true
	default:
		return w.host != "" && p.gate.coolingDown(w.host)
	}
}

func (p *gatePacer) admitLocked(s *Semaphore) bool {
	if p.timer != nil {
		return false
	}
	delay := time.Until(p.gate.cooldownDeadline(""))
	if delay <= 0 {
		now := time.Now()
		// The gate always configures a positive rate and a burst of at least 1.
		res := p.gate.limiter.ReserveN(now, 1)
		delay = res.DelayFrom(now)
		if delay <= 0 {
			return true
		}
		res.CancelAt(now)
	}
	p.timer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		p.timer = nil
		s.grantLocked()
	})
	return false
}

// A callback already running will clear the timer under the same lock.
func (p *gatePacer) stopIfIdleLocked() {
	if len(p.waiters) == 0 && p.timer != nil && p.timer.Stop() {
		p.timer = nil
	}
}

// A cooldown may start while this caller is queued. Restart without
// holding a permit so unrelated hosts can continue.
func (g *RequestGate) tryAdmit(ctx context.Context, host string, rateLimited bool) (func(), error) {
	release, err := g.concurrency.acquire(ctx, host, rateLimited)
	if release != nil && g.coolingDown(host) {
		release()
		return nil, nil
	}
	return release, err
}

func requestHost(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
}

// Do executes req through client while holding a gate permit until resp.Body is closed.
// Rate-limited requests automatically report header latency to [RequestGate.ObserveSuccess],
// excluding local admission waits and response body reads.
func (g *RequestGate) Do(ctx context.Context, client *http.Client, req *http.Request, rateLimited bool) (*http.Response, error) {
	// Unpaced bootstrap requests are already included in Ready.
	var trace *requesttrace.Trace
	var waiting time.Time
	if rateLimited {
		trace = requesttrace.From(ctx)
		if trace != nil {
			waiting = time.Now()
		}
	}
	release, err := g.acquireHost(ctx, requestHost(req), rateLimited)
	if trace != nil {
		trace.AddWait(time.Since(waiting))
	}
	if err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	rtt := time.Since(start)
	if trace != nil {
		var status int
		if resp != nil {
			status = resp.StatusCode
		}
		trace.Attempt(rtt, status)
	}
	if err != nil || resp == nil {
		release()
		return nil, err
	}
	// A fast catalog miss (404) is still a healthy upstream response.
	if rateLimited && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
		g.ObserveSuccess(max(rtt, time.Nanosecond))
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
// retrying at most once if the request body can be rewound via req.GetBody (or has no body).
func (g *RequestGate) DoWith429Retry(
	ctx context.Context,
	client *http.Client,
	req *http.Request,
	rateLimited bool,
	retryDelay func(http.Header) time.Duration,
) (*http.Response, error) {
	return g.DoWithCooldown(ctx, client, req, rateLimited, retryDelay, true)
}

// DoWithCooldown cools down the upstream host on HTTP 429. Only rate-limited
// requests also back off the shared adaptive rate. Set retry only for
// requests safe to replay; a non-rewindable body is never retried.
func (g *RequestGate) DoWithCooldown(ctx context.Context, client *http.Client, req *http.Request, rateLimited bool, retryDelay func(http.Header) time.Duration, retry bool) (*http.Response, error) {
	if retryDelay == nil {
		retryDelay = DefaultRetryDelay
	}
	maxRetries := 0
	if retry {
		maxRetries = EffectiveMaxRetries(ctx, 1)
	}
	for attempt := 0; ; attempt++ {
		resp, err := g.Do(ctx, client, req, rateLimited)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}
		g.penalizeHost(requestHost(req), retryDelay(resp.Header), rateLimited)
		if attempt >= maxRetries {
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
	g.penalize(delay, true)
}

func (g *RequestGate) penalize(delay time.Duration, rateLimited bool) {
	if delay <= 0 {
		return
	}
	if rateLimited {
		g.backoffOn429()
	}
	if delay > MaxCooldown {
		slog.Default().Warn("upstream retry delay exceeds cooldown cap; clamping",
			"component", "schedule", "requested", delay, "applied", MaxCooldown)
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
	g.penalizeHost(host, delay, true)
}

func (g *RequestGate) penalizeHost(host string, delay time.Duration, rateLimited bool) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		g.penalize(delay, rateLimited)
		return
	}
	if delay <= 0 {
		return
	}
	if rateLimited {
		g.backoffOn429()
	}
	if delay > MaxCooldown {
		slog.Default().Warn("upstream retry delay exceeds cooldown cap; clamping",
			"component", "schedule", "host", host, "requested", delay, "applied", MaxCooldown)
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
}

func (b *releaseOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}
