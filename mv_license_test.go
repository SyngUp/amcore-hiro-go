package amcore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestManagerWebPlaybackMusicVideoAndAcquireDRMLicense(t *testing.T) {
	t.Parallel()
	var wpHits atomic.Int32
	var licHits atomic.Int32
	var refreshAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/webPlayback":
			wpHits.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req["salableAdamId"] {
			case "1600001":
				_, _ = w.Write([]byte(`{"songList":[{"hls-playlist-url":"https://mvod.itunes.apple.com/mv.m3u8","hls-key-cert-url":"https://s.mzstatic.com/cert.bin"}]}`))
			case "1600002":
				_, _ = w.Write([]byte(`{"failureType":"3076","customerMessage":"region blocked"}`))
			default:
				_, _ = w.Write([]byte(`{"failureType":"2002","customerMessage":"expired"}`))
			}
		case "/acquireWebPlaybackLicense":
			licHits.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req["adamId"] {
			case "1600001":
				if req["key-system"] != ampapi.KeySystemPlayReady {
					t.Errorf("key-system = %v, want %s", req["key-system"], ampapi.KeySystemPlayReady)
				}
				_, _ = w.Write([]byte(`{"status":0,"license":"AQIDBA=="}`))
			case "1600002":
				_, _ = w.Write([]byte(`{"status":3077,"customerMessage":"unavailable"}`))
			case "1600004":
				_, _ = w.Write([]byte(`{"status":0,"errorCode":"3076","customerMessage":"region blocked"}`))
			case "1600005":
				_, _ = w.Write([]byte(`{"status":-1,"errorCode":3077,"customerMessage":"withdrawn"}`))
			case "1600006":
				_, _ = w.Write([]byte(`{"status":0,"errorCode":2002,"customerMessage":"expired"}`))
			default:
				_, _ = w.Write([]byte(`{"status":-1001,"errorCode":"-1001","customerMessage":"rejected"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	amp := ampapi.NewClient(ampapi.Config{
		HTTPClient:            srv.Client(),
		APIBase:               srv.URL,
		WebPlaybackURL:        srv.URL + "/webPlayback",
		WebPlaybackLicenseURL: srv.URL + "/acquireWebPlaybackLicense",
		AllowInsecureHTTP:     true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-tok", time.Now().Add(time.Hour), nil
		},
	})

	id, err := fairplay.IdentityFromUsername("mv-test@example.com")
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
	offlineStoreHTTP := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			refreshAttempts.Add(1)
			return nil, errors.New("offline-store-refresh")
		}),
	}
	cl, err := NewClient(prof, sess, ClientOptions{
		HTTPClient:       offlineStoreHTTP,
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

	ctx := WithRegion(context.Background(), "jp")
	mv, err := mgr.WebPlaybackMusicVideo(ctx, "1600001")
	if err != nil || mv.HLSPlaylistURL != "https://mvod.itunes.apple.com/mv.m3u8" {
		t.Fatalf("WebPlaybackMusicVideo = %+v, err=%v", mv, err)
	}
	if _, err := mgr.WebPlaybackMusicVideo(ctx, "1600002"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("WebPlaybackMusicVideo(3076) err = %v, want ErrRegionalUnavailable", err)
	}
	if _, err := mgr.WebPlaybackMusicVideo(ctx, ""); err == nil {
		t.Fatal("expected error for empty adamID")
	}

	lic, err := mgr.AcquireDRMLicense(WithAccount(context.Background(), "acct-jp"), "1600001", ampapi.KeySystemPlayReady, "data:text/plain;charset=UTF-16;base64,QQ==", []byte("pr-challenge"))
	if err != nil || string(lic) != "\x01\x02\x03\x04" {
		t.Fatalf("AcquireDRMLicense = %x, err=%v", lic, err)
	}
	if _, err := mgr.AcquireDRMLicense(ctx, "1600002", ampapi.KeySystemPlayReady, "uri", []byte("c")); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("AcquireDRMLicense(3077) err = %v, want ErrRegionalUnavailable", err)
	}
	if _, err := mgr.AcquireDRMLicense(ctx, "1600004", ampapi.KeySystemPlayReady, "uri", []byte("c")); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("AcquireDRMLicense(status=0 errorCode=3076) err = %v, want ErrRegionalUnavailable", err)
	}
	if _, err := mgr.AcquireDRMLicense(ctx, "1600005", ampapi.KeySystemPlayReady, "uri", []byte("c")); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("AcquireDRMLicense(status=-1 errorCode=3077) err = %v, want ErrRegionalUnavailable", err)
	}
	_, err = mgr.AcquireDRMLicense(ctx, "1600003", ampapi.KeySystemWidevine, "uri", []byte("c"))
	var licErr ampapi.LicenseError
	if !errors.As(err, &licErr) || licErr.Status != -1001 {
		t.Fatalf("AcquireDRMLicense(-1001) err = %v, want ampapi.LicenseError", err)
	}
	if _, err := mgr.AcquireDRMLicense(ctx, "1600001", ampapi.KeySystemPlayReady, "uri", nil); err == nil {
		t.Fatal("expected error for empty challenge")
	}
	if _, err := mgr.WebPlaybackMusicVideo(WithRegion(context.Background(), "us"), "1600001"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("WebPlaybackMusicVideo(unknown region) err = %v, want ErrAccountNotFound", err)
	}

	// status=0, errorCode=2002 must trigger token refresh retry rather than returning LicenseError.
	if _, err := mgr.AcquireDRMLicense(ctx, "1600006", ampapi.KeySystemWidevine, "uri", []byte("c")); err == nil {
		t.Fatal("expected error for status=0 errorCode=2002")
	} else if errors.As(err, &licErr) {
		t.Fatalf("status=0 errorCode=2002 must not return LicenseError, got %v", err)
	}
	if refreshAttempts.Load() == 0 {
		t.Fatal("status=0 errorCode=2002 did not trigger media-user-token refresh retry")
	}
	if wpHits.Load() < 2 || licHits.Load() < 5 {
		t.Fatalf("unexpected hit counts wp=%d lic=%d", wpHits.Load(), licHits.Load())
	}
}
