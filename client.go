package amcore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
	"github.com/SyngUp/amcore-hiro-go/internal/requesttrace"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	PlayHost      = "https://play.itunes.apple.com"
	FPSURL        = PlayHost + "/WebObjects/MZPlay.woa/music/fps"
	FPSCertURL    = "https://s.mzstatic.com/skdtool_2021_certbundle.bin"
	DispatchURL   = PlayHost + "/WebObjects/MZPlay.woa/wa/subPlaybackDispatch"
	AMPTokenURL   = account.AMPTokenURL
	SFAPITokenURL = account.SFAPITokenBaseURL + "?clientId=" + account.DefaultClientID + "&version=1"

	mediaTokenTTL = 12 * time.Hour

	// Per-account Store/FPS request pacing defaults tuned for HTTP/2
	// multiplexing against play.itunes.apple.com, paired with conservative AIMD
	// adaptive rate adjustment (2..6 req/s) so single-account albums achieve
	// near-100% gate utilization while staying safely within Apple's normal
	// client envelope (higher throughput scales linearly across multiple accounts).
	DefaultStoreMaxParallel       = 4
	DefaultStoreRequestsPerSecond = 5
	DefaultStoreRequestBurst      = 6

	defaultStoreAdaptiveMinRPS = 2
	defaultStoreAdaptiveMaxRPS = 6
	storeSingleRequestTimeout  = 15 * time.Second

	storeMaxRetries = 2
)

// KeyMaterial is an unwrapped FairPlay AES-128-CBC content key and IV.
type KeyMaterial struct {
	Key    *fairplay.Key
	KeyURI string
	CKC    []byte
	// ContentIV is the CKC content IV used to construct Key.
	ContentIV []byte
	// Extended reports that the CKC carried an ExtendedCK video key block.
	Extended bool
	// ExtendedPayload is the decrypted 448-byte ExtendedCK payload when Extended is true.
	ExtendedPayload []byte
}

// Clone returns a copy of k whose mutable byte slices are independent of k.
func (k *KeyMaterial) Clone() *KeyMaterial {
	if k == nil {
		return nil
	}
	return &KeyMaterial{
		Key:             k.Key,
		KeyURI:          k.KeyURI,
		CKC:             append([]byte(nil), k.CKC...),
		ContentIV:       append([]byte(nil), k.ContentIV...),
		Extended:        k.Extended,
		ExtendedPayload: append([]byte(nil), k.ExtendedPayload...),
	}
}

// DispatchResult holds the parsed subPlaybackDispatch response.
type DispatchResult struct {
	MasterURL     string
	InlineCKC     []byte
	Title         string
	Raw           map[string]any
	SBSyncPacket  []byte
	ClassicAssets []classic.ClassicAsset
	SubKeyBag     []byte
}

// DispatchOptions configures optional dispatch behavior.
type DispatchOptions struct {
	// Bootstrap requests a 628-byte bootstrap sbsync packet so Classic
	// subKeyBag account fields can be imported on first use.
	Bootstrap bool
}

// ClientOptions configures a single-account [Client].
type ClientOptions struct {
	StateDir   string
	CertPath   string
	HTTPClient *http.Client
	AMPClient  *ampapi.Client
	// StoreGate optionally overrides the per-account gate pacing
	// subPlaybackDispatch, /music/fps, radio key delivery, and lease calls.
	// When nil and DisableStoreGate is false, a conservative gate
	// (DefaultStoreMaxParallel, DefaultStoreRequestsPerSecond, DefaultStoreRequestBurst)
	// is created automatically.
	StoreGate *ampapi.RequestGate
	// DisableStoreGate turns off automatic per-account StoreGate pacing.
	DisableStoreGate bool
	// ClassicSeed optionally overrides the instance-scoped Classic seed context.
	ClassicSeed *classic.ClassicSeedContext
	// StorageCodec optionally seals and opens persisted session.json and device.json
	// files. When nil, plaintext JSON is used and encrypted envelopes return
	// ErrCredentialLocked.
	StorageCodec StorageCodec
}

// Client is a pure-Go Apple Music protocol client backed by a provisioned
// Store DeviceProfile and authenticated StoreSession. Safe for concurrent use.
type Client struct {
	store         *account.StoreClient
	session       *account.StoreSession
	http          *http.Client
	amp           *ampapi.Client
	storeGate     *ampapi.RequestGate
	retryBackoff  func(attempt int) time.Duration
	retryDelay    func(http.Header) time.Duration
	storeInFlight atomic.Int64
	stateDir      string
	sessionPath   string
	certPath      string
	classicSeed   *classic.ClassicSeedContext
	storageCodec  StorageCodec

	certMu           sync.Mutex
	certDER          []byte
	certFlight       *bytesFlight
	radioCerts       map[string][]byte
	radioCertFlights map[string]*bytesFlight

	tokMu       sync.Mutex
	tokFlight   *tokenFlight
	tokRetired  bool
	tokRejected string
	tokRetryAt  time.Time
	tokErr      error
	mediaToken  string
	apiToken    string
	apiTokenExp float64
	tokFetched  time.Time
	tokExpires  time.Time
	regionCache string
	onRegion    func(string)
}

type bytesFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// IsAppleGSAHost reports whether host is an Apple Grand Slam Authentication
// (GSA/GSD) endpoint served under Apple's private Root CAs (gsa.apple.com,
// gsas.apple.com, gsd.apple.com, *.gsa.apple.com, or *.gsd.apple.com).
func IsAppleGSAHost(host string) bool {
	return account.IsAppleGSAHost(host)
}

// WithAppleRootCAs returns a cloned *tls.Config whose RootCAs trust Apple's
// official root CAs (used by gsa.apple.com during device provisioning) in
// addition to the operating system trust store and any caller-supplied RootCAs.
//
// Prefer scoping any transport using this config to [IsAppleGSAHost] endpoints.
func WithAppleRootCAs(cfg *tls.Config) *tls.Config {
	return account.WithAppleRootCAs(cfg)
}

func defaultStoreHTTPClient() *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// The host owns the transport and its network policy.
		return &http.Client{Transport: http.DefaultTransport, Timeout: 30 * time.Second}
	}
	tr := base.Clone()
	tr.DialContext = nil
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.ForceAttemptHTTP2 = true
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	disableH2 := false
	edge := cdnhttp.NewEdgeTransport(cdnhttp.EdgeTransportOptions{
		BaseTransport:         tr,
		DialTimeout:           10 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
		DisableHTTP2:          &disableH2,
	})
	return &http.Client{Transport: edge, Timeout: 30 * time.Second}
}

// NewClient creates a Client from an in-memory Store DeviceProfile and StoreSession.
func NewClient(profile *account.DeviceProfile, session *account.StoreSession, opts ClientOptions) (*Client, error) {
	var path string
	if opts.StateDir != "" {
		cand := filepath.Join(opts.StateDir, "session.json")
		if _, err := os.Stat(cand); err == nil {
			path = cand
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("amcore: inspect session: %w", err)
		}
	}
	return newClient(profile, session, opts, path)
}

func newClient(profile *account.DeviceProfile, session *account.StoreSession, opts ClientOptions, sessionPath string) (*Client, error) {
	if profile == nil || session == nil {
		return nil, errors.New("amcore: profile and session are required")
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = defaultStoreHTTPClient()
	}
	storeClient, err := account.NewStoreClient(hc, profile)
	if err != nil {
		return nil, err
	}
	amp := opts.AMPClient
	if amp == nil {
		amp = ampapi.NewClient(ampapi.Config{HTTPClient: hc})
	}
	gate := opts.StoreGate
	if gate == nil && !opts.DisableStoreGate {
		gate = ampapi.NewRequestGate(DefaultStoreMaxParallel, DefaultStoreRequestsPerSecond, DefaultStoreRequestBurst)
		gate.EnableAdaptiveRate(defaultStoreAdaptiveMinRPS, defaultStoreAdaptiveMaxRPS)
	}
	if session.GUID == "" && profile.GUID != "" {
		session.GUID = profile.GUID
	}
	if sf := session.RecordedStorefront(profile); sf != "" {
		session.Storefront = sf
	}
	cl := &Client{
		store:            storeClient,
		session:          session,
		http:             hc,
		amp:              amp,
		storeGate:        gate,
		retryBackoff:     defaultStoreRetryBackoff,
		retryDelay:       ampapi.DefaultRetryDelay,
		stateDir:         opts.StateDir,
		sessionPath:      sessionPath,
		certPath:         opts.CertPath,
		classicSeed:      loadClassicSeedContext(opts.StateDir, profile, opts.ClassicSeed),
		storageCodec:     opts.StorageCodec,
		radioCertFlights: map[string]*bytesFlight{},
	}
	if mut := strings.TrimSpace(session.MediaUserToken); mut != "" {
		var fetched time.Time
		if session.MediaUserTokenAcquiredAt > 0 {
			fetched = time.UnixMilli(int64(session.MediaUserTokenAcquiredAt * 1000))
		}
		cl.cacheMediaToken(mut, fetched)
		if account.IsAPITokenFresh(session.APIToken, session.APITokenExpiresAt, time.Now(), account.DefaultTokenExpirySkew) {
			cl.apiToken = strings.TrimSpace(session.APIToken)
			cl.apiTokenExp = session.APITokenExpiresAt
		}
	}
	return cl, nil
}

// Anchor the deadline once, even for legacy sessions without an acquisition
// time. A future timestamp must not extend the lifetime beyond a full TTL.
// Caller holds tokMu once the client is shared.
func (c *Client) cacheMediaToken(token string, fetched time.Time) {
	c.mediaToken, c.tokFetched = token, fetched
	base := time.Now()
	if !fetched.IsZero() && fetched.Before(base) {
		base = fetched
	}
	c.tokExpires = base.Add(mediaTokenTTL)
}

// OpenStateDir loads device.json and session.json (falling back to store.json
// only when session.json does not exist) from a state directory. When
// opts.StorageCodec is non-nil, validated plaintext files are eagerly migrated
// to encrypted envelopes only after whole-account preflight succeeds.
func OpenStateDir(stateDir string, opts ClientOptions) (*Client, error) {
	pf := preflightAccountDir(stateDir, opts.StorageCodec)
	if pf.recoverErr != nil {
		return nil, pf.recoverErr
	}
	if pf.devErr != nil {
		return nil, fmt.Errorf("amcore: load device.json: %w", pf.devErr)
	}
	if pf.sessErr != nil {
		return nil, fmt.Errorf("amcore: load session: %w", pf.sessErr)
	}
	if opts.StorageCodec != nil {
		if err := migratePlaintextAccountDir(stateDir, pf, opts.StorageCodec); err != nil {
			return nil, fmt.Errorf("amcore: migrate account credentials: %w", err)
		}
	}
	if opts.StateDir == "" {
		opts.StateDir = stateDir
	}
	return newClient(pf.profile, pf.session, opts, pf.sessPath)
}

// Profile returns the underlying DeviceProfile.
func (c *Client) Profile() *account.DeviceProfile { return c.store.Profile() }

// Session returns a snapshot of the session fields and top-level account map.
// The cookie jar and nested read-only account metadata remain shared.
func (c *Client) Session() *account.StoreSession {
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	if c.session == nil {
		return nil
	}
	s := *c.session
	s.Account = maps.Clone(s.Account)
	return &s
}

// StoreClient returns the underlying account.StoreClient.
func (c *Client) StoreClient() *account.StoreClient { return c.store }

// AMPClient returns the underlying ampapi.Client.
func (c *Client) AMPClient() *ampapi.Client { return c.amp }

// HTTPClient returns the underlying *http.Client used for Apple Music requests.
func (c *Client) HTTPClient() *http.Client { return c.http }

// Region returns the 2-letter lowercase region code derived from storefront
// (falling back to AMP AccountStorefront when unknown).
func (c *Client) Region(ctx context.Context) string {
	if region := c.lookupRegion(ctx); region != "" {
		return region
	}
	return "us"
}

// A nil context limits discovery to local state. Never use the public
// Region fallback as evidence of an account's storefront.
func (c *Client) lookupRegion(ctx context.Context) string {
	c.tokMu.Lock()
	cached := c.regionCache
	c.tokMu.Unlock()
	if cached != "" {
		return cached
	}
	region := account.RegionFromStorefront(c.session.RecordedStorefront(c.store.Profile()))
	if region == "" && ctx != nil {
		for range 2 {
			tok, _, _, err := c.MediaUserToken(ctx, false)
			if err != nil {
				break
			}
			sf, err := c.amp.AccountStorefront(ctx, tok)
			if ampapi.IsUserTokenRejected(err) {
				c.rejectMediaToken(tok)
				continue
			}
			if err == nil && ampapi.ValidStorefront(sf) {
				region = sf
			}
			break
		}
	}
	if region == "" {
		return ""
	}
	c.tokMu.Lock()
	if c.regionCache == "" && !c.tokRetired {
		c.regionCache = region
	}
	cached = c.regionCache
	c.tokMu.Unlock()
	if cached != "" && c.onRegion != nil {
		c.onRegion(cached)
	}
	return cached
}

// FPSCertificate returns the DER-encoded FairPlay Streaming certificate bundle,
// reading from explicit CertPath, stateDir/fps_cert.der cache, or fetching from
// Apple's CDN and caching atomically. Concurrent cold-start fetches are
// deduplicated via singleflight.
func (c *Client) FPSCertificate(ctx context.Context) ([]byte, error) {
	c.certMu.Lock()
	if len(c.certDER) > 0 {
		out := append([]byte(nil), c.certDER...)
		c.certMu.Unlock()
		return out, nil
	}
	if f := c.certFlight; f != nil {
		c.certMu.Unlock()
		select {
		case <-f.done:
			if f.err != nil {
				return nil, f.err
			}
			return append([]byte(nil), f.data...), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &bytesFlight{done: make(chan struct{})}
	c.certFlight = f
	c.certMu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		loaded, err := c.loadFPSCertificate(fetchCtx)
		f.data, f.err = loaded, err
		c.certMu.Lock()
		if err == nil && len(loaded) > 0 {
			c.certDER = append([]byte(nil), loaded...)
		}
		if c.certFlight == f {
			c.certFlight = nil
		}
		c.certMu.Unlock()
		close(f.done)
	}()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return append([]byte(nil), f.data...), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) loadFPSCertificate(ctx context.Context) ([]byte, error) {
	if c.certPath != "" {
		raw, err := os.ReadFile(c.certPath)
		if err != nil {
			return nil, fmt.Errorf("amcore: read cert %s: %w", c.certPath, err)
		}
		if _, err := fairplay.SelectLeafCert(raw); err != nil {
			return nil, fmt.Errorf("amcore: validate cert %s: %w", c.certPath, err)
		}
		return raw, nil
	}
	var cachePath string
	if c.stateDir != "" {
		cachePath = filepath.Join(c.stateDir, "fps_cert.der")
		if raw, err := os.ReadFile(cachePath); err == nil && len(raw) > 0 {
			if _, err := fairplay.SelectLeafCert(raw); err == nil {
				return raw, nil
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, FPSCertURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", account.DefaultAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("amcore: fetch FPS cert: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("amcore: fetch FPS cert HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if _, err := fairplay.SelectLeafCert(raw); err != nil {
		return nil, fmt.Errorf("amcore: fetched FPS cert invalid: %w", err)
	}
	if cachePath != "" {
		_ = writeAtomic(cachePath, raw, 0o600)
	}
	return raw, nil
}

func defaultStoreRetryBackoff(attempt int) time.Duration {
	base := 250 * time.Millisecond
	if attempt >= 1 {
		base = 750 * time.Millisecond
	}
	return base + rand.N(base/2+1)
}

func isRetryableStoreStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isRetryableStoreError(ctx context.Context, err error) bool {
	if err == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if ctx == nil && errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var (
		unknownAuth x509.UnknownAuthorityError
		hostErr     x509.HostnameError
		certErr     x509.CertificateInvalidError
	)
	if errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &certErr) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return false
}

type storeStatusError struct {
	op         string
	status     int
	retryAfter time.Duration
}

func newStoreStatusError(op string, status int, header http.Header) *storeStatusError {
	e := &storeStatusError{op: op, status: status}
	if status == http.StatusTooManyRequests || header.Get("Retry-After") != "" {
		e.retryAfter = ampapi.DefaultRetryDelay(header)
	}
	return e
}

func (e *storeStatusError) Error() string {
	return fmt.Sprintf("amcore: %s HTTP %d", e.op, e.status)
}

// StoreGate has already exhausted its own retry budget. Let media callers
// recognize that cooldown without changing other Store error classifications.
func (e *storeStatusError) Unwrap() error {
	if e.status == http.StatusTooManyRequests || e.retryAfter > 0 {
		return ampapi.RequestError{StatusCode: e.status, RetryAfter: e.retryAfter}
	}
	return nil
}

type regionalUnavailableError struct {
	msg   string
	cause error
}

func (e *regionalUnavailableError) Error() string { return e.msg }

func (e *regionalUnavailableError) Unwrap() error { return e.cause }

func (e *regionalUnavailableError) Is(target error) bool {
	return target == ErrRegionalUnavailable
}

func isRegionalRefusalDoc(doc map[string]any) bool {
	if doc == nil {
		return false
	}
	for _, k := range []string{"failureType", "errorCode", "status"} {
		v, ok := doc[k]
		if !ok || v == nil {
			continue
		}
		if _, isBool := v.(bool); isBool {
			continue
		}
		switch strings.TrimSpace(fmt.Sprint(v)) {
		case "3076", "3077", "3046", "-1002":
			return true
		}
	}
	return false
}

func (c *Client) storeLoad() int {
	if c == nil {
		return 0
	}
	load := int(c.storeInFlight.Load())
	if c.storeGate != nil {
		if gateLoad := c.storeGate.InFlight(); gateLoad > load {
			load = gateLoad
		}
	}
	return load
}

func (c *Client) storeParallelLimit() int {
	if c == nil {
		return 1
	}
	if c.storeGate != nil {
		if n := c.storeGate.MaxParallel(); n > 0 {
			return n
		}
	}
	return 1
}

func (c *Client) storeTokenDepleted() bool {
	if c == nil || c.storeGate == nil {
		return false
	}
	return c.storeGate.Saturated()
}

func (c *Client) storeCooldown() time.Duration {
	if c == nil || c.storeGate == nil {
		return 0
	}
	d := c.storeGate.CooldownRemaining("")
	if d < 0 {
		return 0
	}
	return d
}

// doStoreRequest executes an authenticated Store/FPS request through the
// client's StoreGate with bounded retries on HTTP 429 (shared cooldown),
// transient 5xx/408 status codes, and transient transport drops.
func (c *Client) doStoreRequest(
	ctx context.Context,
	method, rawURL string,
	extraHeaders map[string]string,
	body []byte,
	opts account.RequestOptions,
) (int, http.Header, []byte, error) {
	c.storeInFlight.Add(1)
	defer c.storeInFlight.Add(-1)

	trace := requesttrace.From(ctx)
	maxRetries := schedule.EffectiveMaxRetries(ctx, storeMaxRetries)
	backoffFn := c.retryBackoff
	if backoffFn == nil {
		backoffFn = defaultStoreRetryBackoff
	}
	delayFn := c.retryDelay
	if delayFn == nil {
		delayFn = ampapi.DefaultRetryDelay
	}
	for attempt := 0; ; attempt++ {
		var release func()
		if c.storeGate != nil {
			var err error
			var start time.Time
			if trace != nil {
				start = time.Now()
			}
			release, err = c.storeGate.Acquire(ctx, true)
			if trace != nil {
				trace.AddWait(time.Since(start))
			}
			if err != nil {
				return 0, nil, nil, err
			}
		}
		// Apply the single-request network timeout AFTER leaving StoreGate so
		// low-priority queued prefetches on large albums do not time out while
		// legitimately waiting in the local queue.
		reqCtx, reqCancel := context.WithTimeoutCause(ctx, storeSingleRequestTimeout, cdnhttp.ErrTransferStalled)
		reqStart := time.Now()
		status, respHdr, respBody, err := c.store.RequestWithOptions(reqCtx, c.session, method, rawURL, extraHeaders, body, opts)
		reqRTT := time.Since(reqStart)
		if trace != nil {
			trace.Attempt(reqRTT, status)
		}
		reqTimedOut := errors.Is(context.Cause(reqCtx), cdnhttp.ErrTransferStalled) && ctx.Err() == nil
		reqCancel()
		// Publish server backpressure before handing this slot to a waiter.
		throttled := err == nil && (status == http.StatusTooManyRequests || (isRetryableStoreStatus(status) && respHdr.Get("Retry-After") != ""))
		var delay time.Duration
		if throttled {
			delay = delayFn(respHdr)
			if c.storeGate != nil {
				c.storeGate.Penalize(delay)
			}
		}
		if release != nil {
			release()
		}
		if err != nil {
			if attempt >= maxRetries || (!reqTimedOut && !isRetryableStoreError(ctx, err)) {
				return 0, nil, nil, err
			}
			if waitErr := waitWithContext(ctx, backoffFn(attempt)); waitErr != nil {
				return 0, nil, nil, waitErr
			}
			continue
		}
		if status == http.StatusOK && c.storeGate != nil {
			c.storeGate.ObserveSuccess(reqRTT)
		}
		if throttled {
			if attempt >= maxRetries {
				return status, respHdr, respBody, nil
			}
			if c.storeGate == nil {
				if waitErr := waitWithContext(ctx, delay); waitErr != nil {
					return 0, nil, nil, waitErr
				}
			}
			continue
		}
		if isRetryableStoreStatus(status) && attempt < maxRetries {
			if waitErr := waitWithContext(ctx, backoffFn(attempt)); waitErr != nil {
				return 0, nil, nil, waitErr
			}
			continue
		}
		return status, respHdr, respBody, nil
	}
}

func waitWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EffectiveGUID returns the 111-char device GUID (or fallback store GUID).
func (c *Client) EffectiveGUID() string {
	if g := c.store.Profile().GUID; g != "" {
		return g
	}
	if g := c.session.GUID; g != "" {
		return g
	}
	id, _ := c.store.Profile().StoreID()
	return id
}

func (c *Client) dispatchDocument(ctx context.Context, adamID string, bootstrap bool) (map[string]any, int, []byte, error) {
	dsid, err := strconv.ParseUint(strings.TrimSpace(c.session.DSID), 10, 64)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("amcore: invalid session dsid %q: %w", c.session.DSID, err)
	}
	guid := c.EffectiveGUID()
	mid18, err := fairplay.MachineID18FromGUID(guid)
	if err != nil {
		return nil, 0, nil, err
	}
	var (
		status int
		doc    map[string]any
		pkt    []byte
	)
	for attempt := 0; attempt < 2; attempt++ {
		pkt, err = fairplay.GenerateSBSync(dsid, fairplay.SyncTypeTrack, c.store.Profile().State.ProfileData, mid18, &fairplay.SBSyncOptions{Bootstrap: bootstrap})
		if err != nil {
			return nil, 0, nil, err
		}
		body, err := fairplay.BuildDispatchBody(guid, adamID, pkt, nil)
		if err != nil {
			return nil, 0, nil, err
		}
		var respBody []byte
		var header http.Header
		status, header, respBody, err = c.doStoreRequest(ctx, http.MethodPost, DispatchURL, map[string]string{
			"Content-Type": "application/x-apple-plist",
			"Accept":       "*/*",
		}, body, account.RequestOptions{})
		if err != nil {
			return nil, 0, nil, fmt.Errorf("amcore: subPlaybackDispatch request: %w", err)
		}
		if status != http.StatusOK {
			if sf := account.ClassifySessionFailure(status, nil); sf != nil {
				return nil, status, nil, fmt.Errorf("%w: subPlaybackDispatch %s", ErrSessionExpired, sf.Reason)
			}
			return nil, status, nil, newStoreStatusError("subPlaybackDispatch", status, header)
		}
		doc, err = plist.UnmarshalXMLDict(respBody)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("amcore: decode subPlaybackDispatch plist: %w", err)
		}
		if attempt == 0 && fairplay.IsAMDClockRetryable(doc) {
			continue
		}
		break
	}
	return doc, status, pkt, nil
}

// Dispatch posts an XML plist subPlaybackDispatch request with a freshly
// generated 708-byte sbsync packet and returns the master HLS URL and optional
// inline CKC.
func (c *Client) Dispatch(ctx context.Context, adamID string) (*DispatchResult, error) {
	doc, status, pkt, err := c.dispatchDocument(ctx, adamID, false)
	if err != nil {
		return nil, err
	}
	masterURL, err := fairplay.DispatchPlaylistURL(doc)
	if err != nil {
		if account.IsDeviceLimitDoc(doc) {
			return nil, fmt.Errorf("%w: subPlaybackDispatch %v", ErrDeviceLimitReached, err)
		}
		if sf := account.ClassifySessionFailure(status, doc); sf != nil {
			return nil, fmt.Errorf("%w: %s", ErrSessionExpired, fairplay.FormatDispatchFailure(doc, sf.Reason))
		}
		if errors.Is(err, fairplay.ErrNoHLSPlaylist) && !isRegionalRefusalDoc(doc) && fairplay.DiagnoseDispatchDocument(doc) == nil {
			return nil, fmt.Errorf("amcore: %w", err)
		}
		msg := fmt.Sprintf("amcore: %s", fairplay.FormatDispatchFailure(doc, err.Error()))
		if isRegionalRefusalDoc(doc) {
			return nil, &regionalUnavailableError{msg: msg}
		}
		return nil, errors.New(msg)
	}
	inlineCKC, _ := fairplay.DispatchCKC(doc)
	assets := classic.ExtractClassicAssets(doc)
	subKeyBag := fairplay.DispatchSubKeyBag(doc)
	if subKeyBag != nil && pkt != nil && c.classicSeed != nil && !c.classicSeed.HasAccountMaterial() {
		c.bindClassicSeedFromSubKeyBag(subKeyBag, pkt)
	}
	return &DispatchResult{
		MasterURL:     masterURL,
		InlineCKC:     inlineCKC,
		Title:         extractTrackTitle(doc),
		Raw:           doc,
		SBSyncPacket:  pkt,
		ClassicAssets: assets,
		SubKeyBag:     subKeyBag,
	}, nil
}

// DispatchTrack dispatches a track and exposes both HLS and Classic assets.
// Unlike Dispatch, a response with only Classic non-fragmented assets succeeds
// with an empty MasterURL.
func (c *Client) DispatchTrack(ctx context.Context, adamID string, opts DispatchOptions) (*DispatchResult, error) {
	doc, status, pkt, err := c.dispatchDocument(ctx, adamID, opts.Bootstrap)
	if err != nil {
		return nil, err
	}
	assets := classic.ExtractClassicAssets(doc)
	subKeyBag := fairplay.DispatchSubKeyBag(doc)
	masterURL, urlErr := fairplay.DispatchPlaylistURL(doc)

	if subKeyBag != nil && pkt != nil && c.classicSeed != nil && !c.classicSeed.HasAccountMaterial() {
		c.bindClassicSeedFromSubKeyBag(subKeyBag, pkt)
	}
	if urlErr != nil {
		if account.IsDeviceLimitDoc(doc) {
			return nil, fmt.Errorf("%w: subPlaybackDispatch %v", ErrDeviceLimitReached, urlErr)
		}
		if sf := account.ClassifySessionFailure(status, doc); sf != nil {
			return nil, fmt.Errorf("%w: %s", ErrSessionExpired, fairplay.FormatDispatchFailure(doc, sf.Reason))
		}
		if isRegionalRefusalDoc(doc) {
			msg := fmt.Sprintf("amcore: %s", fairplay.FormatDispatchFailure(doc, urlErr.Error()))
			return nil, &regionalUnavailableError{msg: msg}
		}
		if len(assets) == 0 {
			if errors.Is(urlErr, fairplay.ErrNoHLSPlaylist) && fairplay.DiagnoseDispatchDocument(doc) == nil {
				return nil, fmt.Errorf("amcore: %w", urlErr)
			}
			return nil, fmt.Errorf("amcore: %s", fairplay.FormatDispatchFailure(doc, urlErr.Error()))
		}
		masterURL = ""
	}
	inlineCKC, _ := fairplay.DispatchCKC(doc)
	return &DispatchResult{
		MasterURL:     masterURL,
		InlineCKC:     inlineCKC,
		Title:         extractTrackTitle(doc),
		Raw:           doc,
		SBSyncPacket:  pkt,
		ClassicAssets: assets,
		SubKeyBag:     subKeyBag,
	}, nil
}

// ClassicSeedContext returns the instance-scoped Classic seed context.
func (c *Client) ClassicSeedContext() *classic.ClassicSeedContext { return c.classicSeed }

// MasterPlaylistURL returns the device master HLS playlist URL for adamID.
func (c *Client) MasterPlaylistURL(ctx context.Context, adamID string) (string, error) {
	res, err := c.Dispatch(ctx, adamID)
	if err != nil {
		return "", err
	}
	return res.MasterURL, nil
}

// FetchKey builds a fresh SPC v2, posts it to Apple's /music/fps endpoint, and
// unwraps the returned CKC directly into a hardware-accelerated *fairplay.Key.
func (c *Client) FetchKey(ctx context.Context, adamID, keyURI string) (*KeyMaterial, error) {
	keyURI = strings.TrimSpace(keyURI)
	if keyURI == "" {
		return nil, errors.New("amcore: empty keyURI")
	}
	certDER, err := c.FPSCertificate(ctx)
	if err != nil {
		return nil, err
	}
	var numericAdam uint64
	if adamID != "" {
		numericAdam, _ = strconv.ParseUint(strings.TrimSpace(adamID), 10, 64)
	}
	art, err := fairplay.BuildSPC(fairplay.SPCRequest{
		CertDER: certDER,
		KeyURI:  keyURI,
		AdamID:  numericAdam,
	})
	if err != nil {
		return nil, fmt.Errorf("amcore: build SPC: %w", err)
	}

	reqPayload := map[string]string{
		"guid":    c.EffectiveGUID(),
		"offline": "true",
		"adamId":  strings.TrimSpace(adamID),
		"spc":     base64.StdEncoding.EncodeToString(art.Data),
		"keyUri":  keyURI,
	}
	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}
	status, header, respBody, err := c.doStoreRequest(ctx, http.MethodPost, FPSURL, map[string]string{
		"Content-Type": "application/json",
	}, body, account.RequestOptions{})
	if err != nil {
		return nil, fmt.Errorf("amcore: /music/fps request: %w", err)
	}
	if status != http.StatusOK {
		if sf := account.ClassifySessionFailure(status, nil); sf != nil {
			return nil, fmt.Errorf("%w: /music/fps %s", ErrSessionExpired, sf.Reason)
		}
		return nil, newStoreStatusError("/music/fps", status, header)
	}
	var rawDoc map[string]any
	_ = json.Unmarshal(respBody, &rawDoc)
	var reply struct {
		Status    *int   `json:"status"`
		ErrorCode any    `json:"errorCode"`
		CKC       string `json:"ckc"`
	}
	if err := json.Unmarshal(respBody, &reply); err != nil {
		return nil, fmt.Errorf("amcore: decode /music/fps reply: %w", err)
	}
	if reply.Status != nil && *reply.Status != 0 {
		if account.IsDeviceLimitDoc(rawDoc) {
			return nil, fmt.Errorf("%w: /music/fps (status=%d errorCode=%v)", ErrDeviceLimitReached, *reply.Status, reply.ErrorCode)
		}
		if sf := account.ClassifySessionFailure(status, rawDoc); sf != nil {
			return nil, fmt.Errorf("%w: /music/fps %s", ErrSessionExpired, sf.Reason)
		}
		msg := fmt.Sprintf("amcore: /music/fps rejected SPC (status=%d errorCode=%v)", *reply.Status, reply.ErrorCode)
		if *reply.Status == -1002 || isRegionalRefusalDoc(rawDoc) {
			return nil, &regionalUnavailableError{msg: msg}
		}
		return nil, errors.New(msg)
	}
	if reply.CKC == "" {
		return nil, errors.New("amcore: /music/fps reply missing ckc")
	}
	ckcBytes, err := base64.StdEncoding.DecodeString(reply.CKC)
	if err != nil {
		return nil, fmt.Errorf("amcore: decode CKC base64: %w", err)
	}
	return unwrapCKCKeyMaterial(ckcBytes, art.Materials.R1, art.Materials.AntiReplaySeed, art.Materials.SK, keyURI)
}

// DeveloperToken fetches a signed Android API developer JWT via
// sf-api-token-service (SAP signed-actions), falling back to ampapi's
// web-player scraper.
func (c *Client) DeveloperToken(ctx context.Context) (string, error) {
	c.tokMu.Lock()
	cached := c.apiToken
	cachedExp := c.apiTokenExp
	c.tokMu.Unlock()
	if account.IsAPITokenFresh(cached, cachedExp, time.Now(), account.DefaultTokenExpirySkew) {
		return cached, nil
	}
	if _, err := c.store.EnsureSAP(ctx); err == nil {
		if tok, err := c.store.ExchangeAPIToken(ctx, c.session, account.DefaultClientID, 1); err == nil && tok != "" {
			exp, _ := account.ParseJWTExp(tok)
			c.tokMu.Lock()
			c.apiToken = tok
			c.apiTokenExp = exp
			c.tokMu.Unlock()
			return tok, nil
		}
	}
	return c.amp.DeveloperToken(ctx)
}

// SongLyrics fetches TTML lyrics for adamID via AMP API using this account's token,
// retrying once with a freshly minted Media-User-Token if Apple rejects a cached token.
func (c *Client) SongLyrics(ctx context.Context, adamID string, opts LyricsOptions) (string, error) {
	mut, _, _, err := c.MediaUserToken(ctx, false)
	if err != nil {
		return "", err
	}
	region := c.Region(ctx)
	ampOpts := ampapi.LyricsOptions{
		Language: opts.Language,
		Script:   opts.Script,
	}
	out, err := c.amp.SongLyrics(ctx, mut, region, adamID, ampOpts)
	if err != nil && ampapi.IsUserTokenRejected(err) {
		mut2, _, _, rerr := c.mediaUserToken(ctx, false, mut)
		if rerr != nil {
			return "", fmt.Errorf("%w: %w", rerr, err)
		}
		if mut2 != "" && mut2 != mut {
			out, err = c.amp.SongLyrics(ctx, mut2, region, adamID, ampOpts)
			if ampapi.IsUserTokenRejected(err) {
				c.rejectMediaToken(mut2)
			}
		}
	}
	return out, err
}

// SubscriptionStatus checks the account's Apple Music subscription status.
func (c *Client) SubscriptionStatus(ctx context.Context) (SubscriptionStatus, error) {
	// The Store annotates its session with account flags. Do the HTTP work on
	// a private snapshot and publish the annotations under the snapshot lock.
	session := c.Session()
	status, err := c.store.SubscriptionStatus(ctx, session)
	if err == nil && session != nil && session.Account != nil {
		c.tokMu.Lock()
		if !c.tokRetired {
			c.session.Account = session.Account
		}
		c.tokMu.Unlock()
	}
	return status, err
}

// ListDeviceSlots lists all remote device slots bound to this Apple ID (max 10).
func (c *Client) ListDeviceSlots(ctx context.Context) (*DeviceSlotList, error) {
	return c.store.ListDeviceSlots(ctx, c.session)
}

// RemoveDeviceSlot unbinds a remote device slot by GUID from this Apple ID.
func (c *Client) RemoveDeviceSlot(ctx context.Context, guid string) error {
	return c.store.RemoveDeviceSlot(ctx, c.session, guid)
}

// CDNHeaders returns the public headers for CDN playlists and segments.
// Media URLs can point outside the Store's origin. Never send Store cookies.
func (c *Client) CDNHeaders() map[string]string {
	ua := c.session.UserAgent
	if ua == "" {
		ua = account.DefaultAgent
	}
	return map[string]string{"User-Agent": ua}
}

func extractTrackTitle(doc map[string]any) string {
	list, _ := doc["songList"].([]any)
	var item map[string]any
	if len(list) > 0 {
		item, _ = list[0].(map[string]any)
	}
	var meta map[string]any
	var assetMeta map[string]any
	if item != nil {
		meta, _ = item["metadata"].(map[string]any)
		if rawAssets, ok := item["assets"].([]any); ok {
			for _, rawAsset := range rawAssets {
				if am, ok := rawAsset.(map[string]any); ok {
					if m, ok := am["metadata"].(map[string]any); ok && len(m) > 0 {
						assetMeta = m
						break
					}
				}
			}
		}
	}
	for _, container := range []map[string]any{meta, assetMeta, item, doc} {
		if container == nil {
			continue
		}
		for _, k := range []string{"itemName", "songName", "name", "title"} {
			if s, ok := container[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
