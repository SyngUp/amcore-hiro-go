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
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	artHost = "example.com"
	artURL  = "http://example.com/5000.png"
	ipA     = "192.0.2.1"
	ipB     = "192.0.2.2"
	ipC     = "192.0.2.3"
)

func artDNS(ips ...string) func(context.Context, string) ([]net.IPAddr, error) {
	return func(context.Context, string) ([]net.IPAddr, error) {
		var out []net.IPAddr
		for _, ip := range ips {
			out = append(out, net.IPAddr{IP: net.ParseIP(ip)})
		}
		return out, nil
	}
}

func artEdge(t *testing.T, servers map[string]*httptest.Server, ips ...string) *EdgeTransport {
	t.Helper()
	edge := NewCoverEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{},
		LookupIPAddr:  artDNS(ips...),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			srv := servers[host]
			if srv == nil {
				return nil, fmt.Errorf("unexpected target %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}, CoverIPPoolOptions{})
	t.Cleanup(edge.CloseIdleConnections)
	return edge
}

func artServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestCoverPoolWinnerReuse(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%v", h2), func(t *testing.T) {
			t.Parallel()
			var aHits, bHits atomic.Int32
			hold := make(chan struct{})
			started := make(chan struct{})
			newServer := func(h http.HandlerFunc) *httptest.Server {
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Host != artHost || r.TLS.ServerName != artHost || (r.ProtoMajor == 2) != h2 {
						t.Errorf("Host=%s SNI=%s proto=%s", r.Host, r.TLS.ServerName, r.Proto)
					}
					h(w, r)
				}))
				srv.EnableHTTP2 = h2
				srv.StartTLS()
				t.Cleanup(srv.Close)
				return srv
			}
			slow := newServer(func(w http.ResponseWriter, r *http.Request) {
				aHits.Add(1)
				if r.URL.Path == "/held" {
					close(started)
					select {
					case <-hold:
					case <-r.Context().Done():
					}
					return
				}
				<-r.Context().Done()
			})
			// A loopback response can beat the client's WroteRequest hook.
			// Make the first TTFB sample measurable without a timing sleep.
			bothWritten := make(chan struct{})
			fast := newServer(func(w http.ResponseWriter, r *http.Request) {
				bHits.Add(1)
				select {
				case <-bothWritten:
					io.WriteString(w, "fast")
				case <-r.Context().Done():
				}
			})
			roots := x509.NewCertPool()
			roots.AddCert(fast.Certificate())
			disable := !h2
			var lookups atomic.Int32
			edge := NewCoverEdgeTransport(EdgeTransportOptions{
				BaseTransport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: h2},
				DisableHTTP2:  &disable,
				LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
					lookups.Add(1)
					return artDNS(ipA, ipB)(ctx, host)
				},
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					target := slow
					if addr == ipB+":443" {
						target = fast
					}
					return (&net.Dialer{}).DialContext(ctx, network, target.Listener.Addr().String())
				},
			}, CoverIPPoolOptions{})
			defer edge.CloseIdleConnections()
			defer close(hold)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if h2 {
				// Keep an independent stream alive in the old HTTP/2 pool.
				go func() {
					req, _ := http.NewRequestWithContext(ctx, "GET", "https://example.com/held", nil)
					if resp, err := edge.Client().Do(req); err == nil {
						resp.Body.Close()
					}
				}()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			var stats []CoverFetchStats
			p := CoverPolicy{StagedHedging: true, HeaderHedgeDelay: 60 * time.Millisecond, OnFetchStats: func(s CoverFetchStats) { stats = append(stats, s) }}
			var reused atomic.Bool
			var writes atomic.Int32
			for i := 0; i < 2; i++ {
				trace := &httptrace.ClientTrace{}
				if i == 0 {
					trace.WroteRequest = func(info httptrace.WroteRequestInfo) {
						if info.Err == nil && writes.Add(1) == 2 { // primary and hedge
							close(bothWritten)
						}
					}
				} else {
					trace.GotConn = func(info httptrace.GotConnInfo) { reused.Store(info.Reused) }
				}
				data, _, err := FetchCoverWithPolicy(httptrace.WithClientTrace(ctx, trace), edge, []string{"https://user:secret@example.com/5000.png?key=hidden"}, CoverFetchOptions{Size: "5000"}, p)
				if err != nil || string(data) != "fast" {
					t.Fatalf("fetch %d: %q %v", i, data, err)
				}
			}
			want := int32(1)
			if h2 {
				want++
			}
			if !reused.Load() || aHits.Load() != want || bHits.Load() != 2 || lookups.Load() != want+1 {
				t.Fatalf("reused=%t A=%d B=%d DNS=%d", reused.Load(), aHits.Load(), bHits.Load(), lookups.Load())
			}
			if len(stats) != 2 || stats[0].Host != artHost || stats[0].Size != "5000" || stats[0].PrimaryIP != ipA || stats[0].WinnerIP != ipB || !slices.Equal(stats[0].HedgeIPs, []string{ipB}) || stats[0].Bytes != 4 || stats[0].TTFB <= 0 || stats[0].Total < 60*time.Millisecond || len(stats[0].SoftDemotedIPs) != 0 || stats[1].PrimaryIP != ipB || stats[1].Attempts != 1 || strings.Contains(fmt.Sprint(stats), "secret") || edge.IsBadIP(artHost, ipA) {
				t.Fatalf("stats=%+v", stats)
			}
		})
	}
}

func TestCoverPoolOrderAndGeneration(t *testing.T) {
	t.Parallel()
	now := time.Now()
	var pins []netip.Addr
	var proxy string
	et := NewCoverEdgeTransport(EdgeTransportOptions{
		PinnedHosts: []string{artHost}, PinnedIPs: func() []netip.Addr { return pins },
		ProxyURL:     func() string { return proxy },
		LookupIPAddr: artDNS(ipA, "::ffff:"+ipA, ipB, ipC),
	}, CoverIPPoolOptions{})
	et.now = func() time.Time { return now }
	defer et.CloseIdleConnections()
	et.syncProxy()
	origin := coverOrigin{"http", artHost, "80", 0}
	route := func(ips ...string) *coverRoute {
		t.Helper()
		origin.generation = et.cover.generation
		r, err := et.coverRoute(t.Context(), origin)
		if err != nil || !slices.Equal(r.ips, ips) {
			t.Fatalf("route=%v err=%v want=%v", r, err, ips)
		}
		return r
	}
	old := route(ipA, ipB, ipC)
	et.learnCover(old, ipC, []string{ipB})
	route(ipC, ipA, ipB)
	now = now.Add(time.Second)
	et.MarkBadIP("EXAMPLE.COM.", ipC)
	route(ipA, ipB)
	et.cover.soft[badIPKey(artHost, ipA)] = now.Add(2 * time.Minute)
	route(ipB, ipA)
	now = now.Add(3 * time.Minute)
	route(ipA, ipB, ipC)
	et.learnCover(old, ipC, nil)
	et.lookupIPAddr = artDNS(ipA, ipB)
	route(ipA, ipB)
	et.lookupIPAddr = artDNS(ipA, ipB, ipC, "2001:db8::1")
	route(ipA, "2001:db8::1", ipB, ipC)
	et.learnCover(old, ipC, nil)
	now = now.Add(11 * time.Minute)
	route(ipA, "2001:db8::1", ipB, ipC)
	for i := 0; i < maxCoverPools+1; i++ {
		_, err := et.coverTransport(coverPoolKey{origin, fmt.Sprintf("192.0.2.%d", i+1)}, false)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(et.cover.entries) != maxCoverPools || et.cover.entries[coverPoolKey{origin, ipA}] != nil {
		t.Fatal("LRU eviction failed")
	}
	for _, change := range []func(){
		func() { pins = []netip.Addr{netip.MustParseAddr(ipB), netip.MustParseAddr(ipA)}; et.syncPinnedIPs() },
		func() { proxy = "http://localhost:1234"; et.syncProxy() },
	} {
		et.learnCover(old, ipB, nil)
		if _, err := et.coverTransport(coverPoolKey{old.coverOrigin, ipB}, false); err != nil {
			t.Fatal(err)
		}
		change()
		et.learnCover(old, ipA, []string{ipB})
		et.markBadIP(artHost, ipB, old)
		if _, err := et.coverTransport(coverPoolKey{old.coverOrigin, ipB}, false); !errors.Is(err, errCoverRouteChanged) {
			t.Fatal(err)
		}
		if len(et.cover.entries)+len(et.cover.preferred)+len(et.cover.soft)+len(et.badIPs) != 0 {
			t.Fatal("stale pool or late learning")
		}
		old = route(ipB, ipA)
	}
}

func TestCoverBypassesPoolWithProxy(t *testing.T) {
	t.Parallel()
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() {
			t.Error("expected proxy request")
		}
		io.WriteString(w, "proxy")
	})
	proxy, _ := url.Parse(srv.URL)
	for _, dynamic := range []bool{false, true} {
		opts := EdgeTransportOptions{BaseTransport: &http.Transport{Proxy: http.ProxyURL(proxy)}, LookupIPAddr: func(context.Context, string) ([]net.IPAddr, error) {
			t.Error("proxy bypassed")
			return nil, errors.New("unexpected DNS")
		}}
		if dynamic {
			opts.ProxyURL = func() string { return srv.URL }
		}
		et := NewCoverEdgeTransport(opts, CoverIPPoolOptions{})
		var stats CoverFetchStats
		data, _, err := FetchCoverWithPolicy(t.Context(), et, []string{artURL}, CoverFetchOptions{}, CoverPolicy{StagedHedging: true, OnFetchStats: func(s CoverFetchStats) { stats = s }})
		if err != nil || string(data) != "proxy" || stats.WinnerIP != "" || stats.PrimaryIP != "" || len(et.cover.entries)+len(et.badIPs)+len(et.cover.preferred) != 0 {
			t.Fatalf("proxy %q %v %+v", data, err, stats)
		}
		et.CloseIdleConnections()
	}
}

func TestCoverRedirectUsesTargetRoute(t *testing.T) {
	t.Parallel()
	first := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://other.example.com/art", http.StatusFound)
	})
	second := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "other.example.com" {
			t.Error(r.Host)
		}
		io.WriteString(w, "target")
	})
	et := artEdge(t, map[string]*httptest.Server{ipA: first, ipB: second}, ipA)
	et.lookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host == artHost {
			return artDNS(ipA)(ctx, host)
		}
		return artDNS(ipB)(ctx, host)
	}
	var redirects atomic.Int32
	data, _, err := FetchCover(t.Context(), et, []string{artURL}, CoverFetchOptions{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			redirects.Add(1)
			if req.URL.Hostname() != "other.example.com" || len(via) != 1 {
				return errors.New("unexpected redirect")
			}
			return nil
		},
	})
	if err != nil || string(data) != "target" || redirects.Load() != 1 || len(et.cover.preferred) != 0 {
		t.Fatalf("data %q redirects=%d err=%v", data, redirects.Load(), err)
	}
}

func TestCoverLateGenerationResponse(t *testing.T) {
	t.Parallel()
	var pin atomic.Value
	pin.Store(ipA)
	ready, release := make(chan struct{}), make(chan struct{})
	old := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(ready)
		select {
		case <-release:
			io.WriteString(w, "old")
		case <-r.Context().Done():
		}
	})
	current := artServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "current") })
	edge := artEdge(t, map[string]*httptest.Server{ipA: old, ipB: current}, ipA, ipB)
	edge.pinnedHosts = map[string]struct{}{artHost: {}}
	edge.pinnedIPs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr(pin.Load().(string))} }
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := FetchCover(ctx, edge, []string{artURL}, CoverFetchOptions{})
		done <- err
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	pin.Store(ipB)
	data, _, err := FetchCover(ctx, edge, []string{artURL}, CoverFetchOptions{})
	close(release)
	lateErr := <-done
	if err != nil || lateErr != nil || string(data) != "current" || edge.cover.preferred[artHost].ip != ipB || len(edge.cover.entries) != 1 {
		t.Fatalf("winner=%v err=%v late=%v", edge.cover.preferred, err, lateErr)
	}
}

func TestCoverPooledSerialFallbackPastMultipleRefusedEdges(t *testing.T) {
	t.Parallel()
	const ipD = "192.0.2.4"
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		io.WriteString(w, "fourth-ip-ok")
	})
	// First three resolved addresses fail TCP connect immediately; fourth succeeds.
	edge := artEdge(t, map[string]*httptest.Server{ipD: srv}, ipA, ipB, ipC, ipD)
	var stats CoverFetchStats
	data, ct, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{}, CoverPolicy{
		StagedHedging: true,
		MaxHedges:     2,
		OnFetchStats:  func(s CoverFetchStats) { stats = s },
	})
	if err != nil || string(data) != "fourth-ip-ok" || ct != "image/jpeg" {
		t.Fatalf("FetchCoverWithPolicy = (%q, %q, %v), want (fourth-ip-ok, image/jpeg, nil)", data, ct, err)
	}
	if stats.WinnerIP != ipD || stats.Attempts != 4 || stats.Retries != 3 || stats.Hedges != 0 {
		t.Fatalf("expected 4 serial attempts reaching ipD, got %+v", stats)
	}
	if !edge.IsBadIP(artHost, ipA) || !edge.IsBadIP(artHost, ipB) || !edge.IsBadIP(artHost, ipC) || edge.IsBadIP(artHost, ipD) {
		t.Fatalf("expected failed dial IPs marked bad and ipD healthy")
	}
	// Next fetch must hit sticky winner ipD on the very first attempt.
	data2, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{}, CoverPolicy{
		StagedHedging: true,
		OnFetchStats:  func(s CoverFetchStats) { stats = s },
	})
	if err != nil || string(data2) != "fourth-ip-ok" || stats.Attempts != 1 || stats.PrimaryIP != ipD {
		t.Fatalf("sticky follow-up = (%q, %v), stats=%+v", data2, err, stats)
	}
}

// Keep positional literals used by callers source-compatible.
var (
	_ = EdgeTransportOptions{0, nil, nil, nil, 0, 0, 0, 0, nil, nil, nil, nil}
	_ = CoverFetchOptions{0, 0, 0, 0, 0, "", nil, nil, nil, nil, nil}
	_ = CoverEvent{"", "", "", nil}
)
