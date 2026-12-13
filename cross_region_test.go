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

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/internal/teststate"
)

type fakeCatalogSong struct {
	ID            string
	Type          string
	ISRC          string
	ContentRating string
	DurationMs    int
	AudioTraits   []string
	EnhancedHLS   string
}

func makeAMPTestClient(t *testing.T, catalog map[string]map[string]fakeCatalogSong, calls *atomic.Int32) *ampapi.Client {
	t.Helper()
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls != nil {
			calls.Add(1)
		}
		// Expected path: /v1/catalog/<sf>/songs
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 4 || parts[0] != "v1" || parts[1] != "catalog" || parts[3] != "songs" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"errors":[{"status":"404"}]}`)),
			}, nil
		}
		sf := strings.ToLower(parts[2])
		sfSongs := catalog[sf]
		rawIDs := strings.Split(r.URL.Query().Get("ids"), ",")
		var data []map[string]any
		for _, id := range rawIDs {
			id = strings.TrimSpace(id)
			if s, ok := sfSongs[id]; ok {
				resType := s.Type
				if resType == "" {
					resType = "songs"
				}
				data = append(data, map[string]any{
					"id":   s.ID,
					"type": resType,
					"attributes": map[string]any{
						"name":             "Track " + s.ID,
						"isrc":             s.ISRC,
						"contentRating":    s.ContentRating,
						"durationInMillis": s.DurationMs,
						"audioTraits":      s.AudioTraits,
						"extendedAssetUrls": map[string]any{
							"enhancedHls": s.EnhancedHLS,
						},
					},
				})
			}
		}
		if len(data) == 0 {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"errors":[{"status":"404"}]}`)),
			}, nil
		}
		body, _ := json.Marshal(map[string]any{"data": data})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	})
	return ampapi.NewClient(ampapi.Config{
		HTTPClient: &http.Client{Transport: rt},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "test-dev-token", time.Now().Add(time.Hour), nil
		},
	})
}

func TestCrossRegionFingerprintValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P100_default.m3u8"
	altHostHLS := "https://aod-ssl.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P100_default.m3u8?token=xyz"

	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {
			"100": {ID: "100", ISRC: "ISRC100", ContentRating: "explicit", DurationMs: 180000, AudioTraits: []string{"lossless", "atmos"}, EnhancedHLS: baseHLS},
			"101": {ID: "101", ISRC: "ISRC101", ContentRating: "explicit", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"102": {ID: "102", ISRC: "ISRC102", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"103": {ID: "103", ISRC: "ISRC103", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless", "hi-res-lossless"}, EnhancedHLS: baseHLS},
			"104": {ID: "104", ISRC: "ISRC104", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"105": {ID: "105", ISRC: "ISRC105", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: ""},
			"106": {ID: "106", ISRC: "ISRC106", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"107": {ID: "107", ISRC: "ISRC107", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
		"cn": {
			// Exact match (different trait order + different CDN host/query, same path)
			"100": {ID: "100", ISRC: "ISRC100", ContentRating: "explicit", DurationMs: 180000, AudioTraits: []string{"atmos", "lossless"}, EnhancedHLS: altHostHLS},
			// ContentRating mismatch (explicit vs clean)
			"101": {ID: "101", ISRC: "ISRC101", ContentRating: "clean", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			// Duration mismatch
			"102": {ID: "102", ISRC: "ISRC102", ContentRating: "", DurationMs: 180200, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			// AudioTraits mismatch
			"103": {ID: "103", ISRC: "ISRC103", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			// EnhancedHLS path mismatch
			"104": {ID: "104", ISRC: "ISRC104", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/dd/ee/ff/uuid/P999_default.m3u8"},
			// Empty EnhancedHLS in both -> ineligible
			"105": {ID: "105", ISRC: "ISRC105", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: ""},
			// ISRC mismatch
			"106": {ID: "106", ISRC: "ISRC999", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			// 107 missing in CN
		},
	}

	var ampCalls atomic.Int32
	mgr, err := Open(dir, ManagerOptions{
		AMPClient:       makeAMPTestClient(t, catalog, &ampCalls),
		CrossRegionMode: CrossRegionSpillover,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"100", "101", "102", "103", "104", "105", "106", "107"}); err != nil {
		t.Fatalf("WarmCrossRegionEligibility: %v", err)
	}
	if ampCalls.Load() != 2 {
		t.Fatalf("AMP batch calls = %d, want 2 (1 JP + 1 CN)", ampCalls.Load())
	}

	now := mgr.now()
	if !mgr.crossRegion.isEligible(now, "jp", "cn", "100", assetHLS) {
		t.Fatal("100 should be eligible (5-field match)")
	}
	if !mgr.crossRegion.isEligible(now, "cn", "jp", "100", assetHLS) {
		t.Fatal("100 should be symmetrically eligible cn->jp")
	}
	for _, id := range []string{"101", "102", "103", "104", "105", "106", "107"} {
		if mgr.crossRegion.isEligible(now, "jp", "cn", id, assetHLS) {
			t.Fatalf("%s should NOT be eligible", id)
		}
	}

	// Second warm call hits cache (0 additional AMP calls).
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"100", "101", "107"}); err != nil {
		t.Fatalf("second warm: %v", err)
	}
	if ampCalls.Load() != 2 {
		t.Fatalf("cached warm made extra AMP calls: got %d, want 2", ampCalls.Load())
	}

	// All-404 batch in peer storefront should NOT return an error and should cache negative.
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"107"}); err != nil {
		t.Fatalf("404 warm err = %v", err)
	}
}

func TestCrossRegionSpilloverSaturationAndIsolation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P100_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {
			"2001": {ID: "2001", ISRC: "ISRC1", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"2002": {ID: "2002", ISRC: "ISRC2", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"2003": {ID: "2003", ISRC: "ISRC3", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"2999": {ID: "2999", ISRC: "ISRC9", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
		"cn": {
			"2001": {ID: "2001", ISRC: "ISRC1", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"2002": {ID: "2002", ISRC: "ISRC2", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"2003": {ID: "2003", ISRC: "ISRC3", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
	}

	jpBusyStarted := make(chan struct{}, 2)
	releaseJP := make(chan struct{})
	var mu sync.Mutex
	hits := map[string]int{}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		hits[dsid]++
		n := hits[dsid]
		mu.Unlock()
		if dsid == "20001" && n == 2 {
			// Hold request #2 on JP to saturate JP (DisableStoreGate -> parallelLimit=1).
			jpBusyStarted <- struct{}{}
			<-releaseJP
		}
		return plistMasterResponse("https://cdn.example/" + dsid + "/m.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, nil),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionSpillover,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"2001", "2002", "2003", "2999"}); err != nil {
		t.Fatal(err)
	}

	jpCtx := WithAccount(context.Background(), "jp")

	// 1. Light load (JP idle): stays 100% on JP, 0 hits on CN.
	if _, err := mgr.M3U8(jpCtx, "2001"); err != nil {
		t.Fatalf("light load M3U8: %v", err)
	}
	mu.Lock()
	if hits["20001"] != 1 || hits["30001"] != 0 {
		t.Fatalf("light load hits: jp=%d cn=%d, want 1/0", hits["20001"], hits["30001"])
	}
	mu.Unlock()

	// 2. Saturate JP with 2002, then request eligible 2003 -> must spill over to CN immediately.
	doneJP := make(chan error, 1)
	go func() {
		_, err := mgr.M3U8(jpCtx, "2002")
		doneJP <- err
	}()
	<-jpBusyStarted

	if _, err := mgr.M3U8(jpCtx, "2003"); err != nil {
		t.Fatalf("spillover M3U8(2003): %v", err)
	}
	mu.Lock()
	cnAfterSpill := hits["30001"]
	mu.Unlock()
	if cnAfterSpill != 1 {
		t.Fatalf("expected spillover to CN (hits=%d, want 1)", cnAfterSpill)
	}

	// 3. Explicit account selector NEVER spills over even while JP is saturated.
	doneExplicit := make(chan error, 1)
	go func() {
		_, err := mgr.M3U8(WithAccount(context.Background(), "jp@example.com"), "2003-explicit")
		doneExplicit <- err
	}()
	// 4. Ineligible JP-only track (2999) NEVER spills over to CN.
	doneInelig := make(chan error, 1)
	go func() {
		_, err := mgr.M3U8(jpCtx, "2999")
		doneInelig <- err
	}()

	close(releaseJP)
	if err := <-doneJP; err != nil {
		t.Fatalf("JP 2002: %v", err)
	}
	if err := <-doneExplicit; err != nil {
		t.Fatalf("explicit: %v", err)
	}
	if err := <-doneInelig; err != nil {
		t.Fatalf("ineligible 2999: %v", err)
	}

	mu.Lock()
	finalJP, finalCN := hits["20001"], hits["30001"]
	mu.Unlock()
	if finalCN != 1 || finalJP != 4 {
		t.Fatalf("final hits jp=%d cn=%d, want 4/1", finalJP, finalCN)
	}
}

func TestCrossRegionPeerRefusalNegativeCacheAndFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P300_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {
			"3001": {ID: "3001", ISRC: "ISRC3001", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"3002": {ID: "3002", ISRC: "ISRC3002", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
		"cn": {
			"3001": {ID: "3001", ISRC: "ISRC3001", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"3002": {ID: "3002", ISRC: "ISRC3002", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
	}

	var mu sync.Mutex
	cnHits := map[string]int{}
	jpHits := map[string]int{}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		adamID := "3001"
		if strings.Contains(bodyStr, "<string>3002</string>") {
			adamID = "3002"
		}
		mu.Lock()
		if dsid == "30001" {
			cnHits[adamID]++
		} else {
			jpHits[adamID]++
		}
		mu.Unlock()

		// CN refuses 3001 with 3076 (runtime regional restriction despite catalog hit),
		// but succeeds for 3002.
		if dsid == "30001" && adamID == "3001" {
			refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
				Body:       io.NopCloser(strings.NewReader(refusal)),
			}, nil
		}
		return plistMasterResponse("https://cdn.example/" + dsid + "/" + adamID + ".m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, nil),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionSpillover,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"3001", "3002"}); err != nil {
		t.Fatal(err)
	}

	// Put JP in temporary soft degrade? No — simulate JP saturated via poolInFlight
	// so CN is chosen first for 3001, refuses with 3076, and transparently falls back to JP.
	jpAcct := mgr.accounts[0]
	cnAcct := mgr.accounts[1]
	if jpAcct.region != "jp" {
		jpAcct, cnAcct = cnAcct, jpAcct
	}
	jpAcct.poolInFlight.Add(1)
	defer jpAcct.poolInFlight.Add(-1)

	jpCtx := WithAccount(context.Background(), "jp")
	u, err := mgr.M3U8(jpCtx, "3001")
	if err != nil {
		t.Fatalf("M3U8(3001) should fall back to JP after CN 3076: %v", err)
	}
	if !strings.Contains(u, "/20001/3001.m3u8") {
		t.Fatalf("got URL %q, want JP fallback", u)
	}

	// CN must NOT be marked degraded by a regional 3076 refusal.
	if cnAcct.isDegraded(mgr.now()) {
		t.Fatal("CN account was degraded after 3076 regional refusal")
	}
	// (jp, cn, 3001) must now be negative-cached.
	if mgr.crossRegion.isEligible(mgr.now(), "jp", "cn", "3001", assetHLS) {
		t.Fatal("3001 should be negative-cached after CN 3076")
	}

	// Evict M3U8 cache and retry 3001 -> must go straight to JP without hitting CN again.
	mgr.InvalidateM3U8(jpCtx, "3001")
	if _, err := mgr.M3U8(jpCtx, "3001"); err != nil {
		t.Fatalf("second M3U8(3001): %v", err)
	}
	mu.Lock()
	if cnHits["3001"] != 1 || jpHits["3001"] != 2 {
		t.Fatalf("3001 hits: cn=%d jp=%d, want 1/2", cnHits["3001"], jpHits["3001"])
	}
	mu.Unlock()

	// Meanwhile CN is still healthy and immediately serves 3002.
	u2, err := mgr.M3U8(jpCtx, "3002")
	if err != nil {
		t.Fatalf("M3U8(3002): %v", err)
	}
	if !strings.Contains(u2, "/30001/3002.m3u8") {
		t.Fatalf("expected healthy CN to serve 3002 while JP busy, got %q", u2)
	}
}

func TestCrossRegionWarmWithTargetSkipsTargetBatchAndOnAccountOutcome(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P400_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"cn": {
			"4001": {ID: "4001", ISRC: "ISRC4001", DurationMs: 210000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
	}

	var ampCalls atomic.Int32
	var outcomesMu sync.Mutex
	outcomes := map[string][]error{}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Dsid") == "20001" {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("unauthorized")),
			}, nil
		}
		return plistMasterResponse("https://cdn.example/30001/4001.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, &ampCalls),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionSpillover,
		OnAccountOutcome: func(accountID string, err error) {
			outcomesMu.Lock()
			outcomes[accountID] = append(outcomes[accountID], err)
			outcomesMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	targetSongs := []ampapi.Song{{
		ID:               "4001",
		ISRC:             "ISRC4001",
		DurationInMillis: 210000,
		AudioTraits:      []string{"lossless"},
		EnhancedHLS:      baseHLS,
	}}
	if err := mgr.WarmCrossRegionEligibilityWithTarget(context.Background(), "jp", targetSongs); err != nil {
		t.Fatalf("WarmCrossRegionEligibilityWithTarget: %v", err)
	}
	if ampCalls.Load() != 1 {
		t.Fatalf("AMP calls = %d, want 1 (peer only, skipped target)", ampCalls.Load())
	}

	// JP returns 401 -> fails over to verified CN and fires OnAccountOutcome for both!
	u, err := mgr.M3U8(WithAccount(context.Background(), "jp"), "4001")
	if err != nil {
		t.Fatalf("M3U8(4001) failover to CN: %v", err)
	}
	if !strings.Contains(u, "/30001/4001.m3u8") {
		t.Fatalf("got %q, want CN failover URL", u)
	}

	outcomesMu.Lock()
	defer outcomesMu.Unlock()
	var sawExpired, sawHealthy bool
	for _, errs := range outcomes {
		for _, e := range errs {
			if errors.Is(e, ErrSessionExpired) {
				sawExpired = true
			}
			if e == nil {
				sawHealthy = true
			}
		}
	}
	if !sawExpired || !sawHealthy {
		t.Fatalf("OnAccountOutcome missing expected events: sawExpired=%v sawHealthy=%v", sawExpired, sawHealthy)
	}
}

func TestCrossRegionSpilloverConcurrentBurstWithStoreGate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testCrossRegionSpilloverConcurrentBurstWithStoreGate)
}

func testCrossRegionSpilloverConcurrentBurstWithStoreGate(t *testing.T) {
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P500_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {},
		"cn": {},
	}
	var ids []string
	for i := range 12 {
		id := strconv.Itoa(5000 + i)
		ids = append(ids, id)
		s := fakeCatalogSong{ID: id, ISRC: "ISRC" + id, DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS}
		catalog["jp"][id] = s
		catalog["cn"][id] = s
	}

	var jpCount, cnCount atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		if dsid == "20001" {
			jpCount.Add(1)
		} else {
			cnCount.Add(1)
		}
		time.Sleep(40 * time.Millisecond)
		return plistMasterResponse("https://cdn.example/" + dsid + "/m.m3u8"), nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:             &http.Client{Transport: rt},
		AMPClient:              makeAMPTestClient(t, catalog, nil),
		StoreMaxParallel:       2,
		StoreRequestsPerSecond: 100,
		StoreRequestBurst:      100,
		CrossRegionMode:        CrossRegionSpillover,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", ids); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(ids))
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if _, err := mgr.M3U8(WithAccount(context.Background(), "jp"), id); err != nil {
				errCh <- err
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("burst M3U8 err: %v", err)
	}

	// With maxParallel=2 and 12 simultaneous requests, spillover must split load onto CN.
	if jpCount.Load() == 0 || cnCount.Load() == 0 {
		t.Fatalf("expected burst spillover across JP and CN, got jp=%d cn=%d", jpCount.Load(), cnCount.Load())
	}
}

func TestRequestGatePriorityPromotionAndAIMD(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testRequestGatePriorityPromotionAndAIMD)
}

func testRequestGatePriorityPromotionAndAIMD(t *testing.T) {
	sem := ampapi.NewSemaphore(1)
	relHold, err := sem.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	order := make(chan string, 3)

	// Enqueue low-priority waiter with promoter, plus a medium-priority waiter.
	lowBase := ampapi.WithPriority(context.Background(), 100)
	promoter, lowCtx := ampapi.NewPriorityPromoter(lowBase)
	go func() {
		rel, err := sem.Acquire(lowCtx)
		if err == nil {
			order <- "promoted-low"
			rel()
		}
	}()
	// Wait until low waiter is queued.
	synctest.Wait()
	if sem.Load() != 2 {
		t.Fatal("waiter not queued")
	}

	medCtx := ampapi.WithPriority(context.Background(), 50)
	go func() {
		rel, err := sem.Acquire(medCtx)
		if err == nil {
			order <- "medium"
			rel()
		}
	}()
	synctest.Wait()
	if sem.Load() != 3 {
		t.Fatal("waiter not queued")
	}

	// Promote low waiter to highest priority (10 < 50) before releasing holder.
	promoter.PromoteFromContext(ampapi.WithPriority(context.Background(), 10))
	relHold()

	first := <-order
	second := <-order
	if first != "promoted-low" || second != "medium" {
		t.Fatalf("acquire order = [%s, %s], want [promoted-low, medium]", first, second)
	}

	// Verify AIMD adaptive rate increase, slow-spike backoff, and 429 halving.
	g := ampapi.NewRequestGate(4, 8, 10)
	g.EnableAdaptiveRate(3, 12)
	for range 8 {
		g.ObserveSuccess(300 * time.Millisecond)
	}
	if r := g.CurrentRate(); r != 8.5 {
		t.Fatalf("rate after 8 fast OKs = %v, want 8.5", r)
	}
	for range 3 {
		g.ObserveSuccess(2 * time.Second)
	}
	if r := g.CurrentRate(); r >= 8.5 {
		t.Fatalf("rate after 3 slow spikes = %v, want < 8.5", r)
	}
	before429 := g.CurrentRate()
	g.Penalize(10 * time.Millisecond)
	if r := g.CurrentRate(); r > before429*0.5+0.01 {
		t.Fatalf("rate after 429 = %v, want <= %v", r, before429*0.5)
	}
}

func TestOnPlaybackRouteReportsSameRegionAndCrossRegion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")
	seedTestAccount(t, dir, "cn1@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P900_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {"9001": {ID: "9001", ISRC: "ISRC9001", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS}},
		"cn": {"9001": {ID: "9001", ISRC: "ISRC9001", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS}},
	}

	var mu sync.Mutex
	var events []PlaybackRouteEvent

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/m.m3u8"), nil
	})
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, nil),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionSpillover,
		OnPlaybackRoute: func(_ context.Context, ev PlaybackRouteEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"9001"}); err != nil {
		t.Fatal(err)
	}

	jpCtx := WithAccount(context.Background(), "jp")
	// 1. Same-region pooled route (both JP accounts idle).
	if _, err := mgr.M3U8(jpCtx, "9001"); err != nil {
		t.Fatal(err)
	}
	// 2. Saturate both JP accounts -> spill over to CN.
	for _, a := range mgr.accounts {
		if a.region == "jp" {
			a.poolInFlight.Add(1)
			defer a.poolInFlight.Add(-1)
		}
	}
	mgr.InvalidateM3U8(jpCtx, "9001")
	if _, err := mgr.M3U8(jpCtx, "9001"); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2: %+v", len(events), events)
	}
	if events[0].CrossRegion || events[0].PrimaryCount != 2 || events[0].AccountRegion != "jp" {
		t.Fatalf("event[0] = %+v, want same-region JP pool", events[0])
	}
	if !events[1].CrossRegion || events[1].AccountRegion != "cn" || events[1].TargetRegion != "jp" {
		t.Fatalf("event[1] = %+v, want cross-region CN spillover", events[1])
	}
}

func TestCrossRegionActiveBalancesVerifiedPeersEqually(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P950_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {},
		"cn": {},
	}
	var sharedIDs []string
	for i := range 6 {
		id := strconv.Itoa(9500 + i)
		sharedIDs = append(sharedIDs, id)
		s := fakeCatalogSong{ID: id, ISRC: "ISRC" + id, DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS}
		catalog["jp"][id] = s
		catalog["cn"][id] = s
	}
	catalog["jp"]["9599"] = fakeCatalogSong{ID: "9599", ISRC: "ISRC9599", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS}

	var mu sync.Mutex
	hits := map[string]int{}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		hits[dsid]++
		mu.Unlock()
		return plistMasterResponse("https://cdn.example/" + dsid + "/m.m3u8"), nil
	})
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, nil),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", append(sharedIDs, "9599")); err != nil {
		t.Fatal(err)
	}

	jpCtx := WithAccount(context.Background(), "jp")
	for _, id := range sharedIDs {
		if _, err := mgr.M3U8(jpCtx, id); err != nil {
			t.Fatalf("M3U8(%s): %v", id, err)
		}
	}
	mu.Lock()
	jpHits, cnHits := hits["20001"], hits["30001"]
	mu.Unlock()
	if jpHits != 3 || cnHits != 3 {
		t.Fatalf("CrossRegionActive verified hits: jp=%d cn=%d, want 3/3", jpHits, cnHits)
	}

	// Unverified/ineligible track stays strictly on JP.
	if _, err := mgr.M3U8(jpCtx, "9599"); err != nil {
		t.Fatalf("M3U8(9599): %v", err)
	}
	mu.Lock()
	if hits["20001"] != 4 || hits["30001"] != 3 {
		t.Fatalf("after JP-only track: jp=%d cn=%d, want 4/3", hits["20001"], hits["30001"])
	}
	mu.Unlock()
}

func TestCrossRegionEAFPBalancesWithoutWarmupAndRespectsExplicitIsolation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	var ampCalls atomic.Int32
	var mu sync.Mutex
	hits := map[string]int{}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		hits[dsid]++
		mu.Unlock()
		return plistMasterResponse("https://cdn.example/" + dsid + "/m.m3u8"), nil
	})
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, nil, &ampCalls),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attest target catalog playability (0 HTTP calls, zero peer pre-checks).
	var ids []string
	for i := range 6 {
		ids = append(ids, strconv.Itoa(8100+i))
	}
	mgr.MarkTargetPlayable("jp", ids)

	// Without any peer WarmCrossRegionEligibility call, traffic balances 50/50 immediately.
	jpCtx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	for _, id := range ids {
		if _, err := mgr.M3U8(jpCtx, id); err != nil {
			t.Fatalf("EAFP M3U8(%s): %v", id, err)
		}
	}
	if ampCalls.Load() != 0 {
		t.Fatalf("EAFP made %d upfront AMP calls, want 0", ampCalls.Load())
	}
	mu.Lock()
	jpHits, cnHits := hits["20001"], hits["30001"]
	mu.Unlock()
	if jpHits != 3 || cnHits != 3 {
		t.Fatalf("EAFP light-load hits: jp=%d cn=%d, want 3/3", jpHits, cnHits)
	}

	// Explicit single-account selector remains strictly isolated.
	explicitCtx := WithAccount(context.Background(), "jp@example.com")
	for i := range 3 {
		if _, err := mgr.M3U8(explicitCtx, strconv.Itoa(8200+i)); err != nil {
			t.Fatalf("explicit M3U8(%d): %v", i, err)
		}
	}
	mu.Lock()
	if hits["20001"] != 6 || hits["30001"] != 3 {
		t.Fatalf("after explicit calls: jp=%d cn=%d, want 6/3", hits["20001"], hits["30001"])
	}
	mu.Unlock()
}

func TestCrossRegionEAFPRefusalFallsBackToPrimaryFirstAndOnDemandPeerCheck(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")
	seedTestAccount(t, dir, "us@example.com", "143441-1,29", "10001")

	baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P880_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {
			"8801": {ID: "8801", ISRC: "ISRC8801", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"8802": {ID: "8802", ISRC: "ISRC8802", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"8803": {ID: "8803", ISRC: "ISRC8803", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			"8804": {ID: "8804", ISRC: "ISRC8804", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
		// CN only carries 8804 (8801..8803 are JP-exclusive).
		"cn": {
			"8804": {ID: "8804", ISRC: "ISRC8804", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
		// US also misses 8801..8803.
		"us": {
			"8804": {ID: "8804", ISRC: "ISRC8804", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		},
	}

	targetSongs := []ampapi.Song{
		{ID: "8801", ISRC: "ISRC8801", DurationInMillis: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		{ID: "8802", ISRC: "ISRC8802", DurationInMillis: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		{ID: "8803", ISRC: "ISRC8803", DurationInMillis: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		{ID: "8804", ISRC: "ISRC8804", DurationInMillis: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
	}

	var ampCalls atomic.Int32
	var mu sync.Mutex
	var trace []string
	var refusals []CrossRegionRefusalEvent

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		adamID := "8801"
		for _, id := range []string{"8801", "8802", "8803", "8804"} {
			if strings.Contains(bodyStr, "<string>"+id+"</string>") {
				adamID = id
				break
			}
		}
		mu.Lock()
		trace = append(trace, dsid+":"+adamID)
		mu.Unlock()
		if (dsid == "30001" || dsid == "10001") && adamID != "8804" {
			refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
				Body:       io.NopCloser(strings.NewReader(refusal)),
			}, nil
		}
		return plistMasterResponse("https://cdn.example/" + dsid + "/" + adamID + ".m3u8"), nil
	})

	var mgr *Manager
	var err error
	mgr, err = Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, &ampCalls),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
		OnCrossRegionRefusal: func(ctx context.Context, ev CrossRegionRefusalEvent) {
			mu.Lock()
			refusals = append(refusals, ev)
			mu.Unlock()
			_ = mgr.WarmCrossRegionPeerWithTarget(ctx, ev.TargetRegion, ev.AccountRegion, targetSongs)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attest target catalog playability (0 peer AMP calls up front).
	mgr.NoteTargetCatalog("jp", targetSongs)

	// Arrange order so pool is [jp, cn, us] and point lbCursor at index 1 (cn)
	// to deterministically exercise peer refusal -> primary-first fallback.
	mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com", "us@example.com"})
	mgr.lbCursor.Store(1)

	jpCtx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	u, err := mgr.M3U8(jpCtx, "8801")
	if err != nil {
		t.Fatalf("M3U8(8801) err = %v", err)
	}
	if !strings.Contains(u, "/20001/8801.m3u8") {
		t.Fatalf("M3U8(8801) = %q, want JP primary fallback", u)
	}

	// Verify 8801 hit CN once, skipped US completely, and jumped straight to JP!
	mu.Lock()
	gotTrace := append([]string(nil), trace...)
	gotRefusals := append([]CrossRegionRefusalEvent(nil), refusals...)
	mu.Unlock()
	if len(gotTrace) != 2 || gotTrace[0] != "30001:8801" || gotTrace[1] != "20001:8801" {
		t.Fatalf("8801 trace = %v, want [30001:8801 20001:8801] (must skip US and jump to JP)", gotTrace)
	}
	if len(gotRefusals) != 1 || gotRefusals[0].AccountRegion != "cn" || gotRefusals[0].TargetRegion != "jp" || gotRefusals[0].Op != "m3u8" {
		t.Fatalf("refusals = %+v, want 1 cn refusal", gotRefusals)
	}
	// On-demand WarmCrossRegionPeerWithTarget must have queried ONLY CN (1 AMP call, 0 JP, 0 US).
	if ampCalls.Load() != 1 {
		t.Fatalf("on-demand peer AMP calls = %d, want 1 (CN only)", ampCalls.Load())
	}
	// CN must now be negative-cached for 8802/8803, while still allowed for 8804, and not degraded.
	now := mgr.now()
	if !mgr.crossRegion.isDenied(now, "jp", "cn", "8802", assetHLS) || !mgr.crossRegion.isDenied(now, "jp", "cn", "8803", assetHLS) {
		t.Fatal("expected 8802 and 8803 to be negative-cached for CN after on-demand check")
	}
	if mgr.crossRegion.isDenied(now, "jp", "cn", "8804", assetHLS) {
		t.Fatal("expected shared track 8804 to remain allowed for CN")
	}
	for _, a := range mgr.accounts {
		if a.region == "cn" && a.isDegraded(now) {
			t.Fatal("CN account should not be degraded by regional 3076")
		}
	}

	// Subsequent requests for 8802 & 8803 must never touch CN again.
	for _, id := range []string{"8802", "8803"} {
		if _, err := mgr.M3U8(jpCtx, id); err != nil {
			t.Fatalf("M3U8(%s): %v", id, err)
		}
	}
	mu.Lock()
	for _, entry := range trace[2:] {
		if strings.HasPrefix(entry, "30001:") {
			t.Fatalf("CN was hit again after on-demand peer check: %v", trace)
		}
	}
	mu.Unlock()
}

func TestCrossRegionEAFPTargetUnavailableDeterministicAndNoCachePollution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	var jpHits, cnHits atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		if dsid == "30001" {
			cnHits.Add(1)
			return plistMasterResponse("https://cdn.example/30001/9991.m3u8"), nil
		}
		jpHits.Add(1)
		refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
			Body:       io.NopCloser(strings.NewReader(refusal)),
		}, nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Placeholders in target catalog (dur=0 or empty EnhancedHLS) must NOT be
	// attested target-playable.
	mgr.NoteTargetCatalog("jp", []ampapi.Song{
		{ID: "9991", DurationInMillis: 0, EnhancedHLS: ""},
		{ID: "9992", DurationInMillis: 176961, EnhancedHLS: ""},
	})

	ctx := WithAccount(context.Background(), "jp")
	// Peer-first cursor (1): must still fail deterministically on JP without touching CN or polluting cache.
	mgr.lbCursor.Store(1)
	if _, err := mgr.M3U8(ctx, "9991"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("peer-first cold M3U8(9991) = %v, want ErrRegionalUnavailable", err)
	}
	// Cached/second read must also fail deterministically.
	if _, err := mgr.M3U8(ctx, "9991"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("second M3U8(9991) = %v, want ErrRegionalUnavailable", err)
	}
	// Primary-first cursor (0) after invalidate must match peer-first outcome identically.
	mgr.InvalidateM3U8(ctx, "9991")
	mgr.lbCursor.Store(0)
	if _, err := mgr.M3U8(ctx, "9991"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("primary-first cold M3U8(9991) = %v, want ErrRegionalUnavailable", err)
	}
	if _, err := mgr.M3U8(ctx, "9992"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("placeholder M3U8(9992) = %v, want ErrRegionalUnavailable", err)
	}
	if cnHits.Load() != 0 {
		t.Fatalf("CN peer was touched %d time(s) for target-unavailable tracks, want 0", cnHits.Load())
	}
	if jpHits.Load() != 4 {
		t.Fatalf("JP primary hits = %d, want 4", jpHits.Load())
	}

	// If a stale target attestation later gets 3076 from primary, attestation is
	// revoked and subsequent stale NoteTargetCatalog / MarkTargetPlayable calls
	// must NOT override the live Store refusal or serve stale cached manifests.
	staleSong := ampapi.Song{
		ID:               "9993",
		ISRC:             "ISRC9993",
		DurationInMillis: 200000,
		AudioTraits:      []string{"lossless"},
		EnhancedHLS:      "https://example.org/9993.m3u8",
	}
	mgr.NoteTargetCatalog("jp", []ampapi.Song{staleSong})
	// Seed a previously cached target M3U8 entry to verify negative evidence evicts it.
	jpPool, err := mgr.pickPlaybackPool(ctx, "jp", "9993", false, assetHLS)
	if err != nil {
		t.Fatal(err)
	}
	mgr.m3u8.Put(jpPool.scope, "9993", "https://cdn.example/stale/9993.m3u8")

	mgr.lbCursor.Store(0) // primary tried first -> 3076 -> revokes attestation & evicts cache
	if _, err := mgr.Dispatch(ctx, "9993"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("stale-attested primary Dispatch(9993) = %v, want ErrRegionalUnavailable", err)
	}
	if _, hit := mgr.m3u8.Get(jpPool.scope, "9993"); hit {
		t.Fatal("expected primary 3076 to evict cached target M3U8 for 9993")
	}
	// Re-feeding stale catalog metadata must NOT override live Store 3076.
	mgr.NoteTargetCatalog("jp", []ampapi.Song{staleSong})
	mgr.MarkTargetPlayable("jp", []string{"9993"})
	mgr.lbCursor.Store(1)
	if _, err := mgr.M3U8(ctx, "9993"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("post-stale-catalog M3U8(9993) = %v, want ErrRegionalUnavailable", err)
	}

	// Previously positive catalog entry downgraded to placeholder (dur=0, hls="")
	// must revoke target playability and evict cached manifests.
	phSong := ampapi.Song{
		ID:               "9994",
		ISRC:             "ISRC9994",
		DurationInMillis: 200000,
		AudioTraits:      []string{"lossless"},
		EnhancedHLS:      "https://example.org/9994.m3u8",
	}
	mgr.NoteTargetCatalog("jp", []ampapi.Song{phSong})
	mgr.m3u8.Put(jpPool.scope, "9994", "https://cdn.example/stale/9994.m3u8")
	phSong.DurationInMillis = 0
	phSong.EnhancedHLS = ""
	mgr.NoteTargetCatalog("jp", []ampapi.Song{phSong})
	if _, hit := mgr.m3u8.Get(jpPool.scope, "9994"); hit {
		t.Fatal("expected placeholder NoteTargetCatalog to evict cached target M3U8 for 9994")
	}
	mgr.lbCursor.Store(1)
	if _, err := mgr.M3U8(ctx, "9994"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("post-placeholder M3U8(9994) = %v, want ErrRegionalUnavailable", err)
	}
	if cnHits.Load() != 0 {
		t.Fatalf("CN peer was touched %d time(s) after stale/placeholder evidence, want 0", cnHits.Load())
	}
}

func TestCrossRegionEAFPSuspendsPeerOnExclusiveSerialBurstAndRecovers(t *testing.T) {
	t.Parallel()

	t.Run("serial_exclusive_without_amp_check_or_failed_check", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
		seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

		var jpHits, cnHits, refusals atomic.Int32
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("X-Dsid") == "30001" {
				cnHits.Add(1)
				refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
					Body:       io.NopCloser(strings.NewReader(refusal)),
				}, nil
			}
			jpHits.Add(1)
			return plistMasterResponse("https://cdn.example/20001/ok.m3u8"), nil
		})
		mgr, err := Open(dir, ManagerOptions{
			HTTPClient:       &http.Client{Transport: rt},
			DisableStoreGate: true,
			CrossRegionMode:  CrossRegionEAFP,
			OnCrossRegionRefusal: func(context.Context, CrossRegionRefusalEvent) {
				// Intentionally do NOT verify peer (equivalent to AMP check failing/unavailable).
				refusals.Add(1)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for i := range 20 {
			ids = append(ids, strconv.Itoa(7100+i))
		}
		mgr.MarkTargetPlayable("jp", ids)
		mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})
		mgr.lbCursor.Store(1) // force CN first

		ctx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
		for _, id := range ids {
			if _, err := mgr.Dispatch(ctx, id); err != nil {
				t.Fatalf("Dispatch(%s): %v", id, err)
			}
		}
		if cnHits.Load() != 1 || refusals.Load() != 1 {
			t.Fatalf("serial 20-track exclusive hit CN %d times (refusals=%d), want 1/1", cnHits.Load(), refusals.Load())
		}
		if jpHits.Load() != 20 {
			t.Fatalf("JP hits = %d, want 20", jpHits.Load())
		}
	})

	t.Run("concurrent_burst_cancels_queued_unverified_peer_waiters", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
			seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

			var jpHits, cnHits, refusals atomic.Int32
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("X-Dsid") == "30001" {
					cnHits.Add(1)
					time.Sleep(15 * time.Millisecond)
					refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
						Body:       io.NopCloser(strings.NewReader(refusal)),
					}, nil
				}
				jpHits.Add(1)
				time.Sleep(5 * time.Millisecond)
				return plistMasterResponse("https://cdn.example/20001/ok.m3u8"), nil
			})
			mgr, err := Open(dir, ManagerOptions{
				HTTPClient:             &http.Client{Transport: rt},
				StoreMaxParallel:       1,
				StoreRequestsPerSecond: 100,
				StoreRequestBurst:      100,
				CrossRegionMode:        CrossRegionEAFP,
				OnCrossRegionRefusal: func(context.Context, CrossRegionRefusalEvent) {
					refusals.Add(1)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for i := range 20 {
				ids = append(ids, strconv.Itoa(7200+i))
			}
			mgr.MarkTargetPlayable("jp", ids)
			mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})
			mgr.lbCursor.Store(1)

			ctx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
			var wg sync.WaitGroup
			errCh := make(chan error, len(ids))
			for _, id := range ids {
				wg.Add(1)
				go func(id string) {
					defer wg.Done()
					if _, err := mgr.Dispatch(ctx, id); err != nil {
						errCh <- err
					}
				}(id)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("burst Dispatch err: %v", err)
			}
			if cnHits.Load() > 1 || refusals.Load() > 1 {
				t.Fatalf("burst 20-track exclusive hit CN %d times (refusals=%d), want <= 1", cnHits.Load(), refusals.Load())
			}
			if jpHits.Load() != 20 {
				t.Fatalf("JP hits = %d, want 20", jpHits.Load())
			}
		})
	})

	t.Run("scope_isolation_verified_recovery_and_unscoped_ttl_recovery", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
		seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

		baseHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P730_default.m3u8"
		catalog := map[string]map[string]fakeCatalogSong{
			"jp": {
				"7301": {ID: "7301", ISRC: "ISRC7301", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
				"7302": {ID: "7302", ISRC: "ISRC7302", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
				"7303": {ID: "7303", ISRC: "ISRC7303", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			},
			"cn": {
				"7302": {ID: "7302", ISRC: "ISRC7302", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
				"7303": {ID: "7303", ISRC: "ISRC7303", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
			},
		}

		var mu sync.Mutex
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		cnByID := map[string]int{}
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			dsid := r.Header.Get("X-Dsid")
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyStr := string(bodyBytes)
			adamID := "7301"
			for _, id := range []string{"7301", "7302", "7303", "7310", "7311", "7320", "7321"} {
				if strings.Contains(bodyStr, "<string>"+id+"</string>") {
					adamID = id
					break
				}
			}
			if dsid == "30001" {
				mu.Lock()
				cnByID[adamID]++
				mu.Unlock()
				if adamID == "7301" || adamID == "7320" {
					refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
						Body:       io.NopCloser(strings.NewReader(refusal)),
					}, nil
				}
			}
			return plistMasterResponse("https://cdn.example/" + dsid + "/" + adamID + ".m3u8"), nil
		})

		mgr, err := Open(dir, ManagerOptions{
			HTTPClient:       &http.Client{Transport: rt},
			AMPClient:        makeAMPTestClient(t, catalog, nil),
			DisableStoreGate: true,
			CrossRegionMode:  CrossRegionEAFP,
		})
		if err != nil {
			t.Fatal(err)
		}
		mgr.nowFn = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		mgr.MarkTargetPlayable("jp", []string{"7301", "7302", "7303", "7310", "7311", "7320", "7321"})
		mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})

		// 1. Scope A hits CN refusal on 7301 -> CN blind trials suspended in Scope A.
		scopeA := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(scopeA, "7301"); err != nil {
			t.Fatalf("Scope A 7301: %v", err)
		}
		// Unverified 7302 inside suspended Scope A stays on JP (0 CN hits).
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(scopeA, "7302"); err != nil {
			t.Fatalf("Scope A unverified 7302: %v", err)
		}
		mu.Lock()
		if cnByID["7302"] != 0 {
			t.Fatalf("suspended Scope A still blind-tried CN for 7302: %v", cnByID)
		}
		mu.Unlock()

		// 2. Concurrent/next Scope B is NOT suspended by Scope A -> uses CN immediately.
		scopeB := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(scopeB, "7310"); err != nil {
			t.Fatalf("Scope B 7310: %v", err)
		}
		mu.Lock()
		if cnByID["7310"] != 1 {
			t.Fatalf("fresh Scope B did not use CN: %v", cnByID)
		}
		mu.Unlock()

		// 3. Once on-demand peer check confirms 7303 is shared, Scope A resumes using CN for 7303!
		if err := mgr.WarmCrossRegionPeerWithTarget(context.Background(), "jp", "cn", []ampapi.Song{
			{ID: "7303", ISRC: "ISRC7303", DurationInMillis: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: baseHLS},
		}); err != nil {
			t.Fatalf("WarmCrossRegionPeerWithTarget: %v", err)
		}
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(scopeA, "7303"); err != nil {
			t.Fatalf("Scope A verified 7303: %v", err)
		}
		mu.Lock()
		if cnByID["7303"] != 1 {
			t.Fatalf("verified shared track 7303 did not resume CN inside Scope A: %v", cnByID)
		}
		mu.Unlock()

		// 4. Unscoped refusal triggers manager-level cooldown, then recovers after TTL.
		unscoped := WithAccount(context.Background(), "jp")
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(unscoped, "7320"); err != nil {
			t.Fatalf("unscoped 7320: %v", err)
		}
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(unscoped, "7321"); err != nil {
			t.Fatalf("unscoped 7321 during cooldown: %v", err)
		}
		mu.Lock()
		if cnByID["7321"] != 0 {
			t.Fatalf("unscoped 7321 hit CN during manager cooldown: %v", cnByID)
		}
		now = now.Add(defaultPeerBlindSuspendTTL + time.Second)
		mu.Unlock()
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(unscoped, "7321"); err != nil {
			t.Fatalf("unscoped 7321 after cooldown: %v", err)
		}
		mu.Lock()
		if cnByID["7321"] != 1 {
			t.Fatalf("unscoped 7321 did not recover CN after cooldown TTL: %v", cnByID)
		}
		mu.Unlock()
	})
}

func TestCrossRegionEAFPOnDemandMatchesExactAdamIDIgnoringFiveFieldsAndKeepsLegacyStrict(t *testing.T) {
	t.Parallel()

	jpHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P500_default.m3u8"
	cnDiffHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/xx/yy/zz/other/P999_alt.m3u8"

	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {
			"500": {ID: "500", ISRC: "JPISRC500", ContentRating: "explicit", DurationMs: 180000, AudioTraits: []string{"lossless", "atmos"}, EnhancedHLS: jpHLS},
			"501": {ID: "501", ISRC: "JPISRC501", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: jpHLS},
			"502": {ID: "502", ISRC: "JPISRC502", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: jpHLS},
			"503": {ID: "503", ISRC: "JPISRC503", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: jpHLS},
			"504": {ID: "504", ISRC: "JPISRC504", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: jpHLS},
			"505": {ID: "505", ISRC: "JPISRC505", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: jpHLS},
		},
		"cn": {
			// 500: same exact adamID with ALL 5 fingerprint fields differing vs JP.
			"500": {ID: "500", ISRC: "CNISRC999", ContentRating: "clean", DurationMs: 181234, AudioTraits: []string{"lossy-stereo"}, EnhancedHLS: cnDiffHLS},
			// 501: missing in CN (404).
			// 502: substitute/equivalent ID returned by CN (different s.ID).
			"502": {ID: "999502", ISRC: "JPISRC502", ContentRating: "", DurationMs: 180000, AudioTraits: []string{"lossless"}, EnhancedHLS: jpHLS},
			// 503: confirmed placeholder (dur=0, hls="").
			"503": {ID: "503", ISRC: "JPISRC503", ContentRating: "", DurationMs: 0, AudioTraits: nil, EnhancedHLS: ""},
			// 504: non-song resource (music-videos) must be ignored.
			"504": {ID: "504", Type: "music-videos", ISRC: "JPISRC504", DurationMs: 180000, EnhancedHLS: jpHLS},
			// 505: non-HLS .m4p URL with dur>0 -> HLS denied, WebPlayback remains unknown.
			"505": {ID: "505", ISRC: "JPISRC505", DurationMs: 180000, EnhancedHLS: "https://streamingaudio.itunes.apple.com/505.plus.aac.a.m4p"},
		},
	}

	// 1. CrossRegionEAFP: peer-only check accepts exact song adamID 500 despite all 5 fields differing.
	t.Run("eafp", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
		seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

		var cnDispatchHits atomic.Int32
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("X-Dsid") == "30001" {
				cnDispatchHits.Add(1)
			}
			return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/ok.m3u8"), nil
		})
		var ampCalls atomic.Int32
		mgr, err := Open(dir, ManagerOptions{
			HTTPClient:       &http.Client{Transport: rt},
			AMPClient:        makeAMPTestClient(t, catalog, &ampCalls),
			DisableStoreGate: true,
			CrossRegionMode:  CrossRegionEAFP,
		})
		if err != nil {
			t.Fatal(err)
		}
		mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})
		targetSongs := []ampapi.Song{
			{ID: "500", ISRC: "JPISRC500", ContentRating: "explicit", DurationInMillis: 180000, AudioTraits: []string{"lossless", "atmos"}, EnhancedHLS: jpHLS, ExtendedAssetURLsResolved: true},
			{ID: "501", DurationInMillis: 180000, EnhancedHLS: jpHLS, ExtendedAssetURLsResolved: true},
			{ID: "502", DurationInMillis: 180000, EnhancedHLS: jpHLS, ExtendedAssetURLsResolved: true},
			{ID: "503", DurationInMillis: 180000, EnhancedHLS: jpHLS, ExtendedAssetURLsResolved: true},
			{ID: "504", DurationInMillis: 180000, EnhancedHLS: jpHLS, ExtendedAssetURLsResolved: true},
			{ID: "505", DurationInMillis: 180000, EnhancedHLS: jpHLS, ExtendedAssetURLsResolved: true},
		}
		mgr.NoteTargetCatalog("jp", targetSongs)
		if err := mgr.WarmCrossRegionPeerWithTarget(context.Background(), "jp", "cn", targetSongs); err != nil {
			t.Fatalf("WarmCrossRegionPeerWithTarget: %v", err)
		}
		if ampCalls.Load() != 1 {
			t.Fatalf("EAFP peer check AMP calls = %d, want 1 (peer CN only, 0 target calls)", ampCalls.Load())
		}
		now := mgr.now()
		if !mgr.crossRegion.isEligible(now, "jp", "cn", "500", assetHLS) {
			t.Fatal("expected EAFP to accept exact song adamID 500 despite differing 5 fields")
		}
		if _, knownWP := mgr.crossRegion.lookup(now, "jp", "cn", "500", assetWebPlayback); knownWP {
			t.Fatal("HLS catalog check for 500 must not blindly attest or deny assetWebPlayback")
		}
		for _, id := range []string{"501", "502", "503", "504"} {
			if !mgr.crossRegion.isDenied(now, "jp", "cn", id, assetHLS) {
				t.Fatalf("expected EAFP to deny assetHLS for %s", id)
			}
			if !mgr.crossRegion.isDenied(now, "jp", "cn", id, assetWebPlayback) {
				t.Fatalf("expected EAFP to deny assetWebPlayback for missing/substitute/placeholder/non-song %s", id)
			}
		}
		if !mgr.crossRegion.isDenied(now, "jp", "cn", "505", assetHLS) {
			t.Fatal("expected EAFP to deny assetHLS for .m4p track 505")
		}
		if _, knownWP := mgr.crossRegion.lookup(now, "jp", "cn", "505", assetWebPlayback); knownWP {
			t.Fatal("expected .m4p dur>0 track 505 to leave assetWebPlayback unknown")
		}

		// Verified 500 resumes CN balancing even inside a suspended scope.
		scope := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
		mgr.suspendPeerBlindTrial(crossRegionScopeFromContext(scope), now, "jp", "cn", assetHLS)
		mgr.lbCursor.Store(1)
		if _, err := mgr.Dispatch(scope, "500"); err != nil {
			t.Fatalf("Dispatch(500): %v", err)
		}
		if cnDispatchHits.Load() != 1 {
			t.Fatalf("CN dispatch hits for verified 500 = %d, want 1", cnDispatchHits.Load())
		}
	})

	// 2. Legacy CrossRegionActive & CrossRegionSpillover keep strict 5-field fingerprint equality.
	for _, tc := range []struct {
		name string
		mode CrossRegionMode
	}{
		{name: "active", mode: CrossRegionActive},
		{name: "spillover", mode: CrossRegionSpillover},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
			seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

			var ampCalls atomic.Int32
			mgr, err := Open(dir, ManagerOptions{
				AMPClient:       makeAMPTestClient(t, catalog, &ampCalls),
				CrossRegionMode: tc.mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"500", "502", "503", "504", "505"}); err != nil {
				t.Fatalf("WarmCrossRegionEligibility: %v", err)
			}
			if ampCalls.Load() != 2 {
				t.Fatalf("%s AMP calls = %d, want 2 (target + peer)", tc.name, ampCalls.Load())
			}
			now := mgr.now()
			for _, id := range []string{"500", "502", "503", "504", "505"} {
				if mgr.crossRegion.isEligible(now, "jp", "cn", id, assetHLS) {
					t.Fatalf("%s must reject %s when 5-field fingerprint does not match", tc.name, id)
				}
			}
		})
	}
}

func TestCrossRegionEAFPNoHLSWebPlaybackAndAssetIsolation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	var jpWPHits, cnWPHits, jpLicHits, cnLicHits atomic.Int32
	var denyCNKey atomic.Bool
	var denyJPID atomic.Value
	denyJPID.Store("7002")

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mut := r.Header.Get("X-Apple-Music-User-Token")
		switch r.URL.Path {
		case "/webPlayback":
			var req struct {
				SalableAdamID string `json:"salableAdamId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if mut == "mut-jp" {
				jpWPHits.Add(1)
				if req.SalableAdamID == denyJPID.Load().(string) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"failureType":"3076","customerMessage":"not available"}`)),
					}, nil
				}
			} else {
				cnWPHits.Add(1)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"songList":[{"assets":[{"flavor":"30:cbcp256","URL":"https://aod-ssl.itunes.apple.com/` +
					req.SalableAdamID + `.cphq.aac.wa.m3u8","metadata":{"bitRate":256,"sampleRate":44100}}]}]}`)),
			}, nil
		case "/acquireWebPlaybackLicense":
			if mut == "mut-jp" {
				jpLicHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":3077,"customerMessage":"jp-test-stop"}`)),
				}, nil
			}
			cnLicHits.Add(1)
			if denyCNKey.Load() {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":3076,"customerMessage":"cn-unavailable"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"status":500,"customerMessage":"cn-reached"}`)),
			}, nil
		default:
			return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/ok.m3u8"), nil
		}
	})

	amp := ampapi.NewClient(ampapi.Config{
		APIBase:               "https://amp-api.test",
		WebPlaybackURL:        "https://amp-api.test/webPlayback",
		WebPlaybackLicenseURL: "https://amp-api.test/acquireWebPlaybackLicense",
		HTTPClient:            &http.Client{Transport: rt},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-tok", time.Now().Add(time.Hour), nil
		},
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:          &http.Client{Transport: rt},
		AMPClient:           amp,
		DisableStoreGate:    true,
		DisableDiskKeyCache: true,
		CrossRegionMode:     CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	cert := makeTestFPSCertDER(t)
	for _, a := range mgr.accounts {
		a.client.session.MediaUserToken = "mut-" + a.region
		a.client.cacheMediaToken(a.client.session.MediaUserToken, time.Now())
		a.client.certDER = cert
	}
	mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})

	ctx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	jpPool, err := mgr.pickPlaybackPool(ctx, "jp", "7001", false, assetHLS)
	if err != nil {
		t.Fatal(err)
	}

	// Resolved no-HLS track (dur>0, hls=""): revokes assetHLS & evicts m3u8 only,
	// does NOT blindly attest assetWebPlayback, and does NOT evict webPlayback cache.
	mgr.m3u8.Put(jpPool.scope, "7001", "https://cdn.example/stale/7001.m3u8")
	noHLS7001 := ampapi.Song{ID: "7001", DurationInMillis: 195000, EnhancedHLS: "", ExtendedAssetURLsResolved: true}
	noHLS7002 := ampapi.Song{ID: "7002", DurationInMillis: 195000, EnhancedHLS: "", ExtendedAssetURLsResolved: true}
	mgr.NoteTargetCatalog("jp", []ampapi.Song{noHLS7001, noHLS7002})
	if _, hit := mgr.m3u8.Get(jpPool.scope, "7001"); hit {
		t.Fatal("resolved no-HLS NoteTargetCatalog should evict stale m3u8 cache")
	}
	if mgr.crossRegion.isTargetPlayable(mgr.now(), "jp", "7001", assetWebPlayback) {
		t.Fatal("resolved no-HLS NoteTargetCatalog must NOT blindly attest assetWebPlayback")
	}

	// 1. Target-unavailable WebPlayback track 7002: peer-first cursor must stay on JP and fail deterministically.
	mgr.lbCursor.Store(1)
	if _, err := mgr.WebPlaybackVariants(ctx, "7002"); !errors.Is(err, ErrRegionalUnavailable) {
		t.Fatalf("WebPlaybackVariants(7002) = %v, want ErrRegionalUnavailable", err)
	}
	if cnWPHits.Load() != 0 {
		t.Fatalf("CN WebPlayback hits for target-unavailable 7002 = %d, want 0", cnWPHits.Load())
	}

	// 2. Target-playable no-HLS track 7001: first WebPlaybackVariants stays on JP primary (unknown state),
	// succeeds, and attests assetWebPlayback with Store evidence.
	mgr.lbCursor.Store(1)
	if variants, err := mgr.WebPlaybackVariants(ctx, "7001"); err != nil || len(variants) != 1 {
		t.Fatalf("WebPlaybackVariants(7001) = %v, %v, want 1 variant", variants, err)
	}
	if cnWPHits.Load() != 0 || jpWPHits.Load() != 2 {
		t.Fatalf("initial WebPlayback hits jp=%d cn=%d, want 2/0", jpWPHits.Load(), cnWPHits.Load())
	}
	if !mgr.crossRegion.isTargetPlayable(mgr.now(), "jp", "7001", assetWebPlayback) {
		t.Fatal("expected primary WebPlaybackVariants success to attest assetWebPlayback")
	}

	// Re-feeding resolved no-HLS or unresolved stub must NOT revoke assetWebPlayback or evict webPlayback cache.
	mgr.NoteTargetCatalog("jp", []ampapi.Song{
		noHLS7001,
		{ID: "7001", DurationInMillis: 195000, EnhancedHLS: "", ExtendedAssetURLsResolved: false},
	})
	if _, hit := mgr.webPlayback.Get(jpPool.scope, "7001"); !hit {
		t.Fatal("resolved no-HLS / unresolved stub must NOT evict cached webPlayback variants")
	}
	if !mgr.crossRegion.isTargetPlayable(mgr.now(), "jp", "7001", assetWebPlayback) {
		t.Fatal("resolved no-HLS / unresolved stub must NOT revoke assetWebPlayback")
	}

	// 3. Now WebPlayback Key (afs_) can balance to CN peer on cursor=1, and peer refusal
	// suspends assetWebPlayback blind trials WITHOUT polluting assetHLS!
	mgr.MarkTargetPlayable("jp", []string{"7001"}) // attest HLS independently to check isolation
	denyCNKey.Store(true)
	mgr.lbCursor.Store(1)
	_, _ = mgr.Key(ctx, "7001", WebPlaybackKeyURIPrefix+"7001_31_a_Music128/v4/aa/bb/cc/id")
	if cnLicHits.Load() != 1 {
		t.Fatalf("CN WebPlayback license hits = %d, want 1", cnLicHits.Load())
	}
	now := mgr.now()
	if !mgr.crossRegion.isDenied(now, "jp", "cn", "7001", assetWebPlayback) {
		t.Fatal("expected CN WebPlayback refusal to negative-cache assetWebPlayback")
	}
	if mgr.crossRegion.isDenied(now, "jp", "cn", "7001", assetHLS) {
		t.Fatal("CN WebPlayback refusal must NOT pollute assetHLS")
	}
	scope := crossRegionScopeFromContext(ctx)
	if !mgr.isPeerBlindSuspended(scope, now, "jp", "cn", assetWebPlayback) {
		t.Fatal("expected CN WebPlayback refusal to suspend assetWebPlayback blind trials")
	}
	if mgr.isPeerBlindSuspended(scope, now, "jp", "cn", assetHLS) {
		t.Fatal("CN WebPlayback refusal must NOT suspend assetHLS blind trials")
	}

	// 4. Confirmed placeholder (dur=0, hls="") revokes BOTH assetHLS and assetWebPlayback
	// and evicts BOTH m3u8 and webPlayback caches.
	mgr.m3u8.Put(jpPool.scope, "7001", "https://cdn.example/7001.m3u8")
	mgr.NoteTargetCatalog("jp", []ampapi.Song{{ID: "7001", DurationInMillis: 0, EnhancedHLS: ""}})
	if _, hit := mgr.m3u8.Get(jpPool.scope, "7001"); hit {
		t.Fatal("confirmed placeholder must evict m3u8 cache")
	}
	if _, hit := mgr.webPlayback.Get(jpPool.scope, "7001"); hit {
		t.Fatal("confirmed placeholder must evict webPlayback cache")
	}
	if mgr.crossRegion.isTargetPlayable(mgr.now(), "jp", "7001", assetHLS) ||
		mgr.crossRegion.isTargetPlayable(mgr.now(), "jp", "7001", assetWebPlayback) {
		t.Fatal("confirmed placeholder must revoke both assetHLS and assetWebPlayback")
	}
}

func TestCrossRegionEAFPPeerStoreRefusalNotOverwrittenByCatalog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	hlsURL := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/11/22/33/uuid/P6100_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"cn": {
			// CN catalog STILL advertises playable HLS for 6101 even though CN Store refuses 6101 with 3076.
			"6101": {ID: "6101", ISRC: "ISRC6101", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: hlsURL},
			"6102": {ID: "6102", ISRC: "ISRC6102", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: hlsURL},
		},
	}

	var cnHits6101, cnHits6102 atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		is6101 := strings.Contains(string(body), "<string>6101</string>")
		if r.Header.Get("X-Dsid") == "30001" {
			if is6101 {
				cnHits6101.Add(1)
				refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
					Body:       io.NopCloser(strings.NewReader(refusal)),
				}, nil
			}
			cnHits6102.Add(1)
		}
		return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/ok.m3u8"), nil
	})

	targetSongs := []ampapi.Song{
		{ID: "6101", DurationInMillis: 200000, EnhancedHLS: hlsURL, ExtendedAssetURLsResolved: true},
		{ID: "6102", DurationInMillis: 200000, EnhancedHLS: hlsURL, ExtendedAssetURLsResolved: true},
	}
	var mgr *Manager
	var err error
	mgr, err = Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, nil),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
		OnCrossRegionRefusal: func(ctx context.Context, ev CrossRegionRefusalEvent) {
			_ = mgr.WarmCrossRegionPeerWithTarget(ctx, ev.TargetRegion, ev.AccountRegion, targetSongs)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})
	mgr.NoteTargetCatalog("jp", targetSongs)

	scope := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	mgr.lbCursor.Store(1)
	if _, err := mgr.Dispatch(scope, "6101"); err != nil {
		t.Fatalf("Dispatch(6101): %v", err)
	}
	// Even direct catalog-level positive writes must NOT overwrite active Store-level peer refusal.
	mgr.crossRegion.set(mgr.now(), "jp", "cn", "6101", assetHLS, true, targetEvidenceCatalog)
	if !mgr.crossRegion.isDenied(mgr.now(), "jp", "cn", "6101", assetHLS) {
		t.Fatal("catalog evidence must NOT overwrite live Store peer refusal for 6101")
	}
	if !mgr.crossRegion.isEligible(mgr.now(), "jp", "cn", "6102", assetHLS) {
		t.Fatal("expected on-demand peer check to mark shared 6102 eligible")
	}

	// Re-dispatching 6101 must never hit CN again; 6102 resumes CN balancing.
	mgr.lbCursor.Store(1)
	if _, err := mgr.Dispatch(scope, "6101"); err != nil {
		t.Fatalf("second Dispatch(6101): %v", err)
	}
	mgr.lbCursor.Store(1)
	if _, err := mgr.Dispatch(scope, "6102"); err != nil {
		t.Fatalf("Dispatch(6102): %v", err)
	}
	if cnHits6101.Load() != 1 || cnHits6102.Load() != 1 {
		t.Fatalf("CN hits 6101=%d 6102=%d, want 1/1", cnHits6101.Load(), cnHits6102.Load())
	}
}

func TestCrossRegionEAFPMixedAssetsConcurrentRace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	hlsURL := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P8000_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"cn": {},
	}
	var targetSongs []ampapi.Song
	for i := 0; i < 16; i++ {
		id := strconv.Itoa(8000 + i)
		s := ampapi.Song{ID: id, DurationInMillis: 190000, ExtendedAssetURLsResolved: true}
		if i%2 == 0 {
			s.EnhancedHLS = hlsURL
			if i%4 == 0 {
				catalog["cn"][id] = fakeCatalogSong{ID: id, DurationMs: 191000, EnhancedHLS: hlsURL + ".alt"}
			}
		} else {
			catalog["cn"][id] = fakeCatalogSong{ID: id, DurationMs: 190000, EnhancedHLS: ""}
		}
		targetSongs = append(targetSongs, s)
	}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/catalog/"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			sf := strings.ToLower(parts[2])
			sfSongs := catalog[sf]
			var data []map[string]any
			for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
				id = strings.TrimSpace(id)
				if s, ok := sfSongs[id]; ok {
					data = append(data, map[string]any{
						"id":   s.ID,
						"type": "songs",
						"attributes": map[string]any{
							"name":             "Track " + s.ID,
							"durationInMillis": s.DurationMs,
							"extendedAssetUrls": map[string]any{
								"enhancedHls": s.EnhancedHLS,
							},
						},
					})
				}
			}
			body, _ := json.Marshal(map[string]any{"data": data})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(body))),
			}, nil
		case r.URL.Path == "/webPlayback":
			if r.Header.Get("X-Apple-Music-User-Token") == "mut-cn" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"failureType":"3076","customerMessage":"unavailable"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"songList":[{"assets":[{"flavor":"30:cbcp256","URL":"https://aod-ssl.itunes.apple.com/wp.m3u8","metadata":{"bitRate":256,"sampleRate":44100}}]}]}`)),
			}, nil
		default:
			if r.Header.Get("X-Dsid") == "30001" {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), "8002") || strings.Contains(string(body), "8006") {
					refusal := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>failureType</key><string>3076</string><key>m-allowed</key><false/></dict></plist>`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
						Body:       io.NopCloser(strings.NewReader(refusal)),
					}, nil
				}
			}
			return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/ok.m3u8"), nil
		}
	})

	amp := ampapi.NewClient(ampapi.Config{
		APIBase:        "https://amp-api.test",
		WebPlaybackURL: "https://amp-api.test/webPlayback",
		HTTPClient:     &http.Client{Transport: rt},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "test-dev-token", time.Now().Add(time.Hour), nil
		},
	})
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        amp,
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range mgr.accounts {
		a.client.session.MediaUserToken = "mut-" + a.region
		a.client.cacheMediaToken(a.client.session.MediaUserToken, time.Now())
	}
	mgr.NoteTargetCatalog("jp", targetSongs)

	var wg sync.WaitGroup
	scopeA := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	scopeB := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	for i := 0; i < 16; i++ {
		i := i
		id := strconv.Itoa(8000 + i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := scopeA
			if i%3 == 0 {
				ctx = scopeB
			}
			mgr.NoteTargetCatalog("jp", targetSongs[i:i+1])
			if i%2 == 0 {
				if _, err := mgr.M3U8(ctx, id); err != nil {
					t.Errorf("M3U8(%s): %v", id, err)
				}
			} else {
				if _, err := mgr.WebPlaybackVariants(ctx, id); err != nil {
					t.Errorf("WebPlaybackVariants(%s): %v", id, err)
				}
				_ = mgr.WarmCrossRegionPeerWithTarget(ctx, "jp", "cn", targetSongs)
			}
		}()
	}
	wg.Wait()
}

func TestCrossRegionLegacyActiveSpilloverSharedWebEligibilityAndRefusal(t *testing.T) {
	t.Parallel()
	matchHLS := "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/uuid/P9100_default.m3u8"
	catalog := map[string]map[string]fakeCatalogSong{
		"jp": {
			"9100": {ID: "9100", ISRC: "ISRC9100", ContentRating: "explicit", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: matchHLS},
			"9101": {ID: "9101", ISRC: "ISRC9101", ContentRating: "explicit", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: matchHLS},
		},
		"cn": {
			"9100": {ID: "9100", ISRC: "ISRC9100", ContentRating: "explicit", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: matchHLS},
			"9101": {ID: "9101", ISRC: "ISRC9101", ContentRating: "clean", DurationMs: 200000, AudioTraits: []string{"lossless"}, EnhancedHLS: matchHLS},
		},
	}

	for _, tc := range []struct {
		name string
		mode CrossRegionMode
	}{
		{name: "active", mode: CrossRegionActive},
		{name: "spillover", mode: CrossRegionSpillover},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
			seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

			var cnWPHits, jpWPHits, cnLicHits, jpLicHits atomic.Int32
			var denyCNLic atomic.Bool
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mut := r.Header.Get("X-Apple-Music-User-Token")
				switch {
				case strings.HasPrefix(r.URL.Path, "/v1/catalog/"):
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					sfSongs := catalog[strings.ToLower(parts[2])]
					var data []map[string]any
					for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
						if s, ok := sfSongs[strings.TrimSpace(id)]; ok {
							data = append(data, map[string]any{
								"id":   s.ID,
								"type": "songs",
								"attributes": map[string]any{
									"name":             "Track " + s.ID,
									"isrc":             s.ISRC,
									"contentRating":    s.ContentRating,
									"durationInMillis": s.DurationMs,
									"audioTraits":      s.AudioTraits,
									"extendedAssetUrls": map[string]any{
										"enhancedHls": s.EnhancedHLS,
									},
								},
							})
						}
					}
					body, _ := json.Marshal(map[string]any{"data": data})
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(string(body))),
					}, nil
				case r.URL.Path == "/webPlayback":
					if mut == "mut-cn" {
						cnWPHits.Add(1)
					} else {
						jpWPHits.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"songList":[{"assets":[{"flavor":"30:cbcp256","URL":"https://aod-ssl.itunes.apple.com/9100.cphq.aac.wa.m3u8","metadata":{"bitRate":256,"sampleRate":44100}}]}]}`)),
					}, nil
				case r.URL.Path == "/acquireWebPlaybackLicense":
					if mut == "mut-cn" {
						cnLicHits.Add(1)
						if denyCNLic.Load() {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"status":3076,"customerMessage":"cn-denied"}`)),
							}, nil
						}
					} else {
						jpLicHits.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"status":3077,"customerMessage":"stop-test"}`)),
					}, nil
				default:
					return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/ok.m3u8"), nil
				}
			})

			amp := ampapi.NewClient(ampapi.Config{
				APIBase:               "https://amp-api.test",
				WebPlaybackURL:        "https://amp-api.test/webPlayback",
				WebPlaybackLicenseURL: "https://amp-api.test/acquireWebPlaybackLicense",
				HTTPClient:            &http.Client{Transport: rt},
				DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
					return "dev-tok", time.Now().Add(time.Hour), nil
				},
			})
			mgr, err := Open(dir, ManagerOptions{
				HTTPClient:          &http.Client{Transport: rt},
				AMPClient:           amp,
				DisableStoreGate:    true,
				DisableDiskKeyCache: true,
				CrossRegionMode:     tc.mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			cert := makeTestFPSCertDER(t)
			for _, a := range mgr.accounts {
				a.client.session.MediaUserToken = "mut-" + a.region
				a.client.cacheMediaToken(a.client.session.MediaUserToken, time.Now())
				a.client.certDER = cert
			}
			mgr.SetAccountOrder([]string{"jp@example.com", "cn@example.com"})

			if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"9100", "9101"}); err != nil {
				t.Fatalf("WarmCrossRegionEligibility: %v", err)
			}

			// 1. Verified 5-field match 9100 shares peer eligibility across HLS, WebPlayback,
			// WebPlayback Key, and reverse direction (cn -> jp).
			for _, check := range []struct {
				region string
				asset  playbackAsset
			}{
				{"jp", assetHLS},
				{"jp", assetWebPlayback},
				{"cn", assetHLS},
				{"cn", assetWebPlayback},
			} {
				p, err := mgr.pickPlaybackPool(context.Background(), check.region, "9100", true, check.asset)
				if err != nil {
					t.Fatalf("pickPlaybackPool(%s, 9100, %d): %v", check.region, check.asset, err)
				}
				if len(p.peers) != 1 {
					t.Fatalf("%s pickPlaybackPool(%s, 9100, asset=%d) peers = %d, want 1", tc.name, check.region, check.asset, len(p.peers))
				}
				pMismatch, err := mgr.pickPlaybackPool(context.Background(), check.region, "9101", true, check.asset)
				if err != nil {
					t.Fatalf("pickPlaybackPool(%s, 9101, %d): %v", check.region, check.asset, err)
				}
				if len(pMismatch.peers) != 0 {
					t.Fatalf("%s mismatch 9101 peers = %d, want 0", tc.name, len(pMismatch.peers))
				}
			}

			// Active mode routes WebPlaybackVariants to CN peer when cursor=1; Spillover spills to CN when JP is degraded.
			if tc.mode == CrossRegionSpillover {
				mgr.accounts[0].markDegraded(mgr.now(), time.Minute)
			} else {
				mgr.lbCursor.Store(1)
			}
			if variants, err := mgr.WebPlaybackVariants(WithAccount(context.Background(), "jp"), "9100"); err != nil || len(variants) != 1 {
				t.Fatalf("%s WebPlaybackVariants(9100) = %v, %v", tc.name, variants, err)
			}
			if cnWPHits.Load() != 1 {
				t.Fatalf("%s CN WebPlayback hits = %d, want 1", tc.name, cnWPHits.Load())
			}

			// 2. Peer refusal on WebPlayback Key (afs_) negative-caches shared (jp, cn, 9100)
			// eligibility with Store precedence for both WebPlayback and HLS, and resists re-warm.
			denyCNLic.Store(true)
			if tc.mode == CrossRegionActive {
				mgr.lbCursor.Store(1)
			}
			_, _ = mgr.Key(WithAccount(context.Background(), "jp"), "9100", WebPlaybackKeyURIPrefix+"9100_31_a_Music128/v4/aa/bb/cc/id")
			if cnLicHits.Load() != 1 {
				t.Fatalf("%s CN WebPlayback license hits = %d, want 1", tc.name, cnLicHits.Load())
			}
			// Re-warming catalog must NOT overwrite the Store-level refusal.
			_ = mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"9100"})
			for _, asset := range []playbackAsset{assetHLS, assetWebPlayback} {
				p, err := mgr.pickPlaybackPool(context.Background(), "jp", "9100", true, asset)
				if err != nil {
					t.Fatal(err)
				}
				if len(p.peers) != 0 {
					t.Fatalf("%s after CN WebPlayback Key refusal, asset=%d still has %d peer(s), want 0", tc.name, asset, len(p.peers))
				}
			}
			// Reverse direction (cn -> jp) remains unaffected because JP did not refuse CN.
			pRev, err := mgr.pickPlaybackPool(context.Background(), "cn", "9100", true, assetWebPlayback)
			if err != nil {
				t.Fatal(err)
			}
			if len(pRev.peers) != 1 {
				t.Fatalf("%s reverse cn->jp peers = %d, want 1", tc.name, len(pRev.peers))
			}
		})
	}
}

func TestSetSchedulingExcluded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "cn-main@example.com", "143465-2,31", "10001")
	seedTestAccount(t, dir, "cn-alt@example.com", "143465-2,31", "10002")
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

	var ampCalls atomic.Int32
	var mu sync.Mutex
	hits := map[string]int{}
	resetHits := func() {
		mu.Lock()
		clear(hits)
		mu.Unlock()
	}
	getHits := func(dsid string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[dsid]
	}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		hits[dsid]++
		mu.Unlock()
		return plistMasterResponse("https://cdn.example/" + dsid + "/m.m3u8"), nil
	})
	catalog := map[string]map[string]fakeCatalogSong{
		"cn": {"9500": {ID: "9500", DurationMs: 200000, EnhancedHLS: "https://cdn.example/9500.m3u8"}},
		"jp": {"9500": {ID: "9500", DurationMs: 200000, EnhancedHLS: "https://cdn.example/9500.m3u8"}},
	}
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, catalog, &ampCalls),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetAccountOrder([]string{"cn-main@example.com", "cn-alt@example.com", "jp@example.com"})

	// 1. Exclude cn-main: cn-alt (same-region) and jp (cross-region) share load,
	// while cn-main receives zero pooled requests for either cn or jp.
	mgr.SetSchedulingExcluded([]string{"cn-main@example.com"})
	var cnIDs, jpIDs []string
	for i := range 4 {
		cnIDs = append(cnIDs, strconv.Itoa(9510+i))
		jpIDs = append(jpIDs, strconv.Itoa(9520+i))
	}
	mgr.MarkTargetPlayable("cn", cnIDs)
	mgr.MarkTargetPlayable("jp", jpIDs)

	cnCtx := WithCrossRegionScope(WithAccount(context.Background(), "cn"))
	for _, id := range cnIDs {
		if _, err := mgr.M3U8(cnCtx, id); err != nil {
			t.Fatalf("cn M3U8(%s): %v", id, err)
		}
	}
	if getHits("10001") != 0 || getHits("10002") == 0 || getHits("20001") == 0 {
		t.Fatalf("cn hits with cn-main excluded: main=%d alt=%d jp=%d, want main=0 alt>0 jp>0",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}

	resetHits()
	jpCtx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
	for _, id := range jpIDs {
		if _, err := mgr.M3U8(jpCtx, id); err != nil {
			t.Fatalf("jp M3U8(%s): %v", id, err)
		}
	}
	if getHits("10001") != 0 || getHits("10002") == 0 || getHits("20001") == 0 {
		t.Fatalf("jp hits with cn-main excluded: main=%d alt=%d jp=%d, want main=0 alt>0 jp>0",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}

	// 2. Exclude BOTH CN accounts:
	// - JP requests never borrow CN, and WarmCrossRegionEligibility skips CN (0 AMP calls).
	// - Direct CN requests fail with ErrAccountNotFound (strictly never touching disabled CN).
	// - Unscoped default requests skip disabled CN and route to enabled JP.
	mgr.SetSchedulingExcluded([]string{"cn-main@example.com", "cn-alt@example.com"})
	ampCalls.Store(0)
	if err := mgr.WarmCrossRegionEligibility(context.Background(), "jp", []string{"9500"}); err != nil {
		t.Fatalf("WarmCrossRegionEligibility(jp): %v", err)
	}
	if ampCalls.Load() != 0 {
		t.Fatalf("WarmCrossRegionEligibility queried fully-excluded peer region (%d AMP calls), want 0", ampCalls.Load())
	}

	resetHits()
	var jpOnlyIDs []string
	for i := range 4 {
		jpOnlyIDs = append(jpOnlyIDs, strconv.Itoa(9530+i))
	}
	mgr.MarkTargetPlayable("jp", jpOnlyIDs)
	for _, id := range jpOnlyIDs {
		if _, err := mgr.M3U8(jpCtx, id); err != nil {
			t.Fatalf("jp M3U8(%s) with CN excluded: %v", id, err)
		}
	}
	if getHits("10001") != 0 || getHits("10002") != 0 || getHits("20001") != 4 {
		t.Fatalf("jp hits with all CN excluded: main=%d alt=%d jp=%d, want 0/0/4",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}

	resetHits()
	if _, err := mgr.M3U8(cnCtx, "9540"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("cn M3U8 with all CN excluded = %v, want ErrAccountNotFound", err)
	}
	if getHits("10001") != 0 || getHits("10002") != 0 || getHits("20001") != 0 {
		t.Fatalf("excluded CN still received Store hits: main=%d alt=%d jp=%d",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}
	// Empty selector skips disabled CN default and routes to enabled JP.
	if _, err := mgr.M3U8(context.Background(), "9541"); err != nil {
		t.Fatalf("default M3U8 with CN excluded: %v", err)
	}
	if getHits("20001") != 1 || getHits("10001") != 0 || getHits("10002") != 0 {
		t.Fatalf("default M3U8 with CN excluded hits: main=%d alt=%d jp=%d, want 0/0/1",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}

	// Exclude JP too: all accounts excluded => default M3U8 returns ErrNoAccount, zero hits.
	mgr.SetSchedulingExcluded([]string{"cn-main@example.com", "cn-alt@example.com", "jp@example.com"})
	resetHits()
	if _, err := mgr.M3U8(context.Background(), "9542"); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("default M3U8 with all accounts excluded = %v, want ErrNoAccount", err)
	}
	if getHits("10001") != 0 || getHits("10002") != 0 || getHits("20001") != 0 {
		t.Fatalf("all-excluded hits: main=%d alt=%d jp=%d, want 0/0/0",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}

	// 3. Explicit single-account selector and BindPlayback still work on an excluded account.
	resetHits()
	if _, err := mgr.M3U8(WithAccount(context.Background(), "cn-alt@example.com"), "9550"); err != nil {
		t.Fatalf("explicit M3U8 on excluded cn-alt: %v", err)
	}
	bound, err := mgr.BindPlayback("cn-alt@example.com")
	if err != nil {
		t.Fatalf("BindPlayback(cn-alt): %v", err)
	}
	if _, err := bound.M3U8(context.Background(), "9551"); err != nil {
		t.Fatalf("bound M3U8 on excluded cn-alt: %v", err)
	}
	if getHits("10002") != 2 || getHits("10001") != 0 || getHits("20001") != 0 {
		t.Fatalf("explicit/bound hits on excluded cn-alt: main=%d alt=%d jp=%d, want 0/2/0",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}

	// 4. Clearing exclusions immediately restores full EAFP balancing.
	mgr.SetSchedulingExcluded(nil)
	resetHits()
	var restoredIDs []string
	for i := range 6 {
		restoredIDs = append(restoredIDs, strconv.Itoa(9560+i))
	}
	mgr.MarkTargetPlayable("jp", restoredIDs)
	for _, id := range restoredIDs {
		if _, err := mgr.M3U8(jpCtx, id); err != nil {
			t.Fatalf("restored jp M3U8(%s): %v", id, err)
		}
	}
	if getHits("10001") == 0 || getHits("10002") == 0 || getHits("20001") == 0 {
		t.Fatalf("restored hits after clearing exclusions: main=%d alt=%d jp=%d, want all > 0",
			getHits("10001"), getHits("10002"), getHits("20001"))
	}
}

func TestSetSchedulingExcludedConcurrentRace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "cn@example.com", "143465-2,31", "30001")

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return plistMasterResponse("https://cdn.example/" + r.Header.Get("X-Dsid") + "/m.m3u8"), nil
	})
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		AMPClient:        makeAMPTestClient(t, nil, nil),
		DisableStoreGate: true,
		CrossRegionMode:  CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 20 {
		ids = append(ids, strconv.Itoa(9600+i))
	}
	mgr.MarkTargetPlayable("jp", ids)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 40 {
			if i%2 == 0 {
				mgr.SetSchedulingExcluded([]string{"cn@example.com"})
			} else {
				mgr.SetSchedulingExcluded(nil)
			}
		}
	}()
	go func() {
		defer wg.Done()
		ctx := WithCrossRegionScope(WithAccount(context.Background(), "jp"))
		for _, id := range ids {
			if _, err := mgr.M3U8(ctx, id); err != nil {
				t.Errorf("concurrent M3U8(%s): %v", id, err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestWithRegionDisambiguatesStorefrontNamedAccountDirs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	teststate.Seed(t, dir, "jp", "jp1@example.com", "143462-1,31", "20001")
	teststate.Seed(t, dir, "jp-alt", "jp2@example.com", "143462-1,31", "20002")
	teststate.Seed(t, dir, "cn", "cn@example.com", "143465-2,31", "30001")

	var mu sync.Mutex
	seenByDSID := map[string]int{}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "subPlaybackDispatch") {
			dsid := r.Header.Get("X-Dsid")
			mu.Lock()
			seenByDSID[dsid]++
			mu.Unlock()
			return plistMasterResponse("https://cdn.example/" + dsid + "/master.m3u8"), nil
		}
		if strings.Contains(r.URL.Path, "/syllable-lyrics") || strings.Contains(r.URL.Path, "/lyrics") {
			mut := r.Header.Get("Media-User-Token")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"attributes":{"ttml":"<tt>` + mut + `</tt>"}}]}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("{}")),
		}, nil
	})
	amp := ampapi.NewClient(ampapi.Config{
		APIBase:    "https://amp-api.test",
		HTTPClient: &http.Client{Transport: rt},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-tok", time.Now().Add(time.Hour), nil
		},
	})
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:          &http.Client{Transport: rt},
		AMPClient:           amp,
		DisableStoreGate:    true,
		DisableDiskKeyCache: true,
		CrossRegionMode:     CrossRegionEAFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range mgr.accounts {
		a.client.session.MediaUserToken = "mut-" + a.id
		a.client.cacheMediaToken(a.client.session.MediaUserToken, time.Now())
	}
	mgr.SetAccountOrder([]string{"jp", "jp-alt", "cn"})

	var songs []ampapi.Song
	for i := range 9 {
		songs = append(songs, ampapi.Song{
			ID:               strconv.Itoa(9800 + i),
			DurationInMillis: 180000,
			EnhancedHLS:      "https://aod.itunes.apple.com/itunes-assets/HLSMusic221/v4/aa/bb/cc/id/P100.m3u8",
		})
	}
	mgr.NoteTargetCatalog("jp", songs)

	// 1. WithRegion("jp") must build a multi-account regional + EAFP peer pool
	// despite account directories literally named "jp" and "cn".
	regCtx := WithCrossRegionScope(WithRegion(context.Background(), "jp"))
	if AccountFromContext(regCtx) != "" || RegionFromContext(regCtx) != "jp" {
		t.Fatalf("context selectors = (acct=%q, reg=%q), want (\"\", \"jp\")", AccountFromContext(regCtx), RegionFromContext(regCtx))
	}
	for _, s := range songs {
		if _, err := mgr.M3U8(regCtx, s.ID); err != nil {
			t.Fatalf("M3U8(%s): %v", s.ID, err)
		}
	}
	mu.Lock()
	c1, c2, cCN := seenByDSID["20001"], seenByDSID["20002"], seenByDSID["30001"]
	mu.Unlock()
	if c1 == 0 || c2 == 0 || cCN == 0 {
		t.Fatalf("expected load balancing across jp(20001)=%d, jp-alt(20002)=%d, cn(30001)=%d", c1, c2, cCN)
	}

	// 2. Nested WithAccount overrides WithRegion for explicit single-account calls.
	nestedExplicit := WithAccount(regCtx, "jp")
	if AccountFromContext(nestedExplicit) != "jp" || RegionFromContext(nestedExplicit) != "" {
		t.Fatalf("nested explicit selectors = (acct=%q, reg=%q), want (\"jp\", \"\")", AccountFromContext(nestedExplicit), RegionFromContext(nestedExplicit))
	}
	poolExplicit, err := mgr.pickPlaybackPoolFromContext(nestedExplicit, "9800", true, assetHLS)
	if err != nil || !poolExplicit.explicit || len(poolExplicit.primary) != 1 || poolExplicit.primary[0].id != "jp" || len(poolExplicit.peers) != 0 {
		t.Fatalf("nested explicit pool = %+v, err=%v", poolExplicit, err)
	}

	// 3. SetSchedulingExcluded(["jp"]) must omit the literal "jp" folder from
	// WithRegion("jp") pools, Lyrics, and AccountForRegion.
	mgr.SetSchedulingExcluded([]string{"jp"})
	poolExcluded, err := mgr.pickPlaybackPoolFromContext(regCtx, "9800", true, assetHLS)
	if err != nil {
		t.Fatalf("pickPlaybackPoolFromContext with jp excluded: %v", err)
	}
	if poolExcluded.explicit || len(poolExcluded.primary) != 1 || poolExcluded.primary[0].id != "jp-alt" || len(poolExcluded.peers) != 1 || poolExcluded.peers[0].id != "cn" {
		t.Fatalf("excluded pool primary=%v peers=%v explicit=%v", poolExcluded.primary, poolExcluded.peers, poolExcluded.explicit)
	}
	if _, info, err := mgr.AccountForRegion("jp"); err != nil || info.ID != "jp-alt" {
		t.Fatalf("AccountForRegion(jp) = %+v, %v, want jp-alt", info, err)
	}
	if ttml, err := mgr.Lyrics(WithRegion(context.Background(), "jp"), "9800", LyricsOptions{}); err != nil || ttml != "<tt>mut-jp-alt</tt>" {
		t.Fatalf("Lyrics(WithRegion(jp)) = (%q, %v), want <tt>mut-jp-alt</tt>", ttml, err)
	}

	// 4. Excluding all JP accounts must return ErrAccountNotFound for WithRegion("jp"),
	// and InvalidateM3U8(WithRegion("jp"), ...) must NOT wipe CN's cached manifest.
	cnOnlyCtx := WithRegion(context.Background(), "cn")
	if _, err := mgr.M3U8(cnOnlyCtx, "777"); err != nil {
		t.Fatalf("seed CN M3U8(777): %v", err)
	}
	mu.Lock()
	cnCallsBefore := seenByDSID["30001"]
	mu.Unlock()

	mgr.SetSchedulingExcluded([]string{"jp", "jp-alt"})
	if _, err := mgr.M3U8(regCtx, "9899"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("all JP excluded M3U8 err = %v, want ErrAccountNotFound", err)
	}
	mgr.InvalidateM3U8(WithRegion(context.Background(), "jp"), "777")
	if _, err := mgr.M3U8(cnOnlyCtx, "777"); err != nil {
		t.Fatalf("cached CN M3U8(777) after JP invalidate: %v", err)
	}
	mu.Lock()
	cnCallsAfter := seenByDSID["30001"]
	mu.Unlock()
	if cnCallsAfter != cnCallsBefore {
		t.Fatalf("InvalidateM3U8(WithRegion(jp)) evicted CN cache: cnCalls %d -> %d", cnCallsBefore, cnCallsAfter)
	}

	// 5. Mid-flight SetSchedulingExcluded during primary failover must not hit newly excluded account.
	var mgrRef atomic.Pointer[Manager]
	failoverDir := t.TempDir()
	teststate.Seed(t, failoverDir, "jp", "jp1@example.com", "143462-1,31", "20001")
	teststate.Seed(t, failoverDir, "jp-alt", "jp2@example.com", "143462-1,31", "20002")
	var failoverSeen []string
	rtFailover := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dsid := r.Header.Get("X-Dsid")
		mu.Lock()
		failoverSeen = append(failoverSeen, dsid)
		mu.Unlock()
		if dsid == "20001" {
			if m := mgrRef.Load(); m != nil {
				m.SetSchedulingExcluded([]string{"jp-alt"})
			}
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       io.NopCloser(strings.NewReader("unauthorized")),
			}, nil
		}
		return plistMasterResponse("https://cdn.example/" + dsid + "/master.m3u8"), nil
	})
	mgrFailover, err := Open(failoverDir, ManagerOptions{
		HTTPClient:          &http.Client{Transport: rtFailover},
		DisableStoreGate:    true,
		DisableDiskKeyCache: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgrFailover.SetAccountOrder([]string{"jp", "jp-alt"})
	mgrRef.Store(mgrFailover)
	if _, err := mgrFailover.Dispatch(WithRegion(context.Background(), "jp"), "9901"); err == nil {
		t.Fatal("expected Dispatch failure when primary 401s and failover sibling is excluded mid-flight")
	}
	mu.Lock()
	gotFailover := append([]string(nil), failoverSeen...)
	mu.Unlock()
	if len(gotFailover) != 1 || gotFailover[0] != "20001" {
		t.Fatalf("failover hit excluded sibling: seen=%v, want [20001]", gotFailover)
	}
}
