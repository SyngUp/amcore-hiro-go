package wrapper

import (
	"bytes"
	"container/list"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/schedule"
	"golang.org/x/time/rate"
)

var (
	// ErrWrapperResponse indicates an unexpected or malformed upstream reply.
	ErrWrapperResponse = errors.New("remote wrapper returned an unexpected response")
	// ErrUnsafeRemoteURL indicates that a remote wrapper returned a disallowed
	// media, playlist, artwork, or license URL (for example non-HTTP(S) or a
	// private/internal IP). Errors wrapping ErrUnsafeRemoteURL also wrap
	// [ErrWrapperResponse].
	ErrUnsafeRemoteURL = errors.New("remote wrapper returned an unsafe URL")
	// ErrNoClassicAssets indicates GET /classic returned 404 or no usable Classic assets.
	ErrNoClassicAssets = errors.New("remote wrapper returned no Classic assets")
)

const (
	// DefaultTimeout bounds ordinary remote wrapper HTTP requests.
	DefaultTimeout = 30 * time.Second

	// DefaultDataLimit bounds concurrent /lyrics requests.
	DefaultDataLimit = 4
	// DefaultPlaybackLimit bounds concurrent /key and /m3u8 requests.
	// wrapper-lite serializes both behind one mutex inside an 8-thread server.
	DefaultPlaybackLimit = 2
	// DefaultManifestLimit bounds /m3u8 and speculative /key prefetches so
	// decrypt-ready /key calls always retain one playback permit.
	DefaultManifestLimit = 1
	// DefaultIdleConnTimeout closes idle connections before wrapper-lite's
	// 30-second keep-alive timeout.
	DefaultIdleConnTimeout = 5 * time.Second

	// DefaultKeyCacheSize bounds in-memory unpinned keys.
	DefaultKeyCacheSize = 512
	// DefaultM3U8CacheSize and DefaultM3U8CacheTTL bound remote master playlist caching.
	DefaultM3U8CacheSize = 512
	DefaultM3U8CacheTTL  = 15 * time.Minute

	// PrefetchKeyURI is the shared opening key of every Enhanced HLS track.
	// wrapper-lite serves it only with adamId=0.
	PrefetchKeyURI = "skd://itunes.apple.com/P000000000/s1/e1"
	PrefetchAdamID = "0"

	maxReplyBytes        = 16 << 20
	maxKeyRetryAfter     = 30 * time.Second
	playbackWaitTimeouts = 10
	prefetchSubpriority  = 1 << 40
)

var (
	errPlaybackWait       = errors.New("no playback slot became free")
	defaultKeyRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
)

// KeyStore is an optional persistent FairPlay key store (satisfied directly by
// *amcore.KeyStore) sharing the 32-byte key||iv cache across native and remote.
type KeyStore interface {
	Get(uri string) (*fairplay.Key, bool)
	Put(uri string, k *fairplay.Key)
	Delete(uri string)
}

// Config configures a remote wrapper [Client].
type Config struct {
	// Address is an http:// or https:// base URL. If it carries URL userinfo
	// (such as "https://<key>@wrapper.example.com") and Token is empty, the userinfo is
	// extracted as the Bearer token and stripped from outgoing URLs.
	Address string
	// Token is an optional static Bearer API key.
	Token string
	// Timeout bounds one HTTP request (defaults to [DefaultTimeout]).
	Timeout time.Duration
	// DataLimit bounds concurrent /lyrics requests (defaults to [DefaultDataLimit]).
	DataLimit int
	// RateLimit caps total outgoing HTTP requests per second across all remote
	// endpoints (/status, /m3u8, /key, /lyrics, /webplayback, /license, /classic).
	// Values <= 0 disable rate limiting.
	RateLimit float64
	// KeyStore optionally persists extracted 32-byte keys across restarts.
	KeyStore KeyStore
	// UserAgent sets the outgoing HTTP User-Agent header on all remote wrapper
	// requests. Control characters and line breaks are stripped; when empty,
	// [DefaultUserAgent] is sent instead of Go's default "Go-http-client/1.1".
	UserAgent string
}

// Capabilities describes the FairPlay and extended endpoint capabilities
// reported by native-lite, hiro-manager, or wrapper-manager v2 on GET /status.
type Capabilities struct {
	Key             bool     `json:"key"`
	DecryptSample   bool     `json:"decryptSample,omitempty"`
	KeyFormats      []string `json:"keyFormats,omitempty"`
	WebPlayback     bool     `json:"webPlayback,omitempty"`
	License         bool     `json:"license,omitempty"`
	LicenseDRMTypes []string `json:"licenseDrmTypes,omitempty"`
	MVFairPlayKey   bool     `json:"mvFairPlayKey,omitempty"`
	Classic         bool     `json:"classic,omitempty"`
}

// Clone returns a deep copy of c so callers cannot mutate shared slices.
func (c Capabilities) Clone() Capabilities {
	c.KeyFormats = slices.Clone(c.KeyFormats)
	c.LicenseDRMTypes = slices.Clone(c.LicenseDRMTypes)
	return c
}

// SupportsCompactKey reports whether "aes128cbc" is advertised in KeyFormats.
func (c Capabilities) SupportsCompactKey() bool {
	return slices.Contains(c.KeyFormats, "aes128cbc")
}

// SupportsWebPlayback reports whether GET /webplayback is advertised.
func (c Capabilities) SupportsWebPlayback() bool { return c.WebPlayback }

// SupportsLicense reports whether POST /license is advertised for keySystem
// ("wv", "pr", ampapi.KeySystemWidevine, ampapi.KeySystemPlayReady, or "" for any).
func (c Capabilities) SupportsLicense(keySystem string) bool {
	if !c.License {
		return false
	}
	trimmed := strings.TrimSpace(keySystem)
	if trimmed == "" {
		for _, dt := range c.LicenseDRMTypes {
			if norm, _, ok := normalizeLicenseDRMType(dt); ok && (norm == "wv" || norm == "pr") {
				return true
			}
		}
		return false
	}
	want, _, ok := normalizeLicenseDRMType(trimmed)
	if !ok {
		return false
	}
	for _, dt := range c.LicenseDRMTypes {
		if norm, _, ok := normalizeLicenseDRMType(dt); ok && norm == want {
			return true
		}
	}
	return false
}

// SupportsMVFairPlayKey reports whether GET /key?kind=mv is advertised.
func (c Capabilities) SupportsMVFairPlayKey() bool { return c.MVFairPlayKey }

// SupportsClassic reports whether GET /classic is advertised.
func (c Capabilities) SupportsClassic() bool { return c.Classic }

func normalizeLicenseDRMType(raw string) (drmType string, canonical string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pr", ampapi.KeySystemPlayReady:
		return "pr", ampapi.KeySystemPlayReady, true
	case "wv", ampapi.KeySystemWidevine:
		return "wv", ampapi.KeySystemWidevine, true
	default:
		return "", "", false
	}
}

// MVKeyOptions optionally forwards Apple's FairPlay license server and
// certificate URLs on GET /key?kind=mv.
type MVKeyOptions struct {
	KeyServerURL string
	KeyCertURL   string
}

// ClassicOptions configures GET /classic query parameters.
type ClassicOptions struct {
	Media            string
	IncludeSubtitles *bool
}

// ClassicReply holds the parsed assets and pre-derived keys returned by GET /classic.
type ClassicReply struct {
	AdamID     string
	Title      string
	CDNHeaders map[string]string
	Assets     []classic.ClassicAsset
}

type regionContextKey struct{}

func normalizeRegion(region string) string {
	s := strings.ToLower(strings.TrimSpace(region))
	if len(s) < 2 || len(s) > 3 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return ""
		}
	}
	return s
}

// WithRegion attaches an optional storefront region hint (e.g. "jp", "us") to
// ctx for remote wrapper calls.
func WithRegion(ctx context.Context, region string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	norm := normalizeRegion(region)
	if norm == "" {
		return ctx
	}
	return context.WithValue(ctx, regionContextKey{}, norm)
}

// RegionFromContext extracts the normalized storefront region attached via WithRegion.
func RegionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	r, _ := ctx.Value(regionContextKey{}).(string)
	return normalizeRegion(r)
}

// Instance describes one account entry reported by wrapper-manager's GET /status.
type Instance struct {
	ID           string        `json:"id"`
	Region       string        `json:"region"`
	Name         string        `json:"name"`
	Ready        bool          `json:"ready"`
	Degraded     bool          `json:"degraded,omitempty"`
	KeyEpoch     uint64        `json:"keyEpoch,omitempty"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
}

// Status describes the remote wrapper state returned by GET /status.
type Status struct {
	Ready          bool          `json:"ready"`
	LoggedIn       bool          `json:"logged_in"`
	Regions        []string      `json:"regions"`
	LoginSupported bool          `json:"login_supported"`
	Instances      []Instance    `json:"instances,omitempty"`
	Listed         bool          `json:"-"`
	Capabilities   *Capabilities `json:"capabilities,omitempty"`
	Limits         *Limits       `json:"limits,omitempty"`
	KeyEpoch       uint64        `json:"keyEpoch,omitempty"`
	ClientCount    int           `json:"client_count,omitempty"`
	Degraded       int           `json:"degraded,omitempty"`
	Name           string        `json:"name,omitempty"`
}

// LyricsRequestOptions configures GET /lyrics query parameters.
type LyricsRequestOptions struct {
	Language string
	Syllable bool
	Script   string
}

// ReplyError is a non-success response from the remote wrapper.
type ReplyError struct {
	Endpoint   string
	HTTPStatus int
	Code       int
	Msg        string
	RetryAfter time.Duration
}

func (e *ReplyError) Error() string {
	if e.Code == 0 {
		return fmt.Sprintf("remote wrapper %s: HTTP %d: %s", e.Endpoint, e.HTTPStatus, e.Msg)
	}
	return fmt.Sprintf("remote wrapper %s: code %d: %s", e.Endpoint, e.Code, e.Msg)
}

func (e *ReplyError) Unwrap() error { return ErrWrapperResponse }

// NotFound reports whether the upstream replied with HTTP/code 404.
func (e *ReplyError) NotFound() bool {
	return e != nil && (e.HTTPStatus == http.StatusNotFound || e.Code == http.StatusNotFound)
}

// RateLimited reports whether the upstream replied with HTTP/code 429.
func (e *ReplyError) RateLimited() bool {
	return e != nil && (e.HTTPStatus == http.StatusTooManyRequests || e.Code == http.StatusTooManyRequests)
}

// Cooldown reports whether the upstream requested backpressure (HTTP/code 429
// or a positive Retry-After duration).
func (e *ReplyError) Cooldown() bool {
	return e != nil && (e.RateLimited() || e.RetryAfter > 0)
}

// RetryDelay exposes the upstream Retry-After duration when provided.
func (e *ReplyError) RetryDelay() time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfter
}

func (e *ReplyError) clientFault() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusRequestTimeout || e.HTTPStatus == http.StatusTooManyRequests {
		return false
	}
	status := e.Code
	if status == 0 {
		status = e.HTTPStatus
	}
	if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests {
		return false
	}
	return status >= 400 && status < 500
}

// ClientOption customizes a [Client].
type ClientOption func(*Client)

// WithToken configures a dynamic Bearer key reader called on every request.
func WithToken(token func() string) ClientOption {
	return func(c *Client) { c.token = token }
}

// WithRetryDelays overrides the /key retry backoff schedule.
func WithRetryDelays(delays []time.Duration) ClientOption {
	return func(c *Client) { c.retryDelays = append([]time.Duration(nil), delays...) }
}

// WithHTTPClient replaces the underlying HTTP client transport (Bearer auth
// wrapping still applies).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) { c.customHTTP = hc }
}

// WithUserAgent overrides the outgoing HTTP User-Agent header. Passing an empty
// string falls back to [DefaultUserAgent].
func WithUserAgent(ua string) ClientOption {
	return func(c *Client) { c.userAgent = sanitizeUserAgent(ua) }
}

// Client talks to one remote wrapper-lite, native-lite, or multi-region
// wrapper-manager relay. Safe for concurrent use.
type Client struct {
	base          *url.URL
	http          *http.Client
	customHTTP    *http.Client
	timeout       time.Duration
	baseDataLimit int
	totalLimit    *schedule.Semaphore
	dataLimit     *schedule.Semaphore
	playbackLimit *schedule.Semaphore
	manifestLimit *schedule.Semaphore
	rateSem       *schedule.Semaphore

	rateMu       sync.Mutex
	limiter      *rate.Limiter
	userRateRPS  float64
	serverMaxRPS float64
	effectiveRPS float64
	rateWake     chan struct{}

	limitsMu             sync.RWMutex
	lastLimitsSeq        uint64
	limits               *Limits
	serverMaxConcurrency int

	store        KeyStore
	keys         *keyCache
	mvKeys       *mvKeyCache
	m3u8s        *m3u8Cache
	webPlaybacks *ttlCache[webPlaybackCacheKey, ampapi.WebPlaybackVideo]
	classics     *ttlCache[classicCacheKey, *ClassicReply]
	retryDelays  []time.Duration
	compactKey   atomic.Bool

	statusSeq atomic.Uint64

	capMu               sync.RWMutex
	lastStatusSeq       uint64
	statusReady         bool
	hasCaps             bool
	caps                Capabilities
	webPlaybackExplicit bool
	licenseExplicit     bool
	webPlaybackDemoted  bool
	licenseDemoted      bool

	epochMu        sync.Mutex
	lastEpochSeq   uint64
	lastKeyEpoch   uint64
	instanceEpochs map[string]uint64

	token     func() string
	userAgent string
	life      context.Context
	shutdown  context.CancelFunc
}

// NewClient creates a [Client] for cfg.Address without making network calls.
func NewClient(cfg Config, options ...ClientOption) (*Client, error) {
	cleanAddr, embeddedTok := SplitAddressToken(cfg.Address)
	base, err := url.Parse(cleanAddr)
	if err != nil {
		return nil, fmt.Errorf("parse remote wrapper address: %w", err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("remote wrapper address %q is not an http:// or https:// URL", RedactAddress(cfg.Address))
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	dataLimit := cfg.DataLimit
	if dataLimit <= 0 {
		dataLimit = DefaultDataLimit
	}
	connLimit := max(dataLimit+DefaultPlaybackLimit+1, defaultIdleConnHeadroom)

	life, shutdown := context.WithCancel(context.Background())
	c := &Client{
		base:          base,
		timeout:       timeout,
		baseDataLimit: dataLimit,
		totalLimit:    schedule.NewSemaphore(unboundedConcurrency),
		dataLimit:     schedule.NewSemaphore(dataLimit),
		playbackLimit: schedule.NewSemaphore(DefaultPlaybackLimit),
		manifestLimit: schedule.NewSemaphore(DefaultManifestLimit),
		rateSem:       schedule.NewSemaphore(1),
		rateWake:      make(chan struct{}),
		store:         cfg.KeyStore,
		keys:          newKeyCache(DefaultKeyCacheSize),
		mvKeys:        newMVKeyCache(DefaultKeyCacheSize),
		m3u8s:         newM3U8Cache(DefaultM3U8CacheSize, DefaultM3U8CacheTTL),
		webPlaybacks:  newTTLCache[webPlaybackCacheKey, ampapi.WebPlaybackVideo](DefaultM3U8CacheSize, DefaultM3U8CacheTTL),
		classics:      newTTLCache[classicCacheKey, *ClassicReply](DefaultM3U8CacheSize, DefaultM3U8CacheTTL),
		retryDelays:   append([]time.Duration(nil), defaultKeyRetryDelays...),
		userAgent:     sanitizeUserAgent(cfg.UserAgent),
		life:          life,
		shutdown:      shutdown,
	}
	c.SetRateLimit(cfg.RateLimit)
	staticTok := strings.TrimSpace(cfg.Token)
	if staticTok == "" {
		staticTok = embeddedTok
	}
	if staticTok != "" {
		c.token = func() string { return staticTok }
	}
	for _, opt := range options {
		if opt != nil {
			opt(c)
		}
	}
	if c.userAgent == "" {
		c.userAgent = DefaultUserAgent()
	}

	var baseTransport http.RoundTripper
	if c.customHTTP != nil && c.customHTTP.Transport != nil {
		baseTransport = c.customHTTP.Transport
	} else if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := base.Clone()
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		// Leave MaxConnsPerHost uncapped at the transport layer so dynamic
		// data.limits.maxConcurrency increases are never choked by a fixed pool;
		// totalLimit and lane semaphores enforce exact in-flight concurrency.
		tr.MaxConnsPerHost = 0
		tr.MaxIdleConnsPerHost = connLimit
		tr.IdleConnTimeout = DefaultIdleConnTimeout
		baseTransport = tr
	} else {
		baseTransport = http.DefaultTransport
	}
	c.http = &http.Client{
		Transport: tokenTransport{origin: base, token: c.token, next: baseTransport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req.URL == nil || req.URL.User != nil || !sameOrigin(base, req.URL) {
				req.Header.Del("Authorization")
				target := ""
				if req.URL != nil {
					target = RedactAddress(req.URL.String())
				}
				return fmt.Errorf("%w: refusing unsafe redirect to %s", ErrWrapperResponse, target)
			}
			if c.customHTTP != nil && c.customHTTP.CheckRedirect != nil {
				return c.customHTTP.CheckRedirect(req, via)
			}
			return nil
		},
	}
	return c, nil
}

// Address returns the sanitized base URL (without userinfo).
func (c *Client) Address() string {
	if c == nil || c.base == nil {
		return ""
	}
	return c.base.String()
}

// UserAgent returns the effective HTTP User-Agent header attached to outgoing
// remote wrapper requests.
func (c *Client) UserAgent() string {
	if c == nil {
		return ""
	}
	return c.userAgent
}

// SetRateLimit updates the client's local outgoing request rate limit (requests
// per second across all endpoints) in place without discarding caches. Values
// <= 0, NaN, or Inf remove the local cap. When the server advertises a hard
// data.limits.maxRequestsPerSecond ceiling via GET /status, the active limiter
// enforces min(local, server) (or server when local <= 0). Any goroutine
// currently sleeping for a rate token wakes immediately to re-evaluate.
func (c *Client) SetRateLimit(rps float64) {
	if c == nil {
		return
	}
	c.rateMu.Lock()
	c.userRateRPS = sanitizeRPS(rps)
	c.recomputeRateLimiterLocked()
	c.rateMu.Unlock()
}

// RateLimit returns the active client-wide rate limit in requests per second
// (after applying any server data.limits.maxRequestsPerSecond ceiling), or 0
// when rate limiting is disabled.
func (c *Client) RateLimit() float64 {
	if c == nil {
		return 0
	}
	c.rateMu.Lock()
	rps := c.effectiveRPS
	c.rateMu.Unlock()
	return rps
}

// Close cancels background key fetches and closes idle connections.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.shutdown()
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
	return nil
}

type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (c *Client) call(ctx context.Context, method, endpoint string, query url.Values, body any) (json.RawMessage, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	target := c.base.JoinPath(endpoint)
	target.RawQuery = query.Encode()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode remote wrapper %s body: %w", endpoint, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, target.String(), reader)
	if err != nil {
		return nil, fmt.Errorf("build remote wrapper %s request: %w", endpoint, err)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, formatRequestError(ctx, endpoint, c.timeout, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return nil, fmt.Errorf("read remote wrapper %s reply: %w", endpoint, err)
	}
	var env envelope
	retryAfter := parseWrapperRetryAfter(resp.Header.Get("Retry-After"))
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Msg: snippet(raw), RetryAfter: retryAfter}
	}
	if env.Code != 0 || resp.StatusCode != http.StatusOK {
		return nil, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg, RetryAfter: retryAfter}
	}
	return env.Data, nil
}

func (c *Client) get(ctx context.Context, endpoint string, query url.Values, out any) error {
	data, err := c.call(ctx, http.MethodGet, endpoint, query, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: remote wrapper %s data: %v", ErrWrapperResponse, endpoint, err)
	}
	return nil
}

func formatRequestError(parent context.Context, endpoint string, timeout time.Duration, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if errors.Is(err, ErrUnauthorized) {
		return ErrUnauthorized
	}
	if parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("remote wrapper %s: no reply within %s: %w", endpoint, timeout, err)
	}
	return fmt.Errorf("remote wrapper %s: %w", endpoint, err)
}

func snippet(raw []byte) string {
	const n = 200
	if len(raw) > n {
		return string(raw[:n]) + "..."
	}
	return string(raw)
}

type statusCapabilitiesBody struct {
	Key             *bool    `json:"key"`
	DecryptSample   *bool    `json:"decryptSample"`
	KeyFormats      []string `json:"keyFormats"`
	WebPlayback     *bool    `json:"webPlayback"`
	License         *bool    `json:"license"`
	LicenseDRMTypes []string `json:"licenseDrmTypes"`
	MVFairPlayKey   *bool    `json:"mvFairPlayKey"`
	Classic         *bool    `json:"classic"`
}

func (b *statusCapabilitiesBody) toCapabilities() Capabilities {
	if b == nil {
		return Capabilities{}
	}
	var c Capabilities
	if b.Key != nil {
		c.Key = *b.Key
	}
	if b.DecryptSample != nil {
		c.DecryptSample = *b.DecryptSample
	}
	c.KeyFormats = slices.Clone(b.KeyFormats)
	if b.WebPlayback != nil {
		c.WebPlayback = *b.WebPlayback
	}
	if b.License != nil {
		c.License = *b.License
	}
	c.LicenseDRMTypes = slices.Clone(b.LicenseDRMTypes)
	if b.MVFairPlayKey != nil {
		c.MVFairPlayKey = *b.MVFairPlayKey
	}
	if b.Classic != nil {
		c.Classic = *b.Classic
	}
	return c
}

func (b *statusCapabilitiesBody) toCapabilitiesPtr() *Capabilities {
	if b == nil {
		return nil
	}
	c := b.toCapabilities()
	return &c
}

type statusBody struct {
	Regions      []string                `json:"regions"`
	ClientCount  *int                    `json:"clientCount"`
	Degraded     int                     `json:"degraded"`
	Ready        *bool                   `json:"ready"`
	Instances    *[]Instance             `json:"instances"`
	Capabilities *statusCapabilitiesBody `json:"capabilities"`
	Limits       *Limits                 `json:"limits"`
	KeyEpoch     uint64                  `json:"keyEpoch"`
	Name         string                  `json:"name"`
}

func isRouteUnsupportedReply(err error) bool {
	var re *ReplyError
	if !errors.As(err, &re) {
		return false
	}
	if re.HTTPStatus == http.StatusMethodNotAllowed || re.HTTPStatus == http.StatusNotImplemented {
		return true
	}
	if re.HTTPStatus != http.StatusNotFound {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(re.Msg))
	for _, itemHint := range []string{
		"apple music",
		"failuretype",
		"webplayback not available",
		"track",
		"song",
		"video",
		"item",
		"catalog",
		"region",
	} {
		if strings.Contains(lower, itemHint) {
			return false
		}
	}
	return lower == "" ||
		lower == "not found" ||
		strings.Contains(lower, "404 page not found") ||
		strings.Contains(lower, "endpoint not found") ||
		strings.Contains(lower, "endpoint not available") ||
		strings.Contains(lower, "route not found") ||
		strings.Contains(lower, "unknown endpoint") ||
		strings.Contains(lower, "no such endpoint")
}

func (c *Client) demoteInferredWebPlayback() {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	if c.webPlaybackExplicit {
		return
	}
	c.webPlaybackDemoted = true
	c.caps.WebPlayback = false
}

func (c *Client) demoteInferredLicense() {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	if c.licenseExplicit {
		return
	}
	c.licenseDemoted = true
	c.caps.License = false
	c.caps.LicenseDRMTypes = nil
}

// SupportsCompactKey reports whether the remote wrapper advertised "aes128cbc"
// in /status capabilities.keyFormats.
func (c *Client) SupportsCompactKey() bool {
	return c != nil && c.compactKey.Load()
}

// Capabilities returns the last active capability snapshot observed from GET /status.
// When the backend reported ready:false or has not been probed yet, extended
// capabilities report false.
func (c *Client) Capabilities() Capabilities {
	if c == nil {
		return Capabilities{}
	}
	c.capMu.RLock()
	defer c.capMu.RUnlock()
	if !c.statusReady {
		return Capabilities{}
	}
	return c.caps.Clone()
}

// SupportsWebPlayback reports whether the active remote backend advertises GET /webplayback.
func (c *Client) SupportsWebPlayback() bool {
	return c.Capabilities().SupportsWebPlayback()
}

// SupportsLicense reports whether the active remote backend advertises POST /license
// for keySystem ("wv", "pr", ampapi.KeySystemWidevine, ampapi.KeySystemPlayReady, or "" for any).
func (c *Client) SupportsLicense(keySystem string) bool {
	return c.Capabilities().SupportsLicense(keySystem)
}

// SupportsMVFairPlayKey reports whether the active remote backend advertises GET /key?kind=mv.
func (c *Client) SupportsMVFairPlayKey() bool {
	return c.Capabilities().SupportsMVFairPlayKey()
}

// SupportsClassic reports whether the active remote backend advertises GET /classic.
func (c *Client) SupportsClassic() bool {
	return c.Capabilities().SupportsClassic()
}

var (
	reRemoteFailureType    = regexp.MustCompile(`(?i)\bfailureType[\s:=]+(\d+)\b`)
	reRemoteLicenseStatus  = regexp.MustCompile(`\bstatus=(-?\d+)\b`)
	reRemoteLicenseErrCode = regexp.MustCompile(`\berrorCode=([^\s:)]+)`)
)

func extractBalancedParenTail(s string, enclosed bool) string {
	s = strings.TrimSpace(s)
	if !enclosed {
		return s
	}
	depth := 1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
}

func parseRemotePlaybackError(endpoint string, err error) (ampapi.PlaybackError, bool) {
	var re *ReplyError
	if !errors.As(err, &re) {
		return ampapi.PlaybackError{}, false
	}
	loc := reRemoteFailureType.FindStringSubmatchIndex(re.Msg)
	if len(loc) < 4 {
		return ampapi.PlaybackError{}, false
	}
	ft := re.Msg[loc[2]:loc[3]]
	var customerMsg string
	tail := strings.TrimSpace(re.Msg[loc[1]:])
	if strings.HasPrefix(tail, ":") {
		before := re.Msg[:loc[0]]
		enclosed := strings.Count(before, "(") > strings.Count(before, ")")
		customerMsg = extractBalancedParenTail(tail[1:], enclosed)
	}
	return ampapi.PlaybackError{
		Endpoint:        endpoint,
		FailureType:     ft,
		CustomerMessage: customerMsg,
	}, true
}

func parseRemoteLicenseError(canonicalKeySystem string, err error) (ampapi.LicenseError, bool) {
	var re *ReplyError
	if !errors.As(err, &re) {
		return ampapi.LicenseError{}, false
	}
	msg := re.Msg
	if !strings.Contains(msg, "acquireWebPlaybackLicense") {
		return ampapi.LicenseError{}, false
	}
	if strings.Contains(strings.ToLower(msg), "failuretype") {
		return ampapi.LicenseError{}, false
	}
	afterRejected := msg
	hasRejected := false
	if ridx := strings.Index(msg, "rejected"); ridx >= 0 {
		afterRejected = msg[ridx+len("rejected"):]
		hasRejected = true
	}

	var (
		status    int
		hasStatus bool
		errCode   string
		hasCode   bool
	)
	if m := reRemoteLicenseStatus.FindStringSubmatch(afterRejected); len(m) == 2 {
		if v, convErr := strconv.Atoi(m[1]); convErr == nil {
			status = v
			hasStatus = true
		}
	}
	if m := reRemoteLicenseErrCode.FindStringSubmatch(afterRejected); len(m) == 2 {
		errCode = strings.TrimSpace(m[1])
		hasCode = errCode != ""
	}
	if !hasStatus && !hasCode {
		return ampapi.LicenseError{}, false
	}
	customerMsg := extractLicenseCustomerMessage(afterRejected, hasRejected)
	return ampapi.LicenseError{
		KeySystem:       canonicalKeySystem,
		Status:          status,
		ErrorCode:       errCode,
		CustomerMessage: customerMsg,
	}, true
}

func extractLicenseCustomerMessage(scope string, hasRejected bool) string {
	if hasRejected {
		if open := strings.Index(scope, "("); open >= 0 {
			inner := scope[open+1:]
			if closeIdx := strings.LastIndex(inner, ")"); closeIdx >= 0 {
				inner = inner[:closeIdx]
			}
			if _, tail, ok := strings.Cut(inner, ":"); ok {
				return strings.TrimSpace(tail)
			}
			return ""
		}
	} else {
		// Without "rejected", anchor on the status=/errorCode= match to avoid
		// an earlier parenthesized keySystem like "(com.widevine.alpha)".
		anchor := -1
		if loc := reRemoteLicenseStatus.FindStringIndex(scope); len(loc) == 2 {
			anchor = loc[0]
		}
		if loc := reRemoteLicenseErrCode.FindStringIndex(scope); len(loc) == 2 && (anchor < 0 || loc[0] < anchor) {
			anchor = loc[0]
		}
		if anchor >= 0 {
			if open := strings.LastIndex(scope[:anchor], "("); open >= 0 {
				inner := scope[open+1:]
				if closeIdx := strings.LastIndex(inner, ")"); closeIdx >= 0 {
					inner = inner[:closeIdx]
				}
				if _, tail, ok := strings.Cut(inner, ":"); ok {
					return strings.TrimSpace(tail)
				}
				return ""
			}
			if _, tail, ok := strings.Cut(scope[anchor:], ":"); ok {
				return strings.TrimSpace(tail)
			}
			return ""
		}
	}
	if _, tail, ok := strings.Cut(scope, ":"); ok {
		return strings.TrimSpace(tail)
	}
	return ""
}

func decodeBase64Tolerant(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	} else if strings.Contains(s, "=") {
		return nil, err
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func validateExtendedAdamID(endpoint, raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" || id == "0" {
		return "", fmt.Errorf("remote wrapper %s: invalid adamId %q", endpoint, raw)
	}
	return id, nil
}

// WebPlayback queries GET /webplayback for adamID.
func (c *Client) WebPlayback(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	if c == nil {
		return ampapi.WebPlaybackVideo{}, errors.New("remote wrapper /webplayback: nil client")
	}
	adamID, err := validateExtendedAdamID("/webplayback", adamID)
	if err != nil {
		return ampapi.WebPlaybackVideo{}, err
	}
	region := RegionFromContext(ctx)
	cacheKey := webPlaybackCacheKey{region: region, adamID: adamID}
	if v, ok := c.webPlaybacks.get(cacheKey); ok {
		return v, nil
	}

	tok := c.webPlaybacks.beginFetch(adamID)
	defer c.webPlaybacks.endFetch(tok)

	params := url.Values{"adamId": {adamID}}
	if region != "" {
		params.Set("region", region)
	}
	var body struct {
		M3U8         string `json:"m3u8"`
		KeyServerURL string `json:"keyServerUrl"`
		KeyCertURL   string `json:"keyCertUrl"`
	}
	err = c.withPermit(ctx, c.dataLimit, func() error {
		return c.get(ctx, "/webplayback", params, &body)
	})
	if err != nil {
		if pe, ok := parseRemotePlaybackError("webPlayback", err); ok {
			return ampapi.WebPlaybackVideo{}, pe
		}
		if isRouteUnsupportedReply(err) {
			c.demoteInferredWebPlayback()
		}
		return ampapi.WebPlaybackVideo{}, err
	}
	video := ampapi.WebPlaybackVideo{
		HLSPlaylistURL: strings.TrimSpace(body.M3U8),
		KeyServerURL:   strings.TrimSpace(body.KeyServerURL),
		KeyCertURL:     strings.TrimSpace(body.KeyCertURL),
	}
	if video.HLSPlaylistURL == "" {
		return ampapi.WebPlaybackVideo{}, fmt.Errorf("%w: remote wrapper /webplayback returned empty m3u8", ErrWrapperResponse)
	}
	allowLoopback := c.allowLoopbackReturnedURLs()
	if err := validateReturnedURL(video.HLSPlaylistURL, allowLoopback); err != nil {
		return ampapi.WebPlaybackVideo{}, fmt.Errorf("%w: %w: remote wrapper /webplayback returned unsafe m3u8 URL: %v", ErrWrapperResponse, ErrUnsafeRemoteURL, err)
	}
	if video.KeyServerURL != "" {
		if err := validateReturnedURL(video.KeyServerURL, allowLoopback); err != nil {
			return ampapi.WebPlaybackVideo{}, fmt.Errorf("%w: %w: remote wrapper /webplayback returned unsafe keyServerUrl: %v", ErrWrapperResponse, ErrUnsafeRemoteURL, err)
		}
	}
	if video.KeyCertURL != "" {
		if err := validateReturnedURL(video.KeyCertURL, allowLoopback); err != nil {
			return ampapi.WebPlaybackVideo{}, fmt.Errorf("%w: %w: remote wrapper /webplayback returned unsafe keyCertUrl: %v", ErrWrapperResponse, ErrUnsafeRemoteURL, err)
		}
	}
	c.webPlaybacks.putIfValid(tok, cacheKey, adamID, video)
	return video, nil
}

// InvalidateWebPlayback evicts adamID from the in-memory /webplayback cache.
func (c *Client) InvalidateWebPlayback(adamID string) {
	if c == nil || c.webPlaybacks == nil {
		return
	}
	if id := strings.TrimSpace(adamID); id != "" {
		c.webPlaybacks.invalidateGroup(id)
	}
}

// AcquireLicense posts a Widevine or PlayReady challenge to POST /license.
func (c *Client) AcquireLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	if c == nil {
		return nil, errors.New("remote wrapper /license: nil client")
	}
	adamID, err := validateExtendedAdamID("/license", adamID)
	if err != nil {
		return nil, err
	}
	keyURI = strings.TrimSpace(keyURI)
	if keyURI == "" {
		return nil, errors.New("remote wrapper /license: empty keyURI")
	}
	if len(challenge) == 0 {
		return nil, errors.New("remote wrapper /license: empty challenge")
	}
	drmType, canonicalKeySystem, ok := normalizeLicenseDRMType(keySystem)
	if !ok {
		return nil, fmt.Errorf("remote wrapper /license: unsupported keySystem %q", keySystem)
	}

	var params url.Values
	if region := RegionFromContext(ctx); region != "" {
		params = url.Values{"region": {region}}
	}
	payload := struct {
		AdamID    string `json:"adamId"`
		Challenge string `json:"challenge"`
		URI       string `json:"uri"`
		DRMType   string `json:"drm-type"`
	}{
		AdamID:    adamID,
		Challenge: base64.StdEncoding.EncodeToString(challenge),
		URI:       keyURI,
		DRMType:   drmType,
	}

	var raw json.RawMessage
	err = c.withPermit(ctx, c.dataLimit, func() error {
		var callErr error
		raw, callErr = c.call(ctx, http.MethodPost, "/license", params, payload)
		return callErr
	})
	if err != nil {
		if pe, ok := parseRemotePlaybackError("acquireWebPlaybackLicense", err); ok {
			return nil, pe
		}
		if le, ok := parseRemoteLicenseError(canonicalKeySystem, err); ok {
			return nil, le
		}
		if isRouteUnsupportedReply(err) {
			c.demoteInferredLicense()
		}
		return nil, err
	}

	var body struct {
		License string `json:"license"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("%w: remote wrapper /license data: %v", ErrWrapperResponse, err)
	}
	licStr := strings.TrimSpace(body.License)
	if licStr == "" {
		return nil, fmt.Errorf("%w: remote wrapper /license returned empty license", ErrWrapperResponse)
	}
	licBytes, err := decodeBase64Tolerant(licStr)
	if err != nil || len(licBytes) == 0 {
		return nil, fmt.Errorf("%w: remote wrapper /license invalid base64: %v", ErrWrapperResponse, err)
	}
	return licBytes, nil
}

// MVFairPlayKey fetches a 1080p music-video FairPlay key via GET /key?kind=mv&format=aes128cbc.
func (c *Client) MVFairPlayKey(ctx context.Context, adamID, keyURI string, opts MVKeyOptions) (*fairplay.Key, error) {
	if c == nil {
		return nil, errors.New("remote wrapper /key?kind=mv: nil client")
	}
	adamID, err := validateExtendedAdamID("/key", adamID)
	if err != nil {
		return nil, err
	}
	keyURI = strings.TrimSpace(keyURI)
	if !strings.HasPrefix(keyURI, "skd://") || len(keyURI) <= len("skd://") {
		return nil, fmt.Errorf("remote wrapper /key: invalid MV keyURI %q", keyURI)
	}
	keyServer := strings.TrimSpace(opts.KeyServerURL)
	keyCert := strings.TrimSpace(opts.KeyCertURL)
	allowLoopback := c.allowLoopbackReturnedURLs()
	if keyServer != "" {
		if err := validateReturnedURL(keyServer, allowLoopback); err != nil {
			return nil, fmt.Errorf("remote wrapper /key: invalid keyServerUrl: %w", err)
		}
	}
	if keyCert != "" {
		if err := validateReturnedURL(keyCert, allowLoopback); err != nil {
			return nil, fmt.Errorf("remote wrapper /key: invalid keyCertUrl: %w", err)
		}
	}
	region := RegionFromContext(ctx)

	cacheKey := mvKeyCacheKey{
		adamID:    adamID,
		uri:       keyURI,
		keyServer: keyServer,
		keyCert:   keyCert,
	}
	return c.mvKeys.get(ctx, c.life, cacheKey, func(fetchCtx context.Context) (*fairplay.Key, error) {
		return c.fetchMVKey(fetchCtx, adamID, keyURI, keyServer, keyCert, region)
	})
}

func (c *Client) fetchMVKey(ctx context.Context, adamID, keyURI, keyServer, keyCert, region string) (*fairplay.Key, error) {
	maxRetries := schedule.EffectiveMaxRetries(ctx, len(c.retryDelays))
	for attempt := 0; ; attempt++ {
		k, err := c.fetchMVKeyOnce(ctx, adamID, keyURI, keyServer, keyCert, region)
		if err == nil {
			return k, nil
		}
		if attempt >= maxRetries || !keyRetryable(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("fetch remote MV key for %s (attempt %d): %w", keyURI, attempt+1, err)
		}
		timer := time.NewTimer(c.keyRetryDelay(attempt, err))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("fetch remote MV key for %s (attempt %d): %w", keyURI, attempt+1, err)
		case <-timer.C:
		}
	}
}

func (c *Client) fetchMVKeyOnce(ctx context.Context, adamID, keyURI, keyServer, keyCert, region string) (*fairplay.Key, error) {
	var parsed *fairplay.Key
	err := c.withPermit(ctx, c.dataLimit, func() error {
		params := url.Values{
			"adamId": {adamID},
			"uri":    {keyURI},
			"kind":   {"mv"},
			"format": {"aes128cbc"},
		}
		if keyServer != "" {
			params.Set("keyServer", keyServer)
		}
		if keyCert != "" {
			params.Set("keyCert", keyCert)
		}
		if region != "" {
			params.Set("region", region)
		}
		data, err := c.call(ctx, http.MethodGet, "/key", params, nil)
		if err != nil {
			return err
		}
		k, err := fairplay.ParseTemplate(data)
		if err != nil {
			return fmt.Errorf("parse remote MV key template: %w", err)
		}
		parsed = k
		return nil
	})
	return parsed, err
}

// InvalidateMVKey evicts keyURI from the in-memory MV FairPlay key cache.
func (c *Client) InvalidateMVKey(keyURI string) {
	if c == nil || c.mvKeys == nil {
		return
	}
	if uri := strings.TrimSpace(keyURI); uri != "" {
		c.mvKeys.invalidateURI(uri)
	}
}

func normalizeClassicMedia(raw string) (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(raw)); s {
	case "", "all":
		return "", nil
	case "audio", "video":
		return s, nil
	default:
		return "", fmt.Errorf("remote wrapper /classic: invalid media filter %q", raw)
	}
}

func cloneClassicReply(r *ClassicReply) *ClassicReply {
	if r == nil {
		return nil
	}
	out := &ClassicReply{
		AdamID:     r.AdamID,
		Title:      r.Title,
		CDNHeaders: maps.Clone(r.CDNHeaders),
	}
	if r.Assets != nil {
		out.Assets = make([]classic.ClassicAsset, len(r.Assets))
		for i, a := range r.Assets {
			if a.TrackKeys != nil {
				tk := make(map[string]classic.TrackKey, len(a.TrackKeys))
				for name, k := range a.TrackKeys {
					tk[name] = classic.TrackKey{
						Key: bytes.Clone(k.Key),
						IV:  bytes.Clone(k.IV),
					}
				}
				a.TrackKeys = tk
			}
			if a.Sinfs != nil {
				sinfs := make([]classic.SinfEntry, len(a.Sinfs))
				for j, s := range a.Sinfs {
					sinfs[j] = classic.SinfEntry{ID: s.ID, Sinf2: bytes.Clone(s.Sinf2)}
				}
				a.Sinfs = sinfs
			}
			if a.Chunks != nil {
				a.Chunks = &classic.ChunksInfo{
					ChunkSize: a.Chunks.ChunkSize,
					Hashes:    slices.Clone(a.Chunks.Hashes),
				}
			}
			if a.Metadata != nil {
				a.Metadata = maps.Clone(a.Metadata)
			}
			out.Assets[i] = a
		}
	}
	return out
}

type classicWireTrackKey struct {
	TrackID int    `json:"trackId"`
	Key     string `json:"key"`
	IV      string `json:"iv"`
}

type classicWireChunks struct {
	ChunkSize int      `json:"chunkSize"`
	Hashes    []string `json:"hashes"`
}

type classicWireAsset struct {
	Flavor        string                         `json:"flavor"`
	Kind          string                         `json:"kind"`
	IsVideo       bool                           `json:"isVideo"`
	FileExtension string                         `json:"fileExtension"`
	URL           string                         `json:"url"`
	FileSize      int64                          `json:"fileSize"`
	MD5           string                         `json:"md5"`
	Chunks        *classicWireChunks             `json:"chunks"`
	ArtworkURL    string                         `json:"artworkUrl"`
	Metadata      map[string]any                 `json:"metadata"`
	Keys          map[string]classicWireTrackKey `json:"keys"`
}

type classicWireBody struct {
	AdamID     string             `json:"adamId"`
	Title      string             `json:"title"`
	CDNHeaders map[string]string  `json:"cdnHeaders"`
	Assets     []classicWireAsset `json:"assets"`
}

// Classic queries GET /classic for adamID and decodes pre-derived track keys.
func (c *Client) Classic(ctx context.Context, adamID string, opts ClassicOptions) (*ClassicReply, error) {
	if c == nil {
		return nil, errors.New("remote wrapper /classic: nil client")
	}
	adamID, err := validateExtendedAdamID("/classic", adamID)
	if err != nil {
		return nil, err
	}
	media, err := normalizeClassicMedia(opts.Media)
	if err != nil {
		return nil, err
	}
	includeSubtitles := opts.IncludeSubtitles == nil || *opts.IncludeSubtitles
	region := RegionFromContext(ctx)

	cacheKey := classicCacheKey{
		region:           region,
		media:            media,
		includeSubtitles: includeSubtitles,
		adamID:           adamID,
	}
	if cached, ok := c.classics.get(cacheKey); ok {
		return cloneClassicReply(cached), nil
	}

	tok := c.classics.beginFetch(adamID)
	defer c.classics.endFetch(tok)

	params := url.Values{"adamId": {adamID}}
	if media != "" {
		params.Set("media", media)
	}
	if !includeSubtitles {
		params.Set("includeSubtitles", "0")
	}
	if region != "" {
		params.Set("region", region)
	}

	var body classicWireBody
	err = c.withPermit(ctx, c.dataLimit, func() error {
		return c.get(ctx, "/classic", params, &body)
	})
	if err != nil {
		var re *ReplyError
		if errors.As(err, &re) && re.NotFound() {
			return nil, fmt.Errorf("%w: %w", ErrNoClassicAssets, re)
		}
		return nil, err
	}

	allowLoopback := c.allowLoopbackReturnedURLs()
	assets := make([]classic.ClassicAsset, 0, len(body.Assets))
	for _, wa := range body.Assets {
		urlStr := strings.TrimSpace(wa.URL)
		if urlStr == "" {
			continue
		}
		if err := validateReturnedURL(urlStr, allowLoopback); err != nil {
			return nil, fmt.Errorf("%w: %w: remote wrapper /classic returned unsafe asset url: %v", ErrWrapperResponse, ErrUnsafeRemoteURL, err)
		}
		artworkURL := strings.TrimSpace(wa.ArtworkURL)
		if artworkURL != "" {
			if err := validateReturnedURL(artworkURL, allowLoopback); err != nil {
				return nil, fmt.Errorf("%w: %w: remote wrapper /classic returned unsafe artworkUrl: %v", ErrWrapperResponse, ErrUnsafeRemoteURL, err)
			}
		}
		trackKeys := make(map[string]classic.TrackKey, len(wa.Keys))
		for rawName, wk := range wa.Keys {
			name := strings.ToLower(strings.TrimSpace(rawName))
			if name == "" {
				continue
			}
			kb, kerr := hex.DecodeString(strings.TrimSpace(wk.Key))
			ivb, iverr := hex.DecodeString(strings.TrimSpace(wk.IV))
			if kerr != nil || iverr != nil || len(kb) != 16 || len(ivb) != 16 {
				continue
			}
			trackKeys[name] = classic.TrackKey{Key: kb, IV: ivb}
		}
		if len(trackKeys) == 0 {
			continue
		}
		ext := strings.TrimSpace(wa.FileExtension)
		kind := strings.TrimSpace(wa.Kind)
		if wa.IsVideo && ext == "" && kind == "" {
			ext = "m4v"
		}
		var chunks *classic.ChunksInfo
		if wa.Chunks != nil && wa.Chunks.ChunkSize > 0 && len(wa.Chunks.Hashes) > 0 {
			chunks = &classic.ChunksInfo{
				ChunkSize: wa.Chunks.ChunkSize,
				Hashes:    slices.Clone(wa.Chunks.Hashes),
			}
		}
		asset := classic.ClassicAsset{
			Flavor:        strings.TrimSpace(wa.Flavor),
			URL:           urlStr,
			FileSize:      wa.FileSize,
			FileExtension: ext,
			Kind:          kind,
			MD5:           strings.ToLower(strings.TrimSpace(wa.MD5)),
			TrackKeys:     trackKeys,
			Chunks:        chunks,
			Metadata:      maps.Clone(wa.Metadata),
			ArtworkURL:    artworkURL,
		}
		if !asset.HasKeyMaterial() {
			continue
		}
		assets = append(assets, asset)
	}
	if len(assets) == 0 {
		return nil, fmt.Errorf("%w: %w", ErrNoClassicAssets, &ReplyError{
			Endpoint:   "/classic",
			HTTPStatus: http.StatusNotFound,
			Code:       http.StatusNotFound,
			Msg:        "no usable Classic assets",
		})
	}

	replyID := strings.TrimSpace(body.AdamID)
	if replyID == "" {
		replyID = adamID
	}
	reply := &ClassicReply{
		AdamID:     replyID,
		Title:      body.Title,
		CDNHeaders: maps.Clone(body.CDNHeaders),
		Assets:     assets,
	}
	c.classics.putIfValid(tok, cacheKey, adamID, cloneClassicReply(reply))
	return reply, nil
}

// InvalidateClassic evicts adamID from the in-memory /classic cache.
func (c *Client) InvalidateClassic(adamID string) {
	if c == nil || c.classics == nil {
		return
	}
	if id := strings.TrimSpace(adamID); id != "" {
		c.classics.invalidateGroup(id)
	}
}

func (c *Client) recordStatusCapabilities(seq uint64, ready bool, body statusBody) *Capabilities {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	if seq < c.lastStatusSeq {
		if !c.hasCaps {
			return nil
		}
		cp := c.caps.Clone()
		return &cp
	}
	c.lastStatusSeq = seq
	c.statusReady = ready
	if !ready {
		c.webPlaybackDemoted = false
		c.licenseDemoted = false
		c.webPlaybackExplicit = false
		c.licenseExplicit = false
		c.compactKey.Store(false)
		if body.Capabilities != nil {
			c.caps = body.Capabilities.toCapabilities()
			c.hasCaps = true
			cp := c.caps.Clone()
			return &cp
		}
		c.caps = Capabilities{}
		c.hasCaps = false
		return nil
	}

	explicitWP := body.Capabilities != nil && body.Capabilities.WebPlayback != nil
	explicitLic := body.Capabilities != nil && body.Capabilities.License != nil
	if explicitWP {
		c.webPlaybackDemoted = false
	}
	if explicitLic {
		c.licenseDemoted = false
	}
	c.webPlaybackExplicit = explicitWP
	c.licenseExplicit = explicitLic

	var caps Capabilities
	if body.Capabilities != nil {
		caps = body.Capabilities.toCapabilities()
	} else {
		caps.Key = true
	}
	// Legacy wrapper-lite, wrapper-manager, and native-lite servers implement
	// GET /webplayback and POST /license (wv/pr) as baseline endpoints without
	// declaring them in /status capabilities. Only explicit false declarations
	// (e.g. hiro-manager with license disabled) or observed route-missing
	// 404/405 responses disable these baseline endpoints.
	if !explicitWP && !c.webPlaybackDemoted {
		caps.WebPlayback = true
	}
	if !explicitLic && !c.licenseDemoted {
		caps.License = true
		if len(caps.LicenseDRMTypes) == 0 {
			caps.LicenseDRMTypes = []string{"wv", "pr"}
		}
	}

	var out *Capabilities
	if body.Capabilities != nil || caps.WebPlayback || caps.License {
		c.caps = caps.Clone()
		c.hasCaps = true
		cp := c.caps.Clone()
		out = &cp
	} else {
		c.caps = Capabilities{}
		c.hasCaps = false
	}

	if body.Capabilities != nil {
		c.compactKey.Store(ready && c.caps.SupportsCompactKey())
		return out
	}
	if body.Instances == nil {
		c.compactKey.Store(false)
		return out
	}
	readyWithCaps := 0
	allCompact := true
	for _, inst := range *body.Instances {
		if !inst.Ready {
			continue
		}
		if inst.Capabilities == nil || !inst.Capabilities.SupportsCompactKey() {
			allCompact = false
			break
		}
		readyWithCaps++
	}
	if readyWithCaps > 0 {
		c.compactKey.Store(ready && allCompact)
	} else {
		c.compactKey.Store(false)
	}
	return out
}

func (c *Client) observeKeyEpochs(seq uint64, body statusBody) {
	c.epochMu.Lock()
	defer c.epochMu.Unlock()
	if seq < c.lastEpochSeq {
		return
	}
	c.lastEpochSeq = seq
	changed := false
	if body.KeyEpoch != 0 {
		if c.lastKeyEpoch != 0 && c.lastKeyEpoch != body.KeyEpoch {
			changed = true
		}
		c.lastKeyEpoch = body.KeyEpoch
	}
	if body.Instances != nil {
		seen := make(map[string]struct{}, len(*body.Instances))
		for _, in := range *body.Instances {
			if in.ID == "" {
				continue
			}
			seen[in.ID] = struct{}{}
			if in.KeyEpoch == 0 {
				continue
			}
			if c.instanceEpochs == nil {
				c.instanceEpochs = make(map[string]uint64, len(*body.Instances))
			}
			if prev := c.instanceEpochs[in.ID]; prev != 0 && prev != in.KeyEpoch {
				changed = true
			}
			c.instanceEpochs[in.ID] = in.KeyEpoch
		}
		for id := range c.instanceEpochs {
			if _, ok := seen[id]; !ok {
				delete(c.instanceEpochs, id)
			}
		}
	}
	if changed {
		c.ClearKeys()
	}
}

// ClearKeys drops all in-memory cached keys (including the pinned prefetch key
// and cached MV FairPlay keys).
func (c *Client) ClearKeys() {
	if c == nil {
		return
	}
	if c.keys != nil {
		c.keys.clear()
	}
	if c.mvKeys != nil {
		c.mvKeys.clear()
	}
}

// Status queries GET /status and returns regions, readiness, capabilities, and
// any listed account instances.
func (c *Client) Status(ctx context.Context) (Status, error) {
	release, err := c.acquirePaced(ctx, nil)
	if err != nil {
		return Status{}, err
	}
	defer release()

	seq := c.statusSeq.Add(1)
	var body statusBody
	if err := c.get(ctx, "/status", nil, &body); err != nil {
		return Status{}, err
	}
	ready := body.Ready == nil || *body.Ready
	statusCaps := c.recordStatusCapabilities(seq, ready, body)
	statusLimits := c.applyStatusLimits(seq, body.Limits)
	c.observeKeyEpochs(seq, body)
	regions := body.Regions
	if regions == nil {
		regions = []string{}
	}
	status := Status{
		Ready:          ready,
		LoggedIn:       len(regions) > 0,
		Regions:        regions,
		LoginSupported: body.Instances != nil,
		Listed:         body.Instances != nil,
		Capabilities:   statusCaps,
		Limits:         statusLimits,
		KeyEpoch:       body.KeyEpoch,
		Degraded:       body.Degraded,
		Name:           body.Name,
	}
	if body.ClientCount != nil {
		status.ClientCount = *body.ClientCount
	}
	if body.Instances != nil {
		status.Instances = []Instance{}
		for _, in := range *body.Instances {
			if in.ID != "" {
				status.Instances = append(status.Instances, in)
			}
		}
	}
	return status, nil
}

// M3U8 requests the device master HLS playlist URL for adamID.
// Additive fields returned by newer SyngUp/wrapper builds (such as assets[].sinfs)
// are safely ignored.
func (c *Client) M3U8(ctx context.Context, adamID string) (string, error) {
	adamID = strings.TrimSpace(adamID)
	if u, ok := c.m3u8s.get(adamID); ok {
		return u, nil
	}
	var body struct {
		M3U8 string `json:"m3u8"`
	}
	err := c.withPlaybackPermits(ctx, "/m3u8", []*schedule.Semaphore{c.manifestLimit, c.playbackLimit}, func() error {
		return c.get(ctx, "/m3u8", url.Values{"adamId": {adamID}}, &body)
	})
	if err != nil {
		return "", err
	}
	m3u8URL := strings.TrimSpace(body.M3U8)
	if m3u8URL != "" {
		if err := validateReturnedURL(m3u8URL, c.allowLoopbackReturnedURLs()); err != nil {
			return "", fmt.Errorf("%w: %w: remote wrapper /m3u8 returned unsafe m3u8 URL: %v", ErrWrapperResponse, ErrUnsafeRemoteURL, err)
		}
		c.m3u8s.put(adamID, m3u8URL)
	}
	return m3u8URL, nil
}

// InvalidateM3U8 evicts adamID's cached master playlist URL.
func (c *Client) InvalidateM3U8(adamID string) {
	if c != nil && c.m3u8s != nil {
		c.m3u8s.delete(strings.TrimSpace(adamID))
	}
}

// Lyrics fetches adamID's lyrics from GET /lyrics.
func (c *Client) Lyrics(ctx context.Context, adamID string, opts LyricsRequestOptions) (string, error) {
	query := url.Values{"adamId": {adamID}, "syllable": {"0"}}
	if opts.Syllable {
		query.Set("syllable", "1")
	}
	if opts.Language != "" {
		query.Set("language", opts.Language)
	}
	if opts.Script != "" {
		query.Set("script", opts.Script)
	}
	var body struct {
		Lyrics string `json:"lyrics"`
	}
	err := c.withPermit(ctx, c.dataLimit, func() error {
		return c.get(ctx, "/lyrics", query, &body)
	})
	return body.Lyrics, err
}

// Key returns keyURI's hardware-accelerated [*fairplay.Key] from cache or GET /key.
func (c *Client) Key(ctx context.Context, adamID, keyURI string) (*fairplay.Key, error) {
	return c.keyFor(ctx, adamID, keyURI, true)
}

// PrepareKeys fetches any uncached keys for adamID at full priority.
func (c *Client) PrepareKeys(ctx context.Context, adamID string, keys []string) error {
	return c.prepareKeys(ctx, adamID, keys, true)
}

// PrefetchKeys speculatively fetches keys for adamID in the manifest lane
// behind queued /m3u8 calls until [Client.PrepareKeys] or [Client.Key] needs them.
func (c *Client) PrefetchKeys(ctx context.Context, adamID string, keys []string) error {
	return c.prepareKeys(ctx, adamID, keys, false)
}

// InvalidateKey evicts keyURI from memory and persistent [KeyStore].
func (c *Client) InvalidateKey(keyURI string) {
	if c == nil || keyURI == "" {
		return
	}
	c.keys.evict(keyURI)
	if c.store != nil {
		c.store.Delete(keyURI)
	}
}

func (c *Client) prepareKeys(ctx context.Context, adamID string, keys []string, needed bool) error {
	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	for i, key := range keys {
		if key == "" || slices.Contains(keys[:i], key) {
			continue
		}
		wg.Add(1)
		go func(idx int, uri string) {
			defer wg.Done()
			_, errs[idx] = c.keyFor(ctx, adamID, uri, needed)
		}(i, key)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (c *Client) keyFor(ctx context.Context, adamID, keyURI string, needed bool) (*fairplay.Key, error) {
	pinned := keyURI == PrefetchKeyURI
	if pinned {
		adamID = PrefetchAdamID
	}
	return c.keys.get(ctx, keyURI, pinned, needed, func(fetchCtx context.Context, neededCh <-chan struct{}) (*fairplay.Key, error) {
		if c.store != nil {
			if cached, ok := c.store.Get(keyURI); ok {
				return cached, nil
			}
		}
		fetchCtx, cancel := context.WithCancel(fetchCtx)
		defer cancel()
		stop := context.AfterFunc(c.life, cancel)
		defer stop()
		k, err := c.fetchKey(fetchCtx, adamID, keyURI, neededCh)
		if err != nil {
			return nil, err
		}
		if c.store != nil {
			c.store.Put(keyURI, k)
		}
		return k, nil
	})
}

func (c *Client) fetchKey(ctx context.Context, adamID, keyURI string, needed <-chan struct{}) (*fairplay.Key, error) {
	maxRetries := func() int {
		if needed != nil {
			select {
			case <-needed:
			default:
				// Unpromoted speculative PrefetchKeys: zero extra retries (Contract #2).
				return 0
			}
		}
		return schedule.EffectiveMaxRetries(ctx, len(c.retryDelays))
	}
	for attempt := 0; ; attempt++ {
		k, err := c.fetchKeyOnce(ctx, adamID, keyURI, needed)
		if err == nil {
			return k, nil
		}
		if attempt >= maxRetries() || !keyRetryable(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("fetch remote key for %s (attempt %d): %w", keyURI, attempt+1, err)
		}
		timer := time.NewTimer(c.keyRetryDelay(attempt, err))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("fetch remote key for %s (attempt %d): %w", keyURI, attempt+1, err)
		case <-timer.C:
		}
	}
}

func (c *Client) fetchKeyOnce(ctx context.Context, adamID, keyURI string, needed <-chan struct{}) (*fairplay.Key, error) {
	var parsed *fairplay.Key
	err := c.withKeyPermits(ctx, needed, func() error {
		params := url.Values{"adamId": {adamID}, "uri": {keyURI}}
		if c.SupportsCompactKey() {
			params.Set("format", "aes128cbc")
		}
		data, err := c.call(ctx, http.MethodGet, "/key", params, nil)
		if err != nil {
			return err
		}
		k, err := fairplay.ParseTemplate(data)
		if err != nil {
			return fmt.Errorf("parse remote key template: %w", err)
		}
		parsed = k
		return nil
	})
	return parsed, err
}

func (c *Client) hasRateLimit() bool {
	c.rateMu.Lock()
	on := c.limiter != nil
	c.rateMu.Unlock()
	return on
}

func (c *Client) reserveRateToken() (delay time.Duration, wake <-chan struct{}) {
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	if c.limiter == nil {
		return 0, nil
	}
	now := time.Now()
	res := c.limiter.ReserveN(now, 1)
	if !res.OK() {
		return 0, nil
	}
	delay = res.DelayFrom(now)
	if delay <= 0 {
		return 0, nil
	}
	res.CancelAt(now)
	return delay, c.rateWake
}

// acquirePaced acquires any endpoint lane permits, the client-wide hard
// concurrency permit (totalLimit), and a token from the client-wide
// priority-ordered rate limiter. All concurrency permits are released while
// sleeping for a rate token so other endpoints and higher-priority foreground
// calls are never starved behind a rate-limit wait, and rate-limit sleeps
// happen before per-request HTTP timeouts start.
func (c *Client) acquirePaced(ctx context.Context, acquireSems func(context.Context) (func(), error)) (func(), error) {
	for {
		var releaseSems func()
		if acquireSems != nil {
			var err error
			releaseSems, err = acquireSems(ctx)
			if err != nil {
				return nil, err
			}
		}
		var releaseTotal func()
		if c.totalLimit != nil {
			var err error
			releaseTotal, err = c.totalLimit.Acquire(ctx)
			if err != nil {
				if releaseSems != nil {
					releaseSems()
				}
				return nil, err
			}
		}
		releaseAll := func() {
			if releaseTotal != nil {
				releaseTotal()
			}
			if releaseSems != nil {
				releaseSems()
			}
		}
		if !c.hasRateLimit() {
			return releaseAll, nil
		}
		releaseRate, err := c.rateSem.Acquire(ctx)
		if err != nil {
			releaseAll()
			return nil, err
		}
		delay, wake := c.reserveRateToken()
		if delay <= 0 {
			releaseRate()
			return releaseAll, nil
		}
		releaseAll()
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			releaseRate()
		case <-wake:
			timer.Stop()
			releaseRate()
		case <-c.life.Done():
			timer.Stop()
			releaseRate()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, c.life.Err()
		case <-ctx.Done():
			timer.Stop()
			releaseRate()
			return nil, ctx.Err()
		}
	}
}

func (c *Client) withKeyPermits(ctx context.Context, needed <-chan struct{}, run func() error) error {
	wait := playbackWaitTimeouts * c.timeout
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	release, err := c.acquirePaced(waitCtx, func(acqCtx context.Context) (func(), error) {
		var relManifest func()
		select {
		case <-needed:
		default:
			sub, _ := SubpriorityFromContext(acqCtx)
			laneCtx, leaveLane := context.WithCancel(WithSubpriority(acqCtx, prefetchSubpriority+sub))
			stop := make(chan struct{})
			go func() {
				select {
				case <-needed:
					leaveLane()
				case <-stop:
				}
			}()
			rel, err := c.manifestLimit.Acquire(laneCtx)
			close(stop)
			leaveLane()
			if err == nil {
				relManifest = rel
			} else if acqCtx.Err() != nil || !isClosed(needed) {
				return nil, err
			}
		}
		relPlayback, err := c.playbackLimit.Acquire(acqCtx)
		if err != nil {
			if relManifest != nil {
				relManifest()
			}
			return nil, err
		}
		return func() {
			relPlayback()
			if relManifest != nil {
				relManifest()
			}
		}, nil
	})
	if err != nil {
		return playbackWaitError(ctx, "/key", wait, err)
	}
	defer release()
	return run()
}

func (c *Client) withPlaybackPermits(ctx context.Context, endpoint string, sems []*schedule.Semaphore, run func() error) error {
	wait := playbackWaitTimeouts * c.timeout
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	release, err := c.acquirePaced(waitCtx, func(acqCtx context.Context) (func(), error) {
		releases := make([]func(), 0, len(sems))
		for _, sem := range sems {
			rel, err := sem.Acquire(acqCtx)
			if err != nil {
				for i := len(releases) - 1; i >= 0; i-- {
					releases[i]()
				}
				return nil, err
			}
			releases = append(releases, rel)
		}
		return func() {
			for i := len(releases) - 1; i >= 0; i-- {
				releases[i]()
			}
		}, nil
	})
	if err != nil {
		return playbackWaitError(ctx, endpoint, wait, err)
	}
	defer release()
	return run()
}

func (c *Client) withPermit(ctx context.Context, limit *schedule.Semaphore, run func() error) error {
	release, err := c.acquirePaced(ctx, limit.Acquire)
	if err != nil {
		return err
	}
	defer release()
	return run()
}

func playbackWaitError(ctx context.Context, endpoint string, wait time.Duration, err error) error {
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("remote wrapper %s: %w within %s", endpoint, errPlaybackWait, wait)
	}
	return err
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func keyRetryable(err error) bool {
	if errors.Is(err, ErrUnauthorized) {
		return false
	}
	var reply *ReplyError
	if errors.As(err, &reply) && reply.clientFault() {
		return false
	}
	if errors.Is(err, fairplay.ErrAESExtractFailed) || errors.Is(err, fairplay.ErrAESVerifyFailed) {
		return false
	}
	return true
}

func (c *Client) keyRetryDelay(attempt int, err error) time.Duration {
	delay := c.retryDelays[attempt]
	var reply *ReplyError
	if errors.As(err, &reply) && reply.RetryAfter > 0 {
		ra := min(reply.RetryAfter, maxKeyRetryAfter)
		if ra > delay {
			delay = ra
		}
	}
	return delay
}

func parseWrapperRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		const maxSecs = math.MaxInt64 / int64(time.Second)
		if secs > maxSecs {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

// --- Single-flight LRU keyCache ---

type keyCache struct {
	mu       sync.Mutex
	maxSize  int
	gen      uint64
	pinned   map[string]*fairplay.Key
	entries  map[string]*list.Element
	lru      *list.List
	inflight map[string]*keyFlight
}

type keyEntry struct {
	uri string
	key *fairplay.Key
}

type keyFlight struct {
	done     chan struct{}
	needed   chan struct{}
	promoter *schedule.PriorityPromoter
	key      *fairplay.Key
	err      error
	gen      uint64
}

func newKeyCache(maxSize int) *keyCache {
	return &keyCache{
		maxSize:  maxSize,
		pinned:   make(map[string]*fairplay.Key),
		entries:  make(map[string]*list.Element),
		lru:      list.New(),
		inflight: make(map[string]*keyFlight),
	}
}

func (c *keyCache) get(
	ctx context.Context,
	uri string,
	pinned, needed bool,
	fetch func(ctx context.Context, needed <-chan struct{}) (*fairplay.Key, error),
) (*fairplay.Key, error) {
	c.mu.Lock()
	if k, ok := c.pinned[uri]; ok {
		c.mu.Unlock()
		return k, nil
	}
	if el, ok := c.entries[uri]; ok {
		c.lru.MoveToFront(el)
		k := el.Value.(*keyEntry).key
		c.mu.Unlock()
		return k, nil
	}
	if fl, ok := c.inflight[uri]; ok {
		// Leaving the speculative manifest lane alone is not enough: the
		// flight may already be queued for a playback permit.
		fl.promoter.PromoteFromContext(ctx)
		if needed {
			promoteFlight(fl)
		}
		c.mu.Unlock()
		select {
		case <-fl.done:
			return fl.key, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// Key warming outlives individual callers and is bounded by Client.Close.
	promoter, fetchCtx := schedule.NewPriorityPromoter(context.WithoutCancel(ctx))
	fl := &keyFlight{
		promoter: promoter,
		done:     make(chan struct{}),
		needed:   make(chan struct{}),
		gen:      c.gen,
	}
	if needed {
		close(fl.needed)
	}
	c.inflight[uri] = fl
	c.mu.Unlock()

	go func() {
		k, err := fetch(fetchCtx, fl.needed)
		c.mu.Lock()
		fl.key, fl.err = k, err
		if c.inflight[uri] == fl {
			delete(c.inflight, uri)
		}
		if err == nil && k != nil && fl.gen == c.gen {
			if pinned {
				c.pinned[uri] = k
			} else {
				c.putLocked(uri, k)
			}
		}
		close(fl.done)
		c.mu.Unlock()
	}()

	select {
	case <-fl.done:
		return fl.key, fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func promoteFlight(fl *keyFlight) {
	select {
	case <-fl.needed:
	default:
		close(fl.needed)
	}
}

func (c *keyCache) putLocked(uri string, k *fairplay.Key) {
	if el, ok := c.entries[uri]; ok {
		el.Value.(*keyEntry).key = k
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(&keyEntry{uri: uri, key: k})
	c.entries[uri] = el
	for c.lru.Len() > c.maxSize {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.lru.Remove(back)
		delete(c.entries, back.Value.(*keyEntry).uri)
	}
}

func (c *keyCache) evict(uri string) {
	c.mu.Lock()
	delete(c.pinned, uri)
	if el, ok := c.entries[uri]; ok {
		c.lru.Remove(el)
		delete(c.entries, uri)
	}
	delete(c.inflight, uri)
	c.mu.Unlock()
}

func (c *keyCache) clear() {
	c.mu.Lock()
	c.gen++
	clear(c.pinned)
	clear(c.entries)
	c.lru.Init()
	clear(c.inflight)
	c.mu.Unlock()
}

// --- Bounded TTL m3u8Cache ---

type m3u8Entry struct {
	adamID  string
	url     string
	expires time.Time
}

type m3u8Cache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	ll      *list.List
	items   map[string]*list.Element
}

func newM3U8Cache(maxSize int, ttl time.Duration) *m3u8Cache {
	return &m3u8Cache{
		maxSize: maxSize,
		ttl:     ttl,
		ll:      list.New(),
		items:   make(map[string]*list.Element, 32),
	}
}

func (c *m3u8Cache) get(adamID string) (string, bool) {
	if adamID == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[adamID]
	if !ok {
		return "", false
	}
	ent := el.Value.(*m3u8Entry)
	if !time.Now().Before(ent.expires) {
		c.ll.Remove(el)
		delete(c.items, adamID)
		return "", false
	}
	c.ll.MoveToFront(el)
	return ent.url, true
}

func (c *m3u8Cache) put(adamID, masterURL string) {
	if adamID == "" || masterURL == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp := time.Now().Add(c.ttl)
	if el, ok := c.items[adamID]; ok {
		ent := el.Value.(*m3u8Entry)
		ent.url = masterURL
		ent.expires = exp
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&m3u8Entry{adamID: adamID, url: masterURL, expires: exp})
	c.items[adamID] = el
	for c.ll.Len() > c.maxSize {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.ll.Remove(back)
		delete(c.items, back.Value.(*m3u8Entry).adamID)
	}
}

func (c *m3u8Cache) delete(adamID string) {
	if adamID == "" {
		return
	}
	c.mu.Lock()
	if el, ok := c.items[adamID]; ok {
		c.ll.Remove(el)
		delete(c.items, adamID)
	}
	c.mu.Unlock()
}

// --- Isolated single-flight LRU cache for MV FairPlay keys ---

type mvKeyCacheKey struct {
	adamID    string
	uri       string
	keyServer string
	keyCert   string
}

type mvKeyEntry struct {
	key mvKeyCacheKey
	val *fairplay.Key
}

type mvKeyFlight struct {
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int
	invalidated bool
	val         *fairplay.Key
	err         error
}

type mvKeyCache struct {
	mu       sync.Mutex
	maxSize  int
	entries  map[mvKeyCacheKey]*list.Element
	lru      *list.List
	inflight map[mvKeyCacheKey]*mvKeyFlight
}

func newMVKeyCache(maxSize int) *mvKeyCache {
	if maxSize <= 0 {
		maxSize = DefaultKeyCacheSize
	}
	return &mvKeyCache{
		maxSize:  maxSize,
		entries:  make(map[mvKeyCacheKey]*list.Element),
		lru:      list.New(),
		inflight: make(map[mvKeyCacheKey]*mvKeyFlight),
	}
}

func (c *mvKeyCache) get(
	ctx context.Context,
	life context.Context,
	key mvKeyCacheKey,
	fetch func(ctx context.Context) (*fairplay.Key, error),
) (*fairplay.Key, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if el, ok := c.entries[key]; ok {
		c.lru.MoveToFront(el)
		val := el.Value.(*mvKeyEntry).val
		c.mu.Unlock()
		return val, nil
	}
	fl, ok := c.inflight[key]
	if ok {
		fl.waiters++
		c.mu.Unlock()
	} else {
		fetchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		var stopLife func() bool
		if life != nil {
			stopLife = context.AfterFunc(life, cancel)
		}
		fl = &mvKeyFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		c.inflight[key] = fl
		c.mu.Unlock()

		go func() {
			k, err := fetch(fetchCtx)
			if stopLife != nil {
				stopLife()
			}
			cancel()
			c.mu.Lock()
			fl.val, fl.err = k, err
			if c.inflight[key] == fl {
				delete(c.inflight, key)
			}
			if err == nil && k != nil && !fl.invalidated {
				c.putLocked(key, k)
			}
			close(fl.done)
			c.mu.Unlock()
		}()
	}

	select {
	case <-fl.done:
		return fl.val, fl.err
	case <-ctx.Done():
		c.mu.Lock()
		fl.waiters--
		if fl.waiters == 0 {
			fl.invalidated = true
			if c.inflight[key] == fl {
				delete(c.inflight, key)
			}
			fl.cancel()
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *mvKeyCache) putLocked(key mvKeyCacheKey, val *fairplay.Key) {
	if el, ok := c.entries[key]; ok {
		el.Value.(*mvKeyEntry).val = val
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(&mvKeyEntry{key: key, val: val})
	c.entries[key] = el
	for c.lru.Len() > c.maxSize {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.lru.Remove(back)
		delete(c.entries, back.Value.(*mvKeyEntry).key)
	}
}

func (c *mvKeyCache) invalidateURI(uri string) {
	c.mu.Lock()
	for k, el := range c.entries {
		if k.uri == uri {
			c.lru.Remove(el)
			delete(c.entries, k)
		}
	}
	for k, fl := range c.inflight {
		if k.uri == uri {
			fl.invalidated = true
			delete(c.inflight, k)
		}
	}
	c.mu.Unlock()
}

func (c *mvKeyCache) clear() {
	c.mu.Lock()
	clear(c.entries)
	c.lru.Init()
	for _, fl := range c.inflight {
		fl.invalidated = true
	}
	clear(c.inflight)
	c.mu.Unlock()
}

// --- Generation-guarded bounded TTL LRU cache ---

type webPlaybackCacheKey struct {
	region string
	adamID string
}

type classicCacheKey struct {
	region           string
	media            string
	includeSubtitles bool
	adamID           string
}

type fetchToken struct {
	group       string
	seq         uint64
	invalidated bool
}

type ttlCacheEntry[K comparable, V any] struct {
	key     K
	group   string
	val     V
	seq     uint64
	expires time.Time
}

type ttlCache[K comparable, V any] struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	now     func() time.Time
	seq     uint64
	ll      *list.List
	items   map[K]*list.Element
	active  map[string]map[*fetchToken]struct{}
}

func newTTLCache[K comparable, V any](maxSize int, ttl time.Duration) *ttlCache[K, V] {
	if maxSize <= 0 {
		maxSize = DefaultM3U8CacheSize
	}
	if ttl <= 0 {
		ttl = DefaultM3U8CacheTTL
	}
	return &ttlCache[K, V]{
		maxSize: maxSize,
		ttl:     ttl,
		now:     time.Now,
		ll:      list.New(),
		items:   make(map[K]*list.Element, 32),
		active:  make(map[string]map[*fetchToken]struct{}),
	}
}

func (c *ttlCache[K, V]) get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return zero, false
	}
	ent := el.Value.(*ttlCacheEntry[K, V])
	if !c.now().Before(ent.expires) {
		c.ll.Remove(el)
		delete(c.items, key)
		return zero, false
	}
	c.ll.MoveToFront(el)
	return ent.val, true
}

func (c *ttlCache[K, V]) beginFetch(group string) *fetchToken {
	c.mu.Lock()
	c.seq++
	tok := &fetchToken{group: group, seq: c.seq}
	set := c.active[group]
	if set == nil {
		set = make(map[*fetchToken]struct{}, 1)
		c.active[group] = set
	}
	set[tok] = struct{}{}
	c.mu.Unlock()
	return tok
}

func (c *ttlCache[K, V]) endFetch(tok *fetchToken) {
	if tok == nil {
		return
	}
	c.mu.Lock()
	if set := c.active[tok.group]; set != nil {
		delete(set, tok)
		if len(set) == 0 {
			delete(c.active, tok.group)
		}
	}
	c.mu.Unlock()
}

func (c *ttlCache[K, V]) putIfValid(tok *fetchToken, key K, group string, val V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tok != nil && tok.invalidated {
		return
	}
	var seq uint64
	if tok != nil {
		seq = tok.seq
	}
	exp := c.now().Add(c.ttl)
	if el, ok := c.items[key]; ok {
		ent := el.Value.(*ttlCacheEntry[K, V])
		if seq != 0 && seq < ent.seq {
			return
		}
		ent.val = val
		ent.group = group
		ent.seq = seq
		ent.expires = exp
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&ttlCacheEntry[K, V]{
		key:     key,
		group:   group,
		val:     val,
		seq:     seq,
		expires: exp,
	})
	c.items[key] = el
	for c.ll.Len() > c.maxSize {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.ll.Remove(back)
		delete(c.items, back.Value.(*ttlCacheEntry[K, V]).key)
	}
}

func (c *ttlCache[K, V]) invalidateGroup(group string) {
	if group == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*ttlCacheEntry[K, V]).group == group {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	for tok := range c.active[group] {
		tok.invalidated = true
	}
	c.mu.Unlock()
}
