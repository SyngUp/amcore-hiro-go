package amcore

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestDispatchReturnsErrNoHLSPlaylistAndM3U8CachesIt(t *testing.T) {
	t.Parallel()
	var dispatchCalls atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dispatchCalls.Add(1)
		body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict>` +
			`<key>songId</key><string>1436643507</string>` +
			`<key>assets</key><array><dict><key>flavor</key><string>HQ</string><key>URL</key><string>https://streamingaudio.itunes.apple.com/track.plus.aac.a.m4p</string></dict></array>` +
			`</dict></array></dict></plist>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	cl := newDispatchTestClient(t, rt)
	if _, err := cl.Dispatch(context.Background(), "1436643507"); !errors.Is(err, ErrNoHLSPlaylist) {
		t.Fatalf("Client.Dispatch(legacy .m4p) err = %v, want ErrNoHLSPlaylist", err)
	}

	dispatchCalls.Store(0)
	mgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true, DisableStoreGate: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()
	mgr.accounts = []*managedAccount{{id: "acct-in", region: "in", client: cl}}
	mgr.defaultAccount = "acct-in"

	ctx := WithAccount(context.Background(), "in")
	if _, err := mgr.M3U8(ctx, "1436643507"); !errors.Is(err, ErrNoHLSPlaylist) {
		t.Fatalf("first M3U8 err = %v, want ErrNoHLSPlaylist", err)
	}
	if _, err := mgr.M3U8(ctx, "1436643507"); !errors.Is(err, ErrNoHLSPlaylist) {
		t.Fatalf("second M3U8 err = %v, want cached ErrNoHLSPlaylist", err)
	}
	if dispatchCalls.Load() != 1 {
		t.Fatalf("dispatch calls = %d, want 1 (negative cached)", dispatchCalls.Load())
	}

	mgr.InvalidateM3U8(ctx, "1436643507")
	if _, err := mgr.M3U8(ctx, "1436643507"); !errors.Is(err, ErrNoHLSPlaylist) {
		t.Fatalf("post-invalidate M3U8 err = %v, want ErrNoHLSPlaylist", err)
	}
	if dispatchCalls.Load() != 2 {
		t.Fatalf("dispatch calls after invalidate = %d, want 2", dispatchCalls.Load())
	}
}

func TestManagerWebPlaybackVariantsCacheAndFetchKeyRouting(t *testing.T) {
	t.Parallel()
	var wpHits atomic.Int32
	var licHits atomic.Int32
	var fpsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/webPlayback":
			wpHits.Add(1)
			_, _ = w.Write([]byte(`{"songList":[{
				"hls-key-cert-url":"https://s.mzstatic.com/skdtool_2021_certbundle.bin",
				"assets":[
					{"flavor":"30:cbcp256","URL":"https://aod-ssl.itunes.apple.com/track.cphq.aac.wa.m3u8","metadata":{"bitRate":192,"sampleRate":44100}},
					{"flavor":"34:cbcp64","URL":"https://aod-ssl.itunes.apple.com/track.cpsl.aac.wa.m3u8","metadata":{"bitRate":56,"sampleRate":44100}},
					{"flavor":"28:ctrp256","URL":"https://aod-ssl.itunes.apple.com/track.rphq.aac.wa.m3u8","metadata":{"bitRate":192,"sampleRate":44100}}
				]
			}]}`))
		case "/acquireWebPlaybackLicense":
			licHits.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["key-system"] != "com.apple.fps" {
				t.Errorf("key-system = %v, want com.apple.fps", req["key-system"])
			}
			// Return a structured rejection so we verify routing without needing a real Apple FPS cert/CKC.
			_, _ = w.Write([]byte(`{"status":3077,"customerMessage":"unavailable"}`))
		default:
			fpsHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	amp := ampapi.NewClient(ampapi.Config{
		APIBase:               srv.URL,
		WebPlaybackURL:        srv.URL + "/webPlayback",
		WebPlaybackLicenseURL: srv.URL + "/acquireWebPlaybackLicense",
		AllowInsecureHTTP:     true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-tok", time.Now().Add(time.Hour), nil
		},
	})

	id, err := fairplay.IdentityFromUsername("wp-test@example.com")
	if err != nil {
		t.Fatalf("IdentityFromUsername: %v", err)
	}
	prof := &account.DeviceProfile{
		AndroidID:  id.AndroidID,
		GUID:       id.GUID,
		Storefront: "143462-9,29",
		State: account.StateBody{
			Profile:       account.ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	sess := &account.StoreSession{
		GUID:           id.GUID,
		DSID:           "1234567890",
		PasswordToken:  "tok",
		MediaUserToken: "test-media-user-token-0123456789",
		Storefront:     "143462-9,29",
		Cookies:        &account.CookieJar{},
	}
	cl, err := NewClient(prof, sess, ClientOptions{
		HTTPClient:       srv.Client(),
		AMPClient:        amp,
		DisableStoreGate: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	mgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true, DisableStoreGate: true, AMPClient: amp})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()
	mgr.accounts = []*managedAccount{{id: "acct-jp", region: "jp", client: cl}}
	mgr.defaultAccount = "acct-jp"

	ctx := WithAccount(context.Background(), "jp")
	variants, err := mgr.WebPlaybackVariants(ctx, "1436643507")
	if err != nil {
		t.Fatalf("WebPlaybackVariants: %v", err)
	}
	if len(variants) != 2 || variants[0].Audio != "audio-stereo-192" || variants[1].Audio != "audio-HE-stereo-56" {
		t.Fatalf("variants = %+v, want [audio-stereo-192, audio-HE-stereo-56]", variants)
	}
	// Second call hits cache.
	if _, err := mgr.WebPlaybackVariants(ctx, "1436643507"); err != nil {
		t.Fatalf("cached WebPlaybackVariants: %v", err)
	}
	if wpHits.Load() != 1 {
		t.Fatalf("webPlayback hits = %d, want 1", wpHits.Load())
	}
	// InvalidateM3U8 evicts cached WebPlayback variants too.
	mgr.InvalidateM3U8(ctx, "1436643507")
	if _, err := mgr.WebPlaybackVariants(ctx, "1436643507"); err != nil {
		t.Fatalf("post-invalidate WebPlaybackVariants: %v", err)
	}
	if wpHits.Load() != 2 {
		t.Fatalf("webPlayback hits after invalidate = %d, want 2", wpHits.Load())
	}

	if !IsWebPlaybackKeyURI("skd://itunes.apple.com/afs_1436643507_31_a_Music128/v4/50/3f/ae/id") {
		t.Fatal("expected afs_ key URI to be recognized as WebPlayback key URI")
	}
	if IsWebPlaybackKeyURI("skd://itunes.apple.com/P000000000/s1/e1/c22") {
		t.Fatal("expected Enhanced HLS key URI not to be recognized as WebPlayback key URI")
	}

	// Verify FetchKey routes afs_ key URIs to acquireWebPlaybackLicense (not /music/fps)
	// and maps status 3077 to ErrRegionalUnavailable.
	cl.certDER = makeTestFPSCertDER(t)
	_, err = cl.FetchKey(context.Background(), "1436643507", "skd://itunes.apple.com/afs_1436643507_31_a_Music128/v4/50/3f/ae/id")
	if !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("FetchKey(afs_, status=3077) err = %v, want ErrRegionalUnavailable", err)
	}
	if licHits.Load() != 1 || fpsHits.Load() != 0 {
		t.Fatalf("licHits=%d fpsHits=%d, want 1 / 0", licHits.Load(), fpsHits.Load())
	}
}

func TestIsPoolFailoverErrorHandlesAmpapiRequestError(t *testing.T) {
	t.Parallel()
	if !isPoolFailoverError(context.Background(), &ampapi.RequestError{StatusCode: http.StatusServiceUnavailable}) {
		t.Fatalf("expected HTTP 503 ampapi.RequestError to trigger pool failover")
	}
	if !isPoolFailoverError(context.Background(), &ampapi.RequestError{StatusCode: http.StatusTooManyRequests}) {
		t.Fatalf("expected HTTP 429 ampapi.RequestError to trigger pool failover")
	}
	if isPoolFailoverError(context.Background(), &ampapi.RequestError{StatusCode: http.StatusBadRequest}) {
		t.Fatalf("HTTP 400 ampapi.RequestError must not trigger pool failover")
	}
}

func makeTestFPSCertDER(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return der
}
