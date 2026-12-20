package amcore

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func TestCDNHeadersExcludeStoreCookies(t *testing.T) {
	t.Parallel()
	jar := new(account.CookieJar)
	jar.UpdateFromHeaders(DispatchURL, http.Header{"Set-Cookie": {"session=test; Path=/"}})
	c := Client{session: &account.StoreSession{UserAgent: "device", Cookies: jar}}
	h := c.CDNHeaders()
	if len(jar.All()) != 1 || len(h) != 1 || h["User-Agent"] != "device" {
		t.Fatal("CDN headers must carry only the device user agent")
	}
}

func TestManagerPrefetchKeyDoesNotRestartExhaustedStoreCooldown(t *testing.T) {
	t.Parallel()
	cert := makeTestFPSCertDER(t)
	for _, tc := range []struct{ status, wantCalls int32 }{
		{http.StatusTooManyRequests, storeMaxRetries + 1},
		{http.StatusServiceUnavailable, storeMaxRetries + 1},
		{http.StatusBadRequest, 2}, // A rejected prefetch ID still tries the song ID.
	} {
		var hits atomic.Int32
		cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			if r.URL.String() != FPSURL {
				t.Errorf("unexpected request to %s", r.URL.Path)
			}
			h := make(http.Header)
			if tc.status != http.StatusBadRequest {
				h.Set("Retry-After", "17")
			}
			return &http.Response{
				StatusCode: int(tc.status),
				Header:     h,
				Body:       http.NoBody,
			}, nil
		}))
		cl.retryDelay = func(http.Header) time.Duration { return 0 }
		cl.certDER = cert
		mgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true})
		if err != nil {
			t.Fatal(err)
		}
		mgr.accounts = []*managedAccount{{id: "test", region: "us", client: cl}}
		_, err = mgr.Key(WithAccount(t.Context(), "test"), "123", PrefetchKeyURI)
		mgr.Close()
		if hits.Load() != tc.wantCalls || err == nil {
			t.Fatalf("status %d: hits=%d want=%d err=%v", tc.status, hits.Load(), tc.wantCalls, err)
		}
		var re ampapi.RequestError
		if tc.status != http.StatusBadRequest {
			if !errors.As(err, &re) || re.StatusCode != int(tc.status) || re.RetryAfter != 17*time.Second {
				t.Fatalf("lost Store cooldown: %+v, err=%v", re, err)
			}
		} else if errors.As(err, &re) {
			t.Fatalf("unexpected reclassification of HTTP %d: %+v", tc.status, re)
		}
	}
}

func newDispatchTestClient(t *testing.T, rt http.RoundTripper) *Client {
	t.Helper()
	id, err := fairplay.IdentityFromUsername("dispatch-test@example.com")
	if err != nil {
		t.Fatalf("IdentityFromUsername: %v", err)
	}
	prof := &account.DeviceProfile{
		AndroidID:  id.AndroidID,
		GUID:       id.GUID,
		Storefront: "143441-1,29",
		State: account.StateBody{
			Profile:       account.ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	sess := &account.StoreSession{
		GUID:          id.GUID,
		DSID:          "1234567890",
		PasswordToken: "tok",
		Storefront:    "143441-1,29",
		Cookies:       &account.CookieJar{},
	}
	cl, err := NewClient(prof, sess, ClientOptions{
		HTTPClient: &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return cl
}

func TestDispatchRetriesOnceOnAMDClockRejection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var seenOTPs [2]string
	skewedServerTime := time.Now().UTC().Add(120 * time.Second).Truncate(time.Second)

	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n <= 2 {
			seenOTPs[n-1] = r.Header.Get("X-Apple-AMD")
		}
		hdr := http.Header{
			"Content-Type": {"application/x-apple-plist"},
			"Date":         {skewedServerTime.Format(http.TimeFormat)},
		}
		if n == 1 {
			body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>m-allowed</key><false/><key>customerMessage</key><string>AMD-Action:subPlaybackDispatch:SM</string></dict></plist>`
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict><key>hls-playlist-url</key><string>https://example.com/master.m3u8</string></dict></array></dict></plist>`
		return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))

	res, err := cl.Dispatch(context.Background(), "1440857781")
	if err != nil {
		t.Fatalf("Dispatch failed after retry: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("Dispatch attempts = %d, want 2", calls.Load())
	}
	if res.MasterURL != "https://example.com/master.m3u8" {
		t.Fatalf("MasterURL = %q, want https://example.com/master.m3u8", res.MasterURL)
	}
	if seenOTPs[0] == "" || seenOTPs[1] == "" || seenOTPs[0] == seenOTPs[1] {
		t.Fatalf("expected second Dispatch attempt to use refreshed OTP after clock sync (first=%q, second=%q)", seenOTPs[0], seenOTPs[1])
	}
	if off := cl.StoreClient().ClockOffset(); off < 100*time.Second || off > 140*time.Second {
		t.Fatalf("ClockOffset = %v, want ~120s", off)
	}
}

func TestDispatchFormatsNonRetryableFailureWithoutRetry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>m-allowed</key><false/><key>failureType</key><string>3046</string><key>customerMessage</key><string>Not Available In Region</string></dict></plist>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}))

	_, err := cl.Dispatch(context.Background(), "1440857781")
	if err == nil {
		t.Fatal("expected Dispatch error for failureType=3046")
	}
	if calls.Load() != 1 {
		t.Fatalf("Dispatch attempts = %d, want 1 (non-retryable)", calls.Load())
	}
	for _, want := range []string{"failureType=3046", "m-allowed=false", "storefront or region"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Dispatch error = %q, missing %q", err.Error(), want)
		}
	}
}

func TestManagerManifestPreservesRetryBudget(t *testing.T) {
	for _, status := range []int{429, 503} {
		for _, ahead := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/ahead=%t", status, ahead), func(t *testing.T) {
				var hits atomic.Int32
				cl := newDispatchTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody}, nil
				}))
				cl.retryBackoff = func(int) time.Duration { return 0 }
				cl.retryDelay = func(http.Header) time.Duration { return 0 }
				mgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				mgr.accounts = []*managedAccount{{id: "test", region: "us", client: cl}}
				ctx := WithAccount(t.Context(), "test")
				want := int32(storeMaxRetries + 1)
				if ahead {
					ctx = schedule.WithMaxRetries(ctx, 0)
					want = 1
				}
				if _, err := mgr.M3U8(ctx, "123"); err == nil || hits.Load() != want {
					t.Fatalf("hits=%d want=%d err=%v", hits.Load(), want, err)
				}
			})
		}
	}
}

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
