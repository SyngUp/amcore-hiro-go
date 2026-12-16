package amcore

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/schedule"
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
							"fairPlayKeyCertificateUrl": "https://certs.apple.com/fps.cer",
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
	if asset.KeyServerURL != RadioFPSURL || asset.CertURL != "https://certs.apple.com/fps.cer" {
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

func TestRadioStationClassificationNextTracksAndMultiEndpointLicenses(t *testing.T) {
	if st, v := ClassifyStation(&RadioStationInfo{IsLive: true, MediaKind: "video"}); st != StationTypeLive || !v {
		t.Fatalf("live video = (%q, %v)", st, v)
	}
	if st, v := ClassifyStation(&RadioStationInfo{StreamingRadioSubType: "Episode", PlayParams: map[string]any{"mediaType": float64(1)}}); st != StationTypeEpisode || !v {
		t.Fatalf("episode video = (%q, %v)", st, v)
	}
	if st, v := ClassifyStation(&RadioStationInfo{Kind: "editorial", PlayParams: map[string]any{"format": "tracks"}}); st != StationTypeTracks || v {
		t.Fatalf("tracks = (%q, %v)", st, v)
	}
	if st, v := ClassifyStation(&RadioStationInfo{PlayParams: map[string]any{"format": "stream"}}); st != StationTypeStream || v {
		t.Fatalf("stream = (%q, %v)", st, v)
	}

	if !IsAllowedRadioKeyServer("https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense") {
		t.Fatal("expected acquireWebPlaybackLicense allowed")
	}
	if !IsAllowedRadioKeyServer("https://play.itunes.apple.com/WebObjects/MZPlay.woa/podcast/hls/license/streaming/start") {
		t.Fatal("expected podcast license allowed")
	}
	if IsAllowedRadioKeyServer("https://play.itunes.apple.com/WebObjects/../v1/radio/streaming-key-delivery") {
		t.Fatal("expected traversal rejected")
	}
	if IsAllowedRadioCertURL("https://evil.example/cert.cer") || !IsAllowedRadioCertURL("https://is1-ssl.mzstatic.com/cert.cer") {
		t.Fatal("unexpected cert allowlist result")
	}
	if !IsGeoblockedRadioURL("https://events.applemusic.com/nogeo/master.m3u8") || IsGeoblockedRadioURL("https://events.applemusic.com/live/master.m3u8") {
		t.Fatal("unexpected geoblock detection")
	}
	iv, err := ParseRadioHexIV("0x1a2b")
	if err != nil || len(iv) != 16 || iv[14] != 0x1a || iv[15] != 0x2b {
		t.Fatalf("ParseRadioHexIV = %x, %v", iv, err)
	}

	streamingPayload, err := BuildRadioLicensePayload([]byte("SPC"), "skd://itunes.apple.com/P1/s1/e1", RadioKeyOptions{
		KeyServerURL:             "https://play.itunes.apple.com/v1/hls/streaming-key-delivery",
		KeyServerQueryParameters: map[string]any{"extra": "val"},
	})
	if err != nil {
		t.Fatalf("streaming payload: %v", err)
	}
	if !strings.Contains(string(streamingPayload), `"streaming-request"`) || !strings.Contains(string(streamingPayload), `"extra":"val"`) {
		t.Fatalf("unexpected streaming payload: %s", streamingPayload)
	}
	podcastPayload, err := BuildRadioLicensePayload([]byte("SPC"), "skd://itunes.apple.com/P1/s1/e1", RadioKeyOptions{
		KeyServerURL: "https://play.itunes.apple.com/WebObjects/MZPlay.woa/podcast/hls/license/streaming/start",
		StationID:    "ra.12345",
	})
	if err != nil || !strings.Contains(string(podcastPayload), `"license-requests"`) || !strings.Contains(string(podcastPayload), `"adam-id":"ra.12345"`) {
		t.Fatalf("unexpected podcast payload: %s, %v", podcastPayload, err)
	}

	var nextTracksCalls int
	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/me/stations/next-tracks/ra.999":
			nextTracksCalls++
			w.Header().Set("Content-Type", "application/json")
			if nextTracksCalls == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{
						map[string]any{"id": "101", "type": "songs", "attributes": map[string]any{"name": "Track A", "artistName": "Artist A"}},
						map[string]any{"id": "102", "type": "songs", "attributes": map[string]any{"name": "Track B", "artistName": "Artist B"}},
					},
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{
						map[string]any{"id": "102", "type": "songs", "attributes": map[string]any{"name": "Track B", "artistName": "Artist B"}},
						map[string]any{"id": "103", "type": "songs", "attributes": map[string]any{"name": "Track C", "artistName": "Artist C"}},
					},
				})
			}
		case r.URL.Path == "/v1/play/assets":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": map[string]any{
					"assets": []any{
						map[string]any{
							"url": "https://events.applemusic.com/nogeo/master.m3u8",
						},
					},
				},
			})
		case r.URL.Path == "/nogeo/master.m3u8":
			_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-aac-256",NAME="Main",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS="avc1.640028",AUDIO="audio-aac-256"
video_1080.m3u8
`))
		default:
			http.NotFound(w, r)
		}
	})
	cl.tokMu.Lock()
	cl.cacheMediaToken("TEST_MUT", time.Now())
	cl.apiToken = "TEST_API_JWT"
	cl.apiTokenExp = float64(time.Now().Add(time.Hour).Unix())
	cl.tokMu.Unlock()

	tracks, err := cl.RadioStationNextTracks(context.Background(), "ra.999", 3)
	if err != nil || len(tracks) != 3 || tracks[0].ID != "101" || tracks[2].ID != "103" {
		t.Fatalf("RadioStationNextTracks = %+v, %v", tracks, err)
	}
	clearAsset, err := cl.RadioPlayAsset(context.Background(), map[string]any{"id": "ra.free", "hasDrm": false})
	if err != nil || clearAsset.HasDRM || clearAsset.KeyServerURL != "" {
		t.Fatalf("clear radio asset = %+v, %v", clearAsset, err)
	}
	resolved, err := cl.ResolveRadioPlaylist(context.Background(), clearAsset.HLSURL, "auto", "1080p", true)
	if err != nil || !resolved.IsVideo || !resolved.IsDualTrack || !resolved.Geoblocked ||
		!strings.HasSuffix(resolved.MediaURL, "/video_1080.m3u8") || !strings.HasSuffix(resolved.AudioURL, "/audio.m3u8") {
		t.Fatalf("ResolveRadioPlaylist = %+v, %v", resolved, err)
	}
}

func TestRadioKeyWithOptionsClonesQueryParamsOnCancel(t *testing.T) {
	certDER := makeSelfSignedDERCert(t)
	certStarted := make(chan struct{})
	releaseCert := make(chan struct{})
	postDone := make(chan map[string]any, 1)

	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cert.der":
			close(certStarted)
			<-releaseCert
			_, _ = w.Write(certDER)
		case "/v1/hls/streaming-key-delivery":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			postDone <- body
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
	mgr := &Manager{
		accounts: []*managedAccount{
			{name: "default", region: "us", client: cl},
		},
		keys:    NewKeyStore("", 16),
		flights: make(map[string]*keyFlight),
	}
	params := map[string]any{
		"token":  "initial",
		"nested": map[string]string{"k": "v1"},
		"tags":   []string{"a", "b"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = mgr.RadioKeyWithOptions(ctx, "default", "skd://hls/1", "https://static.apple.com/cert.der", RadioKeyOptions{
			KeyServerURL:             "https://play.itunes.apple.com/v1/hls/streaming-key-delivery",
			KeyServerQueryParameters: params,
		})
	}()
	<-certStarted
	cancel()
	wg.Wait()
	// Mutating caller's map and nested typed map/slice after cancellation must not race or affect the detached flight.
	params["token"] = "mutated"
	params["nested"].(map[string]string)["k"] = "v2"
	params["tags"].([]string)[0] = "z"
	close(releaseCert)

	body := <-postDone
	sr, _ := body["streaming-request"].(map[string]any)
	keys, _ := sr["streaming-keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("unexpected streaming-keys: %+v", body)
	}
	entry, _ := keys[0].(map[string]any)
	tags, _ := entry["tags"].([]any)
	if entry["token"] != "initial" || entry["nested"].(map[string]any)["k"] != "v1" || len(tags) != 2 || tags[0] != "a" {
		t.Fatalf("detached flight observed caller mutation: %+v", entry)
	}
}

func TestFetchRadioKeyPreservesCooldownAndTopLevelSessionFailure(t *testing.T) {
	certDER := makeSelfSignedDERCert(t)
	noRetryCtx := schedule.WithMaxRetries(context.Background(), 0)

	cl429 := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := cl429.FetchRadioKeyWithOptions(noRetryCtx, "skd://hls/1", certDER, RadioKeyOptions{
		KeyServerURL: "https://play.itunes.apple.com/v1/hls/streaming-key-delivery",
	})
	if st, ok := mediahttp.Cooldown(err); !ok || st.StatusCode != http.StatusTooManyRequests || st.RetryAfter != 60*time.Second {
		t.Fatalf("expected 429 cooldown RetryAfter=60s, got (%+v, %v) err=%v", st, ok, err)
	}

	cl5002 := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errorCode":5002}`))
	})
	_, err = cl5002.FetchRadioKeyWithOptions(noRetryCtx, "skd://hls/1", certDER, RadioKeyOptions{
		KeyServerURL: "https://play.itunes.apple.com/v1/hls/streaming-key-delivery",
	})
	if !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expected ErrSessionExpired for top-level errorCode=5002, got %v", err)
	}

	// Radio AMP, FPS cert, and playlist endpoints must also preserve 429 cooldown.
	clAll429 := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "15")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	clAll429.apiToken = "tok"
	clAll429.apiTokenExp = float64(time.Now().Add(time.Hour).Unix())
	clAll429.mediaToken = "mut"
	clAll429.tokFetched = time.Now()
	clAll429.tokExpires = time.Now().Add(time.Hour)
	if _, err := clAll429.RadioStation(noRetryCtx, "ra.978194965", "us"); err == nil {
		t.Fatal("expected AMP 429 error")
	} else if st, ok := mediahttp.Cooldown(err); !ok || st.RetryAfter != 15*time.Second {
		t.Fatalf("radio AMP lost cooldown: (%+v, %v) err=%v", st, ok, err)
	}
	if _, err := clAll429.RadioCertificate(noRetryCtx, "https://static.apple.com/cert.der"); err == nil {
		t.Fatal("expected cert 429 error")
	} else if st, ok := mediahttp.Cooldown(err); !ok || st.RetryAfter != 15*time.Second {
		t.Fatalf("radio cert lost cooldown: (%+v, %v) err=%v", st, ok, err)
	}
	if _, err := clAll429.ResolveRadioPlaylist(noRetryCtx, "https://example.org/master.m3u8", "aac", "best", false); err == nil {
		t.Fatal("expected playlist 429 error")
	} else if st, ok := mediahttp.Cooldown(err); !ok || st.RetryAfter != 15*time.Second {
		t.Fatalf("radio playlist lost cooldown: (%+v, %v) err=%v", st, ok, err)
	}
}

func TestPlaybackAccountRadioKeyWithOptions(t *testing.T) {
	certDER := makeSelfSignedDERCert(t)
	var gotBody map[string]any
	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cert.der":
			_, _ = w.Write(certDER)
		case "/v1/hls/streaming-key-delivery":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
	acct := &managedAccount{id: "a1", name: "default", region: "us", client: cl}
	mgr := &Manager{
		accounts:       []*managedAccount{acct},
		defaultAccount: "a1",
		keys:           NewKeyStore("", 16),
		flights:        make(map[string]*keyFlight),
	}
	bound, err := mgr.BindPlayback("default")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bound.RadioKeyWithOptions(context.Background(), "", "skd://hls/1", "https://static.apple.com/cert.der", RadioKeyOptions{
		KeyServerURL:             "https://play.itunes.apple.com/v1/hls/streaming-key-delivery",
		StationID:                "ra.12345",
		KeyServerQueryParameters: map[string]any{"asset-id": "bound-asset"},
	})
	sr, _ := gotBody["streaming-request"].(map[string]any)
	keys, _ := sr["streaming-keys"].([]any)
	if len(keys) != 1 || keys[0].(map[string]any)["asset-id"] != "bound-asset" {
		t.Fatalf("PlaybackAccount.RadioKeyWithOptions lost query parameters: %+v", gotBody)
	}
}

func TestResolveRadioPlaylistMixedAudioRedirectAndOversize(t *testing.T) {
	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mixed/master.m3u8":
			_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,CODECS="avc1.640028",AUDIO="audio-stereo-256"
video.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"
audio.m3u8
`))
		case "/live":
			http.Redirect(w, r, "https://example.org/cdn/master.m3u8", http.StatusFound)
		case "/cdn/master.m3u8":
			_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"
audio.m3u8
`))
		case "/huge.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\",AUDIO=\"audio-stereo-64\"\nlow.m3u8\n"))
			_, _ = w.Write([]byte(strings.Repeat("#padding\n", (maxRadioResponseBytes/9)+10)))
		default:
			http.NotFound(w, r)
		}
	})

	mixed, err := cl.ResolveRadioPlaylist(context.Background(), "https://example.org/mixed/master.m3u8", "aac", "best", false)
	if err != nil || mixed.IsVideo || !strings.HasSuffix(mixed.MediaURL, "/audio.m3u8") {
		t.Fatalf("mixed preferVideo=false = %+v, %v; want audio.m3u8", mixed, err)
	}

	redir, err := cl.ResolveRadioPlaylist(context.Background(), "https://example.org/live", "aac", "best", false)
	if err != nil || redir.MediaURL != "https://example.org/cdn/audio.m3u8" || redir.HLSURL != "https://example.org/live" {
		t.Fatalf("redirect resolve = %+v, %v; want MediaURL=https://example.org/cdn/audio.m3u8", redir, err)
	}

	if _, err := cl.ResolveRadioPlaylist(context.Background(), "https://example.org/huge.m3u8", "aac", "best", false); err == nil {
		t.Fatal("expected error for oversized radio playlist")
	}
}
