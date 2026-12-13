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
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

type fakeCatalogSong struct {
	ID            string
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
	if !mgr.crossRegion.isEligible(now, "jp", "cn", "100") {
		t.Fatal("100 should be eligible (5-field match)")
	}
	if !mgr.crossRegion.isEligible(now, "cn", "jp", "100") {
		t.Fatal("100 should be symmetrically eligible cn->jp")
	}
	for _, id := range []string{"101", "102", "103", "104", "105", "106", "107"} {
		if mgr.crossRegion.isEligible(now, "jp", "cn", id) {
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
	if mgr.crossRegion.isEligible(mgr.now(), "jp", "cn", "3001") {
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
	for sem.Load() < 2 {
		time.Sleep(time.Millisecond)
	}

	medCtx := ampapi.WithPriority(context.Background(), 50)
	go func() {
		rel, err := sem.Acquire(medCtx)
		if err == nil {
			order <- "medium"
			rel()
		}
	}()
	for sem.Load() < 3 {
		time.Sleep(time.Millisecond)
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
	if !mgr.crossRegion.isDenied(now, "jp", "cn", "8802") || !mgr.crossRegion.isDenied(now, "jp", "cn", "8803") {
		t.Fatal("expected 8802 and 8803 to be negative-cached for CN after on-demand check")
	}
	if mgr.crossRegion.isDenied(now, "jp", "cn", "8804") {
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
	jpPool, err := mgr.pickPlaybackPool(ctx, "jp", "9993", false)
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
