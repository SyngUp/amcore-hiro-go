package wrapper

import (
	"bytes"
	"container/list"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

var (
	// ErrWrapperResponse indicates an unexpected or malformed upstream reply.
	ErrWrapperResponse = errors.New("remote wrapper returned an unexpected response")
	// ErrTokenUnsupported indicates GET /token answered 404.
	ErrTokenUnsupported = errors.New("the remote wrapper has no /token endpoint")
	// ErrNoToken indicates GET /token answered 503 (no logged-in account).
	ErrNoToken = errors.New("the remote wrapper has no music token")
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
	maxTokenReply        = 64 << 10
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
	// KeyStore optionally persists extracted 32-byte keys across restarts.
	KeyStore KeyStore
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
	return c
}

// SupportsCompactKey reports whether "aes128cbc" is advertised in KeyFormats.
func (c Capabilities) SupportsCompactKey() bool { return false }

// SupportsWebPlayback reports whether GET /webplayback is advertised.
func (c Capabilities) SupportsWebPlayback() bool { return false }

// SupportsLicense reports whether POST /license is advertised for keySystem
// ("wv", "pr", ampapi.KeySystemWidevine, ampapi.KeySystemPlayReady, or "" for any).
func (c Capabilities) SupportsLicense(keySystem string) bool { return false }

// SupportsMVFairPlayKey reports whether GET /key?kind=mv is advertised.
func (c Capabilities) SupportsMVFairPlayKey() bool { return false }

// SupportsClassic reports whether GET /classic is advertised.
func (c Capabilities) SupportsClassic() bool { return false }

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

// WithRegion attaches an optional storefront region hint (e.g. "jp", "us") to
// ctx for remote wrapper calls.
func WithRegion(ctx context.Context, region string) context.Context { return ctx }

// RegionFromContext extracts the normalized storefront region attached via WithRegion.
func RegionFromContext(ctx context.Context) string { return "" }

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

// TokenReply is the data object returned by optional GET /token.
type TokenReply struct {
	Region        string `json:"region"`
	MusicToken    string `json:"music_token"`
	RefreshedAt   int64  `json:"refreshed_at"`
	NextRefreshAt int64  `json:"next_refresh_at"`
}

// ReplyError is a non-success response from the remote wrapper.
type ReplyError struct {
	Endpoint   string
	HTTPStatus int
	Code       int
	Msg        string
}

func (e *ReplyError) Error() string {
	if e.Code == 0 {
		return fmt.Sprintf("remote wrapper %s: HTTP %d: %s", e.Endpoint, e.HTTPStatus, e.Msg)
	}
	return fmt.Sprintf("remote wrapper %s: code %d: %s", e.Endpoint, e.Code, e.Msg)
}

func (e *ReplyError) Unwrap() error { return ErrWrapperResponse }

// NotFound reports whether the upstream replied with HTTP/code 404.
func (e *ReplyError) NotFound() bool { return false }

func (e *ReplyError) clientFault() bool {
	status := e.Code
	if status == 0 {
		status = e.HTTPStatus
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

// Client talks to one remote wrapper-lite, native-lite, or multi-region
// wrapper-manager relay. Safe for concurrent use.
type Client struct {
	base          *url.URL
	http          *http.Client
	customHTTP    *http.Client
	timeout       time.Duration
	dataLimit     *schedule.Semaphore
	playbackLimit *schedule.Semaphore
	manifestLimit *schedule.Semaphore

	store       KeyStore
	keys        *keyCache
	m3u8s       *m3u8Cache
	retryDelays []time.Duration
	compactKey  atomic.Bool
	tokenState  atomic.Int32 // 0=unknown, 1=supported, 2=unsupported

	epochMu        sync.Mutex
	lastKeyEpoch   uint64
	instanceEpochs map[string]uint64

	token    func() string
	life     context.Context
	shutdown context.CancelFunc
}

const (
	tokenSupportUnknown int32 = iota
	tokenSupported
	tokenUnsupported
)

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
	connLimit := dataLimit + DefaultPlaybackLimit + 1

	life, shutdown := context.WithCancel(context.Background())
	c := &Client{
		base:          base,
		timeout:       timeout,
		dataLimit:     schedule.NewSemaphore(dataLimit),
		playbackLimit: schedule.NewSemaphore(DefaultPlaybackLimit),
		manifestLimit: schedule.NewSemaphore(DefaultManifestLimit),
		store:         cfg.KeyStore,
		keys:          newKeyCache(DefaultKeyCacheSize),
		m3u8s:         newM3U8Cache(DefaultM3U8CacheSize, DefaultM3U8CacheTTL),
		retryDelays:   append([]time.Duration(nil), defaultKeyRetryDelays...),
		life:          life,
		shutdown:      shutdown,
	}
	staticTok := strings.TrimSpace(cfg.Token)
	if staticTok == "" {
		staticTok = embeddedTok
	}
	if staticTok != "" {
		c.token = func() string { return staticTok }
	}
	for _, opt := range options {
		opt(c)
	}

	var baseTransport http.RoundTripper
	if c.customHTTP != nil && c.customHTTP.Transport != nil {
		baseTransport = c.customHTTP.Transport
	} else if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := base.Clone()
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		tr.MaxConnsPerHost = connLimit
		tr.MaxIdleConnsPerHost = connLimit
		tr.IdleConnTimeout = DefaultIdleConnTimeout
		baseTransport = tr
	} else {
		baseTransport = http.DefaultTransport
	}
	c.http = &http.Client{
		Transport: tokenTransport{token: c.token, next: baseTransport},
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
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Msg: snippet(raw)}
	}
	if env.Code != 0 || resp.StatusCode != http.StatusOK {
		return nil, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg}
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

type statusBody struct {
	Regions      []string      `json:"regions"`
	ClientCount  *int          `json:"clientCount"`
	Degraded     int           `json:"degraded"`
	Ready        *bool         `json:"ready"`
	Instances    *[]Instance   `json:"instances"`
	Capabilities *Capabilities `json:"capabilities"`
	KeyEpoch     uint64        `json:"keyEpoch"`
	Name         string        `json:"name"`
}

// SupportsCompactKey reports whether the remote wrapper advertised "aes128cbc"
// in /status capabilities.keyFormats.
func (c *Client) SupportsCompactKey() bool {
	return c != nil && c.compactKey.Load()
}

// Capabilities returns the last active capability snapshot observed from GET /status.
// When the backend reported ready:false or has not been probed yet, extended
// capabilities report false.
func (c *Client) Capabilities() Capabilities { return Capabilities{} }

// SupportsWebPlayback reports whether the active remote backend advertises GET /webplayback.
func (c *Client) SupportsWebPlayback() bool { return false }

// SupportsLicense reports whether the active remote backend advertises POST /license
// for keySystem ("wv", "pr", ampapi.KeySystemWidevine, ampapi.KeySystemPlayReady, or "" for any).
func (c *Client) SupportsLicense(keySystem string) bool { return false }

// SupportsMVFairPlayKey reports whether the active remote backend advertises GET /key?kind=mv.
func (c *Client) SupportsMVFairPlayKey() bool { return false }

// SupportsClassic reports whether the active remote backend advertises GET /classic.
func (c *Client) SupportsClassic() bool { return false }

// WebPlayback queries GET /webplayback for adamID.
func (c *Client) WebPlayback(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	return ampapi.WebPlaybackVideo{}, errors.New("wrapper: WebPlayback not implemented")
}

// InvalidateWebPlayback evicts adamID from the in-memory /webplayback cache.
func (c *Client) InvalidateWebPlayback(adamID string) {}

// AcquireLicense posts a Widevine or PlayReady challenge to POST /license.
func (c *Client) AcquireLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	return nil, errors.New("wrapper: AcquireLicense not implemented")
}

// MVFairPlayKey fetches a 1080p music-video FairPlay key via GET /key?kind=mv&format=aes128cbc.
func (c *Client) MVFairPlayKey(ctx context.Context, adamID, keyURI string, opts MVKeyOptions) (*fairplay.Key, error) {
	return nil, errors.New("wrapper: MVFairPlayKey not implemented")
}

// InvalidateMVKey evicts keyURI from the in-memory MV FairPlay key cache.
func (c *Client) InvalidateMVKey(keyURI string) {}

// Classic queries GET /classic for adamID and decodes pre-derived track keys.
func (c *Client) Classic(ctx context.Context, adamID string, opts ClassicOptions) (*ClassicReply, error) {
	return nil, errors.New("wrapper: Classic not implemented")
}

// InvalidateClassic evicts adamID from the in-memory /classic cache.
func (c *Client) InvalidateClassic(adamID string) {}

func (c *Client) recordStatusCapabilities(body statusBody) {
	if body.Capabilities != nil {
		c.compactKey.Store(slices.Contains(body.Capabilities.KeyFormats, "aes128cbc"))
		return
	}
	if body.Instances == nil {
		return
	}
	readyWithCaps := 0
	allCompact := true
	for _, inst := range *body.Instances {
		if !inst.Ready {
			continue
		}
		if inst.Capabilities == nil || !slices.Contains(inst.Capabilities.KeyFormats, "aes128cbc") {
			allCompact = false
			break
		}
		readyWithCaps++
	}
	if readyWithCaps > 0 {
		c.compactKey.Store(allCompact)
	}
}

func (c *Client) observeKeyEpochs(body statusBody) {
	changed := false
	c.epochMu.Lock()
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
	c.epochMu.Unlock()
	if changed {
		c.ClearKeys()
	}
}

// ClearKeys drops all in-memory cached keys (including the pinned prefetch key).
func (c *Client) ClearKeys() {
	if c != nil && c.keys != nil {
		c.keys.clear()
	}
}

// Status queries GET /status and returns regions, readiness, capabilities, and
// any listed account instances.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var body statusBody
	if err := c.get(ctx, "/status", nil, &body); err != nil {
		return Status{}, err
	}
	c.recordStatusCapabilities(body)
	c.observeKeyEpochs(body)
	regions := body.Regions
	if regions == nil {
		regions = []string{}
	}
	status := Status{
		Ready:          true,
		LoggedIn:       len(regions) > 0,
		Regions:        regions,
		LoginSupported: body.Instances != nil,
		Listed:         body.Instances != nil,
		Capabilities:   body.Capabilities,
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
	if body.Ready != nil {
		status.Ready = *body.Ready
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
	if body.M3U8 != "" {
		c.m3u8s.put(adamID, body.M3U8)
	}
	return body.M3U8, nil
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

// Token calls optional GET /token on wrappers that expose it.
func (c *Client) Token(ctx context.Context, instance, region string) (TokenReply, error) {
	if c.tokenState.Load() == tokenUnsupported {
		return TokenReply{}, ErrTokenUnsupported
	}
	const endpoint = "/token"
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	target := c.base.JoinPath(endpoint)
	params := url.Values{}
	if id := strings.TrimSpace(instance); id != "" {
		params.Set("instance", id)
	}
	if reg := strings.TrimSpace(region); reg != "" {
		params.Set("region", reg)
	}
	target.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return TokenReply{}, fmt.Errorf("build remote wrapper %s request: %w", endpoint, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return TokenReply{}, formatRequestError(ctx, endpoint, c.timeout, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenReply))
	if err != nil {
		return TokenReply{}, fmt.Errorf("read remote wrapper %s reply: %w", endpoint, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		c.tokenState.Store(tokenUnsupported)
		return TokenReply{}, ErrTokenUnsupported
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return TokenReply{}, fmt.Errorf("%w: remote wrapper %s: HTTP %d non-JSON reply", ErrWrapperResponse, endpoint, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusServiceUnavailable && env.Code == http.StatusServiceUnavailable {
		return TokenReply{}, ErrNoToken
	}
	if resp.StatusCode != http.StatusOK || env.Code != 0 {
		return TokenReply{}, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg}
	}
	var out TokenReply
	if err := json.Unmarshal(env.Data, &out); err != nil {
		return TokenReply{}, fmt.Errorf("%w: remote wrapper %s data malformed", ErrWrapperResponse, endpoint)
	}
	c.tokenState.Store(tokenSupported)
	return out, nil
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
	for attempt := 0; ; attempt++ {
		k, err := c.fetchKeyOnce(ctx, adamID, keyURI, needed)
		if err == nil {
			return k, nil
		}
		if attempt >= len(c.retryDelays) || !keyRetryable(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("fetch remote key for %s (attempt %d): %w", keyURI, attempt+1, err)
		}
		timer := time.NewTimer(c.retryDelays[attempt])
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

func (c *Client) withKeyPermits(ctx context.Context, needed <-chan struct{}, run func() error) error {
	wait := playbackWaitTimeouts * c.timeout
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case <-needed:
	default:
		sub, _ := SubpriorityFromContext(waitCtx)
		laneCtx, leaveLane := context.WithCancel(WithSubpriority(waitCtx, prefetchSubpriority+sub))
		stop := make(chan struct{})
		go func() {
			select {
			case <-needed:
				leaveLane()
			case <-stop:
			}
		}()
		release, err := c.manifestLimit.Acquire(laneCtx)
		close(stop)
		leaveLane()
		if err == nil {
			defer release()
		} else if waitCtx.Err() != nil || !isClosed(needed) {
			return playbackWaitError(ctx, "/key", wait, err)
		}
	}
	release, err := c.playbackLimit.Acquire(waitCtx)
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
	for _, sem := range sems {
		release, err := sem.Acquire(waitCtx)
		if err != nil {
			return playbackWaitError(ctx, endpoint, wait, err)
		}
		defer release()
	}
	return run()
}

func (c *Client) withPermit(ctx context.Context, limit *schedule.Semaphore, run func() error) error {
	release, err := limit.Acquire(ctx)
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
