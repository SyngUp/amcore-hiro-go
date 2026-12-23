package wrapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newRateLimitTestServer(t *testing.T, onReq func(r *http.Request)) *httptest.Server {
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
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready":   true,
					"regions": []string{"jp"},
					"capabilities": map[string]any{
						"key":             true,
						"keyFormats":      []string{"aes128cbc"},
						"webPlayback":     true,
						"license":         true,
						"licenseDrmTypes": []string{"wv", "pr"},
						"mvFairPlayKey":   true,
						"classic":         true,
					},
				},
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

func TestRateLimitCoversAllEndpointsAndSkipsCacheHits(t *testing.T) {
	t.Parallel()
	var (
		mu         sync.Mutex
		timestamps []time.Time
		endpoints  []string
	)
	srv := newRateLimitTestServer(t, func(r *http.Request) {
		mu.Lock()
		timestamps = append(timestamps, time.Now())
		ep := r.URL.Path
		if ep == "/key" && r.URL.Query().Get("kind") == "mv" {
			ep = "/key?kind=mv"
		}
		endpoints = append(endpoints, ep)
		mu.Unlock()
	})
	defer srv.Close()

	// 25 req/s => 40ms minimum interval between outgoing requests across ALL endpoints.
	c, err := NewClient(Config{Address: srv.URL, RateLimit: 25})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	}
	if _, err := c.M3U8(ctx, "101"); err != nil {
		t.Fatalf("M3U8: %v", err)
	}
	if _, err := c.Key(ctx, "101", "skd://itunes.apple.com/p1/c1"); err != nil {
		t.Fatalf("Key: %v", err)
	}
	if _, err := c.MVFairPlayKey(ctx, "101", "skd://itunes.apple.com/mv1/c1", MVKeyOptions{}); err != nil {
		t.Fatalf("MVFairPlayKey: %v", err)
	}
	if _, err := c.Lyrics(ctx, "101", LyricsRequestOptions{}); err != nil {
		t.Fatalf("Lyrics: %v", err)
	}
	if _, err := c.WebPlayback(ctx, "101"); err != nil {
		t.Fatalf("WebPlayback: %v", err)
	}
	if _, err := c.AcquireLicense(ctx, "101", "wv", "data:text/plain;base64,AA==", []byte("chal")); err != nil {
		t.Fatalf("AcquireLicense: %v", err)
	}
	if _, err := c.Classic(ctx, "101", ClassicOptions{}); err != nil {
		t.Fatalf("Classic: %v", err)
	}

	mu.Lock()
	gotCount := len(timestamps)
	span := timestamps[len(timestamps)-1].Sub(timestamps[0])
	gotEndpoints := append([]string(nil), endpoints...)
	mu.Unlock()

	if gotCount != 8 {
		t.Fatalf("outgoing requests = %d (%v), want 8", gotCount, gotEndpoints)
	}
	// 8 requests spaced at 40ms requires at least 7 * 40ms = 280ms; allow small timer jitter.
	if span < 230*time.Millisecond {
		t.Fatalf("8 requests across all endpoints finished in %v, want >= 230ms (endpoints=%v)", span, gotEndpoints)
	}

	// Cache hits must return immediately without consuming rate-limit budget.
	cacheStart := time.Now()
	if _, err := c.M3U8(ctx, "101"); err != nil {
		t.Fatalf("cached M3U8: %v", err)
	}
	if _, err := c.Key(ctx, "101", "skd://itunes.apple.com/p1/c1"); err != nil {
		t.Fatalf("cached Key: %v", err)
	}
	if _, err := c.MVFairPlayKey(ctx, "101", "skd://itunes.apple.com/mv1/c1", MVKeyOptions{}); err != nil {
		t.Fatalf("cached MVFairPlayKey: %v", err)
	}
	if _, err := c.WebPlayback(ctx, "101"); err != nil {
		t.Fatalf("cached WebPlayback: %v", err)
	}
	if _, err := c.Classic(ctx, "101", ClassicOptions{}); err != nil {
		t.Fatalf("cached Classic: %v", err)
	}
	if elapsed := time.Since(cacheStart); elapsed >= 30*time.Millisecond {
		t.Fatalf("cached calls took %v, expected near-zero latency", elapsed)
	}
	mu.Lock()
	afterCacheCount := len(timestamps)
	mu.Unlock()
	if afterCacheCount != 8 {
		t.Fatalf("cache hits sent %d extra requests", afterCacheCount-8)
	}
}

func TestRateLimitPriorityPreemptsBackground(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		order []string
	)
	srv := newRateLimitTestServer(t, func(r *http.Request) {
		mu.Lock()
		order = append(order, r.URL.Path+":"+r.URL.Query().Get("adamId"))
		mu.Unlock()
	})
	defer srv.Close()

	// 12.5 req/s => 80ms between tokens so queued callers deterministically compete on rateSem.
	c, err := NewClient(Config{Address: srv.URL, RateLimit: 12.5})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Consume the initial burst token so subsequent requests queue behind the pacer.
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	bgIDs := []string{"bg1", "bg2", "bg3", "bg4"}
	for i, id := range bgIDs {
		wg.Add(1)
		go func(rank int64, adamID string) {
			defer wg.Done()
			ctx := WithPriority(context.Background(), 100+rank)
			_, _ = c.Lyrics(ctx, adamID, LyricsRequestOptions{})
		}(int64(i), id)
	}

	// Wait briefly so background callers are queued on rateSem (one sleeping on
	// the next 80ms tick, the remaining three waiting in the priority heap).
	time.Sleep(15 * time.Millisecond)

	// Interactive (untagged) request must overtake remaining background waiters.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = c.Lyrics(context.Background(), "fg", LyricsRequestOptions{})
	}()
	wg.Wait()

	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()

	fgIdx := -1
	for i, entry := range got {
		if entry == "/lyrics:fg" {
			fgIdx = i
			break
		}
	}
	// Index 0 is /status, index 1 may be the single background caller already sleeping
	// for the first tick; fg must land at index 1 or 2, ahead of the other 3 background calls.
	if fgIdx < 1 || fgIdx > 2 {
		t.Fatalf("interactive request ran at index %d (order=%v), want 1 or 2", fgIdx, got)
	}
}

func TestRateLimitWaitDoesNotBurnHTTPTimeout(t *testing.T) {
	t.Parallel()
	srv := newRateLimitTestServer(t, nil)
	defer srv.Close()

	// Request timeout (120ms) is shorter than the total rate-limit queue wait
	// (3 calls at 10 req/s => 200ms queue wait for the 3rd request).
	c, err := NewClient(Config{
		Address:   srv.URL,
		Timeout:   120 * time.Millisecond,
		RateLimit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = c.Lyrics(context.Background(), "song", LyricsRequestOptions{})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d failed (rate wait burned per-request timeout?): %v", i, err)
		}
	}
}

func TestSetRateLimitHotUpdatesAndWakesSleepers(t *testing.T) {
	t.Parallel()
	var reqCount atomic.Int32
	srv := newRateLimitTestServer(t, func(*http.Request) {
		reqCount.Add(1)
	})
	defer srv.Close()

	// Very slow rate (0.2 req/s => 5s between tokens).
	c, err := NewClient(Config{Address: srv.URL, RateLimit: 0.2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if got := c.RateLimit(); got != 0.2 {
		t.Fatalf("RateLimit() = %v, want 0.2", got)
	}

	// Prime the M3U8 cache and consume the initial burst token.
	if _, err := c.M3U8(context.Background(), "cached-song"); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := c.Lyrics(context.Background(), "wake-song", LyricsRequestOptions{})
		done <- err
	}()

	// Give the goroutine time to enter the 5-second sleep, then disable rate limiting.
	time.Sleep(30 * time.Millisecond)
	c.SetRateLimit(0)
	if got := c.RateLimit(); got != 0 {
		t.Fatalf("RateLimit() after disable = %v, want 0", got)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("woken Lyrics failed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("sleeping waiter did not wake promptly after SetRateLimit(0)")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("woken Lyrics took %v, expected immediate wake", elapsed)
	}

	// Cached M3U8 must still be intact after in-place SetRateLimit.
	before := reqCount.Load()
	if _, err := c.M3U8(context.Background(), "cached-song"); err != nil {
		t.Fatal(err)
	}
	if reqCount.Load() != before {
		t.Fatal("SetRateLimit evicted in-memory M3U8 cache")
	}

	// Invalid values sanitize to disabled (0).
	c.SetRateLimit(math.NaN())
	if c.RateLimit() != 0 {
		t.Fatalf("NaN RateLimit = %v, want 0", c.RateLimit())
	}
	c.SetRateLimit(math.Inf(1))
	if c.RateLimit() != 0 {
		t.Fatalf("+Inf RateLimit = %v, want 0", c.RateLimit())
	}
	c.SetRateLimit(-5)
	if c.RateLimit() != 0 {
		t.Fatalf("negative RateLimit = %v, want 0", c.RateLimit())
	}
}

func TestRateLimitWaitHonorsCancelAndClose(t *testing.T) {
	t.Parallel()
	srv := newRateLimitTestServer(t, nil)
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL, RateLimit: 0.1})
	if err != nil {
		t.Fatal(err)
	}

	// Consume burst token.
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 1. Caller context cancellation exits immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Lyrics(ctx, "cancel-me", LyricsRequestOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled Lyrics err = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("canceled Lyrics took %v", elapsed)
	}

	// 2. Client.Close aborts a waiter promptly.
	done := make(chan error, 1)
	go func() {
		_, err := c.Lyrics(context.Background(), "close-me", LyricsRequestOptions{})
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	_ = c.Close()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("closed Lyrics err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Client.Close did not abort rate-limited waiter")
	}
}
