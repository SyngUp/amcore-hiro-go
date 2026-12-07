package amcore

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestM3U8CacheTTLAndLRU(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	c := newM3U8Cache(2, time.Hour)
	c.now = func() time.Time { return now }

	c.Put("acct1", "1", "https://cdn.example/1.m3u8")
	c.Put("acct1", "2", "https://cdn.example/2.m3u8")
	// Touch "1" so "2" becomes LRU.
	if u, ok := c.Get("acct1", "1"); !ok || u != "https://cdn.example/1.m3u8" {
		t.Fatalf("Get(1) = %q, %v", u, ok)
	}
	c.Put("acct1", "3", "https://cdn.example/3.m3u8")
	if _, ok := c.Get("acct1", "2"); ok {
		t.Fatal("expected LRU entry 2 to be evicted")
	}
	if _, ok := c.Get("acct1", "1"); !ok {
		t.Fatal("expected recently used entry 1 to survive")
	}

	now = now.Add(time.Hour)
	if _, ok := c.Get("acct1", "1"); ok {
		t.Fatal("expected entry 1 to expire at TTL")
	}
}

func TestManagerM3U8CachesSingleflightsAndInvalidates(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "us@example.com", "143441-1,29", "10001")
	seedTestAccount(t, dir, "jp@example.com", "143462-9,29", "10002")

	var calls atomic.Int32
	gate := make(chan struct{})
	firstStarted := make(chan struct{}, 4)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			firstStarted <- struct{}{}
			<-gate
		}
		dsid := r.Header.Get("X-Dsid")
		url := "https://cdn.example/" + dsid + "/v" + strconv.Itoa(int(n)) + ".m3u8"
		body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict><key>hls-playlist-url</key><string>` + url + `</string></dict></array></dict></plist>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient: &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent M3U8 calls for the same (account, adamID) coalesce into 1 Dispatch.
	usCtx := WithAccount(context.Background(), "us")
	var wg sync.WaitGroup
	results := make([]string, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.M3U8(usCtx, "999")
		}(i)
	}
	<-firstStarted
	time.Sleep(10 * time.Millisecond)
	close(gate)
	wg.Wait()

	for i := range 4 {
		if errs[i] != nil {
			t.Fatalf("goroutine %d err: %v", i, errs[i])
		}
		if results[i] != "https://cdn.example/10001/v1.m3u8" {
			t.Fatalf("goroutine %d url = %q", i, results[i])
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent M3U8 calls = %d, want 1", calls.Load())
	}

	// Subsequent call hits cache.
	if u, err := mgr.M3U8(usCtx, "999"); err != nil || u != "https://cdn.example/10001/v1.m3u8" {
		t.Fatalf("cached M3U8 = %q, %v", u, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after cache hit = %d, want 1", calls.Load())
	}

	// Different storefront/account gets its own cache entry.
	jpCtx := WithAccount(context.Background(), "jp")
	if u, err := mgr.M3U8(jpCtx, "999"); err != nil || u != "https://cdn.example/10002/v2.m3u8" {
		t.Fatalf("jp M3U8 = %q, %v", u, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls after jp fetch = %d, want 2", calls.Load())
	}

	// Invalidate US only; JP stays cached.
	mgr.InvalidateM3U8(usCtx, "999")
	if u, err := mgr.M3U8(jpCtx, "999"); err != nil || u != "https://cdn.example/10002/v2.m3u8" {
		t.Fatalf("jp M3U8 after us invalidate = %q, %v", u, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("jp should remain cached, calls = %d", calls.Load())
	}
	if u, err := mgr.M3U8(usCtx, "999"); err != nil || u != "https://cdn.example/10001/v3.m3u8" {
		t.Fatalf("us M3U8 after invalidate = %q, %v", u, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls after us refresh = %d, want 3", calls.Load())
	}
}

func TestDispatchRetries429And503ViaStoreGate(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"0"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("busy")),
			}, nil
		default:
			body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict><key>hls-playlist-url</key><string>https://cdn.example/ok.m3u8</string></dict></array></dict></plist>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}
	}))
	cl.retryBackoff = func(int) time.Duration { return time.Millisecond }
	cl.retryDelay = func(http.Header) time.Duration { return time.Millisecond }

	res, err := cl.Dispatch(context.Background(), "1440857781")
	if err != nil {
		t.Fatalf("Dispatch failed after transient retries: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", calls.Load())
	}
	if res.MasterURL != "https://cdn.example/ok.m3u8" {
		t.Fatalf("MasterURL = %q", res.MasterURL)
	}
}

func TestDispatchRetriesTransientEOF(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict><key>hls-playlist-url</key><string>https://cdn.example/recovered.m3u8</string></dict></array></dict></plist>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}))
	cl.retryBackoff = func(int) time.Duration { return time.Millisecond }

	res, err := cl.Dispatch(context.Background(), "1440857781")
	if err != nil {
		t.Fatalf("Dispatch failed after EOF retry: %v", err)
	}
	if calls.Load() != 2 || res.MasterURL != "https://cdn.example/recovered.m3u8" {
		t.Fatalf("calls=%d url=%q", calls.Load(), res.MasterURL)
	}
}

func TestFPSCertificateSingleflight(t *testing.T) {
	t.Parallel()
	certDER := generateTestSelfSignedCert(t)
	var calls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-gate
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(string(certDER))),
		}, nil
	}))

	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got, err := cl.FPSCertificate(context.Background())
			if err == nil && len(got) != len(certDER) {
				err = errors.New("unexpected cert length")
			}
			errs[idx] = err
		}(i)
	}
	<-started
	time.Sleep(10 * time.Millisecond)
	close(gate)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("FPSCertificate HTTP calls = %d, want 1", calls.Load())
	}
}

func generateTestSelfSignedCert(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-fps"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func seedTestAccount(t *testing.T, stateDir, user, storefront, dsid string) {
	t.Helper()
	id := AccountID(user)
	ad := filepath.Join(stateDir, "accounts", id)
	devID, err := fairplay.IdentityFromUsername(user)
	if err != nil {
		t.Fatal(err)
	}
	prof := &account.DeviceProfile{
		AndroidID:  devID.AndroidID,
		GUID:       devID.GUID,
		DeviceID:   devID.DeviceID,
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
		DSID:          dsid,
		PasswordToken: "tok-" + dsid,
		Storefront:    storefront,
		GUID:          devID.GUID,
		Cookies:       &account.CookieJar{},
	}
	if err := account.SaveProfile(filepath.Join(ad, "device.json"), prof); err != nil {
		t.Fatal(err)
	}
	if err := account.SaveRunSession(filepath.Join(ad, "session.json"), sess); err != nil {
		t.Fatal(err)
	}
	rawID, _ := json.Marshal(map[string]string{"username": user})
	if err := writeAtomic(filepath.Join(ad, "identity.json"), rawID, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManagerSharesSingleAMPClientAcrossAccounts(t *testing.T) {
	dir := t.TempDir()
	seedTestAccount(t, dir, "user-us@example.com", "143441-1,29", "1001")
	seedTestAccount(t, dir, "user-jp@example.com", "143462-9,29", "1002")

	// Default Manager shares one internally created ampapi.Client across accounts.
	mgr, err := Open(dir, ManagerOptions{DisableDiskKeyCache: true})
	if err != nil {
		t.Fatal(err)
	}
	if mgr.AMPClient() == nil {
		t.Fatal("Manager.AMPClient() = nil, want shared client")
	}
	if len(mgr.accounts) != 2 {
		t.Fatalf("loaded %d accounts, want 2", len(mgr.accounts))
	}
	if mgr.accounts[0].client.AMPClient() != mgr.AMPClient() || mgr.accounts[1].client.AMPClient() != mgr.AMPClient() {
		t.Fatal("managed accounts did not share Manager's AMPClient")
	}
	if mgr.accounts[0].client.http != mgr.accounts[1].client.http {
		t.Fatal("managed accounts did not share Manager's pooled HTTPClient")
	}

	// Explicit ManagerOptions.AMPClient is propagated to every managed account.
	customAMP := ampapi.NewClient(ampapi.Config{})
	mgr2, err := Open(dir, ManagerOptions{DisableDiskKeyCache: true, AMPClient: customAMP})
	if err != nil {
		t.Fatal(err)
	}
	if mgr2.AMPClient() != customAMP {
		t.Fatal("Manager did not retain custom AMPClient")
	}
	for _, a := range mgr2.accounts {
		if a.client.AMPClient() != customAMP {
			t.Fatalf("account %s did not receive custom AMPClient", a.id)
		}
	}
}
