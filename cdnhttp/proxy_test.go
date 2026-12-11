package cdnhttp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/account"
)

func TestProxyTransportHotSwapEvictsIdleConns(t *testing.T) {
	t.Parallel()

	var p1Hits, p2Hits atomic.Int32
	proxy1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p1Hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("from-proxy-1"))
	}))
	defer proxy1.Close()

	proxy2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p2Hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("from-proxy-2"))
	}))
	defer proxy2.Close()

	var mu sync.Mutex
	curProxy := proxy1.URL

	client := NewProxyHTTPClient(func() string {
		mu.Lock()
		defer mu.Unlock()
		return curProxy
	}, ProxyOptions{})

	getBody := func() string {
		resp, err := client.Get("http://example.invalid/ping")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if got := getBody(); got != "from-proxy-1" {
		t.Fatalf("body = %q, want from-proxy-1", got)
	}

	mu.Lock()
	curProxy = proxy2.URL
	mu.Unlock()

	if got := getBody(); got != "from-proxy-2" {
		t.Fatalf("body after hot-swap = %q, want from-proxy-2", got)
	}
	if p1Hits.Load() != 1 || p2Hits.Load() != 1 {
		t.Fatalf("proxy hits = (%d, %d), want (1, 1)", p1Hits.Load(), p2Hits.Load())
	}
}

func TestProxyTransportGSAScopedAppleRoots(t *testing.T) {
	t.Parallel()

	pt := NewProxyTransport(nil, ProxyOptions{})
	if pt.gsaTransport == nil {
		t.Fatal("expected gsaTransport to be initialized by default")
	}
	if pt.transport.TLSClientConfig != nil && pt.transport.TLSClientConfig.RootCAs == account.SystemAndAppleRootCAs() {
		t.Fatal("standard transport must not use Apple Root CAs globally")
	}
	if pt.gsaTransport.TLSClientConfig == nil || pt.gsaTransport.TLSClientConfig.RootCAs != account.SystemAndAppleRootCAs() {
		t.Fatal("gsaTransport must trust Apple Root CAs")
	}

	gsaReq, _ := http.NewRequest(http.MethodGet, "https://gsa.apple.com/grandslam/GsService2", nil)
	if pt.transportForRequest(gsaReq) != pt.gsaTransport {
		t.Fatal("expected gsa.apple.com to route to gsaTransport")
	}

	otherReq, _ := http.NewRequest(http.MethodGet, "https://play.itunes.apple.com/WebObjects/MZPlay.woa/music/fps", nil)
	if pt.transportForRequest(otherReq) != pt.transport {
		t.Fatal("expected non-GSA host to route to standard transport")
	}
}

func TestSanitizeProxyErrorRedactsAllFormsAndPreservesUnwrap(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("dial tcp 127.0.0.1:9999: connection refused")
	rawPass := "p@ss w/ord+1"
	qPass := url.QueryEscape(rawPass)
	pPass := url.PathEscape(rawPass)

	// 1. Standalone SanitizeProxyError redacts embedded URL passwords (raw, query-escaped, path-escaped)
	// and preserves Unwrap().
	baseErr := fmt.Errorf(
		"proxyconnect tcp: http://alice:%s@127.0.0.1:8080 raw=%s q=%s p=%s: %w",
		pPass, rawPass, qPass, pPass, sentinel,
	)
	sanitized := SanitizeProxyError(baseErr)
	msg := sanitized.Error()
	for _, secret := range []string{rawPass, qPass, pPass} {
		if strings.Contains(msg, secret) {
			t.Fatalf("sanitized error leaked secret %q in %q", secret, msg)
		}
	}
	if !errors.Is(sanitized, sentinel) {
		t.Fatalf("expected errors.Is(sanitized, sentinel) to be true")
	}

	// 2. Proxy-aware sanitization redacts even when only the password appears without scheme://user:.
	proxyURL, err := ParseProxyURL("http://alice:" + pPass + "@127.0.0.1:8080")
	if err != nil {
		t.Fatalf("ParseProxyURL: %v", err)
	}
	bareErr := fmt.Errorf("auth failed for %s / %s / %s: %w", rawPass, qPass, pPass, sentinel)
	sanitized2 := sanitizeProxyErrorWithURL(bareErr, proxyURL)
	msg2 := sanitized2.Error()
	for _, secret := range []string{rawPass, qPass, pPass} {
		if strings.Contains(msg2, secret) {
			t.Fatalf("sanitizeProxyErrorWithURL leaked secret %q in %q", secret, msg2)
		}
	}
	if !errors.Is(sanitized2, sentinel) {
		t.Fatalf("expected errors.Is(sanitized2, sentinel) to be true")
	}
}

func TestParseProxyURLValidationAndNoLeak(t *testing.T) {
	t.Parallel()

	if u, err := ParseProxyURL(""); err != nil || u != nil {
		t.Fatalf("ParseProxyURL(\"\") = (%v, %v), want (nil, nil)", u, err)
	}
	for _, valid := range []string{
		"http://127.0.0.1:8080",
		"https://user:secret@proxy.example:8443",
		"socks5://127.0.0.1:1080",
		"socks5h://u:p@127.0.0.1:1080/",
	} {
		if u, err := ParseProxyURL(valid); err != nil || u == nil {
			t.Fatalf("ParseProxyURL(%q) failed: %v", valid, err)
		}
	}
	if _, err := ParseProxyURL("ftp://user:TopSecret99@proxy.example:21"); err == nil {
		t.Fatal("expected unsupported scheme to fail")
	} else if strings.Contains(err.Error(), "TopSecret99") {
		t.Fatalf("validation error leaked secret: %v", err)
	}
}
