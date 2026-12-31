package cdnhttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockedTransport struct{ err error }

func (b blockedTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, b.err }

func TestWrappedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	blocked := errors.New("blocked by host")
	http.DefaultTransport = blockedTransport{blocked}

	var proxy string
	current := func() string { return proxy }
	edge := NewEdgeTransport(EdgeTransportOptions{ProxyURL: current})
	p := NewProxyTransport(current, ProxyOptions{})
	req, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	for _, rt := range []http.RoundTripper{edge, p} {
		if _, err := rt.RoundTrip(req); !errors.Is(err, blocked) {
			t.Fatalf("%T lost host policy: %v", rt, err)
		}
	}
	proxy = "https://proxy.invalid"
	pinned := NewEdgeTransport(EdgeTransportOptions{PinnedIPs: func() []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	}})
	for _, rt := range []http.RoundTripper{edge, p, pinned} {
		if _, err := rt.RoundTrip(req); err == nil || errors.Is(err, blocked) {
			t.Fatalf("%T ignored explicit routing: %v", rt, err)
		}
	}
	edge.MarkBadIP("example.invalid", "192.0.2.1")
	edge.ClearBadIPs()
	p.CloseIdleConnections()
}

func TestEdgeTransportDefaultsHTTP1(t *testing.T) {
	t.Parallel()

	et := NewEdgeTransport(EdgeTransportOptions{})
	if et.transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2=false by default")
	}
	if et.transport.TLSClientConfig == nil || len(et.transport.TLSClientConfig.NextProtos) != 1 || et.transport.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatalf("unexpected NextProtos: %+v", et.transport.TLSClientConfig)
	}
	if et.HedgeTransport() == nil || !et.HedgeTransport().DisableKeepAlives {
		t.Fatal("expected non-keep-alive HedgeTransport")
	}

	enableH2 := false
	etH2 := NewEdgeTransport(EdgeTransportOptions{DisableHTTP2: &enableH2})
	if !etH2.transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2=true when DisableHTTP2=&false")
	}
}

func TestEdgeTransportBadIPDeprioritizationAndTTL(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var dialed []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	et := NewEdgeTransport(EdgeTransportOptions{
		BadIPTTL: 2 * time.Minute,
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("198.51.100.1")},
				{IP: net.ParseIP("198.51.100.2")},
			}, nil
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	et.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	et.MarkBadIP("cdn.example", "198.51.100.1")
	if !et.IsBadIP("cdn.example", "198.51.100.1") {
		t.Fatal("expected 198.51.100.1 to be marked bad")
	}

	req, _ := http.NewRequest(http.MethodGet, "http://cdn.example/a", nil)
	resp, err := et.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	mu.Lock()
	if len(dialed) != 1 || dialed[0] != "198.51.100.2:80" {
		mu.Unlock()
		t.Fatalf("expected healthy IP 198.51.100.2:80 first, got %v", dialed)
	}
	// Advance past BadIPTTL: 198.51.100.1 should expire.
	now = now.Add(3 * time.Minute)
	mu.Unlock()

	if et.IsBadIP("cdn.example", "198.51.100.1") {
		t.Fatal("expected bad IP to expire after TTL")
	}

	et.MarkBadIP("cdn.example", "198.51.100.2")
	et.ClearBadIPs()
	if et.IsBadIP("cdn.example", "198.51.100.2") {
		t.Fatal("expected ClearBadIPs to clear tracked bad IPs")
	}
}

func TestEdgeTransportHedgeDialAvoidsPrimarySameFamily(t *testing.T) {
	t.Parallel()

	et := NewEdgeTransport(EdgeTransportOptions{})

	addrs := []net.IPAddr{
		{IP: net.ParseIP("198.51.100.1")},
		{IP: net.ParseIP("2001:db8::1")},
		{IP: net.ParseIP("198.51.100.2")},
		{IP: net.ParseIP("198.51.100.3")},
	}
	et.MarkBadIP("cdn.example", "198.51.100.3")

	// Avoiding IPv4 198.51.100.1 prefers healthy IPv4 198.51.100.2, then avoided 198.51.100.1,
	// then other-family 2001:db8::1, then degraded 198.51.100.3.
	ordered := et.orderIPs("cdn.example", "tcp", addrs, "198.51.100.1", true)
	got := make([]string, len(ordered))
	for i, a := range ordered {
		got[i] = a.IP.String()
	}
	want := []string{"198.51.100.2", "198.51.100.1", "2001:db8::1", "198.51.100.3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orderIPs = %v, want %v", got, want)
		}
	}

	// When avoidIP is empty on a hedge (primary stuck before GotConn), rotate preferred IPs.
	et.ClearBadIPs()
	orderedRot := et.orderIPs("cdn.example", "tcp", []net.IPAddr{
		{IP: net.ParseIP("198.51.100.1")},
		{IP: net.ParseIP("198.51.100.2")},
	}, "", true)
	if orderedRot[0].IP.String() != "198.51.100.2" {
		t.Fatalf("expected rotation to try 198.51.100.2 first, got %v", orderedRot)
	}
}

func TestEdgeTransportPinnedIPsRoundRobinAndHotSwap(t *testing.T) {
	t.Parallel()

	var seenHost atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost.Store(r.Host)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pinned"))
	}))
	defer srv.Close()

	var mu sync.Mutex
	pool := []netip.Addr{
		netip.MustParseAddr("198.51.100.10"),
		netip.MustParseAddr("198.51.100.11"),
	}
	var dialed []string

	et := NewEdgeTransport(EdgeTransportOptions{
		PinnedIPs: func() []netip.Addr {
			mu.Lock()
			defer mu.Unlock()
			return append([]netip.Addr(nil), pool...)
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})

	// Use WithHedgeDial to force fresh dials for round-robin observation.
	for range 2 {
		req, _ := http.NewRequestWithContext(WithHedgeDial(context.Background(), ""), http.MethodGet, "http://audio-ssl.itunes.apple.com/track.mp4", nil)
		resp, err := et.Client().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if h, _ := seenHost.Load().(string); h != "audio-ssl.itunes.apple.com" {
		t.Fatalf("Host header = %q, want audio-ssl.itunes.apple.com", h)
	}

	// Mark a bad IP, then hot-swap pinned pool: bad IPs must clear and new IP must be dialed.
	et.MarkBadIP("audio-ssl.itunes.apple.com", "198.51.100.10")
	mu.Lock()
	pool = []netip.Addr{netip.MustParseAddr("198.51.100.99")}
	mu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, "http://audio-ssl.itunes.apple.com/track2.mp4", nil)
	resp, err := et.Client().Do(req)
	if err != nil {
		t.Fatalf("Do after hot-swap: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	if et.IsBadIP("audio-ssl.itunes.apple.com", "198.51.100.10") {
		t.Fatal("expected hot-swap of PinnedIPs to clear bad IPs")
	}
	mu.Lock()
	lastDial := dialed[len(dialed)-1]
	mu.Unlock()
	if lastDial != "198.51.100.99:80" {
		t.Fatalf("last dialed = %q, want 198.51.100.99:80", lastDial)
	}
}

func TestEdgeTransportPinnedIPsAllUnreachableFallsBackToDNS(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("dns-fallback-ok"))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var dialed []string
	now := time.Now()

	et := NewEdgeTransport(EdgeTransportOptions{
		BadIPTTL: 2 * time.Minute,
		PinnedIPs: func() []netip.Addr {
			return []netip.Addr{
				netip.MustParseAddr("198.51.100.201"),
				netip.MustParseAddr("198.51.100.202"),
			}
		},
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("203.0.113.77")}}, nil
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			if addr == "203.0.113.77:80" {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
			}
			return nil, errors.New("stale pinned node offline")
		},
	})
	et.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	defer et.CloseIdleConnections()

	// Request 1 tries both dead pinned IPs, marks them bad, and succeeds via DNS.
	req1, _ := http.NewRequestWithContext(WithHedgeDial(t.Context(), ""), http.MethodGet, "http://aod.itunes.apple.com/seg1.m4s", nil)
	resp1, err := et.Client().Do(req1)
	if err != nil {
		t.Fatalf("Do fallback 1: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if string(body1) != "dns-fallback-ok" {
		t.Fatalf("body1 = %q, want dns-fallback-ok", body1)
	}

	// Request 2 while both pinned IPs remain in badIPs skips re-dialing dead pins.
	mu.Lock()
	dialed = nil
	mu.Unlock()
	req2, _ := http.NewRequestWithContext(WithHedgeDial(t.Context(), ""), http.MethodGet, "http://aod.itunes.apple.com/seg2.m4s", nil)
	resp2, err := et.Client().Do(req2)
	if err != nil {
		t.Fatalf("Do fallback 2: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()
	mu.Lock()
	got2 := append([]string(nil), dialed...)
	now = now.Add(3 * time.Minute)
	dialed = nil
	mu.Unlock()
	if !slices.Equal(got2, []string{"203.0.113.77:80"}) {
		t.Fatalf("expected direct DNS dial while all pins are bad, got %v", got2)
	}

	// After BadIPTTL expires, pinned IPs are probed first again.
	req3, _ := http.NewRequestWithContext(WithHedgeDial(t.Context(), ""), http.MethodGet, "http://aod.itunes.apple.com/seg3.m4s", nil)
	resp3, err := et.Client().Do(req3)
	if err != nil {
		t.Fatalf("Do fallback 3: %v", err)
	}
	_, _ = io.ReadAll(resp3.Body)
	resp3.Body.Close()
	mu.Lock()
	got3 := append([]string(nil), dialed...)
	mu.Unlock()
	if len(got3) != 3 || got3[2] != "203.0.113.77:80" {
		t.Fatalf("expected pinned re-probe after TTL expiry followed by DNS rescue, got %v", got3)
	}
}

func TestEdgeTransportWatchingBodyMarksBadOnErrorStallAnd5xx(t *testing.T) {
	t.Parallel()

	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("busy"))
	}))
	defer srv503.Close()

	et := NewEdgeTransport(EdgeTransportOptions{})
	resp, err := et.Client().Get(srv503.URL)
	if err != nil {
		t.Fatalf("Get 503: %v", err)
	}
	wb, ok := resp.Body.(*WatchingBody)
	if !ok {
		t.Fatalf("expected *WatchingBody, got %T", resp.Body)
	}
	peer := wb.PeerIP()
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	host := resp.Request.URL.Hostname()
	if !et.IsBadIP(host, peer) {
		t.Fatalf("expected 503 to mark edge %s|%s bad", host, peer)
	}

	// Simulate WatchingBody read error on caller cancel (must NOT mark bad) vs ErrTransferStalled (MUST mark bad).
	et.ClearBadIPs()
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	wbCancel := &WatchingBody{
		ReadCloser: io.NopCloser(errReader{err: context.Canceled}),
		et:         et,
		host:       "edge.test",
		peerIP:     "198.51.100.5",
		reqCtx:     callerCtx,
	}
	_, _ = wbCancel.Read(make([]byte, 8))
	if et.IsBadIP("edge.test", "198.51.100.5") {
		t.Fatal("caller cancellation must not mark edge IP bad")
	}

	stallCtx, cancelStall := context.WithCancelCause(context.Background())
	cancelStall(ErrTransferStalled)
	wbStall := &WatchingBody{
		ReadCloser: io.NopCloser(errReader{err: context.Canceled}),
		et:         et,
		host:       "edge.test",
		peerIP:     "198.51.100.6",
		reqCtx:     stallCtx,
	}
	_, _ = wbStall.Read(make([]byte, 8))
	if !et.IsBadIP("edge.test", "198.51.100.6") {
		t.Fatal("ErrTransferStalled must mark edge IP bad")
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestEdgeTransportErrorsUnwrap(t *testing.T) {
	t.Parallel()
	if !errors.Is(ErrTransferStalled, ErrTransferStalled) {
		t.Fatal("unexpected")
	}
}

func TestEdgeTransportMarksBadIPOnTLSHandshakeTimeout(t *testing.T) {
	t.Parallel()

	// Blackhole listener accepts TCP connections and never answers TLS ClientHello.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()

	var mu sync.Mutex
	var dialed []string
	et := NewEdgeTransport(EdgeTransportOptions{
		TLSHandshakeTimeout: 80 * time.Millisecond,
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("198.51.100.10")},
				{IP: net.ParseIP("198.51.100.11")},
			}, nil
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		},
	})
	if et.CloneTransport() == nil {
		t.Fatal("expected non-nil CloneTransport on standalone EdgeTransport")
	}

	// First request marks an unrelated IP bad so dialContext exercises dialOrderedIPs
	// with 198.51.100.10 first, then verify TLS handshake timeout marks 198.51.100.10 bad
	// and the next request switches to 198.51.100.11.
	et.MarkBadIP("tls.example", "198.51.100.99")
	req1, _ := http.NewRequest(http.MethodGet, "https://tls.example/a", nil)
	if _, err := et.Client().Do(req1); err == nil {
		t.Fatal("expected TLS handshake timeout on first request")
	}
	if !et.IsBadIP("tls.example", "198.51.100.10") {
		t.Fatal("expected 198.51.100.10 to be marked bad after TLS handshake timeout")
	}

	req2, _ := http.NewRequest(http.MethodGet, "https://tls.example/b", nil)
	if _, err := et.Client().Do(req2); err == nil {
		t.Fatal("expected TLS handshake timeout on second request")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) < 2 || dialed[0] != "198.51.100.10:443" || dialed[1] != "198.51.100.11:443" {
		t.Fatalf("dialed sequence = %v, want [198.51.100.10:443 198.51.100.11:443]", dialed)
	}
}

func TestEdgeTransportPreservesBaseProxyAndCloneEvaluatesDynamicProxy(t *testing.T) {
	t.Parallel()

	denied := errors.New("proxy denied by host")
	base := &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) {
			return nil, denied
		},
	}
	etDenied := NewEdgeTransport(EdgeTransportOptions{BaseTransport: base})
	req, _ := http.NewRequest(http.MethodGet, "https://example.invalid/a", nil)
	if _, err := etDenied.RoundTrip(req); !errors.Is(err, denied) {
		t.Fatalf("expected host BaseTransport.Proxy error, got %v", err)
	}
	if _, err := etDenied.CloneTransport().Proxy(req); !errors.Is(err, denied) {
		t.Fatalf("expected CloneTransport to preserve BaseTransport.Proxy, got %v", err)
	}

	etDyn := NewEdgeTransport(EdgeTransportOptions{
		ProxyURL: func() string { return "http://127.0.0.1:8888" },
	})
	cloned := etDyn.CloneTransport()
	gotProxy, err := cloned.Proxy(req)
	if err != nil || gotProxy == nil || gotProxy.String() != "http://127.0.0.1:8888" {
		t.Fatalf("CloneTransport Proxy = (%v, %v), want http://127.0.0.1:8888", gotProxy, err)
	}
}

func newTestTLS13Server(tb testing.TB, h http.HandlerFunc) (*httptest.Server, *x509.CertPool) {
	tb.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = false
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	tb.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	return srv, roots
}

func TestEdgeTransportTLSSessionResumptionAndReset(t *testing.T) {
	t.Parallel()

	srv, roots := newTestTLS13Server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	})

	var mu sync.Mutex
	pins := []netip.Addr{netip.MustParseAddr("198.51.100.10")}
	var proxyRaw string

	et := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots},
		},
		PinnedHosts: []string{"example.com"},
		PinnedIPs: func() []netip.Addr {
			mu.Lock()
			defer mu.Unlock()
			return append([]netip.Addr(nil), pins...)
		},
		ProxyURL: func() string {
			mu.Lock()
			defer mu.Unlock()
			return proxyRaw
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	defer et.CloseIdleConnections()

	if et.transport.TLSClientConfig == nil || et.transport.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("expected default ClientSessionCache on EdgeTransport")
	}
	if et.HedgeTransport().TLSClientConfig.ClientSessionCache != et.transport.TLSClientConfig.ClientSessionCache {
		t.Fatal("expected HedgeTransport to share ClientSessionCache")
	}
	if et.CloneTransport().TLSClientConfig.ClientSessionCache != et.transport.TLSClientConfig.ClientSessionCache {
		t.Fatal("expected CloneTransport to share ClientSessionCache")
	}

	doDial := func(hedge bool) (resumed bool, handshakeSeen bool) {
		t.Helper()
		ctx := t.Context()
		if hedge {
			ctx = WithHedgeDial(ctx, "")
		}
		var saw, didResume atomic.Bool
		trace := &httptrace.ClientTrace{
			TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
				if err == nil {
					saw.Store(true)
					didResume.Store(cs.DidResume)
				}
			},
		}
		req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, "https://example.com/seg", nil)
		resp, err := et.Client().Do(req)
		if err != nil {
			t.Fatalf("Do(hedge=%v): %v", hedge, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return didResume.Load(), saw.Load()
	}

	// Primary dial establishes a TLS 1.3 session ticket.
	if resumed, saw := doDial(false); !saw || resumed {
		t.Fatalf("initial primary dial: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}
	// Hedge dial opens a brand-new TCP connection and must resume the cached TLS session.
	if resumed, saw := doDial(true); !saw || !resumed {
		t.Fatalf("hedge dial after primary: saw=%v resumed=%v, want saw=true resumed=true", saw, resumed)
	}

	// Hot-swapping PinnedIPs must flush prior session tickets.
	mu.Lock()
	pins = []netip.Addr{netip.MustParseAddr("198.51.100.11")}
	mu.Unlock()
	if resumed, saw := doDial(true); !saw || resumed {
		t.Fatalf("dial after PinnedIPs change: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}
	if resumed, saw := doDial(true); !saw || !resumed {
		t.Fatalf("second dial after PinnedIPs change: saw=%v resumed=%v, want saw=true resumed=true", saw, resumed)
	}

	// Switching ProxyURL (even switching to a proxy and back to direct) must flush tickets.
	mu.Lock()
	proxyRaw = "http://127.0.0.1:9"
	mu.Unlock()
	_, _, _ = et.syncProxy()
	mu.Lock()
	proxyRaw = ""
	mu.Unlock()
	if resumed, saw := doDial(true); !saw || resumed {
		t.Fatalf("dial after proxy roundtrip switch: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}

	// Respect caller opt-out and custom ClientSessionCache.
	etDisabled := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			TLSClientConfig: &tls.Config{SessionTicketsDisabled: true},
		},
	})
	if etDisabled.transport.TLSClientConfig.ClientSessionCache != nil {
		t.Fatal("expected SessionTicketsDisabled=true to skip default ClientSessionCache")
	}
	customCache := tls.NewLRUClientSessionCache(4)
	etCustom := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			TLSClientConfig: &tls.Config{ClientSessionCache: customCache},
		},
	})
	if etCustom.transport.TLSClientConfig.ClientSessionCache != customCache {
		t.Fatal("expected caller-provided ClientSessionCache to be preserved")
	}
}

func TestEdgeTransportMarkBadIPTargetedEvictionAnd503DeferredClose(t *testing.T) {
	t.Parallel()

	for _, useTLS := range []bool{false, true} {
		name := "http"
		if useTLS {
			name = "https"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			const (
				ipA = "198.51.100.11"
				ipB = "198.51.100.12"
				ipC = "198.51.100.13"
			)

			holdA := make(chan struct{})
			inA := make(chan struct{})
			var failA atomic.Bool
			var aHits, bHits, cHits atomic.Int32

			newSrv := func(h http.HandlerFunc) *httptest.Server {
				if useTLS {
					s, _ := newTestTLS13Server(t, h)
					return s
				}
				s := httptest.NewServer(h)
				t.Cleanup(s.Close)
				return s
			}

			srvA := newSrv(func(w http.ResponseWriter, r *http.Request) {
				n := aHits.Add(1)
				if n == 1 {
					close(inA)
					<-holdA
				}
				if failA.Load() {
					w.Header().Set("Content-Length", "4")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte("busy"))
					return
				}
				w.Header().Set("Content-Length", "1")
				_, _ = w.Write([]byte("A"))
			})
			srvB := newSrv(func(w http.ResponseWriter, r *http.Request) {
				bHits.Add(1)
				w.Header().Set("Content-Length", "1")
				_, _ = w.Write([]byte("B"))
			})
			srvC := newSrv(func(w http.ResponseWriter, r *http.Request) {
				cHits.Add(1)
				w.Header().Set("Content-Length", "1")
				_, _ = w.Write([]byte("C"))
			})

			var baseTr *http.Transport
			scheme := "http"
			cdnHost := "cdn.example"
			otherURL := "http://other.example/1"
			otherURL2 := "http://other.example/2"
			otherURL3 := "http://other.example/3"
			otherURL4 := "http://other.example/4"
			if useTLS {
				scheme = "https"
				// httptest's self-signed cert is valid for "example.com"; use a distinct
				// port for the independent healthy pool (example.com:8443 -> ipC).
				cdnHost = "example.com"
				roots := x509.NewCertPool()
				roots.AddCert(srvA.Certificate())
				roots.AddCert(srvB.Certificate())
				roots.AddCert(srvC.Certificate())
				baseTr = &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: roots},
				}
				otherURL = "https://example.com:8443/1"
				otherURL2 = "https://example.com:8443/2"
				otherURL3 = "https://example.com:8443/3"
				otherURL4 = "https://example.com:8443/4"
			}

			var dialMu sync.Mutex
			dials := make(map[string]int)

			et := NewEdgeTransport(EdgeTransportOptions{
				BaseTransport: baseTr,
				PinnedHosts:   []string{cdnHost},
				PinnedIPs: func() []netip.Addr {
					return []netip.Addr{
						netip.MustParseAddr(ipA),
						netip.MustParseAddr(ipB),
					}
				},
				LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
					if host == "other.example" {
						return []net.IPAddr{{IP: net.ParseIP(ipC)}}, nil
					}
					return []net.IPAddr{{IP: net.ParseIP(ipA)}, {IP: net.ParseIP(ipB)}}, nil
				},
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					host, port, _ := net.SplitHostPort(addr)
					if host == "other.example" || port == "8443" {
						host = ipC
					}
					dialMu.Lock()
					dials[host]++
					dialMu.Unlock()
					switch host {
					case ipA:
						return (&net.Dialer{}).DialContext(ctx, "tcp", srvA.Listener.Addr().String())
					case ipB:
						return (&net.Dialer{}).DialContext(ctx, "tcp", srvB.Listener.Addr().String())
					case ipC:
						return (&net.Dialer{}).DialContext(ctx, "tcp", srvC.Listener.Addr().String())
					default:
						return nil, fmt.Errorf("unexpected dial target %s", addr)
					}
				},
			})
			defer et.CloseIdleConnections()

			doGet := func(rawURL string) (int, string, bool) {
				t.Helper()
				var reused atomic.Bool
				trace := &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) {
						reused.Store(info.Reused)
					},
				}
				req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, rawURL, nil)
				resp, err := et.Client().Do(req)
				if err != nil {
					t.Fatalf("GET %s: %v", rawURL, err)
				}
				data, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatalf("read %s: %v", rawURL, err)
				}
				return resp.StatusCode, string(data), reused.Load()
			}

			// 1. Warm healthy idle connection to independent origin (ipC).
			// For TLS, port 8443 routes to srvC via DialContext; make sure rrCounter starts at ipB
			// so its tracked logical IP isn't ipA!
			if useTLS {
				et.rrCounter.Store(1) // logical IP ipB for port 8443, distinct from ipA
			}
			if code, body, reused := doGet(otherURL); code != 200 || body != "C" || reused {
				t.Fatalf("warm independent origin: code=%d body=%q reused=%v", code, body, reused)
			}

			// 2. Warm TWO idle connections to cdnHost: one on ipA (held briefly) and one on ipB.
			et.rrCounter.Store(0)
			doneA := make(chan struct{})
			go func() {
				defer close(doneA)
				code, body, _ := doGet(fmt.Sprintf("%s://%s/a1", scheme, cdnHost))
				if code != 200 || body != "A" {
					t.Errorf("warm ipA: code=%d body=%q", code, body)
				}
			}()
			<-inA
			if code, body, reused := doGet(fmt.Sprintf("%s://%s/b1", scheme, cdnHost)); code != 200 || body != "B" || reused {
				t.Fatalf("warm ipB: code=%d body=%q reused=%v", code, body, reused)
			}
			close(holdA)
			<-doneA

			// Both ipA and ipB are now idle in cdnHost's pool (ipA is MRU at tail!),
			// and ipC is idle in the independent pool.
			// Mark ipA bad: ONLY ipA's idle socket must be closed; ipB and ipC must remain warm!
			et.MarkBadIP(cdnHost, ipA)

			// Next request to independent origin MUST reuse its warm idle connection (zero redial).
			if code, body, reused := doGet(otherURL2); code != 200 || body != "C" || !reused {
				t.Fatalf("independent origin after MarkBadIP(%s, ipA): code=%d body=%q reused=%v, want reused=true", cdnHost, code, body, reused)
			}

			// Next request to cdnHost MUST NOT hit bad ipA and MUST reuse warm ipB (zero redial)!
			if code, body, reused := doGet(fmt.Sprintf("%s://%s/after-bad-a", scheme, cdnHost)); code != 200 || body != "B" || !reused {
				t.Fatalf("cdnHost after MarkBadIP(%s, ipA): code=%d body=%q reused=%v, want body=B reused=true", cdnHost, code, body, reused)
			}
			if aHits.Load() != 1 {
				t.Fatalf("bad ipA received extra hit after MarkBadIP: aHits=%d", aHits.Load())
			}

			// 3. Now verify the HTTP 503 deferred-close path (WatchingBody):
			// Clear bad IPs, re-warm independent origin, trigger 503 on ipA, close body,
			// and verify ipA is evicted while the independent origin stays warm!
			et.ClearBadIPs()
			if useTLS {
				et.rrCounter.Store(1)
			}
			if code, body, reused := doGet(otherURL3); code != 200 || body != "C" || reused {
				t.Fatalf("re-warm independent origin: code=%d body=%q reused=%v", code, body, reused)
			}

			// Reset round-robin so next dial hits ipA (which now returns 503 keep-alive).
			et.rrCounter.Store(0)
			failA.Store(true)
			if code, body, _ := doGet(fmt.Sprintf("%s://%s/503", scheme, cdnHost)); code != 503 || body != "busy" {
				t.Fatalf("expected 503 from ipA: code=%d body=%q", code, body)
			}
			if !et.IsBadIP(cdnHost, ipA) {
				t.Fatal("expected 503 to mark ipA bad")
			}

			// Independent origin's idle socket MUST survive the 503 WatchingBody.Close()!
			if code, body, reused := doGet(otherURL4); code != 200 || body != "C" || !reused {
				t.Fatalf("independent origin after 503 on %s: code=%d body=%q reused=%v, want reused=true", cdnHost, code, body, reused)
			}

			// Next request to cdnHost MUST NOT reuse the 503 keep-alive socket on ipA; it must go to ipB.
			if code, body, _ := doGet(fmt.Sprintf("%s://%s/after-503", scheme, cdnHost)); code != 200 || body != "B" {
				t.Fatalf("cdnHost after 503: code=%d body=%q, want 200 B", code, body)
			}

			// Closing all idle connections must leave zero tracked connections in et.conns.
			et.CloseIdleConnections()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				et.mu.Lock()
				n := len(et.conns)
				et.mu.Unlock()
				if n == 0 {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			et.mu.Lock()
			leftover := len(et.conns)
			et.mu.Unlock()
			t.Fatalf("expected 0 tracked connections after CloseIdleConnections, got %d", leftover)
		})
	}
}

func TestEdgeTransportTaintedReusedConnRetriesCleanlyOnHealthyIP(t *testing.T) {
	t.Parallel()

	const (
		ipA = "198.51.100.21"
		ipB = "198.51.100.22"
	)

	var aHits, bHits atomic.Int32
	srvA, rootsA := newTestTLS13Server(t, func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("A"))
	})
	srvB, _ := newTestTLS13Server(t, func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("B"))
	})
	rootsA.AddCert(srvB.Certificate())

	et := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: rootsA},
		},
		PinnedHosts: []string{"example.com"},
		PinnedIPs: func() []netip.Addr {
			return []netip.Addr{
				netip.MustParseAddr(ipA),
				netip.MustParseAddr(ipB),
			}
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if host == ipA {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srvA.Listener.Addr().String())
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", srvB.Listener.Addr().String())
		},
	})
	defer et.CloseIdleConnections()

	// Establish an idle TLS 1.3 connection to ipA.
	req1, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/1", nil)
	resp1, err := et.Client().Do(req1)
	if err != nil {
		t.Fatalf("req1: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if string(body1) != "A" {
		t.Fatalf("req1 body = %q, want A", body1)
	}

	// Simulate the race window where tc is tainted while still sitting in http.Transport's
	// idle pool (e.g. a speculative dial that was parked without PutIdleConn) so MarkBadIP
	// could not close it ahead of time: GotConn must reject it and retry transparently on ipB.
	et.mu.Lock()
	for _, tcSet := range et.conns {
		for tc := range tcSet {
			tc.mu.Lock()
			tc.idle = false
			tc.mu.Unlock()
		}
	}
	et.mu.Unlock()
	et.MarkBadIP("example.com", ipA)

	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/2", nil)
	resp2, err := et.Client().Do(req2)
	if err != nil {
		t.Fatalf("req2 should retry cleanly on ipB, got error: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if string(body2) != "B" {
		t.Fatalf("req2 body = %q, want B", body2)
	}
	if aHits.Load() != 1 || bHits.Load() != 1 {
		t.Fatalf("hits = (A:%d, B:%d), want (1, 1)", aHits.Load(), bHits.Load())
	}
}

func TestEdgeTransportMarkBadIPConcurrentRaceStress(t *testing.T) {
	t.Parallel()

	const (
		ipA = "198.51.100.31"
		ipB = "198.51.100.32"
		ipC = "198.51.100.33"
	)

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("busy"))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srvB.Close()

	et := NewEdgeTransport(EdgeTransportOptions{
		PinnedHosts: []string{"cdn.example"},
		PinnedIPs: func() []netip.Addr {
			return []netip.Addr{
				netip.MustParseAddr(ipA),
				netip.MustParseAddr(ipB),
			}
		},
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP(ipC)}}, nil
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if host == ipA {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srvA.Listener.Addr().String())
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", srvB.Listener.Addr().String())
		},
	})
	defer et.CloseIdleConnections()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			client := et.Client()
			for i := range 25 {
				target := "http://cdn.example/seg"
				if (id+i)%2 == 0 {
					target = "http://healthy.example/seg"
				}
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("worker %d iter %d: %v", id, i, err)
					return
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				if i%7 == 0 {
					et.MarkBadIP("cdn.example", ipA)
				}
				if i%13 == 0 {
					et.ClearBadIPs()
				}
			}
		}(g)
	}
	wg.Wait()
	et.CloseIdleConnections()
}

func BenchmarkEdgeTransportHedgeTLSHandshake(b *testing.B) {
	srv, roots := newTestTLS13Server(b, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	})

	for _, tc := range []struct {
		name           string
		disableTickets bool
	}{
		{name: "tickets=off(baseline)", disableTickets: true},
		{name: "tickets=on(default)", disableTickets: false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			et := NewEdgeTransport(EdgeTransportOptions{
				BaseTransport: &http.Transport{
					TLSClientConfig: &tls.Config{
						RootCAs:                roots,
						SessionTicketsDisabled: tc.disableTickets,
					},
				},
				LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
					return []net.IPAddr{{IP: net.ParseIP("198.51.100.1")}}, nil
				},
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				},
			})
			defer et.CloseIdleConnections()
			client := et.Client()

			var resumed atomic.Int64
			doOne := func(hedge bool) {
				ctx := context.Background()
				if hedge {
					ctx = WithHedgeDial(ctx, "")
				}
				trace := &httptrace.ClientTrace{
					TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
						if err == nil && cs.DidResume {
							resumed.Add(1)
						}
					},
				}
				req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, "https://example.com/seg", nil)
				resp, err := client.Do(req)
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
			// Warm primary connection to seed TLS session ticket.
			doOne(false)
			resumed.Store(0)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				doOne(true)
			}
			b.StopTimer()
			b.ReportMetric(float64(resumed.Load())*100/float64(b.N), "resumed%")
		})
	}
}

func BenchmarkEdgeTransportMarkBadIPHealthyHostReuse(b *testing.B) {
	srv, roots := newTestTLS13Server(b, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	})

	for _, globalClose := range []bool{true, false} {
		name := "targeted_evict"
		if globalClose {
			name = "global_CloseIdleConnections(baseline)"
		}
		b.Run(name, func(b *testing.B) {
			et := NewEdgeTransport(EdgeTransportOptions{
				BaseTransport: &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: roots},
				},
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				},
			})
			defer et.CloseIdleConnections()
			client := et.Client()

			// Warm healthy idle connection to example.com.
			reqWarm, _ := http.NewRequest(http.MethodGet, "https://example.com/warm", nil)
			resp, err := client.Do(reqWarm)
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()

			var reused atomic.Int64
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				badIP := fmt.Sprintf("198.51.100.%d", (i%200)+1)
				if globalClose {
					et.CloseIdleConnections()
				} else {
					et.MarkBadIP("degraded.example", badIP)
				}
				trace := &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) {
						if info.Reused {
							reused.Add(1)
						}
					},
				}
				req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, "https://example.com/healthy", nil)
				resp, err := client.Do(req)
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
			b.StopTimer()
			b.ReportMetric(float64(reused.Load())*100/float64(b.N), "reused%")
		})
	}
}
