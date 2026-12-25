package cdnhttp

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"
)

// CoverPolicy adds opt-in controls without changing positional literals of
// CoverFetchOptions. Share one HedgeBudget across concurrent fetches.
type CoverPolicy struct {
	// StagedHedging requires NewCoverEdgeTransport and distinct direct IPs.
	// Otherwise a zero policy retains the single HedgeDelay timer.
	StagedHedging     bool
	ConnectHedgeDelay time.Duration // default 1.5s from dial start
	HeaderHedgeDelay  time.Duration // default 5.5s after writing the request
	BodyHedgeDelay    time.Duration // default 2.5s from 200 OK
	MaxHedges         int           // staged default 1, maximum 2
	// MaxTotalBudget caps how far active body progress may extend TotalBudget
	// while real payload chunks keep arriving. Zero defaults to
	// DefaultCoverMaxTotalBudget when CoverFetchOptions.TotalBudget is also
	// zero, or CoverFetchOptions.TotalBudget when an explicit base budget is
	// supplied without opting into progress extension.
	MaxTotalBudget time.Duration
	HedgeBudget    *CoverHedgeBudget
	// OnFetchStats runs once per attempted candidate URL, including failures.
	OnFetchStats func(CoverFetchStats)
}

// CoverFetchStats omits URLs, headers and errors. IPs are direct pool targets
// only. TTFB is measured from request write to first byte for the winning
// (or last completed) attempt. Size is the caller-supplied display label.
type CoverFetchStats struct {
	Host, Size                string
	WinnerIP, PrimaryIP       string
	HedgeIPs                  []string
	Attempts, Hedges, Retries int
	TTFB, Total               time.Duration
	Bytes                     int
	TimedOut                  bool
	SoftDemotedIPs            []string
}

// CoverHedgeBudget limits concurrent extra attempts, never primary requests.
type CoverHedgeBudget struct{ permits chan struct{} }

// NewCoverHedgeBudget creates a non-blocking budget. A nonpositive limit
// disables hedges. A nil budget allows unlimited concurrent hedges.
func NewCoverHedgeBudget(limit int) *CoverHedgeBudget {
	return &CoverHedgeBudget{make(chan struct{}, max(0, limit))}
}

// TryAcquire reports whether an extra attempt may start immediately.
func (b *CoverHedgeBudget) TryAcquire() bool {
	if b == nil {
		return true
	}
	select {
	case b.permits <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release returns one successfully acquired permit.
func (b *CoverHedgeBudget) Release() {
	if b != nil {
		<-b.permits
	}
}

func (p CoverPolicy) resolved() CoverPolicy {
	if p.ConnectHedgeDelay <= 0 {
		p.ConnectHedgeDelay = 1500 * time.Millisecond
	}
	if p.HeaderHedgeDelay <= 0 {
		p.HeaderHedgeDelay = 5500 * time.Millisecond
	}
	if p.BodyHedgeDelay <= 0 {
		p.BodyHedgeDelay = 2500 * time.Millisecond
	}
	p.MaxHedges = min(2, max(1, p.MaxHedges))
	if !p.StagedHedging {
		p.MaxHedges = 1
	}
	return p
}

type coverAttemptKey struct{}

func coverAttemptFrom(ctx context.Context) *coverAttempt {
	a, _ := ctx.Value(coverAttemptKey{}).(*coverAttempt)
	return a
}

// Trace hooks may run concurrently, even after RoundTrip has returned.
type coverAttempt struct {
	base         http.RoundTripper
	suppress     *atomic.Bool
	index        int
	fresh, hedge bool
	mu           sync.Mutex
	state        coverSample
}

type coverSample struct {
	route               *coverRoute
	ip, peer            string
	dial, connected     time.Time
	wrote, first        time.Time
	body, lastRead, end time.Time
	length, bytes       int64
	throttled           error
	replays             int
}

func (a *coverAttempt) snapshot() coverSample {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}

func (a *coverAttempt) selection() (*coverRoute, int, bool) {
	if a == nil {
		return nil, 0, false
	}
	return a.snapshot().route, a.index, a.fresh
}

func (a *coverAttempt) selected(route *coverRoute, ip string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.state.route = route
	a.state.ip = ip
	a.mu.Unlock()
}

func (a *coverAttempt) disableRouting() {
	a.suppress.Store(true)
	a.selected(nil, "")
}

func (a *coverAttempt) dialStarted() {
	a.mu.Lock()
	if a.state.connected.IsZero() && a.state.end.IsZero() {
		a.state.dial = time.Now()
	}
	a.mu.Unlock()
}

func (a *coverAttempt) waitingHeaders() bool {
	if a == nil {
		return false
	}
	s := a.snapshot()
	return !s.wrote.IsZero() && s.first.IsZero()
}

// activelyStreaming reports whether the attempt has transferred substantial
// body bytes and received fresh data within window, indicating a live transfer
// constrained by link bandwidth/size rather than a dead or stalled edge IP.
func (a *coverAttempt) activelyStreaming(now time.Time, window time.Duration) bool {
	if a == nil {
		return false
	}
	s := a.snapshot()
	if s.body.IsZero() || s.bytes < 64<<10 || s.lastRead.IsZero() {
		return false
	}
	if window <= 0 {
		window = 2 * time.Second
	}
	return now.Sub(s.lastRead) < window
}

func (a *coverAttempt) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			a.mu.Lock()
			a.state.connected = time.Now()
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				a.state.peer = remoteAddrIP(info.Conn.RemoteAddr().String())
			}
			a.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				a.mu.Lock()
				a.state.wrote = time.Now()
				a.mu.Unlock()
			}
		},
		GotFirstResponseByte: func() {
			a.mu.Lock()
			a.state.first = time.Now()
			a.mu.Unlock()
		},
	}
}

// Observe throttling before RequestGate can consume a 429 and replay it.
// A replay's 404 must not hide a transient response from the same URL.
func (a *coverAttempt) RoundTrip(req *http.Request) (*http.Response, error) {
	if a.hedge && req.Response == nil && a.suppress.Load() {
		return nil, errCoverHedgeLost
	}
	a.mu.Lock()
	if a.state.throttled != nil && req.Response == nil {
		a.state.replays++
	}
	a.state.dial, a.state.connected, a.state.wrote, a.state.first = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	a.mu.Unlock()
	resp, err := a.base.RoundTrip(req)
	if err == nil && (resp.StatusCode == http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "") {
		a.suppress.Store(true)
		if resp.StatusCode == http.StatusTooManyRequests {
			a.mu.Lock()
			a.state.throttled = coverHTTPError{resp.StatusCode, resp.Status}
			a.mu.Unlock()
		}
	}
	return resp, err
}

func (a *coverAttempt) startBody(length int64) {
	a.mu.Lock()
	a.state.body = time.Now()
	a.state.lastRead = a.state.body
	a.state.length = length
	a.mu.Unlock()
}

func (a *coverAttempt) progress(n int) {
	a.mu.Lock()
	a.state.bytes += int64(n)
	a.state.lastRead = time.Now()
	a.mu.Unlock()
}

// Covers cannot resume via HTTP Range; every hedge re-downloads from byte 0.
// Keep the body rate floor conservative (~192 KiB/s) so 4-12 Mbps mobile/hotel
// links and busy multi-track downloads do not self-cannibalize bandwidth.
const slowCoverRate = 192 << 10

func (s coverSample) rate(now time.Time) float64 {
	if s.body.IsZero() || !now.After(s.body) {
		return 0
	}
	return float64(s.bytes) / now.Sub(s.body).Seconds()
}

func (s coverSample) connectingSlow(now time.Time, p CoverPolicy) bool {
	return !s.dial.IsZero() && s.connected.IsZero() && now.Sub(s.dial) >= p.ConnectHedgeDelay
}

func (s coverSample) needsHedge(now time.Time, p CoverPolicy, allowHeader bool) bool {
	if s.route == nil || !s.end.IsZero() {
		return false
	}
	if s.connectingSlow(now, p) {
		return true
	}
	if s.body.IsZero() {
		return allowHeader && !s.wrote.IsZero() && s.first.IsZero() && now.Sub(s.wrote) >= p.HeaderHedgeDelay
	}
	elapsed := now.Sub(s.body)
	if elapsed < p.BodyHedgeDelay {
		return false
	}
	if now.Sub(s.lastRead) >= p.BodyHedgeDelay {
		return true
	}
	// Once at least half of a known-length cover has arrived and bytes are
	// still flowing without a stall, restarting from byte 0 wastes bandwidth.
	if s.length > 0 && s.bytes*2 >= s.length {
		return false
	}
	rate := s.rate(now)
	if rate >= slowCoverRate {
		return false
	}
	if s.length <= 0 {
		return elapsed >= 2*p.BodyHedgeDelay
	}
	return float64(s.length-s.bytes) > rate*p.BodyHedgeDelay.Seconds()
}

// Count from real network activity, excluding gate admission and any delay
// in the progress hook. A reused connection has no new dial timestamp.
func (s coverSample) allowsThird(now time.Time, p CoverPolicy) bool {
	start := s.dial
	if start.IsZero() {
		start = s.connected
	}
	return !start.IsZero() && now.Sub(start) >= 2500*time.Millisecond && s.needsHedge(now, p, false)
}

func (s coverSample) demotable(now time.Time, p CoverPolicy, winnerRate float64) bool {
	if !s.end.IsZero() && s.end.Before(now) {
		return false
	}
	if s.connectingSlow(now, p) {
		return true
	}
	return !s.body.IsZero() && now.Sub(s.body) >= 1200*time.Millisecond &&
		s.rate(now) < slowCoverRate && s.rate(now) < winnerRate/2
}
