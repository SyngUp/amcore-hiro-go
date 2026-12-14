package account

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestEmbeddedAppleRootCAs(t *testing.T) {
	t.Parallel()

	wantFingerprints := map[string]string{
		"Apple Root CA":      "b0b1730ecbc7ff4505142c49f1295e6eda6bcaed7e2c68c5be91b5a11001f024",
		"Apple Root CA - G2": "c2b9b042dd57830e7d117dac55ac8ae19407d38e41d88f3215bc3a890444a050",
		"Apple Root CA - G3": "63343abfb89a6a03ebb57e9b3f5fa7be7c4f5c756f3017b3a8c488c3653e9179",
	}

	rest := AppleRootCAsPEM()
	seen := map[string]bool{}
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			t.Fatalf("unexpected PEM block type %q", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("parse embedded cert: %v", err)
		}
		if !cert.IsCA {
			t.Fatalf("embedded cert %q is not a CA", cert.Subject.CommonName)
		}
		sum := sha256.Sum256(cert.Raw)
		gotFP := hex.EncodeToString(sum[:])
		wantFP, ok := wantFingerprints[cert.Subject.CommonName]
		if !ok {
			t.Fatalf("unexpected embedded cert %q", cert.Subject.CommonName)
		}
		if gotFP != wantFP {
			t.Fatalf("%q SHA-256 = %s, want %s", cert.Subject.CommonName, gotFP, wantFP)
		}
		seen[cert.Subject.CommonName] = true
	}
	if len(seen) != len(wantFingerprints) {
		t.Fatalf("parsed %d embedded Apple Root CAs, want %d", len(seen), len(wantFingerprints))
	}
}

func TestIsAppleGSAHost(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		want bool
	}{
		{"gsa.apple.com", true},
		{"GSA.APPLE.COM.", true},
		{" gsas.apple.com ", true},
		{"gsd.apple.com", true},
		{"GSD.APPLE.COM.", true},
		{"p01.gsa.apple.com", true},
		{"p01.gsd.apple.com", true},
		{"init.itunes.apple.com", false},
		{"auth.itunes.apple.com", false},
		{"amp-api.music.apple.com", false},
		{"fakegsa.apple.com", false},
		{"fakegsd.apple.com", false},
		{"gsa.apple.com.evil.com", false},
		{"gsd.apple.com.evil.com", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsAppleGSAHost(tc.host); got != tc.want {
			t.Errorf("IsAppleGSAHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestWithAppleRootCAsPreservesCallerRootsAndOptions(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	baseTr := srv.Client().Transport.(*http.Transport)
	origCfg := baseTr.TLSClientConfig.Clone()
	origCfg.NextProtos = []string{"http/1.1"}

	augmented := WithAppleRootCAs(origCfg)
	if augmented == origCfg {
		t.Fatal("WithAppleRootCAs returned the caller's tls.Config without cloning")
	}
	if len(augmented.NextProtos) != 1 || augmented.NextProtos[0] != "http/1.1" {
		t.Fatalf("NextProtos = %v, want [http/1.1]", augmented.NextProtos)
	}

	// Verify caller-supplied TLS test server root is preserved.
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: augmented}}
	defer cl.CloseIdleConnections()
	resp, err := cl.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET test TLS server with augmented roots failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGSAPreservesWrappedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	blocked := errors.New("blocked by host")
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, blocked
	})
	for _, base := range []*http.Client{nil, {}} {
		cl, cleanup := httpClientForGSA(base)
		defer cleanup()
		if _, err := cl.Get("https://gsa.apple.com/"); !errors.Is(err, blocked) {
			t.Fatalf("transport lost: %v", err)
		}
		other, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
		if cl.CheckRedirect == nil || cl.CheckRedirect(other, nil) == nil {
			t.Fatal("accepted a redirect outside GSA")
		}
	}
}

func TestHTTPClientForGSA(t *testing.T) {
	t.Parallel()

	t.Run("nil client gets Apple roots and GSA redirect guard", func(t *testing.T) {
		t.Parallel()
		cl, cleanup := httpClientForGSA(nil)
		defer cleanup()
		tr, ok := cl.Transport.(*http.Transport)
		if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs != SystemAndAppleRootCAs() {
			t.Fatalf("expected *http.Transport with SystemAndAppleRootCAs")
		}
		if cl.CheckRedirect == nil {
			t.Fatal("expected GSA redirect guard on CheckRedirect")
		}
	})

	t.Run("http.Transport preserves Proxy without mutating caller", func(t *testing.T) {
		t.Parallel()
		proxyCalled := false
		baseTr := &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				proxyCalled = true
				return nil, nil
			},
		}
		base := &http.Client{Transport: baseTr}
		got, cleanup := httpClientForGSA(base)
		defer cleanup()
		if got == base {
			t.Fatal("expected cloned client for transport without Apple roots")
		}
		clonedTr := got.Transport.(*http.Transport)
		if clonedTr.TLSClientConfig == nil || clonedTr.TLSClientConfig.RootCAs != SystemAndAppleRootCAs() {
			t.Fatal("expected cloned transport to have SystemAndAppleRootCAs")
		}
		if baseTr.TLSClientConfig != nil && baseTr.TLSClientConfig.RootCAs != nil {
			t.Fatal("caller's base transport RootCAs was mutated")
		}
		req, _ := http.NewRequest(http.MethodGet, "https://gsa.apple.com/", nil)
		_, _ = clonedTr.Proxy(req)
		if !proxyCalled {
			t.Fatal("cloned transport did not preserve caller Proxy callback")
		}
	})

	t.Run("opaque custom RoundTripper is preserved with GSA redirect guard", func(t *testing.T) {
		t.Parallel()
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK}, nil
		})
		base := &http.Client{Transport: rt}
		got, cleanup := httpClientForGSA(base)
		defer cleanup()
		if got.Transport == nil {
			t.Fatal("expected caller Transport to be preserved")
		}
		if got.CheckRedirect == nil {
			t.Fatal("expected GSA redirect guard on cloned client")
		}
	})

	t.Run("transportCloner wrapper gets Apple roots while preserving proxy", func(t *testing.T) {
		t.Parallel()
		proxyCalled := false
		inner := &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				proxyCalled = true
				return nil, nil
			},
		}
		wrapper := testClonableTransport{inner: inner}
		got, cleanup := httpClientForGSA(&http.Client{Transport: wrapper})
		defer cleanup()
		clonedTr, ok := got.Transport.(*http.Transport)
		if !ok || clonedTr.TLSClientConfig == nil || clonedTr.TLSClientConfig.RootCAs != SystemAndAppleRootCAs() {
			t.Fatalf("expected cloned *http.Transport with SystemAndAppleRootCAs, got %T", got.Transport)
		}
		req, _ := http.NewRequest(http.MethodGet, "https://gsa.apple.com/", nil)
		_, _ = clonedTr.Proxy(req)
		if !proxyCalled {
			t.Fatal("expected wrapped transport Proxy to be preserved")
		}
	})

	t.Run("redirect guard blocks non-GSA and non-HTTPS targets", func(t *testing.T) {
		t.Parallel()
		cl, cleanup := httpClientForGSA(nil)
		defer cleanup()

		for _, okRaw := range []string{
			"https://gsas.apple.com/grandslam",
			"https://gsd.apple.com/grandslam/MidService/startMachineProvisioning",
			"https://p01.gsd.apple.com/grandslam",
		} {
			okReq, _ := http.NewRequest(http.MethodGet, okRaw, nil)
			if err := cl.CheckRedirect(okReq, nil); err != nil {
				t.Fatalf("expected %q redirect to be allowed, got: %v", okRaw, err)
			}
		}
		for _, raw := range []string{
			"https://example.com/hijack",
			"https://auth.itunes.apple.com/other",
			"http://gsa.apple.com/downgrade",
			"http://gsd.apple.com/downgrade",
		} {
			badReq, _ := http.NewRequest(http.MethodGet, raw, nil)
			if err := cl.CheckRedirect(badReq, nil); err == nil {
				t.Errorf("expected redirect to %q to be refused", raw)
			}
		}
	})
}

func TestAnnotateGSATLSError(t *testing.T) {
	t.Parallel()

	ua := x509.UnknownAuthorityError{}
	wrapped := annotateGSATLSError(ua)
	if !errors.As(wrapped, &x509.UnknownAuthorityError{}) {
		t.Fatalf("annotateGSATLSError lost x509.UnknownAuthorityError in error chain")
	}
	if !strings.Contains(wrapped.Error(), "Apple GSA private root CA") {
		t.Fatalf("unexpected annotated error: %v", wrapped)
	}

	other := errors.New("dial tcp: i/o timeout")
	if got := annotateGSATLSError(other); got != other {
		t.Fatalf("non-authority error was unexpectedly rewritten: %v", got)
	}
}

type testClonableTransport struct{ inner *http.Transport }

func (w testClonableTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return w.inner.RoundTrip(r)
}

func (w testClonableTransport) CloneTransport() *http.Transport {
	return w.inner.Clone()
}
