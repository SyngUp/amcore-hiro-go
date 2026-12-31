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

// EdgeTransport wraps an HTTP/1.1 keep-alive *http.Transport together with a
// non-keep-alive hedge *http.Transport, per-host bad-IP deprioritization,
// dynamic proxy hot-switching, and optional pinned CDN edge IP pooling.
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
	sessionCache       *resettableSessionCache
	hasCustomTLSDialer bool
	now                func() time.Time
	badIPTTL           time.Duration
	rrCounter          atomic.Uint64

	proxyMu  sync.Mutex
	inited   bool
	lastRaw  string
	parsed   *url.URL
	parseErr error

	mu            sync.Mutex
	cover         *coverPool
	lastPinnedIPs []netip.Addr
	badIPs        map[string]time.Time // "host|ip" -> expiry
	conns         map[string]map[*trackedEdgeConn]struct{}
}

// resettableSessionCache wraps an LRU tls.ClientSessionCache so proxy or
// pinned-IP pool switches can atomically discard prior session tickets across
// all transports cloned from the same EdgeTransport.
type resettableSessionCache struct {
	capacity int
	inner    atomic.Pointer[tls.ClientSessionCache]
}

func newResettableSessionCache(capacity int) *resettableSessionCache {
	c := &resettableSessionCache{capacity: capacity}
	c.Reset()
	return c
}

func (c *resettableSessionCache) Reset() {
	if c == nil {
		return
	}
	cache := tls.NewLRUClientSessionCache(c.capacity)
	c.inner.Store(&cache)
}

func (c *resettableSessionCache) Get(sessionKey string) (*tls.ClientSessionState, bool) {
	if c == nil {
		return nil, false
	}
	if p := c.inner.Load(); p != nil {
		return (*p).Get(sessionKey)
	}
	return nil, false
}

func (c *resettableSessionCache) Put(sessionKey string, cs *tls.ClientSessionState) {
	if c == nil {
		return
	}
	if p := c.inner.Load(); p != nil {
		(*p).Put(sessionKey, cs)
	}
}

// trackedEdgeConn wraps a direct keep-alive net.Conn owned by EdgeTransport's
// primary transport so MarkBadIP can evict only idle/returning sockets for the
// degraded (host, ip) pair without closing healthy idle connections.
//
// Lock discipline: never hold et.mu while acquiring tc.mu or calling tc.Close,
// and never hold tc.mu while acquiring et.mu or calling tc.Close.
type trackedEdgeConn struct {
	net.Conn
	et  *EdgeTransport
	key string
	ip  string

	mu      sync.Mutex
	idle    bool
	tainted bool
	h2      bool
	closed  bool
}

func (tc *trackedEdgeConn) Close() error {
	tc.mu.Lock()
	if tc.closed {
		tc.mu.Unlock()
		return nil
	}
	tc.closed = true
	tc.idle = false
	tc.mu.Unlock()

	tc.et.untrackConn(tc)
	return tc.Conn.Close()
}

func unwrapTrackedEdgeConn(c net.Conn) (*trackedEdgeConn, bool) {
	isH2 := false
	for c != nil {
		if tc, ok := c.(*trackedEdgeConn); ok {
			return tc, isH2
		}
		if tlsConn, ok := c.(*tls.Conn); ok {
			if tlsConn.ConnectionState().NegotiatedProtocol == "h2" {
				isH2 = true
			}
			c = tlsConn.NetConn()
			continue
		}
		if unwrapper, ok := c.(interface{ NetConn() net.Conn }); ok {
			c = unwrapper.NetConn()
			continue
		}
		break
	}
	return nil, isH2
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
	}
	var tlsCfg *tls.Config
	if transport.TLSClientConfig != nil {
		tlsCfg = transport.TLSClientConfig.Clone()
	} else {
		tlsCfg = &tls.Config{}
	}
	if disableH2 {
		tlsCfg.NextProtos = []string{"http/1.1"}
	}
	var sessionCache *resettableSessionCache
	if !tlsCfg.SessionTicketsDisabled && tlsCfg.ClientSessionCache == nil {
		sessionCache = newResettableSessionCache(defaultTLSSessionCacheSize)
		tlsCfg.ClientSessionCache = sessionCache
	}
	transport.TLSClientConfig = tlsCfg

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

	et := &EdgeTransport{
		transport:          transport,
		baseProxy:          transport.Proxy,
		baseDial:           baseDial,
		lookupIPAddr:       lookup,
		proxyURL:           opts.ProxyURL,
		pinnedIPs:          opts.PinnedIPs,
		pinnedHosts:        pinnedHosts,
		sessionCache:       sessionCache,
		hasCustomTLSDialer: transport.DialTLSContext != nil || transport.DialTLS != nil,
		now:                time.Now,
		badIPTTL:           badIPTTL,
		badIPs:             make(map[string]time.Time),
	}
	et.lastPinnedIPs = et.currentPinnedIPs()
	transport.Proxy = et.proxyForRequest
	transport.DialContext = et.dialContext

	hedge := transport.Clone()
	hedge.DisableKeepAlives = true
	hedge.MaxIdleConns = 0
	hedge.MaxIdleConnsPerHost = 0
	hedge.Proxy = et.proxyForRequest
	hedge.DialContext = et.dialContext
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
	if et.cover != nil {
		et.mu.Lock()
		retired := et.cover.remove("", "")
		et.mu.Unlock()
		closeCoverPools(retired)
	}
}

func (et *EdgeTransport) closeDefaultIdle() {
	if et.transport != nil {
		et.transport.CloseIdleConnections()
	}
	if et.hedgeTransport != nil {
		et.hedgeTransport.CloseIdleConnections()
	}
}

// MarkBadIP records ip as degraded for host for BadIPTTL. Idle keep-alive
// connections to that (host, ip) pair are evicted without disturbing healthy
// idle connections to sibling edge IPs or other hosts.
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
	var tracked []*trackedEdgeConn
	if set := et.conns[key]; len(set) > 0 {
		tracked = make([]*trackedEdgeConn, 0, len(set))
		for tc := range set {
			tracked = append(tracked, tc)
		}
	}
	et.mu.Unlock()
	closeCoverPools(retired)
	hasH2 := false
	for _, tc := range tracked {
		tc.mu.Lock()
		tc.tainted = true
		if tc.h2 {
			hasH2 = true
		}
		shouldClose := tc.idle && !tc.h2 && !tc.closed
		tc.mu.Unlock()
		if shouldClose {
			_ = tc.Close()
		}
	}
	if newlyDegraded && et.transport != nil && (hasH2 || et.hasCustomTLSDialer) {
		et.transport.CloseIdleConnections()
	}
}

func (et *EdgeTransport) resetSessionCache() {
	if et != nil && et.sessionCache != nil {
		et.sessionCache.Reset()
	}
}

func (et *EdgeTransport) trackConn(ctx context.Context, canonHost, ip string, conn net.Conn) net.Conn {
	if conn == nil || canonHost == "" || ip == "" || ctx == nil {
		return conn
	}
	// Only track keep-alive connections opened on behalf of EdgeTransport.RoundTrip
	// (not hedgeTransport, which disables keep-alives, and not external CloneTransport
	// callers that do not run EdgeTransport's httptrace hooks).
	if _, isHedge := hedgeDialFromContext(ctx); isHedge {
		return conn
	}
	if _, fromRT := ctx.Value(peerIPContextKey{}).(*atomic.Pointer[string]); !fromRT {
		return conn
	}
	key := badIPKey(canonHost, ip)
	tc := &trackedEdgeConn{
		Conn: conn,
		et:   et,
		key:  key,
		ip:   ip,
	}
	now := et.now()
	et.mu.Lock()
	if exp, bad := et.badIPs[key]; bad && now.Before(exp) {
		tc.tainted = true
	}
	if et.conns == nil {
		et.conns = make(map[string]map[*trackedEdgeConn]struct{})
	}
	set := et.conns[key]
	if set == nil {
		set = make(map[*trackedEdgeConn]struct{})
		et.conns[key] = set
	}
	set[tc] = struct{}{}
	et.mu.Unlock()
	return tc
}

func (et *EdgeTransport) untrackConn(tc *trackedEdgeConn) {
	if et == nil || tc == nil {
		return
	}
	et.mu.Lock()
	if set := et.conns[tc.key]; set != nil {
		delete(set, tc)
		if len(set) == 0 {
			delete(et.conns, tc.key)
		}
	}
	et.mu.Unlock()
}

// ClearBadIPs clears all tracked degraded edge IPs and evicts idle connections.
func (et *EdgeTransport) ClearBadIPs() {
	if et == nil {
		return
	}
	et.mu.Lock()
	clear(et.badIPs)
	retired := et.cover.reset()
	et.mu.Unlock()
	closeCoverPools(retired)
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
	proxy, gen, err := et.syncProxy()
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
		customTLS := req.URL.Scheme == "https" && (et.transport.DialTLSContext != nil || et.transport.DialTLS != nil)
		if proxy == nil && !customTLS && (a != nil || !manualHedge) {
			return et.roundTripCover(req, gen, a)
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
	var activeConn atomic.Pointer[trackedEdgeConn]
	var gotConn atomic.Bool
	reqRetryable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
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
			tc, isH2 := unwrapTrackedEdgeConn(info.Conn)
			if tc != nil {
				tc.mu.Lock()
				if isH2 {
					tc.h2 = true
				}
				tc.idle = false
				reject := tc.tainted && !tc.h2 && info.Reused && reqRetryable
				tc.mu.Unlock()
				if reject {
					// Closing before any request bytes are written makes net/http's
					// Transport treat the failure as nothingWrittenError and retry
					// cleanly on a fresh dial to a healthy edge IP.
					activeConn.Store(nil)
					gotConn.Store(false)
					_ = tc.Close()
					return
				}
				activeConn.Store(tc)
			} else {
				activeConn.Store(nil)
			}
			gotConn.Store(true)
			if tc != nil && tc.ip != "" {
				ip := tc.ip
				peerIP.Store(&ip)
			} else if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				if ip := remoteAddrIP(info.Conn.RemoteAddr().String()); ip != "" {
					peerIP.Store(&ip)
				}
			}
		},
		PutIdleConn: func(err error) {
			if err != nil {
				return
			}
			if tc := activeConn.Load(); tc != nil {
				tc.mu.Lock()
				tc.idle = true
				shouldClose := tc.tainted && !tc.h2 && !tc.closed
				tc.mu.Unlock()
				if shouldClose {
					_ = tc.Close()
				}
			}
		},
	}
	tracedReq := req.WithContext(httptrace.WithClientTrace(ctx, trace))
	tr := et.transport
	if _, isHedge := hedgeDialFromContext(ctx); isHedge && et.hedgeTransport != nil {
		tr = et.hedgeTransport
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
	resp.Body = &WatchingBody{
		ReadCloser: resp.Body,
		et:         et,
		host:       host,
		peerIP:     peer,
		reqCtx:     ctx,
		degraded:   degraded,
		conn:       activeConn.Load(),
	}
	return resp, nil
}

// WatchingBody wraps an HTTP response body returned by [EdgeTransport]. If a
// read fails or stalls (other than caller cancellation) or the response had a
// degraded status (5xx/408/429), it marks the edge IP bad and evicts that
// degraded connection on Close without disturbing healthy idle sockets.
type WatchingBody struct {
	io.ReadCloser
	et       *EdgeTransport
	host     string
	peerIP   string
	reqCtx   context.Context
	degraded bool
	reported atomic.Bool
	route    *coverRoute
	conn     *trackedEdgeConn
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

// Close closes the underlying body and evicts the degraded connection if this
// response encountered a degraded status or body error/stall.
func (b *WatchingBody) Close() error {
	err := b.ReadCloser.Close()
	if b.route == nil && (b.degraded || b.reported.Load()) && b.et != nil {
		if b.conn != nil {
			b.conn.mu.Lock()
			b.conn.tainted = true
			hasH2 := b.conn.h2
			shouldClose := b.conn.idle && !b.conn.h2 && !b.conn.closed
			b.conn.mu.Unlock()
			if shouldClose {
				_ = b.conn.Close()
			} else if hasH2 && b.et.transport != nil {
				b.et.transport.CloseIdleConnections()
			}
		} else if b.et.transport != nil && b.et.hasCustomTLSDialer {
			b.et.transport.CloseIdleConnections()
		}
	}
	return err
}

func isEdgeDegradedStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

func (et *EdgeTransport) syncProxy() (*url.URL, uint64, error) {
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
	// Take the generation together with the proxy decision. Later switches
	// invalidate both pool creation and learning from this request.
	var gen uint64
	var retired []*http.Transport
	if et.cover != nil {
		et.mu.Lock()
		if changed {
			clear(et.badIPs)
			retired = et.cover.reset()
		}
		gen = et.cover.generation
		et.mu.Unlock()
	}
	et.proxyMu.Unlock()
	closeCoverPools(retired)
	if changed {
		et.resetSessionCache()
		et.closeDefaultIdle()
	}
	return parsed, gen, parseErr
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
		retired = et.cover.reset()
	}
	et.mu.Unlock()
	closeCoverPools(retired)
	if changed {
		et.resetSessionCache()
		if et.transport != nil {
			et.transport.CloseIdleConnections()
		}
	}
}

func (et *EdgeTransport) isPinnedHost(canonHost string) bool {
	_, ok := et.pinnedHosts[canonHost]
	return ok
}

func (et *EdgeTransport) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if proxy, ok := ctx.Value(proxyContextKey{}).(*url.URL); ok && proxy != nil {
		return et.baseDial(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) != nil {
		conn, dialErr := et.baseDial(ctx, network, addr)
		if dialErr == nil && conn != nil && err == nil {
			return et.trackConn(ctx, canonicalHost(host), normalizeIPString(host), conn), nil
		}
		return conn, dialErr
	}
	canonHost := canonicalHost(host)
	hint, isHedge := hedgeDialFromContext(ctx)

	if pinned := et.currentPinnedIPs(); len(pinned) > 0 && et.isPinnedHost(canonHost) {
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
			return nil, fmt.Errorf("cdnhttp: pinned edge IPs have no address matching network %s", network)
		}
		if !et.allBadIPs(canonHost, ordered) {
			// Dial the pinned edge IP directly; Go's http.Transport keeps the
			// original hostname from req.URL for both HTTP Host and TLS SNI.
			conn, dialErr := et.dialOrderedIPs(ctx, network, canonHost, port, ordered)
			if dialErr == nil || isCallerCanceled(ctx) {
				return conn, dialErr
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
				return et.dialOrderedIPs(ctx, network, canonHost, port, dnsOrdered)
			}
		}
		return et.dialOrderedIPs(ctx, network, canonHost, port, ordered)
	}

	if !isHedge && hint.avoidIP == "" && !et.hasBadIPForHost(canonHost) {
		conn, dialErr := et.baseDial(ctx, network, addr)
		if dialErr == nil && conn != nil {
			var ip string
			if conn.RemoteAddr() != nil {
				ip = remoteAddrIP(conn.RemoteAddr().String())
				if p, ok := ctx.Value(peerIPContextKey{}).(*atomic.Pointer[string]); ok && p != nil && p.Load() == nil {
					recordDialedIP(ctx, ip)
				}
			}
			return et.trackConn(ctx, canonHost, ip, conn), nil
		}
		return conn, dialErr
	}
	addrs, err := et.lookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		conn, dialErr := et.baseDial(ctx, network, addr)
		if dialErr == nil && conn != nil && conn.RemoteAddr() != nil {
			return et.trackConn(ctx, canonHost, remoteAddrIP(conn.RemoteAddr().String()), conn), nil
		}
		return conn, dialErr
	}
	ordered := et.orderIPs(canonHost, network, addrs, hint.avoidIP, isHedge)
	if len(ordered) == 0 {
		conn, dialErr := et.baseDial(ctx, network, addr)
		if dialErr == nil && conn != nil && conn.RemoteAddr() != nil {
			return et.trackConn(ctx, canonHost, remoteAddrIP(conn.RemoteAddr().String()), conn), nil
		}
		return conn, dialErr
	}
	return et.dialOrderedIPs(ctx, network, canonHost, port, ordered)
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
			return et.trackConn(ctx, canonHost, ipStr, conn), nil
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
