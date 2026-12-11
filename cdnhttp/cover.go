package cdnhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

const (
	// DefaultCoverTotalBudget is the default wall-clock budget for fetching a
	// cover across speculative hedging, fresh-edge retries, and fallback URLs.
	DefaultCoverTotalBudget = 25 * time.Second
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
	// Gate optionally paces cover requests through a shared ampapi.RequestGate.
	Gate *ampapi.RequestGate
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
// urls only when confirmed (if a speculative hedge was launched, BOTH edges
// must return explicit 4xx). Network timeouts, body stalls, and transient 5xx
// errors NEVER silently downgrade to later candidate URLs: instead FetchCover
// hedges onto an alternate edge IP after HedgeDelay (default 3s), retries the
// same URL once on a fresh edge within TotalBudget (default 25s), and returns
// an error wrapping [ErrCoverTimeout] (or the transient error) if unsuccessful.
func FetchCover(ctx context.Context, edge *EdgeTransport, urls []string, opts CoverFetchOptions) (data []byte, contentType string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := opts.resolved()
	client := coverClient(edge, resolved)

	budgetCtx, cancelBudget := context.WithTimeout(ctx, resolved.TotalBudget)
	defer cancelBudget()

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
		if budgetCtx.Err() != nil {
			break
		}
		lastURL = rawURL
		body, ct, fetchErr := fetchCoverURL(budgetCtx, ctx, client, rawURL, resolved)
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
	if timeoutErr != nil || isCoverTransientTimeout(lastErr) || budgetCtx.Err() != nil {
		cause := timeoutErr
		if cause == nil {
			cause = lastErr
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

func fetchCoverURL(
	budgetCtx, callerCtx context.Context,
	client *http.Client,
	rawURL string,
	opts CoverFetchOptions,
) ([]byte, string, error) {
	data, ct, failedIP, err := fetchCoverURLHedged(budgetCtx, callerCtx, client, rawURL, opts)
	if err == nil && len(data) > 0 {
		return data, ct, nil
	}
	if callerCtx.Err() != nil || budgetCtx.Err() != nil {
		return nil, "", err
	}
	var httpErr coverHTTPError
	if errors.As(err, &httpErr) && httpErr.urlUnavailable() {
		return nil, "", err
	}

	// Primary (and any hedge) failed transiently and deprioritized their bad
	// edge IPs. If enough budget remains, try the same URL once more on a fresh
	// connection avoiding the failed edge before giving up.
	minRemain := min(time.Second, opts.TotalBudget/5)
	if deadline, ok := budgetCtx.Deadline(); !ok || time.Until(deadline) > minRemain {
		emitCoverEvent(callerCtx, CoverEvent{
			Kind: CoverEventRetry,
			URL:  rawURL,
			Size: opts.Size,
			Err:  err,
		})
		retryCtx := WithHedgeDial(budgetCtx, failedIP)
		data2, ct2, err2 := fetchCoverAttempt(retryCtx, client, rawURL, opts, nil)
		if err2 == nil && len(data2) > 0 {
			return data2, ct2, nil
		}
		if err2 != nil {
			return nil, "", err2
		}
	}
	return nil, "", err
}

func fetchCoverURLHedged(
	budgetCtx, callerCtx context.Context,
	client *http.Client,
	rawURL string,
	opts CoverFetchOptions,
) ([]byte, string, string, error) {
	type attemptResult struct {
		data        []byte
		contentType string
		err         error
	}

	raceCtx, cancelRace := context.WithCancelCause(budgetCtx)
	defer cancelRace(errCoverHedgeLost)

	var primaryPeer atomic.Pointer[string]
	primaryCh := make(chan attemptResult, 1)
	go func() {
		data, ct, err := fetchCoverAttempt(raceCtx, client, rawURL, opts, &primaryPeer)
		primaryCh <- attemptResult{data: data, contentType: ct, err: err}
	}()

	var hedgeTimer *time.Timer
	var hedgeFire <-chan time.Time
	if opts.HedgeDelay > 0 && opts.HedgeDelay < opts.AttemptTimeout {
		hedgeTimer = time.NewTimer(opts.HedgeDelay)
		defer hedgeTimer.Stop()
		hedgeFire = hedgeTimer.C
	}

	select {
	case res := <-primaryCh:
		return res.data, res.contentType, loadAtomicString(&primaryPeer), res.err
	case <-hedgeFire:
		emitCoverEvent(callerCtx, CoverEvent{
			Kind: CoverEventHedge,
			URL:  rawURL,
			Size: opts.Size,
		})
		hedgeCtx := WithHedgeDial(raceCtx, loadAtomicString(&primaryPeer))
		var hedgePeer atomic.Pointer[string]
		hedgeCh := make(chan attemptResult, 1)
		go func() {
			data, ct, err := fetchCoverAttempt(hedgeCtx, client, rawURL, opts, &hedgePeer)
			hedgeCh <- attemptResult{data: data, contentType: ct, err: err}
		}()

		var (
			transientErr     error
			unavailableErr   error
			unavailableCount int
		)
		recordFailure := func(err error) {
			if err == nil {
				err = errors.New("cdnhttp: empty cover response")
			}
			var httpErr coverHTTPError
			if errors.As(err, &httpErr) && httpErr.urlUnavailable() {
				unavailableCount++
				if unavailableErr == nil {
					unavailableErr = err
				}
				return
			}
			if transientErr == nil {
				transientErr = err
			}
		}

		remaining := 2
		for remaining > 0 {
			select {
			case res := <-primaryCh:
				primaryCh = nil
				remaining--
				if res.err == nil && len(res.data) > 0 {
					cancelRace(errCoverHedgeLost)
					if remaining > 0 {
						<-hedgeCh
					}
					return res.data, res.contentType, "", nil
				}
				recordFailure(res.err)
			case res := <-hedgeCh:
				hedgeCh = nil
				remaining--
				if res.err == nil && len(res.data) > 0 {
					cancelRace(errCoverHedgeLost)
					if remaining > 0 {
						<-primaryCh
					}
					return res.data, res.contentType, "", nil
				}
				recordFailure(res.err)
			}
		}
		failedIP := loadAtomicString(&primaryPeer)
		if failedIP == "" {
			failedIP = loadAtomicString(&hedgePeer)
		}
		// Only report url-unavailable (allowing fallback to the next candidate
		// URL) when BOTH edges rejected the URL with explicit 4xx; a single
		// edge's 403/404 must not override a peer that transiently failed.
		if unavailableCount == 2 && unavailableErr != nil {
			return nil, "", failedIP, unavailableErr
		}
		if transientErr != nil {
			return nil, "", failedIP, transientErr
		}
		return nil, "", failedIP, unavailableErr
	}
}

func fetchCoverAttempt(
	ctx context.Context,
	client *http.Client,
	rawURL string,
	opts CoverFetchOptions,
	peerOut *atomic.Pointer[string],
) ([]byte, string, error) {
	if rawURL == "" {
		return nil, "", errors.New("cdnhttp: empty cover url")
	}
	attemptCtx, cancelAttempt := context.WithCancelCause(ctx)
	defer cancelAttempt(nil)

	if opts.AttemptTimeout > 0 {
		attemptTimer := time.AfterFunc(opts.AttemptTimeout, func() {
			cancelAttempt(errCoverAttemptTimeout)
		})
		defer attemptTimer.Stop()
	}

	reqCtx := attemptCtx
	if peerOut != nil {
		reqCtx = httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				if info.Conn != nil && info.Conn.RemoteAddr() != nil {
					if ip := remoteAddrIP(info.Conn.RemoteAddr().String()); ip != "" {
						peerOut.Store(&ip)
					}
				}
			},
		})
	}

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

	var resp *http.Response
	if opts.Gate != nil {
		retryDelay := opts.RetryDelay
		if retryDelay == nil {
			retryDelay = ampapi.DefaultRetryDelay
		}
		resp, err = opts.Gate.DoWith429Retry(reqCtx, client, req, false, retryDelay)
	} else {
		resp, err = client.Do(req)
	}
	if err != nil {
		if cause := context.Cause(attemptCtx); errors.Is(cause, errCoverAttemptTimeout) {
			return nil, "", fmt.Errorf("cdnhttp: cover exceeded %s: %w", opts.AttemptTimeout, errCoverAttemptTimeout)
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
	data, err := readCoverBodyWithStall(attemptCtx, cancelAttempt, resp.Body, opts.MaxBytes, opts.StallTimeout, opts.AttemptTimeout)
	if err != nil {
		return nil, "", err
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func readCoverBodyWithStall(
	attemptCtx context.Context,
	cancel context.CancelCauseFunc,
	body io.Reader,
	limit int64,
	stall, attemptTimeout time.Duration,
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

	var buf bytes.Buffer
	chunk := make([]byte, coverReadBufferBytes)
	for {
		n, err := body.Read(chunk)
		if n > 0 {
			if int64(buf.Len()+n) > limit {
				return nil, fmt.Errorf("cdnhttp: cover response exceeded limit of %d bytes", limit)
			}
			buf.Write(chunk[:n])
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
