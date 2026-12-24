package wrapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newLimitsTestServer(t *testing.T, statusLimits func() any, onReq func(r *http.Request)) *httptest.Server {
	t.Helper()
	kb := bytes.Repeat([]byte{0x11}, 16)
	ivb := bytes.Repeat([]byte{0x22}, 16)
	keyHex := hex.EncodeToString(kb)
	ivHex := hex.EncodeToString(ivb)
	compactKeyJSON := `{"arch":"aes128cbc","key":"` +
		base64.RawStdEncoding.EncodeToString(kb) + `","iv":"` +
		base64.RawStdEncoding.EncodeToString(ivb) + `"}`
	licB64 := base64.StdEncoding.EncodeToString([]byte("license-response"))

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onReq != nil {
			onReq(r)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			data := map[string]any{
				"ready":   true,
				"regions": []string{"jp", "us"},
				"capabilities": map[string]any{
					"key":             true,
					"keyFormats":      []string{"aes128cbc"},
					"webPlayback":     true,
					"license":         true,
					"licenseDrmTypes": []string{"wv", "pr"},
					"mvFairPlayKey":   true,
					"classic":         true,
				},
			}
			if statusLimits != nil {
				if lim := statusLimits(); lim != nil {
					data["limits"] = lim
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS", "data": data,
			})
		case "/m3u8":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"m3u8":"https://cdn.example/master.m3u8"}}`))
		case "/key":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + compactKeyJSON + `}`))
		case "/lyrics":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"lyrics":"<tt/>"}}`))
		case "/webplayback":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"m3u8":"https://cdn.example/mv.m3u8","keyServerUrl":"https://fps.example/k","keyCertUrl":"https://fps.example/c"}}`))
		case "/license":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"license":"` + licB64 + `"}}`))
		case "/classic":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"adamId":"100","title":"T","assets":[{"flavor":"28:ctrp256","kind":"song","fileExtension":"m4p","url":"https://cdn.example/a.m4p","keys":{"audio":{"trackId":1,"key":"` + keyHex + `","iv":"` + ivHex + `"}}}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestStatusLimitsHardConcurrencyAcrossAllEndpoints(t *testing.T) {
	t.Parallel()
	const serverMaxConc = 6

	var inFlight, peak atomic.Int32
	srv := newLimitsTestServer(t, func() any {
		return map[string]any{
			"maxConcurrency":        serverMaxConc,
			"maxRequestsPerSecond":  0, // isolate concurrency test from RPS pacing
			"maxRequestsPerMinute":  120,
			"edgeRequestsPerSecond": 20,
			"tier":                  "demo",
		}
	}, func(r *http.Request) {
		if r.URL.Path == "/status" && inFlight.Load() == 0 {
			// Let the initial bootstrap Status probe return quickly.
			return
		}
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		inFlight.Add(-1)
	})
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL, RateLimit: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	st, err := c.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Limits == nil || st.Limits.MaxConcurrency != serverMaxConc || st.Limits.Tier != "demo" {
		t.Fatalf("unexpected st.Limits: %+v", st.Limits)
	}
	if c.MaxConcurrency() != serverMaxConc {
		t.Fatalf("MaxConcurrency() = %d, want %d", c.MaxConcurrency(), serverMaxConc)
	}
	// Verify internal lanes scaled above legacy DefaultPlaybackLimit = 2.
	if c.playbackLimit.Limit() != serverMaxConc {
		t.Fatalf("playbackLimit = %d, want %d", c.playbackLimit.Limit(), serverMaxConc)
	}
	if c.manifestLimit.Limit() != serverMaxConc/2 {
		t.Fatalf("manifestLimit = %d, want %d", c.manifestLimit.Limit(), serverMaxConc/2)
	}

	// Fan out 24 concurrent calls across every endpoint including /status, /key,
	// /m3u8, /lyrics, /webplayback, /license, /classic.
	var wg sync.WaitGroup
	ctx := context.Background()
	for i := range 24 {
		wg.Go(func() {
			id := fmt.Sprintf("song-%d", i+1)
			switch i % 7 {
			case 0:
				_, _ = c.Key(ctx, id, fmt.Sprintf("skd://itunes.apple.com/p%d/c1", i+1))
			case 1:
				_, _ = c.M3U8(ctx, id)
			case 2:
				_, _ = c.Lyrics(ctx, id, LyricsRequestOptions{})
			case 3:
				_, _ = c.WebPlayback(ctx, id)
			case 4:
				_, _ = c.AcquireLicense(ctx, id, "wv", "data:text/plain;base64,AA==", []byte("chal"))
			case 5:
				_, _ = c.Classic(ctx, id, ClassicOptions{})
			case 6:
				_, _ = c.Status(ctx)
			}
		})
	}
	wg.Wait()

	gotPeak := peak.Load()
	if gotPeak > serverMaxConc {
		t.Fatalf("peak in-flight concurrency = %d, exceeded server maxConcurrency %d", gotPeak, serverMaxConc)
	}
	if gotPeak <= DefaultPlaybackLimit {
		t.Fatalf("peak in-flight concurrency = %d, expected > legacy DefaultPlaybackLimit (%d)", gotPeak, DefaultPlaybackLimit)
	}
}

func TestStatusLimitsPlaybackScalesPastLegacyDefault(t *testing.T) {
	t.Parallel()
	const serverMaxConc = 8
	var inFlight, peak atomic.Int32
	gate := make(chan struct{})

	srv := newLimitsTestServer(t, func() any {
		return map[string]any{"maxConcurrency": serverMaxConc, "tier": "user"}
	}, func(r *http.Request) {
		if r.URL.Path != "/key" {
			return
		}
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		if cur >= serverMaxConc {
			select {
			case <-gate:
			default:
				close(gate)
			}
		}
		select {
		case <-gate:
		case <-time.After(300 * time.Millisecond):
		}
		inFlight.Add(-1)
	})
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			_, _ = c.Key(context.Background(), fmt.Sprintf("k-%d", i+1), fmt.Sprintf("skd://itunes.apple.com/k%d/c1", i+1))
		})
	}
	wg.Wait()

	if got := peak.Load(); got != serverMaxConc {
		t.Fatalf("peak /key concurrency = %d, want %d", got, serverMaxConc)
	}
}

func TestStatusLimitsHardRPSCeilingAndTierTransitions(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		currentLim  any
		lyricsTimes []time.Time
	)
	currentLim = map[string]any{
		"maxConcurrency":       8,
		"maxRequestsPerSecond": 10,
		"maxRequestsPerMinute": 120,
		"tier":                 "user",
	}

	srv := newLimitsTestServer(t, func() any {
		mu.Lock()
		defer mu.Unlock()
		return currentLim
	}, func(r *http.Request) {
		if r.URL.Path == "/lyrics" {
			mu.Lock()
			lyricsTimes = append(lyricsTimes, time.Now())
			mu.Unlock()
		}
	})
	defer srv.Close()

	// 1. User configures 0 (unlimited): server hard cap of 10 RPS still applies.
	c, err := NewClient(Config{Address: srv.URL, RateLimit: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.RateLimit(); got != 10 {
		t.Fatalf("RateLimit() with user=0, server=10 = %v, want 10", got)
	}
	if got := c.ConfiguredRateLimit(); got != 0 {
		t.Fatalf("ConfiguredRateLimit() = %v, want 0", got)
	}

	// Prime M3U8 cache so we can verify tier updates never clear caches.
	if _, err := c.M3U8(context.Background(), "cached-1"); err != nil {
		t.Fatal(err)
	}

	// 2. User sets local limit higher (50 RPS): must remain clamped at server 10 RPS.
	c.SetRateLimit(50)
	if got := c.RateLimit(); got != 10 {
		t.Fatalf("RateLimit() with user=50, server=10 = %v, want 10", got)
	}
	if got := c.ConfiguredRateLimit(); got != 50 {
		t.Fatalf("ConfiguredRateLimit() = %v, want 50", got)
	}

	// Verify actual pacing honors 10 RPS (4 lyrics calls => >= 300ms span, allow jitter).
	for i := range 4 {
		if _, err := c.Lyrics(context.Background(), fmt.Sprintf("l-%d", i), LyricsRequestOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	span := lyricsTimes[len(lyricsTimes)-1].Sub(lyricsTimes[0])
	mu.Unlock()
	if span < 240*time.Millisecond {
		t.Fatalf("4 /lyrics calls under server 10 RPS cap finished in %v, want >= 240ms", span)
	}

	// 3. User sets local limit lower (5 RPS): min(5, 10) = 5 RPS.
	c.SetRateLimit(5)
	if got := c.RateLimit(); got != 5 {
		t.Fatalf("RateLimit() with user=5, server=10 = %v, want 5", got)
	}

	// 4. User sets 25 RPS, then server upgrades to sponsor (16 conc / 20 RPS):
	//    min(25, 20) = 20 RPS, concurrency scales to 16.
	c.SetRateLimit(25)
	if got := c.RateLimit(); got != 10 {
		t.Fatalf("before upgrade RateLimit() = %v, want 10", got)
	}
	mu.Lock()
	currentLim = map[string]any{
		"maxConcurrency":       16,
		"maxRequestsPerSecond": 20,
		"tier":                 "sponsor",
	}
	mu.Unlock()
	st, err := c.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Limits == nil || st.Limits.Tier != "sponsor" || st.Limits.MaxConcurrency != 16 {
		t.Fatalf("unexpected upgraded limits: %+v", st.Limits)
	}
	if got := c.RateLimit(); got != 20 {
		t.Fatalf("after sponsor upgrade RateLimit() = %v, want 20", got)
	}
	if got := c.MaxConcurrency(); got != 16 {
		t.Fatalf("after sponsor upgrade MaxConcurrency() = %d, want 16", got)
	}

	// 5. Server upgrades to unlimited (maxRequestsPerSecond omitted):
	//    client now uses user's remembered 25 RPS!
	mu.Lock()
	currentLim = map[string]any{
		"maxConcurrency": 32,
		"tier":           "unlimited",
	}
	mu.Unlock()
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.RateLimit(); got != 25 {
		t.Fatalf("after unlimited upgrade RateLimit() = %v, want 25", got)
	}

	// 6. Legacy server omits data.limits completely: restores legacy lane defaults
	//    and user's local rate limit.
	mu.Lock()
	currentLim = nil
	mu.Unlock()
	st, err = c.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Limits != nil || c.Limits() != nil {
		t.Fatalf("expected nil Limits when omitted, got status=%+v client=%+v", st.Limits, c.Limits())
	}
	if c.MaxConcurrency() != 0 {
		t.Fatalf("MaxConcurrency() = %d, want 0", c.MaxConcurrency())
	}
	if c.playbackLimit.Limit() != DefaultPlaybackLimit {
		t.Fatalf("playbackLimit = %d, want legacy DefaultPlaybackLimit (%d)", c.playbackLimit.Limit(), DefaultPlaybackLimit)
	}
	if c.manifestLimit.Limit() != DefaultManifestLimit {
		t.Fatalf("manifestLimit = %d, want legacy DefaultManifestLimit (%d)", c.manifestLimit.Limit(), DefaultManifestLimit)
	}
	if c.RateLimit() != 25 {
		t.Fatalf("RateLimit() = %v, want 25", c.RateLimit())
	}
}

func TestStatusLimitsOutOfOrderStatusDoesNotRegress(t *testing.T) {
	t.Parallel()
	c, err := NewClient(Config{Address: "https://example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Newer status seq=2 arrives first (sponsor 16 / 20 RPS).
	got2 := c.applyStatusLimits(2, &Limits{MaxConcurrency: 16, MaxRequestsPerSecond: 20, Tier: "sponsor"})
	if got2 == nil || got2.MaxConcurrency != 16 || c.RateLimit() != 20 {
		t.Fatalf("seq=2 limits = %+v, rate=%v", got2, c.RateLimit())
	}
	// Stale status seq=1 arrives late (demo 6 / 10 RPS): must be ignored.
	got1 := c.applyStatusLimits(1, &Limits{MaxConcurrency: 6, MaxRequestsPerSecond: 10, Tier: "demo"})
	if got1 == nil || got1.MaxConcurrency != 16 || c.MaxConcurrency() != 16 || c.RateLimit() != 20 {
		t.Fatalf("stale seq=1 regressed limits: ret=%+v conc=%d rate=%v", got1, c.MaxConcurrency(), c.RateLimit())
	}
}
