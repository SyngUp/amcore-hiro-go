package account

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestHTTPClientWithAppleRoots(t *testing.T) {
	t.Parallel()

	t.Run("nil client gets Apple roots", func(t *testing.T) {
		t.Parallel()
		cl, cleanup := httpClientWithAppleRoots(nil)
		defer cleanup()
		tr, ok := cl.Transport.(*http.Transport)
		if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs != SystemAndAppleRootCAs() {
			t.Fatalf("expected *http.Transport with SystemAndAppleRootCAs")
		}
	})

	t.Run("already configured transport takes fast path", func(t *testing.T) {
		t.Parallel()
		base := defaultAccountHTTPClient()
		got, cleanup := httpClientWithAppleRoots(base)
		defer cleanup()
		if got != base {
			t.Fatalf("expected fast path returning base client unchanged")
		}
	})

	t.Run("http.Transport preserves Proxy while adding Apple roots", func(t *testing.T) {
		t.Parallel()
		proxyCalled := false
		baseTr := &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				proxyCalled = true
				return nil, nil
			},
		}
		base := &http.Client{Transport: baseTr}
		got, cleanup := httpClientWithAppleRoots(base)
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

	t.Run("opaque custom RoundTripper is returned unchanged", func(t *testing.T) {
		t.Parallel()
		base := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK}, nil
		})}
		got, cleanup := httpClientWithAppleRoots(base)
		defer cleanup()
		if got != base {
			t.Fatal("expected opaque custom RoundTripper client to be returned unchanged")
		}
	})
}
