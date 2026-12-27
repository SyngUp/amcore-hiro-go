package cdnhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	// DefaultCoverTotalBudget is the default base wall-clock budget for fetching
	// a cover across speculative hedging, fresh-edge retries, and fallback URLs
	// when no active body progress extends it.
	DefaultCoverTotalBudget = 25 * time.Second
	// DefaultCoverMaxTotalBudget caps how far active body progress (receiving
	// real payload chunks without stalling) may extend the cover budget, so
	// large 5000x5000 PNGs on slow-but-steady links finish without letting dead
	// edges hang past DefaultCoverTotalBudget.
	DefaultCoverMaxTotalBudget = 90 * time.Second
	// DefaultCoverAttemptTimeout bounds a single cover HTTP attempt.
	DefaultCoverAttemptTimeout = 15 * time.Second
	// DefaultCoverStallTimeout aborts a cover body read when no bytes arrive.
	DefaultCoverStallTimeout = 8 * time.Second
	// DefaultCoverHedgeDelay is the delay before launching a speculative
	// alternate-edge hedge request for the same cover URL.
	DefaultCoverHedgeDelay = 3 * time.Second
	// DefaultMaxCoverBytes bounds the maximum response body size accepted by FetchCover.
	DefaultMaxCoverBytes int64 = 64 << 20

	coverReadBufferBytes  = 32 << 10
	maxDrainResponseBytes = 64 << 10
)

// ErrCoverTimeout reports that a cover fetch exhausted its timeout/stall budget
// on slow or unresponsive CDN edges without silently downgrading resolution.
var ErrCoverTimeout = errors.New("cdnhttp: cover fetch timed out")

// ErrCoverTooLarge reports that a cover response exceeded
// [CoverFetchOptions.MaxBytes], either via its Content-Length header or while
// reading the response body.
var ErrCoverTooLarge = errors.New("cdnhttp: cover response exceeded size limit")

// CoverEventKind classifies live progress notifications emitted by [FetchCover].
type CoverEventKind string

const (
	CoverEventHedge   CoverEventKind = "hedge"
	CoverEventRetry   CoverEventKind = "retry"
	CoverEventTimeout CoverEventKind = "timeout"
)

// CoverEvent describes a notable slow-edge transition inside [FetchCover].
type CoverEvent struct {
	Kind CoverEventKind
	URL  string
	Size string
	Err  error
}

type coverProgressHookKey struct{}

// WithCoverProgressHook attaches a callback invoked when [FetchCover] launches
// a speculative alternate-edge hedge, retries on a fresh edge, or exhausts its
// timeout budget.
func WithCoverProgressHook(ctx context.Context, fn func(CoverEvent)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, coverProgressHookKey{}, fn)
}

func emitCoverEvent(ctx context.Context, ev CoverEvent) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(coverProgressHookKey{}).(func(CoverEvent)); ok && fn != nil {
		fn(ev)
	}
}

// CoverFetchOptions configures [FetchCover]. Zero durations fall back to the
// DefaultCover* production constants.
type CoverFetchOptions struct {
	TotalBudget    time.Duration
	AttemptTimeout time.Duration
	StallTimeout   time.Duration
	HedgeDelay     time.Duration
	MaxBytes       int64
	// Size is an optional human-readable label (e.g. "5000x5000") attached to
	// CoverEvent notifications and ErrCoverTimeout messages.
	Size string
	// Headers optionally supplies custom HTTP request headers. When unset, a
	// standard browser User-Agent and Apple Music Referer are sent.
	Headers http.Header
	// CheckRedirect optionally overrides redirect validation on the cover client.
	CheckRedirect func(req *http.Request, via []*http.Request) error
	// Gate optionally paces cover requests through a shared schedule.RequestGate.
	Gate *schedule.RequestGate
	// RetryDelay optionally overrides 429 retry delay when Gate is set.
	RetryDelay func(http.Header) time.Duration
	// HTTPClient optionally overrides the HTTP client used when edge is nil.
	HTTPClient *http.Client
}

func (o CoverFetchOptions) resolved() CoverFetchOptions {
	out := o
	if out.TotalBudget <= 0 {
		out.TotalBudget = DefaultCoverTotalBudget
	}
	if out.AttemptTimeout <= 0 {
		out.AttemptTimeout = DefaultCoverAttemptTimeout
	}
	if out.StallTimeout <= 0 {
		out.StallTimeout = DefaultCoverStallTimeout
	}
	if out.HedgeDelay <= 0 {
		out.HedgeDelay = DefaultCoverHedgeDelay
	}
	if out.MaxBytes <= 0 {
		out.MaxBytes = DefaultMaxCoverBytes
	}
	return out
}

type coverHTTPError struct {
	statusCode int
	status     string
}

func (e coverHTTPError) Error() string {
	return fmt.Sprintf("cdnhttp: cover request failed: %s", e.status)
}

// urlUnavailable reports an explicit upstream 4xx (excluding 408 and 429) that
// indicates this cover URL/variant is not served, warranting fallback to the
// next candidate URL.
func (e coverHTTPError) urlUnavailable() bool {
	return e.statusCode >= 400 && e.statusCode < 500 &&
		e.statusCode != http.StatusRequestTimeout &&
		e.statusCode != http.StatusTooManyRequests
}

type coverTooLargeError struct {
	limit  int64
	length int64
}

func (e coverTooLargeError) Error() string {
	if e.length > 0 {
		return fmt.Sprintf("cdnhttp: cover response (%d bytes) exceeded limit of %d bytes", e.length, e.limit)
	}
	return fmt.Sprintf("cdnhttp: cover response exceeded limit of %d bytes", e.limit)
}

func (e coverTooLargeError) Unwrap() error { return ErrCoverTooLarge }

// NonRetryable prevents outer retry wrappers from repeating a deterministic
// size-limit rejection against the same cover URL.
func (coverTooLargeError) NonRetryable() bool { return true }

type coverTimeoutError struct {
	size  string
	cause error
}

func (e coverTimeoutError) Error() string {
	label := e.size
	if label == "" {
		label = "cover"
	} else {
		label = "cover " + label
	}
	if e.cause != nil {
		return fmt.Sprintf("cdnhttp: %s timed out: %v", label, e.cause)
	}
	return fmt.Sprintf("cdnhttp: %s timed out", label)
}

func (e coverTimeoutError) Unwrap() []error {
	if e.cause != nil {
		return []error{ErrCoverTimeout, e.cause}
	}
	return []error{ErrCoverTimeout}
}

// NonRetryable prevents outer retry wrappers from multiplying FetchCover's
// bounded total budget across multiple outer attempts.
func (coverTimeoutError) NonRetryable() bool { return true }

// WrapCoverTimeout wraps a timeout/deadline cause in a non-retryable
// [ErrCoverTimeout] error.
func WrapCoverTimeout(size string, cause error) error {
	return coverTimeoutError{size: size, cause: cause}
}

// FetchCover downloads the first available cover from urls using edge (or
// opts.HTTPClient / http.DefaultClient when edge is nil).
//
// Explicit 4xx responses (excluding 408/429) fall back to the next candidate in
// urls only when all attempts for that candidate return explicit 4xx.
// Responses exceeding [CoverFetchOptions.MaxBytes] fail fast without retrying
// the oversized URL and likewise advance to the next smaller candidate (or
// return a non-retryable error wrapping [ErrCoverTooLarge] when none fit).
// Network timeouts, body stalls, and transient 5xx
// errors NEVER silently downgrade to later candidate URLs: instead FetchCover
// hedges onto an alternate edge IP after HedgeDelay (default 3s), retries the
// same URL once on a fresh edge within TotalBudget (default 25s, extending up
// to DefaultCoverMaxTotalBudget / CoverPolicy.MaxTotalBudget while real body
// chunks keep arriving), and returns an error wrapping [ErrCoverTimeout] (or
// the transient error) if unsuccessful.
func FetchCover(ctx context.Context, edge *EdgeTransport, urls []string, opts CoverFetchOptions) (data []byte, contentType string, err error) {
	return FetchCoverWithPolicy(ctx, edge, urls, opts, CoverPolicy{})
}

// FetchCoverWithPolicy applies optional staged hedging, a shared concurrency
// budget and per-candidate diagnostics to FetchCover.
func FetchCoverWithPolicy(ctx context.Context, edge *EdgeTransport, urls []string, opts CoverFetchOptions, policy CoverPolicy) (data []byte, contentType string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	policy = policy.resolved()
	resolved := opts.resolved()
	maxBudget := resolveCoverMaxTotalBudget(opts.TotalBudget, resolved.TotalBudget, policy.MaxTotalBudget)
	client := coverClient(edge, resolved)

	budget := newCoverBudget(ctx, resolved.TotalBudget, maxBudget)
	defer budget.stop()

	var (
		lastURL    string
		lastErr    error
		timeoutErr error
	)
	for _, rawURL := range urls {
		if rawURL == "" {
			continue
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if budget.ctx.Err() != nil {
			break
		}
		lastURL = rawURL
		body, ct, fetchErr := fetchCoverURL(budget, ctx, client, rawURL, resolved, policy)
		if fetchErr == nil && len(body) > 0 {
			return body, ct, nil
		}
		lastErr = fetchErr
		if isCoverTransientTimeout(fetchErr) && timeoutErr == nil {
			timeoutErr = fetchErr
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		var httpErr coverHTTPError
		if errors.As(fetchErr, &httpErr) && httpErr.urlUnavailable() {
			// Confirmed explicit 4xx (not 408/429); try next candidate URL.
			continue
		}
		if errors.Is(fetchErr, ErrCoverTooLarge) {
			// Confirmed oversized rendition (e.g. an >64 MiB original master);
			// try the next smaller candidate URL without retrying this one.
			continue
		}
		// Timeout, stall, 5xx, 408, 429, or network error: NEVER silently
		// downgrade to a smaller resolution candidate URL.
		break
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if lastErr == nil && timeoutErr == nil {
		return nil, "", errors.New("cdnhttp: no cover url available")
	}
	if timeoutErr != nil || isCoverTransientTimeout(lastErr) || budget.timedOut() {
		cause := timeoutErr
		if cause == nil {
			if budget.timedOut() {
				cause = context.DeadlineExceeded
			} else {
				cause = lastErr
			}
		}
		emitCoverEvent(ctx, CoverEvent{
			Kind: CoverEventTimeout,
			URL:  lastURL,
			Size: resolved.Size,
			Err:  cause,
		})
		return nil, "", WrapCoverTimeout(resolved.Size, cause)
	}
	return nil, "", lastErr
}

func resolveCoverMaxTotalBudget(rawTotal, resolvedTotal, maxTotal time.Duration) time.Duration {
	if maxTotal <= 0 {
		if rawTotal <= 0 {
			maxTotal = DefaultCoverMaxTotalBudget
		} else {
			maxTotal = resolvedTotal
		}
	}
	if maxTotal < resolvedTotal {
		maxTotal = resolvedTotal
	}
	return maxTotal
}

// coverBudget enforces a base wall-clock budget that may slide forward up to a
// hard ceiling only while real response body chunks keep arriving.
type coverBudget struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time
	ceiling  time.Time
	expired  bool
	stopped  bool
}

func newCoverBudget(parent context.Context, base, maxBudget time.Duration) *coverBudget {
	if maxBudget < base {
		maxBudget = base
	}
	now := time.Now()
	ctx, cancel := context.WithCancelCause(parent)
	b := &coverBudget{
		ctx:      ctx,
		cancel:   cancel,
		deadline: now.Add(base),
		ceiling:  now.Add(maxBudget),
	}
	b.timer = time.AfterFunc(base, b.onTimeout)
	return b
}

func (b *coverBudget) onTimeout() {
	b.mu.Lock()
	if b.stopped || b.expired {
		b.mu.Unlock()
		return
	}
	if rem := time.Until(b.deadline); rem > 0 {
		b.timer.Reset(rem)
		b.mu.Unlock()
		return
	}
	b.expired = true
	b.mu.Unlock()
	b.cancel(context.DeadlineExceeded)
}

func (b *coverBudget) extend(window time.Duration) {
	if b == nil || window <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || b.expired || !b.ceiling.After(b.deadline) {
		return
	}
	next := time.Now().Add(window)
	if next.After(b.ceiling) {
		next = b.ceiling
	}
	if !next.After(b.deadline) {
		return
	}
	b.deadline = next
	b.timer.Reset(time.Until(next))
}

func (b *coverBudget) remaining() time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.expired {
		return 0
	}
	return time.Until(b.deadline)
}

func (b *coverBudget) timedOut() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.expired
}

func (b *coverBudget) stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.stopped = true
	b.timer.Stop()
	b.mu.Unlock()
	b.cancel(nil)
}

func coverClient(edge *EdgeTransport, opts CoverFetchOptions) *http.Client {
	if edge != nil {
		return &http.Client{
			Transport:     edge,
			CheckRedirect: opts.CheckRedirect,
		}
	}
	if opts.HTTPClient != nil {
		cp := *opts.HTTPClient
		cp.Timeout = 0
		if opts.CheckRedirect != nil {
			cp.CheckRedirect = opts.CheckRedirect
		}
		return &cp
	}
	return &http.Client{
		Transport:     http.DefaultTransport,
		CheckRedirect: opts.CheckRedirect,
	}
}

// Prefer confirmed size-limit rejections (deterministic HTTP 200 payload size),
// then timeout evidence, then any other transient failure, over explicit
// unavailability. This reduction covers the entire candidate, including retries.
func coverFailure(prev, next error) error {
	if prev == nil {
		return next
	}
	if errors.Is(prev, ErrCoverTooLarge) {
		return prev
	}
	if errors.Is(next, ErrCoverTooLarge) || isCoverTransientTimeout(next) {
		return next
	}
	var status coverHTTPError
	if errors.As(prev, &status) && status.urlUnavailable() {
		return next
	}
	return prev
}

type coverResult struct {
	attempt *coverAttempt
	data    []byte
	ct      string
	err     error
}

func (a *coverAttempt) run(ctx context.Context, client *http.Client, rawURL string, opts CoverFetchOptions, budget *coverBudget) coverResult {
	cp := *client
	cp.Transport = a
	data, ct, err := fetchCoverAttempt(ctx, &cp, rawURL, opts, a, budget)
	if err == nil && len(data) == 0 {
		err = errors.New("cdnhttp: empty cover response")
	}
	a.mu.Lock()
	a.state.end = time.Now()
	if err != nil {
		err = coverFailure(a.state.throttled, err)
	}
	a.mu.Unlock()
	return coverResult{a, data, ct, err}
}

func hedgeGateBusy(gate *schedule.RequestGate, host string) bool {
	return gate != nil && (gate.Saturated() || gate.CooldownRemaining(host) > 0)
}

func nextUntriedCoverIndex(route *coverRoute, attempts []*coverAttempt) (int, bool) {
	if route == nil || len(route.ips) == 0 {
		return 0, false
	}
	tried := make(map[string]struct{}, len(attempts))
	for _, prev := range attempts {
		s := prev.snapshot()
		if s.route == route && s.ip != "" {
			tried[s.ip] = struct{}{}
		}
	}
	for i, ip := range route.ips {
		if _, seen := tried[ip]; !seen {
			return i, true
		}
	}
	return 0, false
}

func fetchCoverURL(
	budget *coverBudget, callerCtx context.Context, client *http.Client,
	rawURL string, opts CoverFetchOptions, p CoverPolicy,
) (data []byte, ct string, err error) {
	budgetCtx := budget.ctx
	started := time.Now()
	stats := CoverFetchStats{Size: opts.Size}
	if u, e := url.Parse(rawURL); e == nil {
		stats.Host = canonicalHost(u.Hostname())
	}
	if p.OnFetchStats != nil {
		defer func() {
			stats.Total = time.Since(started)
			stats.Bytes = len(data)
			stats.TimedOut = isCoverTransientTimeout(err) || budget.timedOut()
			p.OnFetchStats(stats)
		}()
	}

	edge, _ := client.Transport.(*EdgeTransport)
	pooled := edge != nil && edge.cover != nil
	raceCtx, cancelRace := context.WithCancelCause(budgetCtx)
	defer cancelRace(errCoverHedgeLost)
	var suppress atomic.Bool
	results := make(chan coverResult, 3)
	var attempts []*coverAttempt
	active := 0
	dnsRescued := false
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	canRescuePinnedDNS := func(r *coverRoute) bool {
		return pooled && r != nil && !dnsRescued &&
			len(edge.currentPinnedIPs()) > 0 && edge.isPinnedHost(r.host) &&
			edge.allHardBadCoverRoute(r)
	}
	launch := func(kind CoverEventKind, primary coverSample) {
		ctx := raceCtx
		a := &coverAttempt{base: base, suppress: &suppress, hedge: kind == CoverEventHedge, fresh: kind == CoverEventRetry}
		if kind == CoverEventRetry && canRescuePinnedDNS(primary.route) {
			// Re-resolve route once so DNS fallback can rescue all-dead pinned IPs.
			dnsRescued = true
			a.state.route = nil
		} else {
			a.state.route = primary.route
		}
		if kind != "" {
			ctx = WithHedgeDial(ctx, primary.peer)
			if a.state.route != nil {
				if idx, ok := nextUntriedCoverIndex(a.state.route, attempts); ok {
					a.index = idx
				} else {
					a.index = len(attempts) % len(a.state.route.ips)
				}
			}
			emitCoverEvent(callerCtx, CoverEvent{Kind: kind, URL: rawURL, Size: opts.Size, Err: err})
		}
		attempts = append(attempts, a)
		active++
		stats.Attempts++
		if a.hedge {
			stats.Hedges++
		}
		if a.fresh {
			stats.Retries++
		}
		go func() {
			res := a.run(ctx, client, rawURL, opts, budget)
			if a.hedge {
				p.HedgeBudget.Release()
			}
			results <- res
		}()
	}
	launch("", coverSample{})

	// The legacy path keeps its single fixed timer. Staged sampling starts no
	// clocks until the pool reports a dial, a write, or a successful response.
	var timer <-chan time.Time
	if p.StagedHedging && pooled {
		interval := max(time.Millisecond, min(50*time.Millisecond, p.ConnectHedgeDelay/10, p.HeaderHedgeDelay/10, p.BodyHedgeDelay/10))
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		timer = ticker.C
	} else if !p.StagedHedging && opts.HedgeDelay < opts.AttemptTimeout {
		t := time.NewTimer(opts.HedgeDelay)
		defer t.Stop()
		timer = t.C
	}
	var winner *coverAttempt
	var slow []string
	for active > 0 {
		select {
		case <-timer:
			now := time.Now()
			primary := attempts[0].snapshot()
			if p.StagedHedging {
				if !primary.needsHedge(now, p, len(attempts) == 1) {
					continue
				}
				if len(attempts) == 2 && !attempts[1].snapshot().allowsThird(now, p) {
					continue
				}
			}
			// Each opportunity is consumed once, including when the shared budget
			// or request gate is full. Never wait for another task to release a slot.
			exhausted := pooled && (primary.route == nil || len(attempts) >= len(primary.route.ips))
			if exhausted || !primary.end.IsZero() || raceCtx.Err() != nil || suppress.Load() ||
				hedgeGateBusy(opts.Gate, stats.Host) || !p.HedgeBudget.TryAcquire() {
				timer = nil
				continue
			}
			launch(CoverEventHedge, primary)
			if stats.Hedges >= p.MaxHedges || primary.route == nil || len(attempts) >= len(primary.route.ips) {
				timer = nil
			}
		case res := <-results:
			active--
			sample := res.attempt.snapshot()
			stats.Retries += sample.replays
			stats.Attempts += sample.replays
			if winner != nil {
				continue
			}
			stats.TTFB = 0
			if !sample.wrote.IsZero() && sample.first.After(sample.wrote) {
				stats.TTFB = sample.first.Sub(sample.wrote)
			}
			if res.err == nil {
				winner = res.attempt
				data, ct, err = res.data, res.ct, nil
				timer = nil
				if p.StagedHedging && sample.route != nil {
					for _, other := range attempts {
						if other == winner {
							continue
						}
						loser := other.snapshot()
						if loser.route == sample.route && loser.demotable(sample.end, p, sample.rate(sample.end)) {
							slow = append(slow, loser.ip)
						}
					}
				}
				cancelRace(errCoverHedgeLost)
				continue
			}
			if !errors.Is(res.err, errCoverHedgeLost) {
				err = coverFailure(err, res.err)
			}
			// An actual failure isn't evidence of two concurrently stalled routes.
			timer = nil
			if errors.Is(res.err, ErrCoverTooLarge) {
				// Payload size exceeding MaxBytes is deterministic for this URL;
				// stop any concurrent hedge so it does not download the same
				// oversized body.
				cancelRace(errCoverHedgeLost)
			}
			if active > 0 || budgetCtx.Err() != nil {
				continue
			}
			var status coverHTTPError
			if errors.As(err, &status) && status.urlUnavailable() {
				continue
			}
			if errors.Is(err, ErrCoverTooLarge) {
				continue
			}
			if budget.remaining() <= min(time.Second, opts.TotalBudget/5) {
				continue
			}
			retryBase := sample
			if retryBase.route == nil {
				retryBase = attempts[0].snapshot()
			}
			canRetry := false
			if !pooled || retryBase.route == nil {
				canRetry = stats.Retries < 1
			} else {
				_, hasUntried := nextUntriedCoverIndex(retryBase.route, attempts)
				rescue := canRescuePinnedDNS(retryBase.route)
				if sample.first.IsZero() && !suppress.Load() {
					// Pre-response failures (e.g. TCP ECONNREFUSED, unreachable
					// AAAA, or TLS handshake error) walk remaining resolved IPs
					// serially within TotalBudget without adding concurrency.
					canRetry = hasUntried || rescue
				} else {
					canRetry = stats.Retries < 1 && (hasUntried || rescue)
				}
			}
			if !canRetry {
				continue
			}
			launch(CoverEventRetry, retryBase)
		}
	}
	stats.PrimaryIP = attempts[0].snapshot().ip
	for _, a := range attempts {
		if a.hedge {
			if ip := a.snapshot().ip; ip != "" {
				stats.HedgeIPs = append(stats.HedgeIPs, ip)
			}
		}
	}
	if winner != nil {
		s := winner.snapshot()
		if pooled && s.route != nil && budgetCtx.Err() == nil {
			stats.WinnerIP = s.ip
			stats.SoftDemotedIPs = edge.learnCover(s.route, s.ip, slow)
		}
	}
	return data, ct, err
}

func fetchCoverAttempt(
	ctx context.Context,
	client *http.Client,
	rawURL string,
	opts CoverFetchOptions,
	a *coverAttempt,
	budget *coverBudget,
) ([]byte, string, error) {
	if rawURL == "" {
		return nil, "", errors.New("cdnhttp: empty cover url")
	}
	attemptCtx, cancelAttempt := context.WithCancelCause(ctx)
	defer cancelAttempt(nil)

	var attemptTimer *time.Timer
	if opts.AttemptTimeout > 0 {
		attemptTimer = time.AfterFunc(opts.AttemptTimeout, func() {
			cancelAttempt(errCoverAttemptTimeout)
		})
		defer attemptTimer.Stop()
	}

	reqCtx := context.WithValue(attemptCtx, coverAttemptKey{}, a)
	reqCtx = httptrace.WithClientTrace(reqCtx, a.trace())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	if len(opts.Headers) > 0 {
		for k, vals := range opts.Headers {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	}
	if req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", "https://music.apple.com/")
	}

	// Recheck after the launch hook and before entering shared admission.
	if a.hedge && (reqCtx.Err() != nil || a.suppress.Load() || hedgeGateBusy(opts.Gate, req.URL.Hostname())) {
		return nil, "", errCoverHedgeLost
	}
	var resp *http.Response
	if opts.Gate != nil {
		resp, err = opts.Gate.DoWithCooldown(reqCtx, client, req, false, opts.RetryDelay, !a.hedge)
	} else {
		resp, err = client.Do(req)
	}
	if err != nil {
		if cause := context.Cause(attemptCtx); errors.Is(cause, errCoverAttemptTimeout) {
			return nil, "", fmt.Errorf("cdnhttp: cover exceeded %s: %w", opts.AttemptTimeout, errCoverAttemptTimeout)
		} else if errors.Is(cause, context.DeadlineExceeded) {
			return nil, "", context.DeadlineExceeded
		}
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		if !isEdgeDegradedStatus(resp.StatusCode) {
			drainResponseBody(resp.Body)
		}
		return nil, "", coverHTTPError{statusCode: resp.StatusCode, status: resp.Status}
	}
	if opts.MaxBytes > 0 && resp.ContentLength > opts.MaxBytes {
		return nil, "", coverTooLargeError{limit: opts.MaxBytes, length: resp.ContentLength}
	}
	if resp.StatusCode == http.StatusOK {
		a.startBody(resp.ContentLength)
	}
	data, err := readCoverBodyWithStall(attemptCtx, cancelAttempt, resp.Body, opts.MaxBytes, opts.StallTimeout, opts.AttemptTimeout, attemptTimer, a, budget)
	if err != nil {
		return nil, "", err
	}
	return data, resp.Header.Get("Content-Type"), nil
}

const coverProgressExtendBytes = 64 << 10

func readCoverBodyWithStall(
	attemptCtx context.Context,
	cancel context.CancelCauseFunc,
	body io.Reader,
	limit int64,
	stall, attemptTimeout time.Duration,
	attemptTimer *time.Timer,
	a *coverAttempt,
	budget *coverBudget,
) ([]byte, error) {
	var stallTimer *time.Timer
	var resetInterval time.Duration
	var lastReset time.Time
	if stall > 0 {
		stallTimer = time.AfterFunc(stall, func() {
			cancel(errCoverStalled)
		})
		defer stallTimer.Stop()
		resetInterval = min(stall/4, 500*time.Millisecond)
		lastReset = time.Now()
	}

	budgetExtendWindow := max(attemptTimeout, stall)
	var buf bytes.Buffer
	var sinceExtend int64
	chunk := make([]byte, coverReadBufferBytes)
	for {
		n, err := body.Read(chunk)
		if n > 0 {
			if limit > 0 && int64(buf.Len()+n) > limit {
				return nil, coverTooLargeError{limit: limit}
			}
			buf.Write(chunk[:n])
			a.progress(n)
			sinceExtend += int64(n)
			if sinceExtend >= coverProgressExtendBytes {
				// Do not cut off a large 5000x5000 PNG mid-stream while real
				// chunks keep arriving; StallTimeout and MaxTotalBudget still
				// bound hangs and overall caller wait.
				if attemptTimer != nil && attemptTimeout > 0 {
					attemptTimer.Reset(attemptTimeout)
				}
				if budget != nil && budgetExtendWindow > 0 {
					budget.extend(budgetExtendWindow)
				}
				sinceExtend = 0
			}
			if stallTimer != nil {
				if now := time.Now(); resetInterval <= 0 || now.Sub(lastReset) >= resetInterval {
					stallTimer.Reset(stall)
					lastReset = now
				}
			}
		}
		if err == io.EOF {
			return buf.Bytes(), nil
		}
		if err != nil {
			cause := context.Cause(attemptCtx)
			switch {
			case errors.Is(cause, errCoverStalled):
				return nil, fmt.Errorf("cdnhttp: cover stalled (no bytes for %s): %w", stall, errCoverStalled)
			case errors.Is(cause, errCoverAttemptTimeout):
				return nil, fmt.Errorf("cdnhttp: cover body exceeded %s: %w", attemptTimeout, errCoverAttemptTimeout)
			case errors.Is(cause, context.DeadlineExceeded):
				return nil, context.DeadlineExceeded
			default:
				return nil, err
			}
		}
	}
}

func isCoverTransientTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCoverTimeout) ||
		errors.Is(err, errCoverStalled) ||
		errors.Is(err, errCoverAttemptTimeout) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}

func drainResponseBody(body io.Reader) {
	if body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, body, maxDrainResponseBytes)
}
