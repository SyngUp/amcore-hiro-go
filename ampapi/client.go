// Package ampapi implements a hardened, rate-limited Apple Music AMP API and
// WebPlayback client shared across Apple Music downloaders and players.
package ampapi

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultAPIBase is Apple Music's internal web-player API host.
	DefaultAPIBase = "https://amp-api.music.apple.com"
	// DefaultEdgeAPIBase is Apple Music's edge-routed AMP API host for public,
	// non-personalized catalog, editorial, recommendation, and storefront reads.
	DefaultEdgeAPIBase = "https://amp-api-edge.music.apple.com"
	// DefaultWebPlayerBase is the Apple Music web player origin used for JWT scraping.
	DefaultWebPlayerBase = "https://music.apple.com"
	// DefaultWebPlaybackURL is the endpoint used by UploadAsset and
	// WebPlaybackFairPlayAssets.
	DefaultWebPlaybackURL = "https://play.music.apple.com/WebObjects/MZPlay.woa/wa/webPlayback"
	// DefaultWebPlaybackLicenseURL is the FairPlay license endpoint used by
	// AcquireWebPlaybackFairPlayLicense for WebPlayback HLS assets.
	DefaultWebPlaybackLicenseURL = "https://play.music.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"
)

// Config configures a Client. Zero fields receive safe production defaults.
type Config struct {
	HTTPClient *http.Client
	Logger     *slog.Logger
	// Language overrides the catalog language tag (default "en-US").
	Language string
	// OmitDefaultLanguage lets Apple choose the storefront language instead
	// of sending the built-in catalog ("en-US") and lyrics ("en") defaults.
	// Explicit languages and cached lyrics languages still take precedence.
	OmitDefaultLanguage bool
	// IncludeMusicVideos keeps embedded music-video items when expanding
	// catalog albums, playlists, and track-based stations (tagged with
	// Song.Kind == TypeVideo). Defaults to false to preserve audio-only
	// collection callers.
	IncludeMusicVideos bool
	// TokenTTL caps developer token reuse (default 12 hours). An earlier
	// provider expiry or JWT exp claim takes precedence.
	TokenTTL               time.Duration
	MaxParallelRequests    int
	RequestsPerSecond      int
	RequestBurst           int
	DeveloperTokenProvider DeveloperTokenProvider
	Gate                   *RequestGate
	RetryDelay             func(http.Header) time.Duration

	// Optional endpoint overrides (useful for testing or custom gateways).
	APIBase string
	// EdgeAPIBase optionally overrides the edge host used for public,
	// unpersonalized GET/HEAD requests (catalog details, charts, editorial,
	// public recommendations, storefronts, and search hints/suggestions),
	// falling back to APIBase on failure. When APIBase is DefaultAPIBase (empty
	// or explicit) and DisableEdge is false, EdgeAPIBase defaults to
	// DefaultEdgeAPIBase. When APIBase is overridden to a custom gateway/server,
	// edge routing stays disabled unless EdgeAPIBase is also set.
	EdgeAPIBase string
	// DisableEdge disables edge routing even when APIBase is DefaultAPIBase.
	DisableEdge           bool
	WebPlayerBase         string
	WebPlaybackURL        string
	WebPlaybackLicenseURL string
	AllowedAPIHosts       []string
	AllowInsecureHTTP     bool
}

// Client is a concurrent-safe Apple Music AMP API & WebPlayback client.
type Client struct {
	http                *http.Client
	logger              *slog.Logger
	language            string
	omitDefaultLanguage bool
	includeMusicVideos  bool
	tokenTTL            time.Duration
	gate                *RequestGate
	retryDelay          func(http.Header) time.Duration
	devTokenProvider    DeveloperTokenProvider

	apiBase               string
	edgeBase              string
	edgeCooldownUntil     atomic.Int64
	webPlayerBase         string
	webPlaybackURL        string
	webPlaybackLicenseURL string
	allowedHosts          map[string]struct{}
	allowInsecureHTTP     bool

	webToken tokenCache

	buildMu  sync.RWMutex
	webBuild string

	// Multi-account AccountStorefront & storefront metadata caches.
	accountMu          sync.RWMutex
	accountStorefronts map[[sha256.Size]byte]AccountStorefrontInfo
	accountFlight      *FlightGroup[[sha256.Size]byte, AccountStorefrontInfo]
	storefronts        map[string]StorefrontInfo
	storefrontFlight   *FlightGroup[string, StorefrontInfo]
	storefrontLangs    map[string]string
}

// NewClient constructs a Client with strict redirect protection, shared
// rate-limiting, single-flight token caching, and multi-account storefront caching.
func NewClient(cfg Config) *Client {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	lang := strings.TrimSpace(cfg.Language)
	if lang == "" && !cfg.OmitDefaultLanguage {
		lang = "en-US"
	}
	ttl := cfg.TokenTTL
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	apiBase := strings.TrimRight(firstNonEmpty(cfg.APIBase, DefaultAPIBase), "/")
	edgeBase := ""
	if !cfg.DisableEdge {
		if v := strings.TrimRight(strings.TrimSpace(cfg.EdgeAPIBase), "/"); v != "" {
			edgeBase = v
		} else if apiBase == DefaultAPIBase {
			edgeBase = DefaultEdgeAPIBase
		}
	}
	webBase := strings.TrimRight(firstNonEmpty(cfg.WebPlayerBase, DefaultWebPlayerBase), "/")
	playbackURL := firstNonEmpty(cfg.WebPlaybackURL, DefaultWebPlaybackURL)
	licenseURL := firstNonEmpty(cfg.WebPlaybackLicenseURL, DefaultWebPlaybackLicenseURL)

	allowedHosts := apiHosts(cfg.AllowedAPIHosts)
	for _, raw := range []string{apiBase, edgeBase, playbackURL, licenseURL} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			allowedHosts[strings.ToLower(u.Hostname())] = struct{}{}
		}
	}

	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	} else {
		hc.Timeout = 30 * time.Second
	}
	hc.CheckRedirect = makeCheckRedirect(allowedHosts, cfg.AllowInsecureHTTP)

	gate := cfg.Gate
	if gate == nil {
		maxPar := cfg.MaxParallelRequests
		if maxPar <= 0 {
			maxPar = 4
		}
		rps := cfg.RequestsPerSecond
		if rps <= 0 {
			rps = 4
		}
		burst := cfg.RequestBurst
		if burst <= 0 {
			burst = 6
		}
		gate = NewRequestGate(maxPar, rps, burst)
	}

	retryDelay := cfg.RetryDelay
	if retryDelay == nil {
		retryDelay = DefaultRetryDelay
	}

	c := &Client{
		http:                  &hc,
		logger:                logger,
		language:              lang,
		omitDefaultLanguage:   cfg.OmitDefaultLanguage,
		includeMusicVideos:    cfg.IncludeMusicVideos,
		tokenTTL:              ttl,
		gate:                  gate,
		retryDelay:            retryDelay,
		devTokenProvider:      cfg.DeveloperTokenProvider,
		apiBase:               apiBase,
		edgeBase:              edgeBase,
		webPlayerBase:         webBase,
		webPlaybackURL:        playbackURL,
		webPlaybackLicenseURL: licenseURL,
		allowedHosts:          allowedHosts,
		allowInsecureHTTP:     cfg.AllowInsecureHTTP,
		accountStorefronts:    make(map[[sha256.Size]byte]AccountStorefrontInfo),
		accountFlight:         NewFlightGroup[[sha256.Size]byte, AccountStorefrontInfo](),
		storefronts:           make(map[string]StorefrontInfo),
		storefrontFlight:      NewFlightGroup[string, StorefrontInfo](),
		storefrontLangs:       make(map[string]string),
	}
	c.webToken.fetch = c.fetchWebToken
	return c
}

// APIBase returns the configured Apple Music API base URL (without trailing slash).
func (c *Client) APIBase() string {
	return c.apiBase
}

// EdgeAPIBase returns the configured edge API base URL (without trailing slash),
// or "" when edge routing is disabled.
func (c *Client) EdgeAPIBase() string {
	return c.edgeBase
}

// Language returns the client's catalog language tag ("en-US" by default),
// or "" when the language query parameter should be omitted.
func (c *Client) Language() string {
	return c.language
}

func (c *Client) catalogQuery(q url.Values) url.Values {
	if c.language != "" {
		q.Set("l", c.language)
	}
	return q
}

// RequestGate returns the client's shared Apple request gate so callers fetching
// playlists or covers can reuse the same concurrency and 429 cooldown pool.
func (c *Client) RequestGate() *RequestGate {
	return c.gate
}

// WebBuild returns the Apple Music web player build string captured alongside
// the scraped developer token (e.g. "2644.9.0-external"), or "" if not scraped.
func (c *Client) WebBuild() string {
	c.buildMu.RLock()
	defer c.buildMu.RUnlock()
	return c.webBuild
}

// DeveloperToken returns a valid cached (or freshly acquired) developer JWT.
func (c *Client) DeveloperToken(ctx context.Context) (string, error) {
	return c.webToken.get(ctx)
}

// CachedDeveloperToken returns only an unexpired cached developer JWT. It
// never invokes the provider, starts a scrape, or waits for one to finish.
func (c *Client) CachedDeveloperToken() (string, bool) {
	return c.webToken.current()
}

// RefreshDeveloperToken invalidates rejected (if still current) and acquires a
// fresh developer JWT.
func (c *Client) RefreshDeveloperToken(ctx context.Context, rejected string) (string, error) {
	return c.webToken.forceRefresh(ctx, rejected)
}

func (c *Client) doAppleRequest(ctx context.Context, req *http.Request, rateLimited bool) (*http.Response, error) {
	return c.gate.DoWith429Retry(ctx, c.http, req, rateLimited, c.retryDelay)
}

func (c *Client) get(ctx context.Context, endpoint string, params url.Values, out any) error {
	return c.getWithUserToken(ctx, endpoint, params, "", out)
}

func (c *Client) getWithUserToken(ctx context.Context, endpoint string, params url.Values, mediaUserToken string, out any) error {
	return c.DoJSON(ctx, RequestOptions{
		PathOrURL: endpoint, Query: params, MediaUserToken: mediaUserToken,
	}, out)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
