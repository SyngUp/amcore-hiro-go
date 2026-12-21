package amcore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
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

func makeMVTestClient(t *testing.T, username, storefront, dsid, mut string, amp *ampapi.Client, storeRT http.RoundTripper) *Client {
	t.Helper()
	id, err := fairplay.IdentityFromUsername(username)
	if err != nil {
		t.Fatalf("IdentityFromUsername(%s): %v", username, err)
	}
	prof := &account.DeviceProfile{
		AndroidID:  id.AndroidID,
		GUID:       id.GUID,
		Storefront: storefront,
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
		DSID:           dsid,
		PasswordToken:  "tok",
		MediaUserToken: mut,
		Storefront:     storefront,
		Cookies:        &account.CookieJar{},
	}
	if storeRT == nil {
		storeRT = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("offline-store")
		})
	}
	cl, err := NewClient(prof, sess, ClientOptions{
		HTTPClient:       &http.Client{Transport: storeRT},
		AMPClient:        amp,
		DisableStoreGate: true,
	})
	if err != nil {
		t.Fatalf("NewClient(%s): %v", username, err)
	}
	return cl
}

func TestMVErrorChainsPreserved(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch r.URL.Path {
		case "/webPlayback":
			switch req["salableAdamId"] {
			case "wp-2002":
				_, _ = w.Write([]byte(`{"failureType":"2002","customerMessage":"token rejected"}`))
			case "wp-5002":
				_, _ = w.Write([]byte(`{"failureType":"5002","customerMessage":"session invalid"}`))
			case "wp-3058":
				_, _ = w.Write([]byte(`{"failureType":"3058","customerMessage":"device limit"}`))
			case "wp-3076":
				_, _ = w.Write([]byte(`{"failureType":"3076","customerMessage":"region blocked"}`))
			default:
				http.NotFound(w, r)
			}
		case "/acquireWebPlaybackLicense":
			switch req["adamId"] {
			case "lic-2002":
				_, _ = w.Write([]byte(`{"failureType":"2002","customerMessage":"token rejected"}`))
			case "lic-3058":
				_, _ = w.Write([]byte(`{"status":3058,"customerMessage":"device limit"}`))
			case "lic-3077":
				_, _ = w.Write([]byte(`{"status":3077,"customerMessage":"withdrawn"}`))
			case "lic-5002":
				_, _ = w.Write([]byte(`{"status":5002,"customerMessage":"session expired"}`))
			default:
				http.NotFound(w, r)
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

	// Store refresh returning 401 -> account.ErrSessionExpired.
	expiredStore := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{},
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})
	cl := makeMVTestClient(t, "errchain@example.com", "143462-9,29", "1001", "tok-initial-0123456789012345", amp, expiredStore)
	// Bypass SAP/apiToken failure path by also testing direct second-attempt rejection:
	// First check 5002, 3058, 3076 on WebPlaybackMusicVideo (no token refresh needed).
	if _, err := cl.WebPlaybackMusicVideo(t.Context(), "wp-5002"); !errors.Is(err, ErrSessionExpired) || !errors.Is(err, account.ErrSessionExpired) {
		t.Fatalf("wp-5002 err = %v, want ErrSessionExpired / account.ErrSessionExpired", err)
	} else {
		var pe ampapi.PlaybackError
		if !errors.As(err, &pe) || pe.FailureType != "5002" {
			t.Fatalf("wp-5002 lost ampapi.PlaybackError: %v", err)
		}
	}
	if _, err := cl.WebPlaybackMusicVideo(t.Context(), "wp-3058"); !errors.Is(err, ErrDeviceLimitReached) {
		t.Fatalf("wp-3058 err = %v, want ErrDeviceLimitReached", err)
	}
	if _, err := cl.WebPlaybackMusicVideo(t.Context(), "wp-3076"); !errors.Is(err, ErrRegionalUnavailable) || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("wp-3076 err = %v, want ErrRegionalUnavailable + ampapi.IsRegionUnavailable", err)
	}

	// AcquireDRMLicense error chains.
	if _, err := cl.AcquireDRMLicense(t.Context(), "lic-3058", ampapi.KeySystemPlayReady, "uri", []byte("c")); !errors.Is(err, ErrDeviceLimitReached) {
		t.Fatalf("lic-3058 err = %v, want ErrDeviceLimitReached", err)
	}
	if _, err := cl.AcquireDRMLicense(t.Context(), "lic-5002", ampapi.KeySystemPlayReady, "uri", []byte("c")); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("lic-5002 err = %v, want ErrSessionExpired", err)
	}
	if _, err := cl.AcquireDRMLicense(t.Context(), "lic-3077", ampapi.KeySystemPlayReady, "uri", []byte("c")); !errors.Is(err, ErrRegionalUnavailable) || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("lic-3077 err = %v, want ErrRegionalUnavailable + ampapi.IsRegionUnavailable", err)
	}

	// Direct classifyMVPlaybackError on 2002 preserves BOTH ErrSessionExpired and ampapi.IsUserTokenRejected.
	pe2002 := ampapi.PlaybackError{Endpoint: "webPlayback", FailureType: "2002", CustomerMessage: "expired"}
	wrapped := classifyMVPlaybackError(pe2002)
	if !errors.Is(wrapped, ErrSessionExpired) || !errors.Is(wrapped, account.ErrSessionExpired) || !ampapi.IsUserTokenRejected(wrapped) {
		t.Fatalf("classifyMVPlaybackError(2002) = %v, want ErrSessionExpired + IsUserTokenRejected", wrapped)
	}
	var gotPE ampapi.PlaybackError
	if !errors.As(wrapped, &gotPE) || gotPE.FailureType != "2002" {
		t.Fatalf("classifyMVPlaybackError(2002) lost PlaybackError: %v", wrapped)
	}

	// wrapMVMediaTokenError on second attempt with ErrUnauthorized maps to ErrSessionExpired too.
	if err := wrapMVMediaTokenError(1, ErrUnauthorized); !errors.Is(err, ErrSessionExpired) || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrapMVMediaTokenError(1, ErrUnauthorized) = %v, want ErrSessionExpired + ErrUnauthorized", err)
	}

	// extractRadioLicenseCKC preserves ErrDeviceLimitReached, ErrRegionalUnavailable, and ErrSessionExpired.
	if _, err := extractRadioLicenseCKC(map[string]any{"status": float64(3058)}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrDeviceLimitReached) {
		t.Fatalf("extractRadioLicenseCKC(3058) = %v, want ErrDeviceLimitReached", err)
	}
	if _, err := extractRadioLicenseCKC(map[string]any{"status": float64(3076), "customerMessage": "blocked"}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrRegionalUnavailable) || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("extractRadioLicenseCKC(3076) = %v, want ErrRegionalUnavailable + IsRegionUnavailable", err)
	}
	if _, err := extractRadioLicenseCKC(map[string]any{"status": float64(2002)}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("extractRadioLicenseCKC(2002) = %v, want ErrSessionExpired", err)
	}
}

func TestManagerMVPoolFailoverSingleflightCacheAndEAFP(t *testing.T) {
	t.Parallel()
	var wpHits atomic.Int32
	var licHits atomic.Int32
	gate := make(chan struct{})
	firstEntered := make(chan struct{})
	var enteredOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Apple-Music-User-Token")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch r.URL.Path {
		case "/webPlayback":
			wpHits.Add(1)
			id, _ := req["salableAdamId"].(string)
			switch {
			case tok == "tok-jp-bad-0123456789012345":
				_, _ = w.Write([]byte(`{"failureType":"5002","customerMessage":"session expired"}`))
			case tok == "tok-us-peer-012345678901234" && (id == "mv-jp-only-1" || id == "mv-jp-only-2"):
				_, _ = w.Write([]byte(`{"failureType":"3076","customerMessage":"region blocked"}`))
			case id == "mv-coalesce":
				enteredOnce.Do(func() { close(firstEntered) })
				<-gate
				_, _ = w.Write([]byte(`{"songList":[{"hls-playlist-url":"https://mvod.itunes.apple.com/coalesce.m3u8"}]}`))
			default:
				_, _ = w.Write([]byte(`{"songList":[{"hls-playlist-url":"https://mvod.itunes.apple.com/` + tok + `/` + id + `.m3u8"}]}`))
			}
		case "/acquireWebPlaybackLicense":
			licHits.Add(1)
			if tok == "tok-jp-bad-0123456789012345" {
				_, _ = w.Write([]byte(`{"status":5002,"customerMessage":"session expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"license":"AQIDBA=="}`))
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

	var (
		obsMu    sync.Mutex
		outcomes []string
		routes   []PlaybackRouteEvent
		refusals []CrossRegionRefusalEvent
		hits     []PlaybackCacheEvent
	)
	mgr, err := Open(t.TempDir(), ManagerOptions{
		DisableDiskKeyCache: true,
		DisableStoreGate:    true,
		AMPClient:           amp,
		CrossRegionMode:     CrossRegionEAFP,
		OnAccountOutcome: func(accountID string, err error) {
			obsMu.Lock()
			if err != nil {
				outcomes = append(outcomes, accountID+":"+err.Error())
			} else {
				outcomes = append(outcomes, accountID+":ok")
			}
			obsMu.Unlock()
		},
		OnPlaybackRoute: func(_ context.Context, ev PlaybackRouteEvent) {
			obsMu.Lock()
			routes = append(routes, ev)
			obsMu.Unlock()
		},
		OnCrossRegionRefusal: func(_ context.Context, ev CrossRegionRefusalEvent) {
			obsMu.Lock()
			refusals = append(refusals, ev)
			obsMu.Unlock()
		},
		OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
			obsMu.Lock()
			hits = append(hits, ev)
			obsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	clBad := makeMVTestClient(t, "jp-bad@example.com", "143462-9,29", "2001", "tok-jp-bad-0123456789012345", amp, nil)
	clGood := makeMVTestClient(t, "jp-good@example.com", "143462-9,29", "2002", "tok-jp-good-012345678901234", amp, nil)
	clUS := makeMVTestClient(t, "us-peer@example.com", "143441-1,29", "2003", "tok-us-peer-012345678901234", amp, nil)

	aBad := &managedAccount{id: "jp-bad", name: "jp-bad", region: "jp", client: clBad}
	aGood := &managedAccount{id: "jp-good", name: "jp-good", region: "jp", client: clGood}
	aUS := &managedAccount{id: "us-peer", name: "us-peer", region: "us", client: clUS}
	mgr.accounts = []*managedAccount{aBad, aGood, aUS}
	mgr.defaultAccount = "jp-bad"
	mgr.lbCursor.Store(0) // deterministic start on jp-bad

	// 1) Same-region failover: jp-bad returns 5002 -> degrades jp-bad, fails over to jp-good.
	ctxJP := WithRegion(t.Context(), "jp")
	got, err := mgr.WebPlaybackMusicVideo(ctxJP, "mv-failover")
	if err != nil {
		t.Fatalf("WebPlaybackMusicVideo failover: %v", err)
	}
	if got.HLSPlaylistURL != "https://mvod.itunes.apple.com/tok-jp-good-012345678901234/mv-failover.m3u8" {
		t.Fatalf("unexpected failover URL: %+v", got)
	}
	if !aBad.isDegraded(mgr.now()) {
		t.Fatal("jp-bad should be degraded after ErrSessionExpired")
	}

	// Second call hits bounded LRU memory cache (zero extra HTTP calls).
	beforeHits := wpHits.Load()
	gotCached, err := mgr.WebPlaybackMusicVideo(ctxJP, "mv-failover")
	if err != nil || gotCached != got || wpHits.Load() != beforeHits {
		t.Fatalf("cached WebPlaybackMusicVideo = %+v, err=%v, wpHits=%d (want %d)", gotCached, err, wpHits.Load(), beforeHits)
	}
	obsMu.Lock()
	cacheHitCount := len(hits)
	obsMu.Unlock()
	if cacheHitCount == 0 {
		t.Fatal("expected OnPlaybackCacheHit for cached MV webPlayback")
	}

	// Invalidate forces re-fetch.
	mgr.InvalidateWebPlaybackMusicVideo(ctxJP, "mv-failover")
	if _, err := mgr.WebPlaybackMusicVideo(ctxJP, "mv-failover"); err != nil || wpHits.Load() != beforeHits+1 {
		t.Fatalf("post-invalidate fetch err=%v wpHits=%d", err, wpHits.Load())
	}

	// 2) Concurrent singleflight coalescing under -race.
	beforeCoalesce := wpHits.Load()
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			v, err := mgr.WebPlaybackMusicVideo(ctxJP, "mv-coalesce")
			if err != nil {
				errs <- err
				return
			}
			if v.HLSPlaylistURL != "https://mvod.itunes.apple.com/coalesce.m3u8" {
				errs <- errors.New("wrong coalesced URL: " + v.HLSPlaylistURL)
			}
		})
	}
	<-firstEntered
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("coalesced worker error: %v", err)
	}
	if got := wpHits.Load() - beforeCoalesce; got != 1 {
		t.Fatalf("singleflight HTTP hits = %d, want 1", got)
	}

	// 3) AcquireDRMLicense routes via pool & skips degraded jp-bad.
	beforeLic := licHits.Load()
	lic, err := mgr.AcquireDRMLicense(ctxJP, "mv-failover", ampapi.KeySystemPlayReady, "uri", []byte("chal"))
	if err != nil || string(lic) != "\x01\x02\x03\x04" {
		t.Fatalf("AcquireDRMLicense = %x, err=%v", lic, err)
	}
	if licHits.Load() != beforeLic+1 {
		t.Fatalf("AcquireDRMLicense hit degraded account? licHits delta=%d", licHits.Load()-beforeLic)
	}

	// 4) CrossRegionEAFP + NewCrossRegionScope: peer US returns 3076 -> refusal callback + blind suspend in scope.
	mgr.MarkTargetMusicVideoPlayable("jp", []string{"mv-jp-only-1", "mv-jp-only-2"})
	scopedCtx := WithCrossRegionScope(ctxJP)
	// Force cursor to hit peer US (index 2 out of [jp-bad(degraded), jp-good, us-peer]).
	mgr.lbCursor.Store(2)
	v1, err := mgr.WebPlaybackMusicVideo(scopedCtx, "mv-jp-only-1")
	if err != nil || v1.HLSPlaylistURL != "https://mvod.itunes.apple.com/tok-jp-good-012345678901234/mv-jp-only-1.m3u8" {
		t.Fatalf("EAFP fallback mv-jp-only-1 = %+v, err=%v", v1, err)
	}
	obsMu.Lock()
	refusalCount1 := len(refusals)
	obsMu.Unlock()
	if refusalCount1 != 1 || refusals[0].AccountRegion != "us" || refusals[0].Op != "mv_webplayback" {
		t.Fatalf("unexpected refusals = %+v", refusals)
	}
	// Second MV in same scope must NOT hit peer US again (blind trial suspended in scope).
	mgr.lbCursor.Store(2)
	v2, err := mgr.WebPlaybackMusicVideo(scopedCtx, "mv-jp-only-2")
	if err != nil || v2.HLSPlaylistURL != "https://mvod.itunes.apple.com/tok-jp-good-012345678901234/mv-jp-only-2.m3u8" {
		t.Fatalf("EAFP suspended mv-jp-only-2 = %+v, err=%v", v2, err)
	}
	obsMu.Lock()
	refusalCount2 := len(refusals)
	obsMu.Unlock()
	if refusalCount2 != refusalCount1 {
		t.Fatalf("peer US should have been suspended in CrossRegionScope: refusals grew from %d to %d", refusalCount1, refusalCount2)
	}

	// 5) Bound PlaybackAccount stays strictly pinned to its account (no cross-region / no pool failover)
	// and has an isolated cache scope.
	boundBad, err := mgr.BindPlayback("jp-bad")
	if err != nil {
		t.Fatalf("BindPlayback(jp-bad): %v", err)
	}
	if _, err := boundBad.WebPlaybackMusicVideo(t.Context(), "mv-failover"); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("boundBad must NOT failover or reuse pool cache: got %v, want ErrSessionExpired", err)
	}
	if _, err := boundBad.AcquireDRMLicense(t.Context(), "mv-failover", ampapi.KeySystemPlayReady, "uri", []byte("chal")); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("boundBad.AcquireDRMLicense must NOT failover: got %v, want ErrSessionExpired", err)
	}
	boundGood, err := mgr.BindPlayback("jp-good")
	if err != nil {
		t.Fatalf("BindPlayback(jp-good): %v", err)
	}
	beforeBound := wpHits.Load()
	bv1, err := boundGood.WebPlaybackMusicVideo(t.Context(), "mv-bound-1")
	if err != nil {
		t.Fatalf("boundGood.WebPlaybackMusicVideo: %v", err)
	}
	bv2, err := boundGood.WebPlaybackMusicVideo(t.Context(), "mv-bound-1")
	if err != nil || bv2 != bv1 || wpHits.Load() != beforeBound+1 {
		t.Fatalf("boundGood cache miss: bv2=%+v err=%v wpHits delta=%d", bv2, err, wpHits.Load()-beforeBound)
	}
	boundGood.InvalidateWebPlaybackMusicVideo(t.Context(), "mv-bound-1")
	if _, err := boundGood.WebPlaybackMusicVideo(t.Context(), "mv-bound-1"); err != nil || wpHits.Load() != beforeBound+2 {
		t.Fatalf("boundGood post-invalidate err=%v wpHits delta=%d", err, wpHits.Load()-beforeBound)
	}
}

func TestManagerAndBoundMVFairPlayKeyCacheAndFailover(t *testing.T) {
	t.Parallel()
	mgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true, DisableStoreGate: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	var hitEvents []PlaybackCacheEvent
	var hitMu sync.Mutex
	mgr.onPlaybackCacheHit = func(_ context.Context, ev PlaybackCacheEvent) {
		hitMu.Lock()
		hitEvents = append(hitEvents, ev)
		hitMu.Unlock()
	}

	cl1 := makeMVTestClient(t, "fp-a@example.com", "143462-9,29", "3001", "tok-fp-a-0123456789012345678", mgr.amp, nil)
	cl2 := makeMVTestClient(t, "fp-b@example.com", "143462-9,29", "3002", "tok-fp-b-0123456789012345678", mgr.amp, nil)
	mgr.accounts = []*managedAccount{
		{id: "fp-a", name: "fp-a", region: "jp", client: cl1},
		{id: "fp-b", name: "fp-b", region: "jp", client: cl2},
	}
	mgr.defaultAccount = "fp-a"

	fpKey, err := fairplay.NewKey([]byte("0123456789abcdef"), []byte("fedcba9876543210"))
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	const keyURI = "skd://itunes.apple.com/P1/c1"
	orig := &KeyMaterial{
		Key:             fpKey,
		KeyURI:          keyURI,
		CKC:             []byte{1, 2, 3, 4},
		ContentIV:       []byte("fedcba9876543210"),
		Extended:        true,
		ExtendedPayload: []byte{9, 8, 7, 6},
	}

	// Seed pooled MV key cache and verify cache hit returns cloned slices + emits OnPlaybackCacheHit.
	poolKey := mvKeyCacheKey(mgr.regionScopeLocked("jp"), keyURI, "", nil)
	mgr.mvKeys.Put(poolKey, orig.Clone(), mvKeyMaterialCost(orig), time.Minute)

	got1, err := mgr.AcquireFairPlayMusicVideoKey(WithRegion(t.Context(), "jp"), "1800001", keyURI, FairPlayMusicVideoKeyOptions{})
	if err != nil {
		t.Fatalf("AcquireFairPlayMusicVideoKey(cache hit): %v", err)
	}
	if !got1.Extended || string(got1.ContentIV) != "fedcba9876543210" || len(got1.ExtendedPayload) != 4 {
		t.Fatalf("unexpected cached KeyMaterial: %+v", got1)
	}
	// Mutate caller's slices and confirm cached entry is unaffected.
	got1.ContentIV[0] = 'X'
	got1.ExtendedPayload[0] = 0xFF
	got2, err := mgr.AcquireFairPlayMusicVideoKey(WithRegion(t.Context(), "jp"), "1800001", keyURI, FairPlayMusicVideoKeyOptions{})
	if err != nil || got2.ContentIV[0] != 'f' || got2.ExtendedPayload[0] != 9 {
		t.Fatalf("KeyMaterial.Clone isolation broken: got2=%+v err=%v", got2, err)
	}

	// Bound PlaybackAccount has an isolated mvKeys cache and does NOT see pooled keys.
	bound, err := mgr.BindPlayback("fp-a")
	if err != nil {
		t.Fatalf("BindPlayback: %v", err)
	}
	boundKey := mvKeyCacheKey(bound.account.playbackScope(), keyURI, "", nil)
	bound.mvKeys.Put(boundKey, &KeyMaterial{
		Key:       fpKey,
		KeyURI:    keyURI,
		ContentIV: []byte("BOUND-IV-0123456"),
	}, 256, time.Minute)

	gotBound, err := bound.AcquireFairPlayMusicVideoKey(t.Context(), "1800001", keyURI, FairPlayMusicVideoKeyOptions{})
	if err != nil || string(gotBound.ContentIV) != "BOUND-IV-0123456" {
		t.Fatalf("bound AcquireFairPlayMusicVideoKey = %+v, err=%v", gotBound, err)
	}

	// Invalidating pool key does not evict bound key, and vice versa.
	mgr.InvalidateMusicVideoKey(keyURI)
	if _, ok := mgr.mvKeys.Get(poolKey); ok {
		t.Fatal("pooled mv key survived InvalidateMusicVideoKey")
	}
	if _, ok := bound.mvKeys.Get(boundKey); !ok {
		t.Fatal("bound mv key evicted by manager InvalidateMusicVideoKey")
	}
	bound.InvalidateMusicVideoKey(keyURI)
	if _, ok := bound.mvKeys.Get(boundKey); ok {
		t.Fatal("bound mv key survived bound.InvalidateMusicVideoKey")
	}

	hitMu.Lock()
	defer hitMu.Unlock()
	if len(hitEvents) != 3 || hitEvents[0].Op != "mv_key" || hitEvents[0].Bound || !hitEvents[2].Bound {
		t.Fatalf("unexpected hitEvents = %+v", hitEvents)
	}
}

func TestManagerMVKeyIsolatesStorefrontFlights(t *testing.T) {
	t.Parallel()
	mgr, err := Open(t.TempDir(), ManagerOptions{
		DisableDiskKeyCache: true,
		DisableStoreGate:    true,
		CrossRegionMode:     CrossRegionOff,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	jpStarted := make(chan struct{})
	releaseJP := make(chan struct{})
	jpRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(jpStarted)
		<-releaseJP
		return nil, errors.New("jp-simulated-network-error")
	})
	usRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("us-distinct-error")
	})

	clJP := makeMVTestClient(t, "iso-jp@example.com", "143462-9,29", "4001", "tok-iso-jp-0123456789012345", mgr.amp, jpRT)
	clUS := makeMVTestClient(t, "iso-us@example.com", "143441-1,29", "4002", "tok-iso-us-0123456789012345", mgr.amp, usRT)
	// Bypass cert fetch by giving each client a non-empty dummy certDER? Instead test via AcquireFairPlayMusicVideoKey
	// reaching each client's FPSCertificate HTTP transport distinctly (distinct errors prove zero cross-storefront flight sharing).
	mgr.accounts = []*managedAccount{
		{id: "iso-jp", name: "iso-jp", region: "jp", client: clJP},
		{id: "iso-us", name: "iso-us", region: "us", client: clUS},
	}
	mgr.defaultAccount = "iso-jp"

	const keyURI = "skd://itunes.apple.com/P99/c1"
	jpDone := make(chan error, 1)
	go func() {
		_, err := mgr.AcquireFairPlayMusicVideoKey(WithRegion(t.Context(), "jp"), "1999", keyURI, FairPlayMusicVideoKeyOptions{})
		jpDone <- err
	}()
	<-jpStarted

	// Concurrent US call for the exact same keyURI must NOT wait on or receive JP's flight/error.
	_, usErr := mgr.AcquireFairPlayMusicVideoKey(WithRegion(t.Context(), "us"), "1999", keyURI, FairPlayMusicVideoKeyOptions{})
	close(releaseJP)
	jpErr := <-jpDone

	if usErr == nil || !errors.Is(usErr, usErr) || usErr.Error() == jpErr.Error() {
		t.Fatalf("US err=%v JP err=%v (expected isolated distinct errors)", usErr, jpErr)
	}
	if jpErr == nil || jpErr.Error() == "" {
		t.Fatalf("expected JP error, got %v", jpErr)
	}
	if got := usErr.Error(); got == "" || got == jpErr.Error() || !containsSubstr(got, "us-distinct-error") {
		t.Fatalf("US leaked JP flight error: got %q, want us-distinct-error", got)
	}
	if got := jpErr.Error(); !containsSubstr(got, "jp-simulated-network-error") {
		t.Fatalf("JP err = %q, want jp-simulated-network-error", got)
	}
}

func containsSubstr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestExtractRadioLicenseCKCRegionAndTokenErrorEdgeCases(t *testing.T) {
	t.Parallel()

	// 1) failureType=3076 with no status field must still return ErrRegionalUnavailable + IsRegionUnavailable.
	if _, err := extractRadioLicenseCKC(map[string]any{
		"failureType":     "3076",
		"customerMessage": "not available in region",
	}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrRegionalUnavailable) || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("failureType=3076 (no status) err = %v, want ErrRegionalUnavailable + IsRegionUnavailable", err)
	}

	// 2) status=0, errorCode=3046 must return ErrRegionalUnavailable.
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status":    float64(0),
		"errorCode": "3046",
	}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("status=0 errorCode=3046 err = %v, want ErrRegionalUnavailable", err)
	}

	// 3) status=1, failureType=-1002 must return ErrRegionalUnavailable.
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status":      float64(1),
		"failureType": "-1002",
	}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("status=1 failureType=-1002 err = %v, want ErrRegionalUnavailable", err)
	}

	// 4) status=1, failureType=2002 must preserve BOTH ErrSessionExpired AND ampapi.IsUserTokenRejected.
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status":          float64(1),
		"failureType":     "2002",
		"customerMessage": "expired",
	}, RadioLicenseFormatRadio, http.StatusOK); !errors.Is(err, ErrSessionExpired) || !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("status=1 failureType=2002 err = %v, want ErrSessionExpired + IsUserTokenRejected", err)
	}

	// 5) Nested streaming format: outer status=1 must NOT mask inner 3076 or 2002.
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status": float64(1),
		"streaming-response": map[string]any{
			"streaming-keys": []any{
				map[string]any{"status": float64(3076), "customerMessage": "region blocked"},
			},
		},
	}, RadioLicenseFormatStreaming, http.StatusOK); !errors.Is(err, ErrRegionalUnavailable) || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("nested streaming outer status=1 inner 3076 err = %v, want ErrRegionalUnavailable + IsRegionUnavailable", err)
	}
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status": float64(1),
		"streaming-response": map[string]any{
			"streaming-keys": []any{
				map[string]any{"status": float64(1), "failureType": "2002"},
			},
		},
	}, RadioLicenseFormatStreaming, http.StatusOK); !errors.Is(err, ErrSessionExpired) || !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("nested streaming outer status=1 inner 2002 err = %v, want ErrSessionExpired + IsUserTokenRejected", err)
	}

	// 6) Nested podcast format: outer status=1 must NOT mask inner 3076 or 2002.
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status": float64(1),
		"license-responses": []any{
			map[string]any{"status": float64(3076)},
		},
	}, RadioLicenseFormatPodcast, http.StatusOK); !errors.Is(err, ErrRegionalUnavailable) || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("nested podcast outer status=1 inner 3076 err = %v, want ErrRegionalUnavailable + IsRegionUnavailable", err)
	}
	if _, err := extractRadioLicenseCKC(map[string]any{
		"status": float64(1),
		"license-responses": []any{
			map[string]any{"status": float64(2002)},
		},
	}, RadioLicenseFormatPodcast, http.StatusOK); !errors.Is(err, ErrSessionExpired) || !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("nested podcast outer status=1 inner 2002 err = %v, want ErrSessionExpired + IsUserTokenRejected", err)
	}
}

func TestInvalidateWebPlaybackUnmatchedSelectorDoesNotEvictOtherAccounts(t *testing.T) {
	t.Parallel()
	mgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true, DisableStoreGate: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	cl := makeMVTestClient(t, "inv-jp@example.com", "143462-9,29", "5001", "tok-inv-jp-0123456789012345", mgr.amp, nil)
	mgr.accounts = []*managedAccount{{id: "inv-jp", name: "inv-jp", region: "jp", client: cl}}
	mgr.defaultAccount = "inv-jp"

	jpKey := m3u8CacheKey(mgr.regionScopeLocked("jp"), "mv-keep")
	mgr.mvWebPlayback.Put(jpKey, ampapi.WebPlaybackVideo{HLSPlaylistURL: "https://mvod.itunes.apple.com/keep.m3u8"}, 256, time.Minute)

	// Unmatched explicit account selector must NOT fall back to global eviction.
	mgr.InvalidateWebPlaybackMusicVideo(WithAccount(t.Context(), "nonexistent-account"), "mv-keep")
	if _, ok := mgr.mvWebPlayback.Get(jpKey); !ok {
		t.Fatal("unmatched WithAccount selector globally evicted JP cache entry")
	}

	// Unmatched explicit selector (unknown region via WithAccount) must NOT evict JP either.
	mgr.InvalidateWebPlaybackMusicVideo(WithAccount(t.Context(), "us"), "mv-keep")
	if _, ok := mgr.mvWebPlayback.Get(jpKey); !ok {
		t.Fatal("unmatched selector 'us' globally evicted JP cache entry")
	}

	// Empty selector (no WithAccount/WithRegion) still performs global eviction.
	mgr.InvalidateWebPlaybackMusicVideo(t.Context(), "mv-keep")
	if _, ok := mgr.mvWebPlayback.Get(jpKey); ok {
		t.Fatal("global InvalidateWebPlaybackMusicVideo did not evict JP entry")
	}
}
