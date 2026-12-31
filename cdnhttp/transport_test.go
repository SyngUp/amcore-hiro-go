package cdnhttp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strings"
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

func newTestCertForHosts(tb testing.TB, hosts ...string) (tls.Certificate, *x509.CertPool) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hosts[0]},
		DNSNames:              hosts,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		tb.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func newTestConnectProxy(t *testing.T, targetAddr string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "expected CONNECT", http.StatusMethodNotAllowed)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		up, err := net.Dial("tcp", targetAddr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		clientConn, _, err := hj.Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() {
			defer clientConn.Close()
			defer up.Close()
			_, _ = io.Copy(up, clientConn)
		}()
		go func() {
			defer clientConn.Close()
			defer up.Close()
			_, _ = io.Copy(clientConn, up)
		}()
	}))
	t.Cleanup(srv.Close)
	return srv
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
	if etDisabled.enableSessionCache {
		t.Fatal("expected SessionTicketsDisabled=true to disable default session cache")
	}
	customCache := tls.NewLRUClientSessionCache(4)
	etCustom := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			TLSClientConfig: &tls.Config{ClientSessionCache: customCache},
		},
	})
	if etCustom.transport.TLSClientConfig.ClientSessionCache != customCache || etCustom.enableSessionCache {
		t.Fatal("expected caller-provided ClientSessionCache to be preserved")
	}
}

func TestEdgeTransportVerifyPeerCertificateDisablesDefaultSessionCache(t *testing.T) {
	t.Parallel()

	srv, roots := newTestTLS13Server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	})

	var verifyCalls atomic.Int32
	et := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs: roots,
				VerifyPeerCertificate: func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
					verifyCalls.Add(1)
					return nil
				},
			},
		},
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("198.51.100.40")}}, nil
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	defer et.CloseIdleConnections()

	// Two fresh TLS handshakes via EdgeTransport (WithHedgeDial) and one via HedgeTransport()
	// must all perform full handshakes and invoke VerifyPeerCertificate every time.
	for i := range 3 {
		var didResume atomic.Bool
		trace := &httptrace.ClientTrace{
			TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
				if err == nil && cs.DidResume {
					didResume.Store(true)
				}
			},
		}
		ctx := httptrace.WithClientTrace(WithHedgeDial(t.Context(), ""), trace)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/verify", nil)
		var (
			resp *http.Response
			err  error
		)
		if i == 2 {
			resp, err = (&http.Client{Transport: et.HedgeTransport()}).Do(req)
		} else {
			resp, err = et.Client().Do(req)
		}
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if didResume.Load() {
			t.Fatalf("attempt %d unexpectedly resumed TLS session when VerifyPeerCertificate was set", i)
		}
	}
	if got := verifyCalls.Load(); got != 3 {
		t.Fatalf("VerifyPeerCertificate calls = %d, want 3", got)
	}
}

func TestEdgeTransportStaleTLSHandshakeDoesNotPolluteNewGenerationCache(t *testing.T) {
	t.Parallel()

	t.Run("pinned_ip_switch", func(t *testing.T) {
		t.Parallel()
		var ticketKey [32]byte
		ticketKey[0] = 0x42
		cert, roots := newTestCertForHosts(t, "example.com")

		for iter := range 10 {
			var blockNext atomic.Bool
			blockNext.Store(true)
			handshakeStarted := make(chan struct{})
			releaseHandshake := make(chan struct{})
			var once sync.Once

			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "2")
				_, _ = w.Write([]byte("ok"))
			}))
			srv.EnableHTTP2 = false
			srv.TLS = &tls.Config{
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{cert},
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					if blockNext.CompareAndSwap(true, false) {
						once.Do(func() { close(handshakeStarted) })
						<-releaseHandshake
					}
					return nil, nil
				},
			}
			srv.TLS.SetSessionTicketKeys([][32]byte{ticketKey})
			srv.StartTLS()

			var mu sync.Mutex
			pins := []netip.Addr{netip.MustParseAddr("198.51.100.51")}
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
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				},
			})

			// Start gen-1 handshake and pause it mid-TLS-handshake.
			errCh := make(chan error, 1)
			go func() {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/old", nil)
				resp, err := et.Client().Do(req)
				if err != nil {
					errCh <- err
					return
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				errCh <- nil
			}()
			<-handshakeStarted

			// Rotate PinnedIPs while gen-1 handshake is still blocked in TLS handshake.
			mu.Lock()
			pins = []netip.Addr{netip.MustParseAddr("198.51.100.52")}
			mu.Unlock()
			et.syncPinnedIPs()

			// Now let gen-1 handshake finish and receive its NewSessionTicket.
			close(releaseHandshake)
			if err := <-errCh; err != nil {
				srv.Close()
				et.CloseIdleConnections()
				t.Fatalf("iter %d gen-1 request: %v", iter, err)
			}

			// A gen-2 handshake against the SAME server & ticket key MUST NOT resume gen-1's ticket.
			var saw, didResume atomic.Bool
			trace := &httptrace.ClientTrace{
				TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
					if err == nil {
						saw.Store(true)
						didResume.Store(cs.DidResume)
					}
				},
			}
			req2, _ := http.NewRequestWithContext(httptrace.WithClientTrace(WithHedgeDial(t.Context(), ""), trace), http.MethodGet, "https://example.com/new", nil)
			resp2, err := et.Client().Do(req2)
			if err != nil {
				srv.Close()
				et.CloseIdleConnections()
				t.Fatalf("iter %d gen-2 request: %v", iter, err)
			}
			_, _ = io.ReadAll(resp2.Body)
			resp2.Body.Close()
			et.CloseIdleConnections()
			srv.Close()

			if !saw.Load() || didResume.Load() {
				t.Fatalf("iter %d: gen-2 handshake saw=%v didResume=%v, want saw=true didResume=false", iter, saw.Load(), didResume.Load())
			}
		}
	})

	t.Run("proxy_to_direct_switch", func(t *testing.T) {
		t.Parallel()
		var ticketKey [32]byte
		ticketKey[0] = 0x53
		cert, roots := newTestCertForHosts(t, "example.com")

		for iter := range 10 {
			var blockNext atomic.Bool
			blockNext.Store(true)
			handshakeStarted := make(chan struct{})
			releaseHandshake := make(chan struct{})
			var once sync.Once

			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "2")
				_, _ = w.Write([]byte("ok"))
			}))
			srv.EnableHTTP2 = false
			srv.TLS = &tls.Config{
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{cert},
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					if blockNext.CompareAndSwap(true, false) {
						once.Do(func() { close(handshakeStarted) })
						<-releaseHandshake
					}
					return nil, nil
				},
			}
			srv.TLS.SetSessionTicketKeys([][32]byte{ticketKey})
			srv.StartTLS()

			proxySrv := newTestConnectProxy(t, srv.Listener.Addr().String())
			var mu sync.Mutex
			proxyRaw := proxySrv.URL

			et := NewEdgeTransport(EdgeTransportOptions{
				BaseTransport: &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: roots},
				},
				ProxyURL: func() string {
					mu.Lock()
					defer mu.Unlock()
					return proxyRaw
				},
				LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
					return []net.IPAddr{{IP: net.ParseIP("198.51.100.55")}}, nil
				},
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if addr == proxySrv.Listener.Addr().String() {
						return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
					}
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				},
			})

			errCh := make(chan error, 1)
			go func() {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/proxied", nil)
				resp, err := et.Client().Do(req)
				if err != nil {
					errCh <- err
					return
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				errCh <- nil
			}()
			<-handshakeStarted

			// Switch proxy -> direct while the proxied TLS handshake is still in flight.
			mu.Lock()
			proxyRaw = ""
			mu.Unlock()
			_, _, _ = et.syncProxy()

			// Unblock the proxied handshake so it completes and receives NewSessionTicket.
			close(releaseHandshake)
			if err := <-errCh; err != nil {
				srv.Close()
				et.CloseIdleConnections()
				t.Fatalf("iter %d proxied request: %v", iter, err)
			}

			// Direct request in the new generation MUST NOT resume the proxied ticket.
			var saw, didResume atomic.Bool
			trace := &httptrace.ClientTrace{
				TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
					if err == nil {
						saw.Store(true)
						didResume.Store(cs.DidResume)
					}
				},
			}
			req2, _ := http.NewRequestWithContext(httptrace.WithClientTrace(WithHedgeDial(t.Context(), ""), trace), http.MethodGet, "https://example.com/direct", nil)
			resp2, err := et.Client().Do(req2)
			if err != nil {
				srv.Close()
				et.CloseIdleConnections()
				t.Fatalf("iter %d direct request: %v", iter, err)
			}
			_, _ = io.ReadAll(resp2.Body)
			resp2.Body.Close()
			et.CloseIdleConnections()
			srv.Close()

			if !saw.Load() || didResume.Load() {
				t.Fatalf("iter %d: direct handshake saw=%v didResume=%v, want saw=true didResume=false", iter, saw.Load(), didResume.Load())
			}
		}
	})

	t.Run("hedge_transport_pinned_switch", func(t *testing.T) {
		t.Parallel()
		var ticketKey [32]byte
		ticketKey[0] = 0x64
		cert, roots := newTestCertForHosts(t, "example.com")

		for iter := range 10 {
			var blockNext atomic.Bool
			blockNext.Store(true)
			handshakeStarted := make(chan struct{})
			releaseHandshake := make(chan struct{})
			var once sync.Once

			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "2")
				_, _ = w.Write([]byte("ok"))
			}))
			srv.EnableHTTP2 = false
			srv.TLS = &tls.Config{
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{cert},
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					if blockNext.CompareAndSwap(true, false) {
						once.Do(func() { close(handshakeStarted) })
						<-releaseHandshake
					}
					return nil, nil
				},
			}
			srv.TLS.SetSessionTicketKeys([][32]byte{ticketKey})
			srv.StartTLS()

			var mu sync.Mutex
			pins := []netip.Addr{netip.MustParseAddr("198.51.100.58")}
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
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				},
			})

			htClient := &http.Client{Transport: et.HedgeTransport()}
			errCh := make(chan error, 1)
			go func() {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/old-hedge", nil)
				resp, err := htClient.Do(req)
				if err != nil {
					errCh <- err
					return
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				errCh <- nil
			}()
			<-handshakeStarted

			mu.Lock()
			pins = []netip.Addr{netip.MustParseAddr("198.51.100.59")}
			mu.Unlock()
			et.syncPinnedIPs()

			close(releaseHandshake)
			if err := <-errCh; err != nil {
				srv.Close()
				et.CloseIdleConnections()
				t.Fatalf("iter %d old hedge request: %v", iter, err)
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
			req2, _ := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, "https://example.com/new-hedge", nil)
			resp2, err := htClient.Do(req2)
			if err != nil {
				srv.Close()
				et.CloseIdleConnections()
				t.Fatalf("iter %d new hedge request: %v", iter, err)
			}
			_, _ = io.ReadAll(resp2.Body)
			resp2.Body.Close()
			et.CloseIdleConnections()
			srv.Close()

			if !saw.Load() || didResume.Load() {
				t.Fatalf("iter %d: new hedge handshake saw=%v didResume=%v, want saw=true didResume=false", iter, saw.Load(), didResume.Load())
			}
		}
	})
}

func TestEdgeTransportHedgeAndCloneTransportSyncPinnedIPs(t *testing.T) {
	t.Parallel()

	var ticketKey [32]byte
	ticketKey[0] = 0x77
	cert, roots := newTestCertForHosts(t, "example.com")

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	}))
	srv.EnableHTTP2 = false
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	srv.TLS.SetSessionTicketKeys([][32]byte{ticketKey})
	srv.StartTLS()
	defer srv.Close()

	const (
		ipA = "198.51.100.61"
		ipB = "198.51.100.62"
	)

	var mu sync.Mutex
	pins := []netip.Addr{netip.MustParseAddr(ipA)}
	var dialed []string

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
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	defer et.CloseIdleConnections()

	doWithTransport := func(rt http.RoundTripper, rawURL string) (saw, resumed bool) {
		t.Helper()
		var gotSaw, gotResumed atomic.Bool
		trace := &httptrace.ClientTrace{
			TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
				if err == nil {
					gotSaw.Store(true)
					gotResumed.Store(cs.DidResume)
				}
			},
		}
		req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, rawURL, nil)
		resp, err := (&http.Client{Transport: rt}).Do(req)
		if err != nil {
			t.Fatalf("Do(%s): %v", rawURL, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return gotSaw.Load(), gotResumed.Load()
	}

	// 1. Direct HedgeTransport() usage: resumes within same pinned IP, resets on switch.
	ht := et.HedgeTransport()
	if saw, resumed := doWithTransport(ht, "https://example.com/h1"); !saw || resumed {
		t.Fatalf("HedgeTransport req1: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}
	if saw, resumed := doWithTransport(ht, "https://example.com/h2"); !saw || !resumed {
		t.Fatalf("HedgeTransport req2 same pin: saw=%v resumed=%v, want saw=true resumed=true", saw, resumed)
	}

	// Switch PinnedIPs WITHOUT calling et.RoundTrip.
	mu.Lock()
	pins = []netip.Addr{netip.MustParseAddr(ipB)}
	mu.Unlock()
	if saw, resumed := doWithTransport(ht, "https://example.com/h3"); !saw || resumed {
		t.Fatalf("HedgeTransport req3 after pin switch: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}
	if saw, resumed := doWithTransport(ht, "https://example.com/h4"); !saw || !resumed {
		t.Fatalf("HedgeTransport req4 same new pin: saw=%v resumed=%v, want saw=true resumed=true", saw, resumed)
	}

	// 2. Direct CloneTransport() usage: must not set DialTLSContext (so callers like
	// account/apple_roots.go can swap cloned.TLSClientConfig.RootCAs), must sync PinnedIPs
	// on dial, and must never resume stale tickets across pinned IP switches.
	ct := et.CloneTransport()
	if ct.DialTLSContext != nil {
		t.Fatal("CloneTransport must not override DialTLSContext so callers can customize TLSClientConfig")
	}
	ct.DisableKeepAlives = true

	// Switch back to ipA WITHOUT calling et.RoundTrip, then dial via CloneTransport().
	mu.Lock()
	pins = []netip.Addr{netip.MustParseAddr(ipA)}
	mu.Unlock()
	if saw, resumed := doWithTransport(ct, "https://example.com/c1"); !saw || resumed {
		t.Fatalf("CloneTransport after pin switch: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}
	// Because CloneTransport synced PinnedIPs via dialContext, EdgeTransport's own
	// generation must already have rotated too (next HedgeTransport dial must not resume ipB's ticket).
	if saw, resumed := doWithTransport(ht, "https://example.com/h5"); !saw || resumed {
		t.Fatalf("HedgeTransport after CloneTransport-synced switch: saw=%v resumed=%v, want saw=true resumed=false", saw, resumed)
	}

	mu.Lock()
	gotDialed := append([]string(nil), dialed...)
	mu.Unlock()
	wantDialed := []string{
		ipA + ":443",
		ipA + ":443",
		ipB + ":443",
		ipB + ":443",
		ipA + ":443",
		ipA + ":443",
	}
	if !slices.Equal(gotDialed, wantDialed) {
		t.Fatalf("dialed = %v, want %v", gotDialed, wantDialed)
	}
}

func TestEdgeTransportMarkBadIPPreservesQueuedNonReplayablePost(t *testing.T) {
	t.Parallel()

	const (
		ipA = "198.51.100.71"
		ipB = "198.51.100.72"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/503" {
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("busy"))
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	for iter := range 10 {
		et := NewEdgeTransport(EdgeTransportOptions{
			BaseTransport: &http.Transport{
				MaxConnsPerHost: 1,
			},
			PinnedHosts: []string{"cdn.example"},
			PinnedIPs: func() []netip.Addr {
				return []netip.Addr{
					netip.MustParseAddr(ipA),
					netip.MustParseAddr(ipB),
				}
			},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
			},
		})
		client := et.Client()

		// Request 1 receives 503 keep-alive while holding the sole MaxConnsPerHost=1 slot.
		req1, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://cdn.example/503", nil)
		resp1, err := client.Do(req1)
		if err != nil {
			et.CloseIdleConnections()
			t.Fatalf("iter %d req1: %v", iter, err)
		}
		if resp1.StatusCode != http.StatusServiceUnavailable {
			resp1.Body.Close()
			et.CloseIdleConnections()
			t.Fatalf("iter %d req1 status = %d, want 503", iter, resp1.StatusCode)
		}

		// Queue Request 2: a non-replayable streaming POST (GetBody == nil) waiting on MaxConnsPerHost=1.
		queued := make(chan struct{})
		postDone := make(chan error, 1)
		payload := fmt.Sprintf("stream-body-%d", iter)
		go func() {
			trace := &httptrace.ClientTrace{
				GetConn: func(string) { close(queued) },
			}
			// Wrap in io.NopCloser(strings.NewReader(...)) so http.NewRequest leaves GetBody == nil.
			body := struct{ io.Reader }{Reader: strings.NewReader(payload)}
			req2, _ := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodPost, "http://cdn.example/upload", body)
			if req2.GetBody != nil {
				postDone <- errors.New("expected non-replayable POST with GetBody == nil")
				return
			}
			resp2, err := client.Do(req2)
			if err != nil {
				postDone <- err
				return
			}
			got, rerr := io.ReadAll(resp2.Body)
			resp2.Body.Close()
			if rerr != nil {
				postDone <- rerr
				return
			}
			if resp2.StatusCode != http.StatusOK || string(got) != payload {
				postDone <- fmt.Errorf("status=%d body=%q want 200 %q", resp2.StatusCode, string(got), payload)
				return
			}
			postDone <- nil
		}()

		<-queued
		time.Sleep(15 * time.Millisecond) // let req2 park on Transport's idleConnWait/connsPerHostWait

		// Finishing & closing resp1 hands the connection directly to queued req2.
		_, _ = io.ReadAll(resp1.Body)
		resp1.Body.Close()

		if err := <-postDone; err != nil {
			et.CloseIdleConnections()
			t.Fatalf("iter %d queued non-replayable POST failed: %v", iter, err)
		}
		et.CloseIdleConnections()
	}
}

func TestEdgeTransportMarkBadIPPreservesInFlightH2CStreams(t *testing.T) {
	t.Parallel()

	const (
		ipA = "198.51.100.81"
		ipB = "198.51.100.82"
		n   = 4
	)

	var arrived atomic.Int32
	allArrived := make(chan struct{})
	release := make(chan struct{})

	var srvProtocols http.Protocols
	srvProtocols.SetUnencryptedHTTP2(true)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.TLS != nil {
			http.Error(w, fmt.Sprintf("expected h2c, got proto=%s tls=%v", r.Proto, r.TLS != nil), http.StatusBadRequest)
			return
		}
		if arrived.Add(1) == n {
			close(allArrived)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("h2c-ok:" + r.URL.Path))
	}))
	srv.Config.Protocols = &srvProtocols
	srv.Start()
	defer srv.Close()

	var clientProtocols http.Protocols
	clientProtocols.SetUnencryptedHTTP2(true)
	disableH2 := false

	et := NewEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{
			Protocols: &clientProtocols,
		},
		DisableHTTP2: &disableH2,
		PinnedHosts:  []string{"cdn.example"},
		PinnedIPs: func() []netip.Addr {
			return []netip.Addr{
				netip.MustParseAddr(ipA),
				netip.MustParseAddr(ipB),
			}
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	defer et.CloseIdleConnections()

	client := et.Client()
	errCh := make(chan error, n)
	for i := range n {
		go func(id int) {
			path := fmt.Sprintf("/s%d", id)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://cdn.example"+path, nil)
			resp, err := client.Do(req)
			if err != nil {
				errCh <- fmt.Errorf("stream %d Do: %w", id, err)
				return
			}
			data, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if rerr != nil {
				errCh <- fmt.Errorf("stream %d Read: %w", id, rerr)
				return
			}
			if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || string(data) != "h2c-ok:"+path {
				errCh <- fmt.Errorf("stream %d got status=%d proto=%s body=%q", id, resp.StatusCode, resp.Proto, string(data))
				return
			}
			errCh <- nil
		}(i)
	}

	<-allArrived
	// Marking ipA bad while 4 h2c streams are multiplexed in-flight must NOT truncate any stream.
	et.MarkBadIP("cdn.example", ipA)
	close(release)

	for range n {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
}

func TestEdgeTransportMarkBadIPHostIsolationAnd503Eviction(t *testing.T) {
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

			var failA atomic.Bool
			var aHits, bHits, cHits atomic.Int32

			var (
				cert  tls.Certificate
				roots *x509.CertPool
			)
			if useTLS {
				cert, roots = newTestCertForHosts(t, "cdn.example", "other.example")
			}

			newSrv := func(h http.HandlerFunc) *httptest.Server {
				if useTLS {
					s := httptest.NewUnstartedServer(h)
					s.EnableHTTP2 = false
					s.TLS = &tls.Config{
						MinVersion:   tls.VersionTLS13,
						Certificates: []tls.Certificate{cert},
					}
					s.StartTLS()
					t.Cleanup(s.Close)
					return s
				}
				s := httptest.NewServer(h)
				t.Cleanup(s.Close)
				return s
			}

			srvA := newSrv(func(w http.ResponseWriter, r *http.Request) {
				aHits.Add(1)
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

			scheme := "http"
			var baseTr *http.Transport
			if useTLS {
				scheme = "https"
				baseTr = &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: roots},
				}
			}

			et := NewEdgeTransport(EdgeTransportOptions{
				BaseTransport: baseTr,
				PinnedHosts:   []string{"cdn.example"},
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
					host, _, _ := net.SplitHostPort(addr)
					if host == "other.example" {
						host = ipC
					}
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

			// 1. Warm healthy idle connections to both other.example (ipC) and cdn.example (ipA).
			if code, body, reused := doGet(scheme + "://other.example/1"); code != 200 || body != "C" || reused {
				t.Fatalf("warm other.example: code=%d body=%q reused=%v", code, body, reused)
			}
			if code, body, reused := doGet(scheme + "://cdn.example/1"); code != 200 || body != "A" || reused {
				t.Fatalf("warm cdn.example: code=%d body=%q reused=%v", code, body, reused)
			}

			// Mark ipA bad on cdn.example: cdn.example's idle socket must be evicted,
			// while other.example's warm idle socket MUST remain reused!
			et.MarkBadIP("cdn.example", ipA)

			if code, body, reused := doGet(scheme + "://other.example/2"); code != 200 || body != "C" || !reused {
				t.Fatalf("other.example after MarkBadIP(cdn, ipA): code=%d body=%q reused=%v, want reused=true", code, body, reused)
			}
			if code, body, _ := doGet(scheme + "://cdn.example/2"); code != 200 || body != "B" {
				t.Fatalf("cdn.example after MarkBadIP(cdn, ipA): code=%d body=%q, want 200 B", code, body)
			}
			if aHits.Load() != 1 {
				t.Fatalf("bad ipA received extra hit after MarkBadIP: aHits=%d", aHits.Load())
			}

			// 2. Verify HTTP 503 deferred eviction (WatchingBody.Close) evicts cdn.example's
			// 503 keep-alive socket while keeping other.example's warm idle socket intact!
			et.ClearBadIPs()
			if code, body, reused := doGet(scheme + "://other.example/3"); code != 200 || body != "C" || reused {
				t.Fatalf("re-warm other.example: code=%d body=%q reused=%v", code, body, reused)
			}
			et.rrCounter.Store(0)
			failA.Store(true)
			if code, body, _ := doGet(scheme + "://cdn.example/503"); code != 503 || body != "busy" {
				t.Fatalf("expected 503 from ipA: code=%d body=%q", code, body)
			}
			if !et.IsBadIP("cdn.example", ipA) {
				t.Fatal("expected 503 to mark ipA bad")
			}

			if code, body, reused := doGet(scheme + "://other.example/4"); code != 200 || body != "C" || !reused {
				t.Fatalf("other.example after 503 on cdn.example: code=%d body=%q reused=%v, want reused=true", code, body, reused)
			}
			if code, body, _ := doGet(scheme + "://cdn.example/after-503"); code != 200 || body != "B" {
				t.Fatalf("cdn.example after 503: code=%d body=%q, want 200 B", code, body)
			}
		})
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
