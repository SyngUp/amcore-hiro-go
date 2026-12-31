package cdnhttp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultBadIPTTL is how long a CDN edge IP that failed a connection,
	// stalled, returned 5xx/408/429, or dropped a transfer mid-body is
	// deprioritized behind other resolved IPs for the same host.
	DefaultBadIPTTL = 2 * time.Minute

	defaultEdgeDialTimeout           = 30 * time.Second
	defaultEdgeTLSHandshakeTimeout   = 15 * time.Second
	defaultEdgeResponseHeaderTimeout = 30 * time.Second
	defaultEdgeMaxParallel           = 16
	defaultTLSSessionCacheSize       = 128
	maxHostPools                     = 32
	maxTrackedBadIPs                 = 64
)

var (
	// ErrTransferStalled is the context cancel cause when a media or segmented
	// response body stops producing bytes for longer than its stall timeout.
	// EdgeTransport treats it as a degraded CDN edge rather than a caller cancel.
	ErrTransferStalled = errors.New("cdnhttp: transfer stalled")

	// errCoverStalled is the cancel cause when an artwork response body stalls.
	errCoverStalled = errors.New("cdnhttp: cover transfer stalled")
	// errCoverAttemptTimeout is the cancel cause when a single cover attempt times out.
	errCoverAttemptTimeout = errors.New("cdnhttp: cover attempt timed out")
	// errCoverHedgeLost is the cancel cause for the losing side of a cover hedge race.
	errCoverHedgeLost = errors.New("cdnhttp: cover hedge lost")
)

// DefaultMediaCDNHosts returns Apple's default media CDN hostnames eligible for
// pinned edge IP pooling when [EdgeTransportOptions.PinnedHosts] is empty.
func DefaultMediaCDNHosts() []string {
	return []string{
		"aod.itunes.apple.com",
		"aod-ssl.itunes.apple.com",
		"audio.itunes.apple.com",
		"audio-ssl.itunes.apple.com",
		"mvod.itunes.apple.com",
	}
}

type hedgeDialContextKey struct{}

type peerIPContextKey struct{}

type hedgeDialHint struct {
	avoidIP string
}

func recordDialedIP(ctx context.Context, ip string) {
	ip = normalizeIPString(ip)
	if ip == "" || ctx == nil {
		return
	}
	if p, ok := ctx.Value(peerIPContextKey{}).(*atomic.Pointer[string]); ok && p != nil {
		p.Store(&ip)
	}
}

// WithHedgeDial marks ctx as a speculative hedge dial. [EdgeTransport] routes
// marked requests through its non-keep-alive hedge transport so hedges always
// open a fresh TCP connection without evicting healthy idle sockets, and
// deprioritizes avoidIP behind healthy same-family edge IPs.
func WithHedgeDial(ctx context.Context, avoidIP string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, hedgeDialContextKey{}, hedgeDialHint{
		avoidIP: normalizeIPString(avoidIP),
	})
}

func hedgeDialFromContext(ctx context.Context) (hedgeDialHint, bool) {
	if ctx == nil {
		return hedgeDialHint{}, false
	}
	hint, ok := ctx.Value(hedgeDialContextKey{}).(hedgeDialHint)
	return hint, ok
}

// EdgeTransportOptions configures [NewEdgeTransport].
type EdgeTransportOptions struct {
	// MaxParallel sizes the idle keep-alive connection pool (<= 0 defaults to 16).
	MaxParallel int
	// ProxyURL optionally returns a dynamic proxy URL string on each request.
	// Empty string falls back to http.ProxyFromEnvironment. Changing the value
	// evicts idle connections immediately.
	ProxyURL func() string
	// PinnedIPs optionally returns a dynamic pool of edge IP addresses to dial
	// round-robin for hosts in PinnedHosts while preserving original HTTP Host
	// and TLS SNI verification. Changing the returned pool clears tracked bad
	// IPs and evicts idle connections.
	PinnedIPs func() []netip.Addr
	// PinnedHosts lists hostnames eligible for PinnedIPs pinning. When empty,
	// defaults to [DefaultMediaCDNHosts] (aod/aod-ssl/audio/audio-ssl/mvod.itunes.apple.com).
	PinnedHosts []string
	// BadIPTTL controls how long a failed/stalled edge IP is deprioritized per
	// host (<= 0 defaults to 2m).
	BadIPTTL time.Duration
	// DialTimeout bounds TCP dials (<= 0 defaults to 30s).
	DialTimeout time.Duration
	// TLSHandshakeTimeout bounds TLS handshakes (<= 0 defaults to 15s).
	TLSHandshakeTimeout time.Duration
	// ResponseHeaderTimeout bounds waiting for response headers (<= 0 defaults to 30s).
	ResponseHeaderTimeout time.Duration
	// DisableHTTP2 forces HTTP/1.1 (disabling HTTP/2 multiplexing so concurrent
	// transfers and hedges avoid single-TCP head-of-line blocking). Defaults to
	// true when nil.
	DisableHTTP2 *bool
	// BaseTransport optionally supplies a base *http.Transport to clone.
	BaseTransport *http.Transport
	// DialContext optionally overrides the underlying TCP dialer.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// LookupIPAddr optionally overrides DNS IP resolution.
	LookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
}

// EdgeTransport wraps per-host HTTP/1.1 keep-alive *http.Transport pools
// together with a non-keep-alive hedge *http.Transport, per-host bad-IP
// deprioritization, dynamic proxy hot-switching, and optional pinned CDN edge
// IP pooling.
type EdgeTransport struct {
	transport          *http.Transport
	hedgeTransport     *http.Transport
	borrowed           http.RoundTripper
	baseProxy          func(*http.Request) (*url.URL, error)
	baseDial           func(ctx context.Context, network, addr string) (net.Conn, error)
	lookupIPAddr       func(ctx context.Context, host string) ([]net.IPAddr, error)
	proxyURL           func() string
	pinnedIPs          func() []netip.Addr
	pinnedHosts        map[string]struct{}
	enableSessionCache bool
	hasCustomTLSDialer bool
	tlsConfigTemplate  *tls.Config
	now                func() time.Time
	badIPTTL           time.Duration
	rrCounter          atomic.Uint64

	proxyMu  sync.Mutex
	inited   bool
	lastRaw  string
	parsed   *url.URL
	parseErr error

	mu            sync.Mutex
	routeGen      uint64
	sessionCache  tls.ClientSessionCache // immutable LRU for current routeGen (nil when disabled)
	hostPools     map[string]*hostPoolEntry
	hostPoolTick  uint64
	proxyPool     *http.Transport
	hedgePool     *http.Transport
	cover         *coverPool
	lastPinnedIPs []netip.Addr
	badIPs        map[string]time.Time // "host|ip" -> expiry
}

type hostPoolEntry struct {
	tr   *http.Transport
	used uint64
}

func closeTransports(retired []*http.Transport) {
	for _, tr := range retired {
		if tr != nil {
			tr.CloseIdleConnections()
		}
	}
}

// NewEdgeTransport constructs an [EdgeTransport] from opts. A wrapped
// http.DefaultTransport owns its dialing, timeouts and connection pool.
// Provide BaseTransport for custom routing or transport tuning in that case.
func NewEdgeTransport(opts EdgeTransportOptions) *EdgeTransport {
	maxPar := opts.MaxParallel
	if maxPar <= 0 {
		maxPar = defaultEdgeMaxParallel
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultEdgeDialTimeout
	}
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = defaultEdgeTLSHandshakeTimeout
	}
	headerTimeout := opts.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = defaultEdgeResponseHeaderTimeout
	}
	badIPTTL := opts.BadIPTTL
	if badIPTTL <= 0 {
		badIPTTL = DefaultBadIPTTL
	}
	disableH2 := true
	if opts.DisableHTTP2 != nil {
		disableH2 = *opts.DisableHTTP2
	}

	var transport *http.Transport
	if opts.BaseTransport != nil {
		transport = opts.BaseTransport.Clone()
	} else {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			et := &EdgeTransport{
				proxyURL: opts.ProxyURL, now: time.Now,
				badIPTTL: badIPTTL, badIPs: make(map[string]time.Time),
			}
			// Leave both transports unset if we cannot enforce the options.
			if opts.DialContext == nil && opts.LookupIPAddr == nil && opts.PinnedIPs == nil && opts.DisableHTTP2 == nil {
				et.borrowed = http.DefaultTransport
			}
			return et
		}
		transport = base.Clone()
		transport.TLSHandshakeTimeout = tlsTimeout
		transport.ResponseHeaderTimeout = headerTimeout
		transport.MaxIdleConns = max(128, maxPar*4)
		transport.MaxIdleConnsPerHost = max(32, maxPar*2)
		transport.IdleConnTimeout = 90 * time.Second
	}
	if opts.TLSHandshakeTimeout > 0 {
		transport.TLSHandshakeTimeout = opts.TLSHandshakeTimeout
	}
	if opts.ResponseHeaderTimeout > 0 {
		transport.ResponseHeaderTimeout = opts.ResponseHeaderTimeout
	}

	if disableH2 {
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		var tlsCfg *tls.Config
		if transport.TLSClientConfig != nil {
			tlsCfg = transport.TLSClientConfig.Clone()
		} else {
			tlsCfg = &tls.Config{}
		}
		tlsCfg.NextProtos = []string{"http/1.1"}
		transport.TLSClientConfig = tlsCfg
	}

	// Only inject default TLS session resumption when the caller has not opted
	// out, has not provided a custom ClientSessionCache, and does not rely on
	// VerifyPeerCertificate (which crypto/tls skips on resumed sessions).
	enableSessionCache := true
	if transport.TLSClientConfig != nil {
		cfg := transport.TLSClientConfig
		if cfg.SessionTicketsDisabled || cfg.ClientSessionCache != nil || cfg.VerifyPeerCertificate != nil {
			enableSessionCache = false
		}
	}
	hasCustomTLSDialer := transport.DialTLSContext != nil || transport.DialTLS != nil

	baseDial := opts.DialContext
	if baseDial == nil {
		if opts.BaseTransport != nil && opts.BaseTransport.DialContext != nil {
			baseDial = opts.BaseTransport.DialContext
		} else {
			dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
			baseDial = dialer.DialContext
		}
	}
	lookup := opts.LookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}

	hosts := opts.PinnedHosts
	if len(hosts) == 0 {
		hosts = DefaultMediaCDNHosts()
	}
	pinnedHosts := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		if ch := canonicalHost(h); ch != "" {
			pinnedHosts[ch] = struct{}{}
		}
	}

	var initialSessionCache tls.ClientSessionCache
	if enableSessionCache {
		initialSessionCache = tls.NewLRUClientSessionCache(defaultTLSSessionCacheSize)
	}

	et := &EdgeTransport{
		transport:          transport,
		baseProxy:          transport.Proxy,
		baseDial:           baseDial,
		lookupIPAddr:       lookup,
		proxyURL:           opts.ProxyURL,
		pinnedIPs:          opts.PinnedIPs,
		pinnedHosts:        pinnedHosts,
		enableSessionCache: enableSessionCache,
		hasCustomTLSDialer: hasCustomTLSDialer,
		now:                time.Now,
		badIPTTL:           badIPTTL,
		sessionCache:       initialSessionCache,
		hostPools:          make(map[string]*hostPoolEntry),
		badIPs:             make(map[string]time.Time),
	}
	et.lastPinnedIPs = et.currentPinnedIPs()
	transport.Proxy = et.proxyForRequest
	transport.DialContext = et.dialContext

	hedge := transport.Clone()
	if hedge.TLSClientConfig != nil {
		et.tlsConfigTemplate = hedge.TLSClientConfig.Clone()
	} else {
		et.tlsConfigTemplate = &tls.Config{}
	}
	hedge.DisableKeepAlives = true
	hedge.MaxIdleConns = 0
	hedge.MaxIdleConnsPerHost = 0
	hedge.Proxy = et.proxyForRequest
	hedge.DialContext = et.dialContext
	if enableSessionCache && !hasCustomTLSDialer {
		hedge.DialTLSContext = et.dialTLSContext
	}
	et.hedgeTransport = hedge

	return et
}

// Client returns an *http.Client using et as its Transport with no whole-request
// Client.Timeout (so large media transfers are bounded by transport and stall
// timers instead of a fixed body deadline).
func (et *EdgeTransport) Client() *http.Client {
	return &http.Client{Transport: et}
}

// HedgeTransport returns the non-keep-alive *http.Transport used for speculative
// hedge dials, or nil when borrowing a wrapped default transport.
func (et *EdgeTransport) HedgeTransport() *http.Transport {
	if et == nil {
		return nil
	}
	return et.hedgeTransport
}

// CloneTransport returns a cloned *http.Transport derived from et's primary
// transport (preserving proxy, dialer, and timeouts), or nil when et is
// borrowing an opaque host RoundTripper.
func (et *EdgeTransport) CloneTransport() *http.Transport {
	if et == nil || et.transport == nil {
		return nil
	}
	return et.transport.Clone()
}

// CloseIdleConnections evicts idle connections from all owned transports.
func (et *EdgeTransport) CloseIdleConnections() {
	if et == nil {
		return
	}
	et.closeDefaultIdle()
	et.mu.Lock()
	var retired []*http.Transport
	for _, e := range et.hostPools {
		retired = append(retired, e.tr)
	}
	if et.proxyPool != nil {
		retired = append(retired, et.proxyPool)
	}
	if et.hedgePool != nil {
		retired = append(retired, et.hedgePool)
	}
	if et.cover != nil {
		retired = append(retired, et.cover.remove("", "")...)
	}
	et.mu.Unlock()
	closeTransports(retired)
}

func (et *EdgeTransport) closeDefaultIdle() {
	if et.transport != nil {
		et.transport.CloseIdleConnections()
	}
	if et.hedgeTransport != nil {
		et.hedgeTransport.CloseIdleConnections()
	}
}

// MarkBadIP records ip as degraded for host for BadIPTTL. When newly degraded,
// idle keep-alive connections for that host's pool (and any matching per-IP
// cover pool) are evicted via http.Transport.CloseIdleConnections without
// disturbing healthy idle connections to other hosts or interrupting in-flight
// requests.
func (et *EdgeTransport) MarkBadIP(host, ip string) {
	et.markBadIP(host, ip, nil)
}

func (et *EdgeTransport) markBadIP(host, ip string, route *coverRoute) {
	if et == nil {
		return
	}
	host = canonicalHost(host)
	ip = normalizeIPString(ip)
	if host == "" || ip == "" {
		return
	}
	now := et.now()
	et.mu.Lock()
	if route != nil && route.generation != et.cover.generation {
		et.mu.Unlock()
		return
	}
	for k, exp := range et.badIPs {
		if !now.Before(exp) {
			delete(et.badIPs, k)
		}
	}
	if len(et.badIPs) >= maxTrackedBadIPs {
		clear(et.badIPs)
	}
	key := badIPKey(host, ip)
	exp, existed := et.badIPs[key]
	newlyDegraded := !existed || !now.Before(exp)
	et.badIPs[key] = now.Add(et.badIPTTL)
	retired := et.cover.remove(host, ip)
	var hostTr *http.Transport
	if newlyDegraded {
		if e := et.hostPools[host]; e != nil {
			hostTr = e.tr
		}
	}
	et.mu.Unlock()
	closeCoverPools(retired)
	if hostTr != nil {
		hostTr.CloseIdleConnections()
	}
}

// advanceRouteGenLocked rotates the TLS session cache generation and retires
// all generation-bound transport pools. Caller must hold et.mu and close the
// returned transports after releasing locks.
func (et *EdgeTransport) advanceRouteGenLocked() []*http.Transport {
	et.routeGen++
	if et.enableSessionCache {
		et.sessionCache = tls.NewLRUClientSessionCache(defaultTLSSessionCacheSize)
	}
	var retired []*http.Transport
	for k, e := range et.hostPools {
		delete(et.hostPools, k)
		retired = append(retired, e.tr)
	}
	if et.proxyPool != nil {
		retired = append(retired, et.proxyPool)
		et.proxyPool = nil
	}
	if et.hedgePool != nil {
		retired = append(retired, et.hedgePool)
		et.hedgePool = nil
	}
	if et.cover != nil {
		retired = append(retired, et.cover.reset()...)
	}
	return retired
}

func (et *EdgeTransport) attachSessionCacheLocked(tr *http.Transport) {
	if tr == nil || !et.enableSessionCache || et.sessionCache == nil {
		return
	}
	attachSessionCache(tr, et.sessionCache)
}

func attachSessionCache(tr *http.Transport, cache tls.ClientSessionCache) {
	if tr == nil || cache == nil {
		return
	}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	} else {
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	}
	tr.TLSClientConfig.ClientSessionCache = cache
}

func (et *EdgeTransport) hostPoolTransport(host string) *http.Transport {
	et.mu.Lock()
	if et.hostPools == nil {
		et.hostPools = make(map[string]*hostPoolEntry)
	}
	et.hostPoolTick++
	if e := et.hostPools[host]; e != nil {
		e.used = et.hostPoolTick
		et.mu.Unlock()
		return e.tr
	}
	var retired *http.Transport
	if len(et.hostPools) >= maxHostPools {
		var oldestKey string
		var oldestUsed uint64
		for k, e := range et.hostPools {
			if oldestKey == "" || e.used < oldestUsed {
				oldestKey = k
				oldestUsed = e.used
				retired = e.tr
			}
		}
		delete(et.hostPools, oldestKey)
	}
	tr := et.transport.Clone()
	if tr.MaxIdleConnsPerHost > 0 && (tr.MaxIdleConns == 0 || tr.MaxIdleConns > tr.MaxIdleConnsPerHost) {
		tr.MaxIdleConns = tr.MaxIdleConnsPerHost
	}
	et.attachSessionCacheLocked(tr)
	et.hostPools[host] = &hostPoolEntry{tr: tr, used: et.hostPoolTick}
	et.mu.Unlock()
	if retired != nil {
		retired.CloseIdleConnections()
	}
	return tr
}

func (et *EdgeTransport) proxyPoolTransport(routeGen uint64, cache tls.ClientSessionCache) *http.Transport {
	et.mu.Lock()
	if routeGen != et.routeGen {
		et.mu.Unlock()
		tr := et.transport.Clone()
		tr.DisableKeepAlives = true
		tr.MaxIdleConns = 0
		tr.MaxIdleConnsPerHost = 0
		attachSessionCache(tr, cache)
		return tr
	}
	if et.proxyPool == nil {
		tr := et.transport.Clone()
		et.attachSessionCacheLocked(tr)
		et.proxyPool = tr
	}
	tr := et.proxyPool
	et.mu.Unlock()
	return tr
}

func (et *EdgeTransport) hedgePoolTransport() *http.Transport {
	et.mu.Lock()
	if et.hedgePool == nil {
		tr := et.transport.Clone()
		tr.DisableKeepAlives = true
		tr.MaxIdleConns = 0
		tr.MaxIdleConnsPerHost = 0
		et.attachSessionCacheLocked(tr)
		et.hedgePool = tr
	}
	tr := et.hedgePool
	et.mu.Unlock()
	return tr
}

// dialTLSContext dials direct TLS connections for HedgeTransport while pinning
// each handshake to an immutable generation-scoped ClientSessionCache so an
// in-flight handshake from an old route can never populate a newer generation's
// cache.
func (et *EdgeTransport) dialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var activeProxy *url.URL
	if et.proxyURL != nil {
		activeProxy, _, _ = et.syncProxy()
	}
	rawConn, genCache, err := et.dialContextWithSessionCache(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	cfg := et.tlsConfigTemplate.Clone()
	if cfg.ServerName == "" {
		if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
			cfg.ServerName = host
		}
	}
	if ctxProxy, ok := ctx.Value(proxyContextKey{}).(*url.URL); ok && ctxProxy != nil {
		activeProxy = ctxProxy
	}
	if activeProxy != nil {
		// Never negotiate HTTP/2 with an HTTPS proxy or reuse target session tickets.
		cfg.NextProtos = nil
		cfg.ClientSessionCache = nil
	} else {
		cfg.ClientSessionCache = genCache
	}
	tlsConn := tls.Client(rawConn, cfg)
	hsCtx := ctx
	var cancel context.CancelFunc
	if d := et.transport.TLSHandshakeTimeout; d > 0 {
		hsCtx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	if err := tlsConn.HandshakeContext(hsCtx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// ClearBadIPs clears all tracked degraded edge IPs and evicts idle connections.
func (et *EdgeTransport) ClearBadIPs() {
	if et == nil {
		return
	}
	et.mu.Lock()
	clear(et.badIPs)
	var retired []*http.Transport
	for _, e := range et.hostPools {
		retired = append(retired, e.tr)
	}
	if et.proxyPool != nil {
		retired = append(retired, et.proxyPool)
	}
	if et.hedgePool != nil {
		retired = append(retired, et.hedgePool)
	}
	if et.cover != nil {
		retired = append(retired, et.cover.reset()...)
	}
	et.mu.Unlock()
	closeTransports(retired)
	et.closeDefaultIdle()
}

// IsBadIP reports whether ip is currently deprioritized for host.
func (et *EdgeTransport) IsBadIP(host, ip string) bool {
	if et == nil {
		return false
	}
	host = canonicalHost(host)
	ip = normalizeIPString(ip)
	if host == "" || ip == "" {
		return false
	}
	now := et.now()
	key := badIPKey(host, ip)
	et.mu.Lock()
	defer et.mu.Unlock()
	exp, ok := et.badIPs[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(et.badIPs, key)
		return false
	}
	return true
}

// RoundTrip implements [http.RoundTripper].
func (et *EdgeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	et.syncPinnedIPs()
	proxy, coverGen, routeGen, sessionCache, err := et.syncProxyState()
	if err != nil {
		return nil, err
	}
	if et.transport == nil {
		return roundTripBorrowed(et.borrowed, req, proxy)
	}
	ctx := req.Context()
	if et.cover != nil {
		if proxy == nil && et.baseProxy != nil {
			proxy, err = et.baseProxy(req)
			if err != nil {
				return nil, err
			}
		}
		a := coverAttemptFrom(ctx)
		_, manualHedge := hedgeDialFromContext(ctx)
		// An opaque TLS dialer owns the destination and certificate policy.
		customTLS := req.URL.Scheme == "https" && et.hasCustomTLSDialer
		if proxy == nil && !customTLS && (a != nil || !manualHedge) {
			return et.roundTripCover(req, coverGen, a)
		}
		if a != nil {
			a.disableRouting()
		}
	}
	if proxy != nil {
		ctx = context.WithValue(ctx, proxyContextKey{}, proxy)
	}
	host := canonicalHost(req.URL.Hostname())
	var peerIP atomic.Pointer[string]
	var logicalIP atomic.Pointer[string]
	var gotConn atomic.Bool
	ctx = context.WithValue(ctx, peerIPContextKey{}, &logicalIP)
	trace := &httptrace.ClientTrace{
		ConnectDone: func(_, addr string, _ error) {
			if !gotConn.Load() {
				if ip := remoteAddrIP(addr); ip != "" {
					peerIP.Store(&ip)
				}
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			gotConn.Store(true)
			if !info.Reused {
				if ip := loadAtomicString(&logicalIP); ip != "" {
					peerIP.Store(&ip)
					return
				}
			}
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				if ip := remoteAddrIP(info.Conn.RemoteAddr().String()); ip != "" {
					peerIP.Store(&ip)
				}
			}
		},
	}
	tracedReq := req.WithContext(httptrace.WithClientTrace(ctx, trace))
	var tr *http.Transport
	_, isHedge := hedgeDialFromContext(ctx)
	switch {
	case isHedge:
		tr = et.hedgePoolTransport()
	case proxy != nil:
		tr = et.proxyPoolTransport(routeGen, sessionCache)
	default:
		tr = et.hostPoolTransport(host)
	}
	resp, err := tr.RoundTrip(tracedReq)
	if err != nil {
		if proxy == nil && !isCallerCanceled(ctx) {
			var ip string
			if gotConn.Load() {
				ip = loadAtomicString(&peerIP)
			} else {
				ip = loadAtomicString(&logicalIP)
				if ip == "" {
					ip = loadAtomicString(&peerIP)
				}
			}
			if ip == "" {
				ip = failedDialIP(err)
			}
			et.MarkBadIP(host, ip)
		}
		return nil, sanitizeProxyErrorWithURL(err, proxy)
	}
	peer := loadAtomicString(&peerIP)
	if !gotConn.Load() && peer == "" {
		peer = loadAtomicString(&logicalIP)
	}
	degraded := proxy == nil && isEdgeDegradedStatus(resp.StatusCode)
	if degraded {
		et.MarkBadIP(host, peer)
	}
	if resp.Body == nil || proxy != nil {
		return resp, nil
	}
	var poolTr *http.Transport
	if !isHedge {
		poolTr = tr
	}
	resp.Body = &WatchingBody{
		ReadCloser: resp.Body,
		et:         et,
		host:       host,
		peerIP:     peer,
		reqCtx:     ctx,
		degraded:   degraded,
		poolTr:     poolTr,
	}
	return resp, nil
}

// WatchingBody wraps an HTTP response body returned by [EdgeTransport]. If a
// read fails or stalls (other than caller cancellation) or the response had a
// degraded status (5xx/408/429), it marks the edge IP bad and evicts idle
// keep-alive connections for that host's pool on Close.
type WatchingBody struct {
	io.ReadCloser
	et       *EdgeTransport
	host     string
	peerIP   string
	reqCtx   context.Context
	degraded bool
	reported atomic.Bool
	route    *coverRoute
	poolTr   *http.Transport
}

// PeerIP returns the remote IP address observed for this response's connection.
func (b *WatchingBody) PeerIP() string {
	if b == nil {
		return ""
	}
	return b.peerIP
}

// Read forwards to the underlying body and marks the edge IP bad on non-EOF
// errors that were not caused by caller cancellation.
func (b *WatchingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !b.reported.Load() {
		activeTimeout := errors.Is(context.Cause(b.reqCtx), errCoverAttemptTimeout) &&
			coverAttemptFrom(b.reqCtx).activelyStreaming(b.et.now(), 2*time.Second)
		if !activeTimeout && !isCallerCanceled(b.reqCtx) && b.reported.CompareAndSwap(false, true) {
			b.et.markBadIP(b.host, b.peerIP, b.route)
		}
	}
	return n, err
}

// Close closes the underlying body and evicts idle keep-alive connections for
// the response's host pool if this response encountered a degraded status or
// body error/stall.
func (b *WatchingBody) Close() error {
	err := b.ReadCloser.Close()
	if b.route == nil && (b.degraded || b.reported.Load()) && b.poolTr != nil {
		b.poolTr.CloseIdleConnections()
	}
	return err
}

func isEdgeDegradedStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

func (et *EdgeTransport) syncProxy() (*url.URL, uint64, error) {
	proxy, coverGen, _, _, err := et.syncProxyState()
	return proxy, coverGen, err
}

func (et *EdgeTransport) syncProxyState() (*url.URL, uint64, uint64, tls.ClientSessionCache, error) {
	var raw string
	if et.proxyURL != nil {
		raw = et.proxyURL()
	}
	et.proxyMu.Lock()
	changed := et.inited && raw != et.lastRaw
	if !et.inited || raw != et.lastRaw {
		et.parsed, et.parseErr = ParseProxyURL(raw)
		et.lastRaw = raw
		et.inited = true
	}
	parsed, parseErr := et.parsed, et.parseErr
	// Take route/cover generations together with the proxy decision so later
	// switches invalidate pool creation, TLS ticket reuse, and cover learning.
	et.mu.Lock()
	var retired []*http.Transport
	if changed {
		clear(et.badIPs)
		retired = et.advanceRouteGenLocked()
	}
	routeGen := et.routeGen
	sessionCache := et.sessionCache
	var coverGen uint64
	if et.cover != nil {
		coverGen = et.cover.generation
	}
	et.mu.Unlock()
	et.proxyMu.Unlock()
	closeTransports(retired)
	if changed {
		et.closeDefaultIdle()
	}
	return parsed, coverGen, routeGen, sessionCache, parseErr
}

func (et *EdgeTransport) proxyForRequest(req *http.Request) (*url.URL, error) {
	if req != nil {
		if proxy, ok := req.Context().Value(proxyContextKey{}).(*url.URL); ok && proxy != nil {
			return proxy, nil
		}
	}
	if et.proxyURL != nil {
		proxy, _, err := et.syncProxy()
		if err != nil {
			return nil, err
		}
		if proxy != nil {
			return proxy, nil
		}
	}
	if et.baseProxy != nil {
		return et.baseProxy(req)
	}
	return nil, nil
}

func (et *EdgeTransport) currentPinnedIPs() []netip.Addr {
	if et.pinnedIPs == nil {
		return nil
	}
	raw := et.pinnedIPs()
	if len(raw) == 0 {
		return nil
	}
	out := make([]netip.Addr, 0, len(raw))
	seen := make(map[netip.Addr]struct{}, len(raw))
	for _, a := range raw {
		if !a.IsValid() || a.IsUnspecified() || a.Zone() != "" {
			continue
		}
		a = a.Unmap()
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	return out
}

func (et *EdgeTransport) syncPinnedIPs() {
	if et.pinnedIPs == nil {
		return
	}
	cur := et.currentPinnedIPs()
	et.mu.Lock()
	var retired []*http.Transport
	changed := !slices.Equal(cur, et.lastPinnedIPs)
	if changed {
		et.lastPinnedIPs = cur
		clear(et.badIPs)
		retired = et.advanceRouteGenLocked()
	}
	et.mu.Unlock()
	closeTransports(retired)
	if changed {
		et.closeDefaultIdle()
	}
}

func (et *EdgeTransport) isPinnedHost(canonHost string) bool {
	_, ok := et.pinnedHosts[canonHost]
	return ok
}

func (et *EdgeTransport) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, _, err := et.dialContextWithSessionCache(ctx, network, addr)
	return conn, err
}

func (et *EdgeTransport) dialContextWithSessionCache(ctx context.Context, network, addr string) (net.Conn, tls.ClientSessionCache, error) {
	if proxy, ok := ctx.Value(proxyContextKey{}).(*url.URL); ok && proxy != nil {
		conn, err := et.baseDial(ctx, network, addr)
		return conn, nil, err
	}
	et.syncPinnedIPs()
	et.mu.Lock()
	pinned := slices.Clone(et.lastPinnedIPs)
	genCache := et.sessionCache
	et.mu.Unlock()

	host, port, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) != nil {
		conn, dialErr := et.baseDial(ctx, network, addr)
		return conn, genCache, dialErr
	}
	canonHost := canonicalHost(host)
	hint, isHedge := hedgeDialFromContext(ctx)

	if len(pinned) > 0 && et.isPinnedHost(canonHost) {
		addrs := make([]net.IPAddr, len(pinned))
		start := 0
		if len(pinned) > 1 {
			start = int((et.rrCounter.Add(1) - 1) % uint64(len(pinned)))
		}
		for i := range pinned {
			ip := pinned[(start+i)%len(pinned)]
			addrs[i] = net.IPAddr{IP: net.IP(ip.AsSlice())}
		}
		ordered := et.orderIPs(canonHost, network, addrs, hint.avoidIP, isHedge)
		if len(ordered) == 0 {
			return nil, nil, fmt.Errorf("cdnhttp: pinned edge IPs have no address matching network %s", network)
		}
		if !et.allBadIPs(canonHost, ordered) {
			// Dial the pinned edge IP directly; Go's http.Transport keeps the
			// original hostname from req.URL for both HTTP Host and TLS SNI.
			conn, dialErr := et.dialOrderedIPs(ctx, network, canonHost, port, ordered)
			if dialErr == nil || isCallerCanceled(ctx) {
				return conn, genCache, dialErr
			}
			slog.Warn("cdnhttp: all pinned edge IPs unreachable; falling back to DNS",
				"host", canonHost, "pinned_count", len(ordered), "err", dialErr)
		}
		// Escape hatch while all pinned IPs are marked bad: try DNS first so
		// stale static CDN entries do not brick transfers, falling back to
		// re-probing the pinned addresses only if DNS cannot resolve.
		dnsAddrs, dnsErr := et.lookupIPAddr(ctx, host)
		if dnsErr == nil && len(dnsAddrs) > 0 {
			if dnsOrdered := et.orderIPs(canonHost, network, dnsAddrs, hint.avoidIP, isHedge); len(dnsOrdered) > 0 {
				conn, dialErr := et.dialOrderedIPs(ctx, network, canonHost, port, dnsOrdered)
				return conn, genCache, dialErr
			}
		}
		conn, dialErr := et.dialOrderedIPs(ctx, network, canonHost, port, ordered)
		return conn, genCache, dialErr
	}

	if !isHedge && hint.avoidIP == "" && !et.hasBadIPForHost(canonHost) {
		conn, dialErr := et.baseDial(ctx, network, addr)
		if dialErr == nil && conn != nil && conn.RemoteAddr() != nil {
			if p, ok := ctx.Value(peerIPContextKey{}).(*atomic.Pointer[string]); ok && p != nil && p.Load() == nil {
				recordDialedIP(ctx, remoteAddrIP(conn.RemoteAddr().String()))
			}
		}
		return conn, genCache, dialErr
	}
	addrs, err := et.lookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		conn, dialErr := et.baseDial(ctx, network, addr)
		return conn, genCache, dialErr
	}
	ordered := et.orderIPs(canonHost, network, addrs, hint.avoidIP, isHedge)
	if len(ordered) == 0 {
		conn, dialErr := et.baseDial(ctx, network, addr)
		return conn, genCache, dialErr
	}
	conn, dialErr := et.dialOrderedIPs(ctx, network, canonHost, port, ordered)
	return conn, genCache, dialErr
}

func (et *EdgeTransport) dialOrderedIPs(ctx context.Context, network, canonHost, port string, ordered []net.IPAddr) (net.Conn, error) {
	var lastErr error
	for _, ipAddr := range ordered {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		target := net.JoinHostPort(ipAddr.String(), port)
		ipStr := normalizeIPString(ipAddr.IP.String())
		recordDialedIP(ctx, ipStr)
		conn, dialErr := et.baseDial(ctx, network, target)
		if dialErr == nil {
			return conn, nil
		}
		if !isCallerCanceled(ctx) {
			et.MarkBadIP(canonHost, ipStr)
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func (et *EdgeTransport) allBadIPs(host string, addrs []net.IPAddr) bool {
	if len(addrs) == 0 {
		return false
	}
	now := et.now()
	et.mu.Lock()
	defer et.mu.Unlock()
	for _, a := range addrs {
		if !now.Before(et.badIPs[badIPKey(host, a.IP.String())]) {
			return false
		}
	}
	return true
}

func (et *EdgeTransport) hasBadIPForHost(host string) bool {
	now := et.now()
	prefix := host + "|"
	et.mu.Lock()
	defer et.mu.Unlock()
	for k, exp := range et.badIPs {
		if !now.Before(exp) {
			delete(et.badIPs, k)
			continue
		}
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (et *EdgeTransport) orderIPs(host, network string, addrs []net.IPAddr, avoidIP string, rotateIfNoAvoid bool) []net.IPAddr {
	now := et.now()
	avoidIP = normalizeIPString(avoidIP)
	avoidParsed := net.ParseIP(avoidIP)
	hasAvoidFamily := avoidParsed != nil
	avoidIsV4 := hasAvoidFamily && avoidParsed.To4() != nil

	et.mu.Lock()
	var preferred, avoided, otherFamily, degraded []net.IPAddr
	for _, a := range addrs {
		if !ipMatchesNetwork(network, a.IP) {
			continue
		}
		ipStr := normalizeIPString(a.IP.String())
		key := badIPKey(host, ipStr)
		if exp, bad := et.badIPs[key]; bad && now.Before(exp) {
			degraded = append(degraded, a)
			continue
		}
		if avoidIP == "" {
			preferred = append(preferred, a)
			continue
		}
		if ipStr == avoidIP {
			avoided = append(avoided, a)
			continue
		}
		// Keep healthy same-family alternatives ahead of avoidIP, and keep
		// avoidIP ahead of an untested other IP family so a hedge never blocks
		// on a blackholed IPv6 route when IPv4 only resolved one address.
		if !hasAvoidFamily || (a.IP.To4() != nil) == avoidIsV4 {
			preferred = append(preferred, a)
		} else {
			otherFamily = append(otherFamily, a)
		}
	}
	et.mu.Unlock()

	// If a speculative hedge fires while the primary is still stuck in TCP/TLS
	// connect (before GotConn reported its peer IP), rotate preferred IPs so
	// the hedge tries a different edge first instead of duplicating addrs[0].
	if rotateIfNoAvoid && avoidIP == "" && len(preferred) > 1 {
		preferred = append(preferred[1:], preferred[0])
	}

	out := make([]net.IPAddr, 0, len(preferred)+len(avoided)+len(otherFamily)+len(degraded))
	out = append(out, preferred...)
	out = append(out, avoided...)
	out = append(out, otherFamily...)
	out = append(out, degraded...)
	return out
}

// isCallerCanceled reports whether ctx ended due to caller cancellation or
// losing a hedge race rather than a stall/attempt-timeout watchdog. Stalled
// edges should be deprioritized; caller cancellations and hedge losers should
// not penalize a healthy edge IP.
func isCallerCanceled(ctx context.Context) bool {
	if ctx == nil || ctx.Err() == nil {
		return false
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, ErrTransferStalled) ||
		errors.Is(cause, errCoverStalled) ||
		errors.Is(cause, errCoverAttemptTimeout) {
		return false
	}
	return true
}

func failedDialIP(err error) string {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Addr != nil {
		return remoteAddrIP(opErr.Addr.String())
	}
	return ""
}

func canonicalHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func normalizeIPString(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return ""
	}
	if parsed := net.ParseIP(ip); parsed != nil {
		return parsed.String()
	}
	return ip
}

func badIPKey(host, ip string) string {
	return host + "|" + normalizeIPString(ip)
}

func remoteAddrIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if parsed := net.ParseIP(host); parsed != nil {
		return parsed.String()
	}
	return host
}

func ipMatchesNetwork(network string, ip net.IP) bool {
	switch network {
	case "tcp4":
		return ip.To4() != nil
	case "tcp6":
		return ip.To4() == nil
	default:
		return true
	}
}

func loadAtomicString(p *atomic.Pointer[string]) string {
	if s := p.Load(); s != nil {
		return *s
	}
	return ""
}
