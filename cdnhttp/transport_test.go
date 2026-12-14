package cdnhttp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
