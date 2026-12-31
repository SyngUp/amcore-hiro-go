package schedule

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRequestGateHoldsConcurrencyUntilBodyClose(t *testing.T) {
	synctest.Test(t, testRequestGateHoldsConcurrencyUntilBodyClose)
}

func testRequestGateHoldsConcurrencyUntilBodyClose(t *testing.T) {
	gate := NewRequestGate(1, 1000, 1000)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	})}
	req, _ := http.NewRequest(http.MethodGet, "https://example.test/one", nil)
	first, err := gate.Do(context.Background(), client, req, false)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/two", nil)
	if _, err := gate.Do(ctx, client, req, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Do error = %v, want deadline exceeded while first body is open", err)
	}
	if err := first.Body.Close(); err != nil {
		t.Fatal(err)
	}

	req, _ = http.NewRequest(http.MethodGet, "https://example.test/three", nil)
	third, err := gate.Do(context.Background(), client, req, false)
	if err != nil {
		t.Fatalf("Do after body close: %v", err)
	}
	third.Body.Close()
}

func TestRequestGateRateLimitIsContextAware(t *testing.T) {
	synctest.Test(t, testRequestGateRateLimitIsContextAware)
}

func testRequestGateRateLimitIsContextAware(t *testing.T) {
	gate := NewRequestGate(2, 1, 1)
	release, err := gate.Acquire(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	release()

	// The next token is a full second away; canceling after 20 ms must end
	// the wait right then.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	started := time.Now()
	_, err = gate.Acquire(ctx, true)
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rate-limited Acquire error = %v, want context cancellation", err)
	}
	if elapsed := time.Since(started); elapsed > 20*time.Millisecond {
		t.Fatalf("canceled Acquire returned after %v, want at most 20ms", elapsed)
	}

	// Requests marked non-rate-limited share concurrency but bypass the token
	// bucket, so artwork and manifests are not serialized by catalog RPS.
	release, err = gate.Acquire(context.Background(), false)
	if err != nil {
		t.Fatalf("non-rate-limited Acquire: %v", err)
	}
	release()
}

func TestRequestGateObservesOnlyUpstreamHeaderLatency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(1, 10, 1)
		gate.EnableAdaptiveRate(1, 10)
		req, _ := http.NewRequest(http.MethodGet, "https://api.example/", nil)
		do := func(status int, latency time.Duration, limited bool) {
			t.Helper()
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				time.Sleep(latency)
				return &http.Response{StatusCode: status, Body: http.NoBody}, nil
			})}
			resp, err := gate.Do(t.Context(), client, req, limited)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}

		// Neither waiting for concurrency and cooldown nor the next token is RTT.
		release, err := gate.Acquire(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		gate.PenalizeHost("api.example", 2*time.Second)
		time.AfterFunc(3*time.Second, release)
		const fast = 20 * time.Millisecond
		do(200, fast, true)
		do(200, fast, true)
		do(429, fast, true)
		do(500, fast, true)
		do(200, fast, false)
		if gate.ewmaRTT != fast || gate.okStreak != 2 || gate.CurrentRate() != 5 {
			t.Fatalf("RTT=%v streak=%d rate=%v, want 20ms/2/5", gate.ewmaRTT, gate.okStreak, gate.CurrentRate())
		}
		for range 3 {
			do(200, 2*time.Second, true)
		}
		if got := gate.CurrentRate(); got != 3.75 {
			t.Fatalf("after slow headers: rate=%v, want 3.75", got)
		}
		for range 13 * 8 {
			do(200, fast, true)
		}
		if got := gate.CurrentRate(); got != 10 {
			t.Fatalf("after recovery: rate=%v, want 10", got)
		}
	})
}

func TestRequestGateCDN429DoesNotThrottleCatalog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(1, 10, 1)
		gate.EnableAdaptiveRate(1, 10)
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "cdn.example" {
				return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"3"}}}, nil
			}
			return &http.Response{StatusCode: 200}, nil
		})}
		start := time.Now()
		for _, host := range []string{"cdn.example", "amp-api.music.apple.com"} {
			req, _ := http.NewRequest(http.MethodGet, "https://"+host+"/", nil)
			resp, err := gate.DoWithCooldown(t.Context(), client, req, host != "cdn.example", nil, false)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		if elapsed := time.Since(start); elapsed != 0 || gate.CurrentRate() != 10 {
			t.Fatalf("catalog waited %v at %v RPS, want 0s at 10 RPS", elapsed, gate.CurrentRate())
		}
		if got := gate.CooldownRemaining("cdn.example"); got != 3*time.Second {
			t.Fatalf("CDN cooldown=%v, want 3s", got)
		}
	})
}

func TestRequestGateSharedCooldownAndCancellation(t *testing.T) {
	synctest.Test(t, testRequestGateSharedCooldownAndCancellation)
}

func testRequestGateSharedCooldownAndCancellation(t *testing.T) {
	gate := NewRequestGate(2, 1000, 1000)
	gate.Penalize(50 * time.Millisecond)
	started := time.Now()
	release, err := gate.Acquire(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if elapsed := time.Since(started); elapsed != 50*time.Millisecond {
		t.Fatalf("Acquire waited %v, want the 50ms shared cooldown", elapsed)
	}

	gate.Penalize(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := gate.Acquire(ctx, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cooldown Acquire error = %v, want deadline exceeded", err)
	}
}

func TestRequestGateDoesNotPreconsumeRateTokensBehindConcurrency(t *testing.T) {
	synctest.Test(t, testRequestGateDoesNotPreconsumeRateTokensBehindConcurrency)
}

func testRequestGateDoesNotPreconsumeRateTokensBehindConcurrency(t *testing.T) {
	gate := NewRequestGate(1, 10, 1)
	first, err := gate.Acquire(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}

	acquired := make(chan time.Time, 2)
	for range 2 {
		go func() {
			release, err := gate.Acquire(context.Background(), true)
			if err != nil {
				return
			}
			acquired <- time.Now()
			release()
		}()
	}
	// Leave both callers queued long enough that the old ordering would have
	// admitted both rate tokens before either could enter the HTTP pool.
	time.Sleep(150 * time.Millisecond)
	first()
	t1 := <-acquired
	t2 := <-acquired
	// 10 requests per second with a burst of 1: exactly 100 ms apart. Had the
	// queued callers taken their tokens while waiting, both would start at once.
	if spacing := t2.Sub(t1); spacing != 100*time.Millisecond {
		t.Fatalf("queued starts were %v apart, want 100ms token-bucket pacing", spacing)
	}
}

func TestRequestGateDoWith429RetryClosesAndPenalizes(t *testing.T) {
	synctest.Test(t, testRequestGateDoWith429RetryClosesAndPenalizes)
}

func testRequestGateDoWith429RetryClosesAndPenalizes(t *testing.T) {
	gate := NewRequestGate(1, 1000, 1000)
	var calls int
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		status := http.StatusOK
		if calls == 1 {
			status = http.StatusTooManyRequests
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("body"))}, nil
	})}
	req, _ := http.NewRequest(http.MethodGet, "https://example.test/manifest", nil)
	started := time.Now()
	resp, err := gate.DoWith429Retry(context.Background(), client, req, false, func(http.Header) time.Duration { return 30 * time.Millisecond })
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if calls != 2 || resp.StatusCode != http.StatusOK {
		t.Fatalf("calls/status = %d/%d, want 2/200", calls, resp.StatusCode)
	}
	if elapsed := time.Since(started); elapsed != 30*time.Millisecond {
		t.Fatalf("retry waited %v, want the 30ms shared cooldown", elapsed)
	}
}

// The first attempt drains a request body, so a POST retried after a 429 must
// carry the whole body again, and a body that cannot be rewound returns the
// 429 rather than an empty retry.
func TestRequestGateDoWith429RetryResendsTheBody(t *testing.T) {
	t.Parallel()
	const payload = `{"salableAdamId":"1"}`
	var lengths []int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		lengths = append(lengths, len(raw))
		status := http.StatusOK
		if len(lengths) == 1 {
			status = http.StatusTooManyRequests
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})}
	noDelay := func(http.Header) time.Duration { return 0 }

	req, _ := http.NewRequest(http.MethodPost, "https://example.test/play", strings.NewReader(payload))
	resp, err := NewRequestGate(1, 1000, 1000).DoWith429Retry(context.Background(), client, req, false, noDelay)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !slices.Equal(lengths, []int{len(payload), len(payload)}) || resp.StatusCode != http.StatusOK {
		t.Fatalf("body lengths/status = %v/%d, want [%d %d]/200", lengths, resp.StatusCode, len(payload), len(payload))
	}

	lengths = nil
	req, _ = http.NewRequest(http.MethodPost, "https://example.test/play", strings.NewReader(payload))
	req.GetBody = nil
	resp, err = NewRequestGate(1, 1000, 1000).DoWith429Retry(context.Background(), client, req, false, noDelay)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !slices.Equal(lengths, []int{len(payload)}) || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("without GetBody: body lengths/status = %v/%d, want [%d]/429", lengths, resp.StatusCode, len(payload))
	}
}

func cooldownRemaining(g *RequestGate) time.Duration {
	return g.CooldownRemaining("")
}

// A huge Retry-After must not freeze every Apple request for its full length:
// the shared cooldown is capped at 60 s and the clamp is logged.
func TestRequestGatePenalizeCapsCooldownAndLogs(t *testing.T) {
	synctest.Test(t, testRequestGatePenalizeCapsCooldownAndLogs)
}

func testRequestGatePenalizeCapsCooldownAndLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	gate := NewRequestGate(1, 1, 1)
	gate.Penalize(10 * time.Minute)
	if remaining := cooldownRemaining(gate); remaining != 60*time.Second {
		t.Fatalf("cooldown after a 10m penalty = %v, want 60s", remaining)
	}
	if !strings.Contains(logs.String(), "clamping") || !strings.Contains(logs.String(), "requested=10m0s") {
		t.Fatalf("clamp not logged with the requested delay: %q", logs.String())
	}

	logs.Reset()
	short := NewRequestGate(1, 1, 1)
	short.Penalize(2 * time.Second)
	if remaining := cooldownRemaining(short); remaining != 2*time.Second {
		t.Fatalf("cooldown after a 2s penalty = %v, want 2s", remaining)
	}
	if logs.Len() != 0 {
		t.Fatalf("an in-range penalty must not log: %q", logs.String())
	}
}

func TestDefaultRetryDelay(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		retryAfter string
		want       time.Duration
	}{
		{name: "seconds", retryAfter: "5", want: 5 * time.Second},
		{name: "zero seconds", retryAfter: "0", want: 0},
		{name: "date in the past", retryAfter: "Wed, 21 Oct 2015 07:28:00 GMT", want: 0},
	} {
		header := http.Header{}
		header.Set("Retry-After", tt.retryAfter)
		if got := DefaultRetryDelay(header); got != tt.want {
			t.Errorf("%s: DefaultRetryDelay(%q) = %v, want %v", tt.name, tt.retryAfter, got, tt.want)
		}
	}

	// Without a usable hint the delay is 1s plus jitter in [0, 250ms); the
	// draws must actually vary, or concurrent retries would fire together.
	seen := map[time.Duration]bool{}
	for _, retryAfter := range append(slices.Repeat([]string{""}, 99), "soon") {
		header := http.Header{}
		if retryAfter != "" {
			header.Set("Retry-After", retryAfter)
		}
		got := DefaultRetryDelay(header)
		if got < time.Second || got >= time.Second+250*time.Millisecond {
			t.Fatalf("fallback delay = %v, want within [1s, 1.25s)", got)
		}
		seen[got] = true
	}
	if len(seen) < 2 {
		t.Fatalf("100 fallback delays were all %v; jitter is not random", seen)
	}
}

func TestRequestGateRateWaitDoesNotStarveNonRateLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Single concurrency slot and 1 req/s burst 1: take the lone token so
		// the next rate-limited caller must wait a full second.
		gate := NewRequestGate(1, 1, 1)
		release, err := gate.Acquire(context.Background(), true)
		if err != nil {
			t.Fatal(err)
		}
		release()

		rateDone := make(chan error, 1)
		go func() {
			rel, err := gate.Acquire(context.Background(), true)
			if err == nil {
				rel()
			}
			rateDone <- err
		}()
		synctest.Wait()

		// While the rate-limited caller is sleeping on the token bucket, an
		// unthrottled caller (artwork/manifest) must obtain the concurrency
		// permit immediately rather than waiting behind the 1s sleep.
		started := time.Now()
		unthrottled, err := gate.Acquire(context.Background(), false)
		if err != nil {
			t.Fatalf("non-rate-limited Acquire failed: %v", err)
		}
		unthrottled()
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("non-rate-limited Acquire waited %v behind rate-limited sleep, want 0", elapsed)
		}

		if err := <-rateDone; err != nil {
			t.Fatalf("rate-limited Acquire failed: %v", err)
		}
		if elapsed := time.Since(started); elapsed != time.Second {
			t.Fatalf("rate-limited Acquire waited %v, want 1s", elapsed)
		}
	})
}

func TestRequestGateHostScoped429Cooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(2, 1000, 1000)
		var hostACalls int
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "amp-api.music.apple.com" {
				hostACalls++
				if hostACalls == 1 {
					return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("limited"))}, nil
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})}

		// Trigger a 500ms cooldown on amp-api; wait for the retry goroutine to
		// enter the host-scoped cooldown.
		retryDone := make(chan time.Duration, 1)
		go func() {
			start := time.Now()
			req, _ := http.NewRequest(http.MethodGet, "https://amp-api.music.apple.com/v1/catalog/us/songs/1", nil)
			resp, err := gate.DoWith429Retry(context.Background(), client, req, true, func(http.Header) time.Duration { return 500 * time.Millisecond })
			if err == nil {
				resp.Body.Close()
			}
			retryDone <- time.Since(start)
		}()
		synctest.Wait()

		// Even another rate-limited host sharing the pacer must not wait
		// on amp-api's 429.
		otherStart := time.Now()
		otherReq, _ := http.NewRequest(http.MethodGet, "https://is1-ssl.mzstatic.com/image/thumb/cover.jpg", nil)
		resp, err := gate.Do(context.Background(), client, otherReq, true)
		if err != nil {
			t.Fatalf("other-host Do failed: %v", err)
		}
		resp.Body.Close()
		if elapsed := time.Since(otherStart); elapsed != 0 {
			t.Fatalf("other host waited %v on amp-api cooldown, want 0", elapsed)
		}

		if elapsed := <-retryDone; elapsed != 500*time.Millisecond {
			t.Fatalf("amp-api retry waited %v, want 500ms", elapsed)
		}
	})
}

func TestRequestGateInteractiveOvertakesQueuedJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(1, 10, 1)
		ctx := context.Background()
		release, err := gate.Acquire(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		order := make(chan string, 3)
		enqueue := func(ctx context.Context, name string) {
			go func() {
				done, err := gate.Acquire(ctx, true)
				if err != nil {
					t.Error(err)
					return
				}
				order <- name
				done()
			}()
			synctest.Wait()
		}
		// No queued caller owns a slot yet. The interactive caller goes
		// first, then equal-priority background callers in arrival order.
		enqueue(WithPriority(ctx, BackgroundPriority), "head")
		enqueue(WithPriority(ctx, BackgroundPriority), "sync")
		enqueue(ctx, "interactive")
		release()
		first, second, third := <-order, <-order, <-order
		synctest.Wait()
		if first != "interactive" || second != "head" || third != "sync" || gate.InFlight() != 0 {
			t.Fatalf("order = %s, %s, %s; in flight = %d", first, second, third, gate.InFlight())
		}
	})
}

func TestRequestGateWritePenalizesWithoutReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(1, 5, 1)
		var calls int
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"2"}},
				Body:       io.NopCloser(strings.NewReader("slow down")),
			}, nil
		})}
		req, _ := http.NewRequest(http.MethodPost, "https://api.example/write", strings.NewReader("mutation"))
		resp, err := gate.DoWithCooldown(context.Background(), client, req, true, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != "slow down" || calls != 1 || gate.InFlight() != 0 {
			t.Fatalf("body=%q err=%v calls=%d active=%d", body, err, calls, gate.InFlight())
		}
		if got := gate.CooldownRemaining("api.example"); got != 2*time.Second {
			t.Fatalf("cooldown = %s", got)
		}
	})
}

func TestRequestGateZeroRetriesKeeps429CooldownAndBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithMaxRetries(t.Context(), 0)
		gate := NewRequestGate(1, 1, 1)
		calls := 0
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"7"}},
				Body:       io.NopCloser(strings.NewReader("slow down")),
			}, nil
		})}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test/", strings.NewReader("data"))
		if err != nil {
			t.Fatal(err)
		}
		req.GetBody = func() (io.ReadCloser, error) {
			t.Error("rewound request with retries disabled")
			return http.NoBody, nil
		}
		start := time.Now()
		resp, err := gate.DoWith429Retry(ctx, client, req, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != "slow down" || resp.StatusCode != 429 || calls != 1 || time.Since(start) != 0 {
			t.Fatalf("calls=%d status=%d body=%q err=%v elapsed=%v", calls, resp.StatusCode, body, err, time.Since(start))
		}
		if got := gate.CooldownRemaining("example.test"); got != 7*time.Second || gate.CooldownRemaining("") > 0 {
			t.Fatalf("host cooldown = %v, want 7s for example.test only", got)
		}
	})
}

func TestRequestGateRelearnsSustainedSlowerBaselineAndReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(2, 10, 10)
		gate.EnableAdaptiveRate(1, 10)

		// Learn a fast 100ms direct baseline first.
		for range 8 {
			gate.ObserveSuccess(100 * time.Millisecond)
		}
		// Shift permanently to a 2s route without calling ResetAdaptiveBaseline:
		// initial spikes back off, then ewmaRTT re-anchors and recovers to 10 RPS.
		for range 12 {
			gate.ObserveSuccess(2 * time.Second)
		}
		if r := gate.CurrentRate(); r >= 10 {
			t.Fatalf("expected initial backoff on 2s shift, got %v", r)
		}
		for range 200 {
			gate.ObserveSuccess(2 * time.Second)
		}
		if r := gate.CurrentRate(); r != 10 {
			t.Fatalf("rate after sustained 2s successes = %v, want 10", r)
		}

		// ResetAdaptiveBaseline immediately clears a fast baseline so the first
		// 2s sample on a newly configured proxy causes zero backoff.
		gate.ResetAdaptiveBaseline()
		gate.ObserveSuccess(100 * time.Millisecond)
		gate.ResetAdaptiveBaseline()
		for range 6 {
			gate.ObserveSuccess(2 * time.Second)
		}
		if r := gate.CurrentRate(); r != 10 {
			t.Fatalf("rate after ResetAdaptiveBaseline + 2s route = %v, want 10", r)
		}
	})
}

func TestRequestGatePromotedJobGetsNextSlot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, full := range []bool{true, false} {
			gate := NewRequestGate(1, 5, 1)
			ctx := t.Context()
			release, err := gate.Acquire(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			if !full {
				release()
			}
			type admission struct {
				id int
				at time.Duration
			}
			order := make(chan admission, 3)
			start := time.Now()
			enqueue := func(ctx context.Context, id int) {
				go func() {
					done, err := gate.Acquire(ctx, true)
					if err != nil {
						t.Error(err)
						return
					}
					order <- admission{id, time.Since(start)}
					done()
				}()
				synctest.Wait()
			}
			job := WithPriority(ctx, 7)
			promoter, promoted := NewPriorityPromoter(WithSubpriority(job, 9))
			enqueue(WithSubpriority(job, 2), 2)
			enqueue(WithSubpriority(job, 1), 1)
			enqueue(promoted, 9)
			promoter.PromoteFromContext(ctx)
			if full {
				release()
			}
			for i, want := range []int{9, 1, 2} {
				got := <-order
				if got.id != want || got.at != time.Duration(i+1)*200*time.Millisecond {
					t.Errorf("full=%v, slot %d: %+v, want id=%d at %dms", full, i, got, want, (i+1)*200)
				}
			}
			synctest.Wait()
			if gate.InFlight() != 0 {
				t.Fatalf("in flight=%d", gate.InFlight())
			}
		}
	})
}

func TestRequestGateSkipsCoolingAndCanceledWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewRequestGate(1, 2, 1)
		ctx := t.Context()
		held, err := g.Acquire(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		type result struct {
			host string
			at   time.Duration
			err  error
		}
		results := make(chan result, 3)
		enqueue := func(ctx context.Context, host string) {
			go func() {
				release, err := g.acquireHost(ctx, host, true)
				results <- result{host, time.Since(start), err}
				if release != nil {
					release()
				}
			}()
			synctest.Wait()
		}
		canceled, cancel := context.WithCancel(ctx)
		defer cancel()
		enqueue(canceled, "removed")
		enqueue(ctx, "limited")
		enqueue(ctx, "ready")
		cancel()
		g.PenalizeHost("limited", time.Second)
		held()
		got := make(map[string]result)
		for range 3 {
			r := <-results
			got[r.host] = r
		}
		for _, want := range []result{{"removed", 0, context.Canceled}, {"ready", 0, nil}, {"limited", time.Second, nil}} {
			if got[want.host] != want {
				t.Fatalf("got %+v, want %+v", got[want.host], want)
			}
		}
		synctest.Wait()
		if g.InFlight() != 0 {
			t.Fatalf("in flight=%d", g.InFlight())
		}
	})
}

func TestRequestGateKeepsRankAndFIFOThroughStoreCooldown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewRequestGate(1, 10, 6)
		ctx := t.Context()
		held, err := g.Acquire(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		order := make(chan int, 5)
		start := time.Now()
		enqueue := func(c context.Context, id int) {
			go func() {
				done, err := g.Acquire(c, true)
				if err != nil {
					t.Error(err)
					return
				}
				if elapsed := time.Since(start); elapsed != time.Second {
					t.Errorf("request %d admitted at %v", id, elapsed)
				}
				order <- id
				done()
			}()
			synctest.Wait()
		}
		job := WithPriority(ctx, 5)
		for i := range 3 {
			enqueue(job, i)
		}
		g.Penalize(time.Second)
		held()
		synctest.Wait()
		enqueue(job, 3)
		enqueue(ctx, 4)
		for _, want := range []int{4, 0, 1, 2, 3} {
			if got := <-order; got != want {
				t.Errorf("admission=%d, want %d", got, want)
			}
		}
		synctest.Wait()
		if g.InFlight() != 0 {
			t.Fatalf("in flight=%d", g.InFlight())
		}
	})
}
