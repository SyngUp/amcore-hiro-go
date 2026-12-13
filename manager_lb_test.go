package amcore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func plistMasterResponse(url string) *http.Response {
	body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict><key>hls-playlist-url</key><string>` + url + `</string></dict></array></dict></plist>`
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestManagerLoadBalancesM3U8AcrossSameRegion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")
	seedTestAccount(t, dir, "cn1@example.com", "143465-2,31", "30001")

	var mu sync.Mutex
	counts := map[string]int{}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		counts[dsid]++
		mu.Unlock()
		return plistMasterResponse("https://cdn.example/" + dsid + "/master.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		DisableStoreGate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetDefault("jp1@example.com"); err != nil {
		t.Fatal(err)
	}

	// 1. Default selector (empty) balances across both JP accounts, never touching CN.
	for i := range 6 {
		if _, err := mgr.M3U8(context.Background(), strconv.Itoa(1000+i)); err != nil {
			t.Fatalf("M3U8(%d): %v", i, err)
		}
	}
	mu.Lock()
	jp1Hits, jp2Hits, cnHits := counts["20001"], counts["20002"], counts["30001"]
	mu.Unlock()
	if jp1Hits != 3 || jp2Hits != 3 || cnHits != 0 {
		t.Fatalf("default-region LB hits: jp1=%d jp2=%d cn=%d, want 3/3/0", jp1Hits, jp2Hits, cnHits)
	}

	// 2. Explicit region selector ("jp") also balances across both JP accounts.
	jpCtx := WithAccount(context.Background(), "jp")
	for i := range 4 {
		if _, err := mgr.M3U8(jpCtx, strconv.Itoa(2000+i)); err != nil {
			t.Fatalf("M3U8(jp, %d): %v", i, err)
		}
	}
	mu.Lock()
	jp1Hits, jp2Hits, cnHits = counts["20001"], counts["20002"], counts["30001"]
	mu.Unlock()
	if jp1Hits != 5 || jp2Hits != 5 || cnHits != 0 {
		t.Fatalf("region-selector LB hits: jp1=%d jp2=%d cn=%d, want 5/5/0", jp1Hits, jp2Hits, cnHits)
	}

	// 3. Explicit account selector routes strictly to that account (no LB).
	explicitCtx := WithAccount(context.Background(), "jp1@example.com")
	for i := range 3 {
		if _, err := mgr.M3U8(explicitCtx, strconv.Itoa(3000+i)); err != nil {
			t.Fatalf("M3U8(explicit, %d): %v", i, err)
		}
	}
	mu.Lock()
	jp1Hits, jp2Hits, cnHits = counts["20001"], counts["20002"], counts["30001"]
	mu.Unlock()
	if jp1Hits != 8 || jp2Hits != 5 || cnHits != 0 {
		t.Fatalf("explicit-account hits: jp1=%d jp2=%d cn=%d, want 8/5/0", jp1Hits, jp2Hits, cnHits)
	}
}

func TestManagerLoadBalancesLeastLoadedAndAvoidsCooldown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")

	firstStarted := make(chan string, 1)
	releaseFirst := make(chan struct{})
	var reqNum atomic.Int32
	var mu sync.Mutex
	dsids := []string{}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		n := reqNum.Add(1)
		mu.Lock()
		dsids = append(dsids, dsid)
		mu.Unlock()
		if n == 1 {
			firstStarted <- dsid
			<-releaseFirst
		}
		return plistMasterResponse("https://cdn.example/" + dsid + "/m.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient: &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Hold request 1 in flight on whichever JP account was picked first.
	done1 := make(chan error, 1)
	go func() {
		_, err := mgr.M3U8(WithAccount(context.Background(), "jp"), "5001")
		done1 <- err
	}()
	busyDSID := <-firstStarted

	// While request 1 is in flight, multiple new requests should pick the idle peer.
	for i := range 3 {
		if _, err := mgr.M3U8(WithAccount(context.Background(), "jp"), strconv.Itoa(5100+i)); err != nil {
			t.Fatalf("concurrent M3U8 %d: %v", i, err)
		}
	}
	close(releaseFirst)
	if err := <-done1; err != nil {
		t.Fatalf("first M3U8: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), dsids...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("total requests = %d, want 4", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i] == busyDSID {
			t.Fatalf("request %d hit busy account %s instead of idle peer (trace=%v)", i, busyDSID, got)
		}
	}

	// Penalize jp1's StoreGate with a 429 cooldown -> all subsequent requests must avoid jp1.
	jp1Client, _, err := mgr.Account("jp1@example.com")
	if err != nil {
		t.Fatal(err)
	}
	jp1Client.storeGate.Penalize(5 * time.Second)
	for i := range 4 {
		u, err := mgr.M3U8(WithAccount(context.Background(), "jp"), strconv.Itoa(6000+i))
		if err != nil {
			t.Fatalf("post-cooldown M3U8 %d: %v", i, err)
		}
		if !strings.Contains(u, "/20002/") {
			t.Fatalf("post-cooldown M3U8 %d routed to %q, want jp2 (20002)", i, u)
		}
	}
}

func TestManagerLoadBalancesSingleflightDeduplicatesSameRegion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testManagerLoadBalancesSingleflightDeduplicatesSameRegion)
}

func testManagerLoadBalancesSingleflightDeduplicatesSameRegion(t *testing.T) {
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")

	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
		return plistMasterResponse("https://cdn.example/shared/master.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		DisableStoreGate: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	urls := make([]string, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			urls[idx], errs[idx] = mgr.M3U8(WithAccount(context.Background(), "jp"), "7777")
		}(i)
	}
	<-started
	synctest.Wait()
	close(release)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil || urls[i] != "https://cdn.example/shared/master.m3u8" {
			t.Fatalf("worker %d = (%q, %v)", i, urls[i], errs[i])
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent same-region M3U8 calls = %d, want 1", calls.Load())
	}

	// Follow-up calls hit the region-scoped cache regardless of LB rotation.
	for range 4 {
		if u, err := mgr.M3U8(WithAccount(context.Background(), "jp"), "7777"); err != nil || u != "https://cdn.example/shared/master.m3u8" {
			t.Fatalf("cached M3U8 = (%q, %v)", u, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after cache hits = %d, want 1", calls.Load())
	}
}

func TestManagerFailoverOnSessionExpiredAndNonFailoverOn3076(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")

	var mu sync.Mutex
	hits := map[string]int{}
	var mode atomic.Int32 // 0 = jp1 returns 401; 1 = both return 3076

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		hits[dsid]++
		mu.Unlock()
		if mode.Load() == 1 {
			body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/><key>customerMessage</key><string>This song is currently unavailable.</string></dict></plist>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}
		if dsid == "20001" {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("unauthorized")),
			}, nil
		}
		return plistMasterResponse("https://cdn.example/" + dsid + "/ok.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		DisableStoreGate: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mode 0: jp1 returns 401 -> first call hitting jp1 fails over to jp2 and degrades jp1.
	for i := range 5 {
		u, err := mgr.M3U8(WithAccount(context.Background(), "jp"), strconv.Itoa(8000+i))
		if err != nil {
			t.Fatalf("M3U8(%d) failover failed: %v", i, err)
		}
		if !strings.Contains(u, "/20002/") {
			t.Fatalf("M3U8(%d) = %q, want jp2 (20002)", i, u)
		}
	}
	mu.Lock()
	jp1AfterDegrade := hits["20001"]
	mu.Unlock()
	if jp1AfterDegrade > 1 {
		t.Fatalf("degraded jp1 was hit %d times, want <= 1", jp1AfterDegrade)
	}

	// Mode 1: 3076 (unavailable in storefront) must NOT be classified as ErrSessionExpired,
	// must NOT failover to another same-region account, and must NOT degrade jp2.
	mode.Store(1)
	mu.Lock()
	jp2Before := hits["20002"]
	mu.Unlock()
	_, err = mgr.M3U8(WithAccount(context.Background(), "jp"), "999999999")
	if err == nil {
		t.Fatal("expected error for 3076 unavailable track")
	}
	if errors.Is(err, ErrSessionExpired) {
		t.Fatalf("3076 must NOT be classified as ErrSessionExpired: %v", err)
	}
	mu.Lock()
	jp2Delta := hits["20002"] - jp2Before
	jp1After3076 := hits["20001"]
	mu.Unlock()
	if jp2Delta != 1 || jp1After3076 != jp1AfterDegrade {
		t.Fatalf("3076 triggered unexpected failover: jp2Delta=%d jp1Hits=%d (prev=%d)", jp2Delta, jp1After3076, jp1AfterDegrade)
	}
	for _, a := range mgr.accounts {
		if a.dsid == "20002" && a.isDegraded(time.Now()) {
			t.Fatal("healthy jp2 was wrongly marked degraded after 3076")
		}
	}
}

func TestManagerKeyLoadBalancesAndHandlesFPSMinus1002(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")
	certDER := generateTestSelfSignedCert(t)

	var mu sync.Mutex
	fpsHits := map[string]int{}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "certbundle") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(string(certDER))),
			}, nil
		}
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		fpsHits[dsid]++
		mu.Unlock()
		// Return -1002 (unavailable key/adamId) — must NOT be classified as ErrSessionExpired
		// and must distribute across both JP accounts across distinct keyURIs.
		body, _ := json.Marshal(map[string]any{"status": -1002})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:          &http.Client{Transport: rt},
		DisableStoreGate:    true,
		DisableDiskKeyCache: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := range 4 {
		_, err := mgr.Key(WithAccount(context.Background(), "jp"), "12345", "skd://itunes.apple.com/p100/c"+strconv.Itoa(i))
		if err == nil {
			t.Fatal("expected error for status=-1002")
		}
		if errors.Is(err, ErrSessionExpired) {
			t.Fatalf("fps status=-1002 must NOT be classified as ErrSessionExpired: %v", err)
		}
	}
	mu.Lock()
	h1, h2 := fpsHits["20001"], fpsHits["20002"]
	mu.Unlock()
	if h1 != 2 || h2 != 2 {
		t.Fatalf("Key() LB hits across same-region accounts: jp1=%d jp2=%d, want 2/2", h1, h2)
	}
}

func TestClientMediaUserTokenDetachesFirstCallerCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testClientMediaUserTokenDetachesFirstCallerCancel)
}

func testClientMediaUserTokenDetachesFirstCallerCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32

	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
		// Return 500 after release; we only verify the underlying flight ctx was NOT cancelled.
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("server err")),
		}, nil
	}))

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, _, _, err := cl.MediaUserToken(ctx1, true)
		errCh1 <- err
	}()
	<-started

	errCh2 := make(chan error, 1)
	go func() {
		_, _, _, err := cl.MediaUserToken(context.Background(), true)
		errCh2 <- err
	}()
	synctest.Wait()

	// Cancel caller 1 -> caller 1 gets context.Canceled, while caller 2's flight continues unaffected.
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-errCh2; errors.Is(err, context.Canceled) {
		t.Fatalf("caller 2 inherited caller 1 cancellation: %v", err)
	}
}
