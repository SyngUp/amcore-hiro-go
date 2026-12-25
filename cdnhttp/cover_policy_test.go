package cdnhttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// Keep the actual production windows here: cold PNG transcodes can be much
// longer than the connect threshold while the response body is very fast.
func TestCoverColdOrigin(t *testing.T) {
	t.Parallel()
	for _, wait := range []time.Duration{3200 * time.Millisecond, 5 * time.Second} {
		t.Run(wait.String(), func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				select {
				case <-time.After(wait):
					io.WriteString(w, "fast")
				case <-r.Context().Done():
				}
			})
			edge := artEdge(t, map[string]*httptest.Server{ipA: srv, ipB: srv, ipC: srv}, ipA, ipB, ipC)
			var stats CoverFetchStats
			_, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{}, CoverPolicy{StagedHedging: true, MaxHedges: 2, OnFetchStats: func(s CoverFetchStats) { stats = s }})
			if err != nil || stats.Attempts != 1 || hits.Load() != 1 || stats.WinnerIP != ipA || len(stats.SoftDemotedIPs) != 0 || edge.IsBadIP(artHost, ipA) {
				t.Fatalf("%+v hits=%d err=%v", stats, hits.Load(), err)
			}
		})
	}
}

func TestCoverStagedBodyRace(t *testing.T) {
	t.Parallel()
	var started [3]atomic.Int64
	slow := func(i int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			started[i].Store(time.Now().UnixNano())
			w.Header().Set("Content-Length", "12000000")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			chunk := make([]byte, 4096)
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
					if _, err := w.Write(chunk); err != nil {
						return
					}
				}
			}
		}
	}
	fast := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		started[2].Store(time.Now().UnixNano())
		w.Write(make([]byte, 1<<20))
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: artServer(t, slow(0)), ipB: artServer(t, slow(1)), ipC: fast}, ipA, ipB, ipC)
	var stats CoverFetchStats
	budget := NewCoverHedgeBudget(2)
	p := CoverPolicy{StagedHedging: true, MaxHedges: 2, HedgeBudget: budget, OnFetchStats: func(s CoverFetchStats) { stats = s }}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, _, err := FetchCoverWithPolicy(ctx, edge, []string{artURL}, CoverFetchOptions{}, p)
	first := time.Duration(started[1].Load() - started[0].Load())
	second := time.Duration(started[2].Load() - started[1].Load())
	if err != nil || first < 2450*time.Millisecond || first > 3400*time.Millisecond || second < 2450*time.Millisecond || second > 3400*time.Millisecond ||
		stats.WinnerIP != ipC || stats.Attempts != 3 || stats.Hedges != 2 || !slices.Equal(stats.HedgeIPs, []string{ipB, ipC}) ||
		!slices.Equal(stats.SoftDemotedIPs, []string{ipA, ipB}) || edge.IsBadIP(artHost, ipA) || edge.IsBadIP(artHost, ipB) || len(budget.permits) != 0 {
		t.Fatalf("delays=%v,%v stats=%+v err=%v", first, second, stats, err)
	}
	_, _, err = FetchCoverWithPolicy(ctx, edge, []string{artURL}, CoverFetchOptions{}, p)
	if err != nil || stats.PrimaryIP != ipC || stats.Attempts != 1 {
		t.Fatalf("sticky: %+v err=%v", stats, err)
	}
}

func TestCoverStagedAddressLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ips  []string
		want int
	}{
		{"one", []string{ipA, "::ffff:" + ipA}, 1},
		{"two", []string{ipA, "::ffff:" + ipA, ipB}, 2},
		{"headers-only", []string{ipA, ipB, ipC}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if tc.name != "headers-only" {
					io.WriteString(w, "start")
					w.(http.Flusher).Flush()
				}
				select {
				case <-time.After(2900 * time.Millisecond):
					io.WriteString(w, "ok")
				case <-r.Context().Done():
				}
			})
			edge := artEdge(t, map[string]*httptest.Server{ipA: srv, ipB: srv, ipC: srv}, tc.ips...)
			var stats CoverFetchStats
			_, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{}, CoverPolicy{StagedHedging: true, BodyHedgeDelay: 100 * time.Millisecond, HeaderHedgeDelay: 100 * time.Millisecond, MaxHedges: 2, OnFetchStats: func(s CoverFetchStats) { stats = s }})
			if err != nil || stats.Attempts != tc.want || int(hits.Load()) != tc.want || len(stats.SoftDemotedIPs) != 0 {
				t.Fatalf("%+v hits=%d err=%v", stats, hits.Load(), err)
			}
		})
	}
}

func TestCoverConnectHedgeExcludesDNSAndGate(t *testing.T) {
	t.Parallel()
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "fast") })
	gate := schedule.NewRequestGate(2, 10, 1)
	release1, _ := gate.Acquire(t.Context(), false)
	release2, _ := gate.Acquire(t.Context(), false)
	defer release1()
	defer release2()
	var lookups atomic.Int32
	var dial atomic.Int64
	unblock := make(chan struct{})
	defer close(unblock)
	edge := NewCoverEdgeTransport(EdgeTransportOptions{
		BaseTransport: &http.Transport{},
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			lookups.Add(1)
			time.Sleep(100 * time.Millisecond)
			return artDNS(ipA, ipB)(ctx, host)
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == ipA+":80" {
				dial.Store(time.Now().UnixNano())
				select {
				case <-unblock:
				case <-ctx.Done():
				}
				return nil, errors.New("late dial")
			}
			if time.Since(time.Unix(0, dial.Load())) < 50*time.Millisecond {
				t.Error("gate or DNS counted as connect time")
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}, CoverIPPoolOptions{})
	defer edge.CloseIdleConnections()
	time.AfterFunc(100*time.Millisecond, func() { release1(); release2() })
	var stats CoverFetchStats
	_, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{Gate: gate}, CoverPolicy{StagedHedging: true, ConnectHedgeDelay: 50 * time.Millisecond, OnFetchStats: func(s CoverFetchStats) { stats = s }})
	if err != nil || lookups.Load() != 1 || stats.WinnerIP != ipB || !slices.Equal(stats.SoftDemotedIPs, []string{ipA}) || edge.IsBadIP(artHost, ipA) {
		t.Fatalf("DNS=%d %+v err=%v", lookups.Load(), stats, err)
	}
}

func TestCoverSharedHedgeBudget(t *testing.T) {
	t.Parallel()
	const n = 6
	var active, peak, primaries atomic.Int32
	ready := make(chan struct{})
	primary := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		if primaries.Add(1) == n {
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		time.Sleep(240 * time.Millisecond)
		io.WriteString(w, "primary")
	})
	hedge := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		count := active.Add(1)
		defer active.Add(-1)
		if count > peak.Load() {
			peak.Store(count)
		}
		<-r.Context().Done()
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: primary, ipB: hedge}, ipA, ipB)
	budget := NewCoverHedgeBudget(1)
	var wg sync.WaitGroup
	var hedges atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for range n {
		wg.Go(func() {
			_, _, err := FetchCoverWithPolicy(ctx, edge, []string{artURL}, CoverFetchOptions{}, CoverPolicy{StagedHedging: true, HeaderHedgeDelay: 60 * time.Millisecond, HedgeBudget: budget, OnFetchStats: func(s CoverFetchStats) { hedges.Add(int32(s.Hedges)) }})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if peak.Load() != 1 || hedges.Load() != 1 || !budget.TryAcquire() || budget.TryAcquire() {
		t.Fatalf("peak=%d hedges=%d", peak.Load(), hedges.Load())
	}
	budget.Release()
}

func TestCoverThrottleSuppression(t *testing.T) {
	t.Parallel()
	for _, code := range []int{200, 429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				if n == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(code)
					if code == 429 {
						return
					}
				}
				w.(http.Flusher).Flush()
				time.Sleep(150 * time.Millisecond)
				io.WriteString(w, "ok")
			})
			edge := artEdge(t, map[string]*httptest.Server{ipA: srv, ipB: srv}, ipA, ipB)
			var stats CoverFetchStats
			_, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{Gate: schedule.NewRequestGate(3, 10, 1), RetryDelay: func(http.Header) time.Duration { return 10 * time.Millisecond }}, CoverPolicy{StagedHedging: true, BodyHedgeDelay: 30 * time.Millisecond, OnFetchStats: func(s CoverFetchStats) { stats = s }})
			want := 1
			if code == 429 {
				want++
			}
			if err != nil || stats.Hedges != 0 || stats.Attempts != want || int(hits.Load()) != want {
				t.Fatalf("%+v hits=%d err=%v", stats, hits.Load(), err)
			}
		})
	}
}

func TestCoverRetryFailureClassification(t *testing.T) {
	t.Parallel()
	for _, code := range []int{503, 408, 429, 0, 404} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			t.Parallel()
			var big, small atomic.Int32
			srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/small" {
					small.Add(1)
					io.WriteString(w, "small")
					return
				}
				if big.Add(1) == 1 {
					if code == 0 {
						<-r.Context().Done()
						return
					}
					w.WriteHeader(code)
					return
				}
				w.WriteHeader(404)
			})
			var stats []CoverFetchStats
			opts := CoverFetchOptions{AttemptTimeout: 100 * time.Millisecond, TotalBudget: time.Second}
			if code == 429 {
				opts.Gate = schedule.NewRequestGate(2, 10, 1)
				opts.RetryDelay = func(http.Header) time.Duration { return time.Millisecond }
			}
			data, _, err := FetchCoverWithPolicy(t.Context(), nil, []string{srv.URL + "/big", srv.URL + "/small"}, opts, CoverPolicy{OnFetchStats: func(s CoverFetchStats) { stats = append(stats, s) }})
			if code == 404 {
				if err != nil || string(data) != "small" || small.Load() != 1 || len(stats) != 2 || stats[0].Bytes != 0 || stats[1].Bytes != 5 {
					t.Fatalf("data=%q err=%v stats=%+v", data, err, stats)
				}
				return
			}
			if err == nil || small.Load() != 0 || big.Load() < 2 || len(stats) != 1 || stats[0].Retries < 1 || stats[0].TimedOut != (code == 0) || errors.Is(err, ErrCoverTimeout) != (code == 0) {
				t.Fatalf("err=%v big=%d small=%d stats=%+v", err, big.Load(), small.Load(), stats)
			}
		})
	}
}

func TestCoverSaturatedGateAndCallerCancel(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: srv, ipB: srv}, ipA, ipB)
	gate := schedule.NewRequestGate(1, 1, 1)
	budget := NewCoverHedgeBudget(1)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	var stats CoverFetchStats
	go func() {
		_, _, err := FetchCoverWithPolicy(ctx, edge, []string{artURL}, CoverFetchOptions{Gate: gate}, CoverPolicy{
			StagedHedging: true, HeaderHedgeDelay: 25 * time.Millisecond, HedgeBudget: budget,
			OnFetchStats: func(s CoverFetchStats) { stats = s },
		})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	time.Sleep(100 * time.Millisecond)
	if gate.InFlight() != 1 || len(budget.permits) != 0 {
		t.Errorf("queued hedge: gate=%d permits=%d", gate.InFlight(), len(budget.permits))
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || stats.Hedges != 0 || stats.WinnerIP != "" || len(edge.cover.soft)+len(edge.badIPs) != 0 {
		t.Fatalf("cancel: %+v err=%v", stats, err)
	}
}

func TestCoverBodyEvidence(t *testing.T) {
	t.Parallel()
	p := CoverPolicy{}.resolved()
	now := time.Now()
	s := coverSample{route: &coverRoute{}, body: now.Add(-3 * time.Second), lastRead: now, bytes: 1 << 20, length: 4 << 20}
	if s.needsHedge(now, p, true) {
		t.Fatal("steady ~341 KiB/s weak-network response must not trigger byte-0 hedge")
	}
	if s.demotable(now, p, 800000) {
		t.Fatal("moderate weak-network speed above trickle floor must not be soft-demoted")
	}
	// Trickle (< 192 KiB/s), past 50% and still receiving bytes: no late byte-0 restart.
	halfTrickle := coverSample{route: &coverRoute{}, body: now.Add(-3 * time.Second), lastRead: now, bytes: 180 << 10, length: 300 << 10}
	if halfTrickle.needsHedge(now, p, false) {
		t.Fatal("post-50% active transfer should not restart from byte 0")
	}
	// Trickle past 50% that genuinely stalled (>= BodyHedgeDelay without bytes) must still hedge.
	halfTrickle.lastRead = now.Add(-p.BodyHedgeDelay)
	if !halfTrickle.needsHedge(now, p, false) {
		t.Fatal("stalled post-50% transfer must still hedge")
	}
	trickle := coverSample{route: &coverRoute{}, body: now.Add(-time.Second), lastRead: now, bytes: 64 << 10, length: 4 << 20}
	if trickle.demotable(now, p, 10000000) {
		t.Fatal("short sample penalized")
	}
	trickle.body = now.Add(-5 * time.Second)
	trickle.length = -1
	if !trickle.needsHedge(now, p, false) {
		t.Fatal("sustained trickle chunked response ignored")
	}
}

func TestCoverWeakNetworkSteadyTransferNoHedgeOrAttemptKill(t *testing.T) {
	t.Parallel()
	const totalBytes = 768 << 10 // 768 KiB at ~512 KiB/s -> ~1.5s transfer (> 450ms AttemptTimeout)
	var hits atomic.Int32
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(totalBytes))
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		chunk := make([]byte, 32<<10)
		for sent := 0; sent < totalBytes; sent += len(chunk) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(60 * time.Millisecond):
				if _, err := w.Write(chunk); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: srv, ipB: srv, ipC: srv}, ipA, ipB, ipC)
	var stats CoverFetchStats
	data, ct, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{
		TotalBudget:    6 * time.Second,
		AttemptTimeout: 450 * time.Millisecond,
		StallTimeout:   350 * time.Millisecond,
		Size:           "5000x5000",
	}, CoverPolicy{
		StagedHedging:  true,
		BodyHedgeDelay: 350 * time.Millisecond,
		MaxHedges:      2,
		OnFetchStats:   func(s CoverFetchStats) { stats = s },
	})
	if err != nil || len(data) != totalBytes || ct != "image/png" {
		t.Fatalf("FetchCoverWithPolicy = (%d bytes, %q, %v), want (%d, image/png, nil)", len(data), ct, err, totalBytes)
	}
	if stats.Attempts != 1 || stats.Hedges != 0 || hits.Load() != 1 || edge.IsBadIP(artHost, ipA) {
		t.Fatalf("expected 1 unhedged attempt and healthy IP, got hits=%d stats=%+v bad=%v", hits.Load(), stats, edge.IsBadIP(artHost, ipA))
	}
}

func TestCoverFetchOptionsResolvedMaxTotalBudget(t *testing.T) {
	t.Parallel()
	if got := resolveCoverMaxTotalBudget(0, DefaultCoverTotalBudget, 0); got != DefaultCoverMaxTotalBudget {
		t.Fatalf("default max budget = %s, want %s", got, DefaultCoverMaxTotalBudget)
	}
	if got := resolveCoverMaxTotalBudget(5*time.Second, 5*time.Second, 0); got != 5*time.Second {
		t.Fatalf("explicit TotalBudget max budget = %s, want 5s", got)
	}
	if got := resolveCoverMaxTotalBudget(10*time.Second, 10*time.Second, 3*time.Second); got != 10*time.Second {
		t.Fatalf("clamped max budget = %s, want 10s", got)
	}
	if got := resolveCoverMaxTotalBudget(10*time.Second, 10*time.Second, 45*time.Second); got != 45*time.Second {
		t.Fatalf("explicit max budget = %s, want 45s", got)
	}
}

func TestCoverProgressExtendsBudgetUpToMaxTotalBudget(t *testing.T) {
	t.Parallel()
	const totalBytes = 640 << 10 // 10 x 64 KiB chunks over ~500ms (> 260ms TotalBudget, < 1.5s MaxTotalBudget)
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(totalBytes))
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		chunk := make([]byte, 64<<10)
		for sent := 0; sent < totalBytes; sent += len(chunk) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
				if _, err := w.Write(chunk); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: srv}, ipA)
	start := time.Now()
	data, ct, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{
		TotalBudget:    260 * time.Millisecond,
		AttemptTimeout: 200 * time.Millisecond,
		StallTimeout:   180 * time.Millisecond,
		Size:           "5000x5000",
	}, CoverPolicy{StagedHedging: true, MaxTotalBudget: 1500 * time.Millisecond})
	if err != nil || len(data) != totalBytes || ct != "image/png" {
		t.Fatalf("FetchCoverWithPolicy = (%d bytes, %q, %v), want (%d, image/png, nil)", len(data), ct, err, totalBytes)
	}
	if elapsed := time.Since(start); elapsed < 350*time.Millisecond {
		t.Fatalf("elapsed = %s, want > TotalBudget (260ms) to verify progress extension", elapsed)
	}
	if edge.IsBadIP(artHost, ipA) {
		t.Fatal("healthy slow IP was marked bad after progress-extended transfer")
	}
}

func TestCoverProgressBudgetCapsAtMaxTotalBudget(t *testing.T) {
	t.Parallel()
	const totalBytes = 2 << 20 // keeps streaming past MaxTotalBudget (550ms)
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(totalBytes))
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		chunk := make([]byte, 64<<10)
		for sent := 0; sent < totalBytes; sent += len(chunk) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
				if _, err := w.Write(chunk); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: srv}, ipA)
	start := time.Now()
	_, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{
		TotalBudget:    220 * time.Millisecond,
		AttemptTimeout: 180 * time.Millisecond,
		StallTimeout:   150 * time.Millisecond,
		Size:           "5000x5000",
	}, CoverPolicy{StagedHedging: true, MaxTotalBudget: 550 * time.Millisecond})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrCoverTimeout) {
		t.Fatalf("FetchCoverWithPolicy err = %v, want ErrCoverTimeout", err)
	}
	if elapsed < 450*time.Millisecond || elapsed > 1200*time.Millisecond {
		t.Fatalf("elapsed = %s, want near MaxTotalBudget (550ms)", elapsed)
	}
	if edge.IsBadIP(artHost, ipA) {
		t.Fatal("actively streaming IP must not be marked bad when MaxTotalBudget expires")
	}
}

func TestCoverIdleOrHeaderHangStillStopsAtBaseTotalBudget(t *testing.T) {
	t.Parallel()
	srv := artServer(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	edge := artEdge(t, map[string]*httptest.Server{ipA: srv}, ipA)
	start := time.Now()
	_, _, err := FetchCoverWithPolicy(t.Context(), edge, []string{artURL}, CoverFetchOptions{
		TotalBudget:    220 * time.Millisecond,
		AttemptTimeout: time.Second,
		StallTimeout:   time.Second,
		Size:           "5000x5000",
	}, CoverPolicy{StagedHedging: true, MaxTotalBudget: 2 * time.Second})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrCoverTimeout) {
		t.Fatalf("FetchCoverWithPolicy err = %v, want ErrCoverTimeout", err)
	}
	if elapsed < 180*time.Millisecond || elapsed > 600*time.Millisecond {
		t.Fatalf("header hang waited %s, want stop near base TotalBudget (220ms) instead of MaxTotalBudget (2s)", elapsed)
	}
}
