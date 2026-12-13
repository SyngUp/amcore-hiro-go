package amcore

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestNormalizeStationID(t *testing.T) {
	cases := []struct {
		in     string
		wantID string
		wantSF string
	}{
		{"978194965", "ra.978194965", ""},
		{"ra.978194965", "ra.978194965", ""},
		{"https://music.apple.com/us/station/apple-music-1/ra.978194965", "ra.978194965", "us"},
		{"https://music.apple.com/jp/station/ra.1498157166", "ra.1498157166", "jp"},
	}
	for _, tc := range cases {
		id, sf, err := NormalizeStationID(tc.in)
		if err != nil || id != tc.wantID || sf != tc.wantSF {
			t.Fatalf("NormalizeStationID(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.in, id, sf, err, tc.wantID, tc.wantSF)
		}
	}
	for _, bad := range []string{"", "https://music.apple.com/us/song/foo/12345", "ra.", "ra.bad/id"} {
		if _, _, err := NormalizeStationID(bad); err == nil {
			t.Fatalf("expected error for invalid station %q", bad)
		}
	}
	if !IsRadioKeyURI("skd://linear/abc123") || IsRadioKeyURI("skd://itunes.apple.com/P000000000/s1/e1") {
		t.Fatal("unexpected IsRadioKeyURI result")
	}
}

func makeSelfSignedDERCert(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "radio-fps-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	return der
}

func TestRadioStationPlayAssetCertAndKeyRequestValidation(t *testing.T) {
	certDER := makeSelfSignedDERCert(t)
	var certHits int
	var gotKeyPayload map[string]string
	var gotKeySig string

	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/catalog/us/stations/ra.978194965":
			if r.Header.Get("Origin") != "" || r.Header.Get("Referer") != "" {
				t.Errorf("Android AMP radio request must not send Origin/Referer")
			}
			if r.Header.Get("Authorization") != "Bearer TEST_API_JWT" || r.Header.Get("Media-User-Token") != "TEST_MUT" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{
					map[string]any{
						"id": "ra.978194965",
						"attributes": map[string]any{
							"name":                "Apple Music 1",
							"isLive":              true,
							"kind":                "streaming",
							"stationProviderName": "Apple Music",
							"supportedDrms":       []string{"fairplay"},
							"artwork":             map[string]any{"url": "https://example.com/{w}x{h}.jpg"},
							"playParams":          map[string]any{"id": "ra.978194965", "kind": "radioStation"},
						},
					},
				},
			})
		case r.URL.Path == "/v1/play/assets":
			if r.URL.Query().Get("keyFormat") != RadioPlayKeyFormat {
				t.Errorf("keyFormat = %q, want %q", r.URL.Query().Get("keyFormat"), RadioPlayKeyFormat)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": map[string]any{
					"assets": []any{
						map[string]any{
							"url":                       "https://stream.example.com/live/master.m3u8",
							"keyServerUrl":              RadioFPSURL,
							"fairPlayKeyCertificateUrl": "https://certs.example.com/fps.cer",
						},
					},
				},
			})
		case r.URL.Path == "/fps.cer":
			certHits++
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(certDER)
		case r.URL.Path == "/v1/radio/streaming-key-delivery":
			gotKeySig = r.Header.Get("X-Apple-ActionSignature")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotKeyPayload)
			w.Header().Set("Content-Type", "application/json")
			// Return status 0 with a syntactically invalid CKC to verify payload construction
			// without needing the server RSA private key.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  0,
				"license": base64.StdEncoding.EncodeToString([]byte("short")),
			})
		default:
			http.NotFound(w, r)
		}
	})

	// Seed cached Android AMP tokens directly so the mock exercises the radio endpoints.
	cl.tokMu.Lock()
	cl.cacheMediaToken("TEST_MUT", time.Now())
	cl.apiToken = "TEST_API_JWT"
	cl.apiTokenExp = float64(time.Now().Add(time.Hour).Unix())
	cl.tokMu.Unlock()

	info, err := cl.RadioStation(context.Background(), "https://music.apple.com/us/station/apple-music-1/ra.978194965", "")
	if err != nil {
		t.Fatalf("RadioStation: %v", err)
	}
	if info.StationID != "ra.978194965" || !info.IsLive || info.Name != "Apple Music 1" {
		t.Fatalf("unexpected station info: %+v", info)
	}

	asset, err := cl.RadioPlayAsset(context.Background(), info.PlayParams)
	if err != nil {
		t.Fatalf("RadioPlayAsset: %v", err)
	}
	if asset.KeyServerURL != RadioFPSURL || asset.CertURL != "https://certs.example.com/fps.cer" {
		t.Fatalf("unexpected radio asset: %+v", asset)
	}

	// Certificate fetch is cached across calls.
	c1, err := cl.RadioCertificate(context.Background(), asset.CertURL)
	if err != nil || len(c1) != len(certDER) {
		t.Fatalf("RadioCertificate #1: len=%d err=%v", len(c1), err)
	}
	c2, err := cl.RadioCertificate(context.Background(), asset.CertURL)
	if err != nil || len(c2) != len(certDER) || certHits != 1 {
		t.Fatalf("RadioCertificate #2: len=%d hits=%d err=%v", len(c2), certHits, err)
	}

	// FetchRadioKey rejects non-linear key URIs and non-allowlisted servers.
	if _, err := cl.FetchRadioKey(context.Background(), "skd://itunes.apple.com/bad", certDER, RadioFPSURL, ""); err == nil {
		t.Fatal("expected error for non-linear radio key URI")
	}
	if _, err := cl.FetchRadioKey(context.Background(), "skd://linear/k1", certDER, "https://evil.example/fps", ""); err == nil {
		t.Fatal("expected error for untrusted radio key server")
	}

	// Verify wire payload format (challenge, uri, key-system, event) and NoSign.
	_, err = cl.FetchRadioKey(context.Background(), "skd://linear/k1", certDER, RadioFPSURL, "")
	if err == nil || !strings.Contains(err.Error(), "CKC") {
		t.Fatalf("expected CKC parse error on synthetic short license, got %v", err)
	}
	if gotKeySig != "" {
		t.Fatalf("radio key request must not send X-Apple-ActionSignature, got %q", gotKeySig)
	}
	if gotKeyPayload["uri"] != "skd://linear/k1" || gotKeyPayload["key-system"] != RadioKeySystem ||
		gotKeyPayload["event"] != RadioDefaultEvent || gotKeyPayload["challenge"] == "" {
		t.Fatalf("unexpected radio key payload: %+v", gotKeyPayload)
	}
}
