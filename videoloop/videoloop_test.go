//go:build !js

package videoloop

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"

	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/hls/fmp4"
	"github.com/SyngUp/amcore-hiro-go/subtitles"
)

func TestPrerollWindowBudgetCapAndExpiry(t *testing.T) {
	t.Parallel()

	t.Run("cap_accounting_and_racing_expiry", func(t *testing.T) {
		t.Parallel()
		window := &prerollWindow{budget: 2}
		var reads [5]int
		fetch := func(_ context.Context, i int) ([]byte, error) {
			reads[i]++
			switch i {
			case 3:
				// len=1, cap=3 > budget=2: must NOT be cached.
				return make([]byte, 1, 3), nil
			case 4:
				// Expiry races with completion of an already admitted request.
				window.expire()
			}
			return []byte{byte(i)}, nil
		}
		for _, i := range []int{0, 1, 1, 3, 3, 2, 1, 0, 4, 4, 0} {
			if _, err := window.read(t.Context(), i, fetch); err != nil {
				t.Fatal(err)
			}
		}
		if reads != [5]int{3, 1, 1, 2, 2} || len(window.parts) != 0 {
			t.Fatalf("unexpected fetches %v; retained %d parts", reads, len(window.parts))
		}
	})

	t.Run("max_parts_cap_8", func(t *testing.T) {
		t.Parallel()
		window := &prerollWindow{budget: 1024}
		var reads [9]int
		fetch := func(_ context.Context, i int) ([]byte, error) {
			reads[i]++
			return []byte{byte(i)}, nil
		}
		for i := range 9 {
			if _, err := window.read(t.Context(), i, fetch); err != nil {
				t.Fatal(err)
			}
		}
		if len(window.parts) != prerollMaxParts {
			t.Fatalf("len(parts) = %d, want %d", len(window.parts), prerollMaxParts)
		}
		// Entries 1..8 must hit cache; entry 0 was evicted.
		for i := 1; i < 9; i++ {
			if _, err := window.read(t.Context(), i, fetch); err != nil {
				t.Fatal(err)
			}
			if reads[i] != 1 {
				t.Fatalf("entry %d fetched %d times, want 1", i, reads[i])
			}
		}
		if _, err := window.read(t.Context(), 0, fetch); err != nil {
			t.Fatal(err)
		}
		if reads[0] != 2 {
			t.Fatalf("evicted entry 0 fetched %d times, want 2", reads[0])
		}
	})

	t.Run("expired_deduplicates_without_caching", func(t *testing.T) {
		t.Parallel()
		window := &prerollWindow{budget: 1024}
		window.expire()

		var calls atomic.Int32
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		fetch := func(_ context.Context, i int) ([]byte, error) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return []byte("seg-bytes"), nil
		}

		var (
			wg         sync.WaitGroup
			b1, b2     []byte
			err1, err2 error
		)
		wg.Go(func() {
			b1, err1 = window.read(t.Context(), 0, fetch)
		})
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("first fetch did not start")
		}
		wg.Go(func() {
			b2, err2 = window.read(t.Context(), 0, fetch)
		})
		// Give second waiter time to join FlightGroup before releasing.
		time.Sleep(30 * time.Millisecond)
		close(release)
		wg.Wait()

		if err1 != nil || err2 != nil {
			t.Fatalf("concurrent expired reads failed: err1=%v err2=%v", err1, err2)
		}
		if string(b1) != "seg-bytes" || string(b2) != "seg-bytes" {
			t.Fatalf("got (%q, %q), want seg-bytes", b1, b2)
		}
		if calls.Load() != 1 {
			t.Fatalf("expired window did not deduplicate in-flight fetches: calls=%d, want 1", calls.Load())
		}
		if len(window.parts) != 0 {
			t.Fatalf("expired window backfilled parts: len=%d", len(window.parts))
		}
		// Subsequent sequential read must re-fetch because window is expired.
		b3, err := window.read(t.Context(), 0, fetch)
		if err != nil || string(b3) != "seg-bytes" || calls.Load() != 2 {
			t.Fatalf("post-expiry sequential read: body=%q err=%v calls=%d", b3, err, calls.Load())
		}
	})
}

func TestServeHLSLeaderCancelFollowerGets200(t *testing.T) {
	t.Parallel()
	var initBuf bytes.Buffer
	if err := mp4ff.CreateEmptyInit().Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	var (
		v0Hits           atomic.Int32
		v0Canceled       atomic.Bool
		v0Started        = make(chan struct{}, 2)
		v0Release        = make(chan struct{})
		v1Started        = make(chan struct{}, 1)
		v1CanceledByPeer = make(chan struct{}, 1)
	)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init":
			_, _ = w.Write(initBuf.Bytes())
		case "/v0":
			v0Hits.Add(1)
			v0Started <- struct{}{}
			select {
			case <-v0Release:
				_, _ = w.Write([]byte("video-seg0-exact-bytes"))
			case <-r.Context().Done():
				v0Canceled.Store(true)
			}
		case "/v1":
			v1Started <- struct{}{}
			<-r.Context().Done()
			v1CanceledByPeer <- struct{}{}
		case "/a0":
			_, _ = w.Write([]byte("audio-seg0"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdn.Close()

	plan := &fmp4.Plan{
		Bandwidth: 3_000_000,
		Video: fmp4.Track{
			Codec: "avc1.640028",
			Init:  fmp4.Piece{URL: cdn.URL + "/init"},
			Segments: []fmp4.Piece{
				{URL: cdn.URL + "/v0", Duration: 6},
				{URL: cdn.URL + "/v1", Duration: 6},
			},
		},
		Audio: fmp4.Track{
			Codec: "mp4a.40.2",
			Init:  fmp4.Piece{URL: cdn.URL + "/init"},
			Segments: []fmp4.Piece{
				{URL: cdn.URL + "/a0", Duration: 6},
			},
		},
	}

	u, stop, err := ServeHLS(t.Context(), plan, HLSOptions{HTTPClient: cdn.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	base := strings.TrimSuffix(u, "master.m3u8")
	hc := &http.Client{Timeout: 5 * time.Second}

	// Leader starts fetching video/0.m4s.
	leaderCtx, leaderCancel := context.WithCancel(t.Context())
	defer leaderCancel()
	leaderDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(leaderCtx, http.MethodGet, base+"video/0.m4s", nil)
		if err != nil {
			leaderDone <- err
			return
		}
		resp, err := hc.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		leaderDone <- err
	}()

	select {
	case <-v0Started:
	case <-time.After(3 * time.Second):
		t.Fatal("leader did not start upstream fetch")
	}

	// Follower starts fetching the same segment and joins the shared flight.
	followerWrote := make(chan struct{}, 1)
	type followerResult struct {
		status       int
		cacheControl string
		body         string
		err          error
	}
	followerDone := make(chan followerResult, 1)
	go func() {
		trace := &httptrace.ClientTrace{
			WroteRequest: func(httptrace.WroteRequestInfo) {
				select {
				case followerWrote <- struct{}{}:
				default:
				}
			},
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, base+"video/0.m4s", nil)
		if err != nil {
			followerDone <- followerResult{err: err}
			return
		}
		resp, err := hc.Do(req)
		if err != nil {
			followerDone <- followerResult{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		followerDone <- followerResult{
			status:       resp.StatusCode,
			cacheControl: resp.Header.Get("Cache-Control"),
			body:         string(b),
			err:          err,
		}
	}()

	select {
	case <-followerWrote:
	case <-time.After(3 * time.Second):
		t.Fatal("follower did not send request")
	}
	// Let the loopback server route the follower request into FlightGroup.Do.
	time.Sleep(50 * time.Millisecond)

	// Cancel leader mid-flight; upstream fetch MUST continue for follower.
	leaderCancel()
	select {
	case err := <-leaderDone:
		if err == nil {
			t.Fatal("expected canceled leader request to return error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("leader did not exit after cancel")
	}
	time.Sleep(25 * time.Millisecond)
	if v0Canceled.Load() {
		t.Fatal("leader cancel aborted upstream fetch despite active follower")
	}

	close(v0Release)
	var fres followerResult
	select {
	case fres = <-followerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("follower did not complete after release")
	}
	if fres.err != nil || fres.status != http.StatusOK || fres.body != "video-seg0-exact-bytes" {
		t.Fatalf("follower = %+v, want 200 OK with exact bytes", fres)
	}
	if fres.cacheControl != "no-store" {
		t.Fatalf("follower Cache-Control = %q, want no-store", fres.cacheControl)
	}
	if v0Hits.Load() != 1 {
		t.Fatalf("upstream fetched %d times, want 1", v0Hits.Load())
	}

	// Complement: when the ONLY waiter cancels, upstream fetch IS canceled promptly.
	soloCtx, soloCancel := context.WithCancel(t.Context())
	soloDone := make(chan struct{})
	go func() {
		defer close(soloDone)
		req, _ := http.NewRequestWithContext(soloCtx, http.MethodGet, base+"video/1.m4s", nil)
		resp, err := hc.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-v1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("solo request did not reach CDN")
	}
	soloCancel()
	select {
	case <-v1CanceledByPeer:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream fetch was not canceled after last waiter exited")
	}
	<-soloDone
}

func TestServeHLSStopCancelsPrefetchAndBlocksCallbacks(t *testing.T) {
	t.Parallel()

	vInit, vSegs := buildCC1VideoFMP4(t, 10*time.Second, 6*time.Second, []string{"Hello"})
	var aInit bytes.Buffer
	if err := mp4ff.CreateEmptyInit().Encode(&aInit); err != nil {
		t.Fatal(err)
	}

	prefetchStarted := make(chan struct{}, 2)
	var prefetchCanceled atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v_init":
			_, _ = w.Write(vInit)
		case "/a_init":
			_, _ = w.Write(aInit.Bytes())
		case "/v0":
			_, _ = w.Write(vSegs[0])
		case "/v1_blocked", "/a1_blocked":
			prefetchStarted <- struct{}{}
			<-r.Context().Done()
			prefetchCanceled.Add(1)
		case "/a0":
			_, _ = w.Write([]byte("audio0"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdn.Close()

	plan := &fmp4.Plan{
		Bandwidth: 4_000_000,
		Video: fmp4.Track{
			Codec: "avc1.640028",
			Init:  fmp4.Piece{URL: cdn.URL + "/v_init"},
			Segments: []fmp4.Piece{
				{URL: cdn.URL + "/v0", Duration: 6},
				{URL: cdn.URL + "/v1_blocked", Duration: 6},
			},
		},
		Audio: fmp4.Track{
			Codec: "mp4a.40.2",
			Init:  fmp4.Piece{URL: cdn.URL + "/a_init"},
			Segments: []fmp4.Piece{
				{URL: cdn.URL + "/a0", Duration: 6},
				{URL: cdn.URL + "/a1_blocked", Duration: 6},
			},
		},
	}

	var (
		cbEntered          = make(chan struct{}, 1)
		cbFinished         atomic.Bool
		stopReturned       atomic.Bool
		callbacksAfterStop atomic.Int32
	)
	u, stop, err := ServeHLS(t.Context(), plan, HLSOptions{
		HTTPClient: cdn.Client(),
		StartAt:    7500 * time.Millisecond,
		OnMediaOrigin: func(time.Duration) {
			if stopReturned.Load() {
				callbacksAfterStop.Add(1)
			}
		},
		OnCaptions: func([]subtitles.Cue) {
			if stopReturned.Load() {
				callbacksAfterStop.Add(1)
				return
			}
			select {
			case cbEntered <- struct{}{}:
			default:
			}
			// Keep callback running briefly so stop() must wait for it.
			time.Sleep(60 * time.Millisecond)
			cbFinished.Store(true)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for both blocked background prefetches (video seg 1 + audio seg 1) to start.
	for range 2 {
		select {
		case <-prefetchStarted:
		case <-time.After(3 * time.Second):
			stop()
			t.Fatal("background prefetch did not start")
		}
	}

	// Trigger segment 0 so an OnCaptions callback is actively executing when stop() runs.
	base := strings.TrimSuffix(u, "master.m3u8")
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(base + "video/0.m4s")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()

	select {
	case <-cbEntered:
	case <-time.After(3 * time.Second):
		stop()
		t.Fatal("OnCaptions did not fire for segment 0")
	}

	startStop := time.Now()
	stop()
	elapsed := time.Since(startStop)
	stopReturned.Store(true)

	if elapsed >= time.Second {
		t.Fatalf("stop() took %v, want < 1s (must cancel blocked prefetch immediately, not wait for pieceTimeout)", elapsed)
	}
	if !cbFinished.Load() {
		t.Fatal("stop() returned while OnCaptions callback was still running")
	}
	if got := prefetchCanceled.Load(); got != 2 {
		t.Fatalf("prefetchCanceled = %d, want 2", got)
	}
	<-clientDone
	// Idempotent stop.
	stop()
	if got := callbacksAfterStop.Load(); got != 0 {
		t.Fatalf("callbacks fired after stop(): %d", got)
	}
}

func TestServeHLSCaptionsMonotonicAndOutsideSlots(t *testing.T) {
	t.Parallel()

	t.Run("monotonic_out_of_order", func(t *testing.T) {
		t.Parallel()
		const segDur = 4 * time.Second
		texts := []string{"S0", "S1", "S2", "S3"}
		vInit, vSegs := buildCC1VideoFMP4(t, 10*time.Second, segDur, texts)
		var aInit bytes.Buffer
		if err := mp4ff.CreateEmptyInit().Encode(&aInit); err != nil {
			t.Fatal(err)
		}

		// Control completion order: 3, then 1, then 2, then 0.
		reached := make([]chan struct{}, 4)
		release := make([]chan struct{}, 4)
		for i := range 4 {
			reached[i] = make(chan struct{}, 1)
			release[i] = make(chan struct{})
		}

		cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v_init":
				_, _ = w.Write(vInit)
			case "/a_init":
				_, _ = w.Write(aInit.Bytes())
			case "/a0":
				_, _ = w.Write([]byte("audio"))
			default:
				if idxStr, ok := strings.CutPrefix(r.URL.Path, "/v"); ok {
					idx, err := strconv.Atoi(idxStr)
					if err == nil && idx >= 0 && idx < len(vSegs) {
						reached[idx] <- struct{}{}
						<-release[idx]
						_, _ = w.Write(vSegs[idx])
						return
					}
				}
				http.NotFound(w, r)
			}
		}))
		defer cdn.Close()

		segs := make([]fmp4.Piece, len(vSegs))
		for i := range segs {
			segs[i] = fmp4.Piece{URL: cdn.URL + "/v" + strconv.Itoa(i), Duration: segDur.Seconds()}
		}
		plan := &fmp4.Plan{
			Bandwidth: 4_000_000,
			Video: fmp4.Track{
				Codec:    "avc1.640028",
				Init:     fmp4.Piece{URL: cdn.URL + "/v_init"},
				Segments: segs,
			},
			Audio: fmp4.Track{
				Codec:    "mp4a.40.2",
				Init:     fmp4.Piece{URL: cdn.URL + "/a_init"},
				Segments: []fmp4.Piece{{URL: cdn.URL + "/a0", Duration: 16}},
			},
		}

		var (
			recMu     sync.Mutex
			inCB      atomic.Int32
			maxConcCB atomic.Int32
			origins   []time.Duration
			snapshots [][]subtitles.Cue
		)
		u, stop, err := ServeHLS(t.Context(), plan, HLSOptions{
			HTTPClient: cdn.Client(),
			OnMediaOrigin: func(origin time.Duration) {
				recMu.Lock()
				origins = append(origins, origin)
				recMu.Unlock()
			},
			OnCaptions: func(cues []subtitles.Cue) {
				cur := inCB.Add(1)
				for {
					prev := maxConcCB.Load()
					if cur <= prev || maxConcCB.CompareAndSwap(prev, cur) {
						break
					}
				}
				// Brief sleep encourages concurrent segment finishes to queue behind deliverMu.
				time.Sleep(15 * time.Millisecond)
				recMu.Lock()
				snapshots = append(snapshots, slices.Clone(cues))
				recMu.Unlock()
				inCB.Add(-1)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		base := strings.TrimSuffix(u, "master.m3u8")
		hc := &http.Client{Timeout: 5 * time.Second}
		var wg sync.WaitGroup
		for i := range 4 {
			idx := i
			wg.Go(func() {
				resp, err := hc.Get(base + "video/" + strconv.Itoa(idx) + ".m4s")
				if err != nil {
					t.Errorf("GET video/%d.m4s: %v", idx, err)
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET video/%d.m4s status = %d", idx, resp.StatusCode)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
			})
		}

		for i := range 4 {
			select {
			case <-reached[i]:
			case <-time.After(3 * time.Second):
				t.Fatalf("segment %d did not reach CDN", i)
			}
		}
		for _, idx := range []int{3, 1, 2, 0} {
			close(release[idx])
			time.Sleep(5 * time.Millisecond)
		}
		wg.Wait()

		if maxConcCB.Load() > 1 {
			t.Fatalf("OnCaptions ran concurrently (max=%d), must be serialized", maxConcCB.Load())
		}
		recMu.Lock()
		defer recMu.Unlock()
		if len(origins) != 1 || origins[0] != 10*time.Second {
			t.Fatalf("OnMediaOrigin calls = %v, want [10s]", origins)
		}
		if len(snapshots) == 0 {
			t.Fatal("OnCaptions was never invoked")
		}
		for i := 1; i < len(snapshots); i++ {
			prev, cur := snapshots[i-1], snapshots[i]
			if len(cur) < len(prev) {
				t.Fatalf("caption snapshot regressed at %d: %d -> %d", i, len(prev), len(cur))
			}
			for _, pc := range prev {
				if !slices.ContainsFunc(cur, func(cc subtitles.Cue) bool { return cc.Text == pc.Text }) {
					t.Fatalf("caption snapshot %d lost cue %q: prev=%+v cur=%+v", i, pc.Text, prev, cur)
				}
			}
		}
		final := snapshots[len(snapshots)-1]
		if len(final) != 4 {
			t.Fatalf("final cues = %+v, want 4", final)
		}
		for i, wantText := range texts {
			wantStart := time.Duration(i)*segDur + time.Second
			wantEnd := wantStart + time.Second
			if final[i].Text != wantText || final[i].Start != wantStart || final[i].End != wantEnd {
				t.Fatalf("cue[%d] = %+v, want %q [%v..%v]", i, final[i], wantText, wantStart, wantEnd)
			}
		}
	})

	t.Run("outside_slots", func(t *testing.T) {
		t.Parallel()
		vInit, vSegs := buildCC1VideoFMP4(t, 10*time.Second, 4*time.Second, []string{"Hold"})
		var aInit bytes.Buffer
		if err := mp4ff.CreateEmptyInit().Encode(&aInit); err != nil {
			t.Fatal(err)
		}

		slotProbeEntered := make(chan struct{}, maxConcurrentCDNReads)
		releaseProbes := make(chan struct{})
		cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v_init":
				_, _ = w.Write(vInit)
			case "/a_init":
				_, _ = w.Write(aInit.Bytes())
			case "/v0":
				_, _ = w.Write(vSegs[0])
			case "/probe":
				slotProbeEntered <- struct{}{}
				<-releaseProbes
				_, _ = w.Write([]byte("probe-ok"))
			case "/a0":
				_, _ = w.Write([]byte("audio"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer cdn.Close()

		segs := []fmp4.Piece{{URL: cdn.URL + "/v0", Duration: 4}}
		for range maxConcurrentCDNReads {
			segs = append(segs, fmp4.Piece{URL: cdn.URL + "/probe", Duration: 4})
		}
		plan := &fmp4.Plan{
			Bandwidth: 4_000_000,
			Video: fmp4.Track{
				Codec:    "avc1.640028",
				Init:     fmp4.Piece{URL: cdn.URL + "/v_init"},
				Segments: segs,
			},
			Audio: fmp4.Track{
				Codec:    "mp4a.40.2",
				Init:     fmp4.Piece{URL: cdn.URL + "/a_init"},
				Segments: []fmp4.Piece{{URL: cdn.URL + "/a0", Duration: 4}},
			},
		}

		inCallback := make(chan struct{}, 1)
		releaseCallback := make(chan struct{})
		u, stop, err := ServeHLS(t.Context(), plan, HLSOptions{
			HTTPClient: cdn.Client(),
			OnCaptions: func([]subtitles.Cue) {
				select {
				case inCallback <- struct{}{}:
				default:
				}
				<-releaseCallback
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		base := strings.TrimSuffix(u, "master.m3u8")
		hc := &http.Client{Timeout: 5 * time.Second}
		var wg sync.WaitGroup
		wg.Go(func() {
			resp, err := hc.Get(base + "video/0.m4s")
			if err != nil {
				t.Errorf("GET video/0.m4s: %v", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET video/0.m4s status = %d", resp.StatusCode)
			}
		})

		select {
		case <-inCallback:
		case <-time.After(3 * time.Second):
			t.Fatal("OnCaptions was not entered")
		}

		// While OnCaptions is blocked, ALL 4 CDN slots must be free!
		for i := 1; i <= maxConcurrentCDNReads; i++ {
			idx := i
			wg.Go(func() {
				resp, err := hc.Get(base + "video/" + strconv.Itoa(idx) + ".m4s")
				if err != nil {
					t.Errorf("GET video/%d.m4s: %v", idx, err)
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET video/%d.m4s status = %d", idx, resp.StatusCode)
				}
			})
		}
		for i := range maxConcurrentCDNReads {
			select {
			case <-slotProbeEntered:
			case <-time.After(2 * time.Second):
				close(releaseCallback)
				close(releaseProbes)
				t.Fatalf("only %d/%d CDN slots available while OnCaptions blocked (caption extraction/callback held a slot)", i, maxConcurrentCDNReads)
			}
		}

		close(releaseCallback)
		close(releaseProbes)
		wg.Wait()
	})
}

func TestServeHLSSeekStartAtSingleflightAndPlaylist(t *testing.T) {
	t.Parallel()

	// Unit-check vodPlaylist edge cases: sub-1s TARGETDURATION clamp and <=0 duration fallback.
	shortPL := vodPlaylist(fmp4.Track{
		Codec:    "avc1.640028",
		Segments: []fmp4.Piece{{Duration: 0.4}},
	}, 0)
	if !strings.Contains(shortPL, "#EXT-X-TARGETDURATION:1\n") {
		t.Fatalf("short segment playlist missing TARGETDURATION:1:\n%s", shortPL)
	}
	fallbackPL := vodPlaylist(fmp4.Track{
		Codec:    "avc1.640028",
		Segments: []fmp4.Piece{{Duration: 0}},
	}, 0)
	if !strings.Contains(fallbackPL, "#EXT-X-TARGETDURATION:6\n") || !strings.Contains(fallbackPL, "#EXTINF:6.000000,\n0.m4s\n") {
		t.Fatalf("non-positive duration fallback failed:\n%s", fallbackPL)
	}

	// Validation errors.
	if _, _, err := ServeHLS(t.Context(), nil, HLSOptions{}); err == nil {
		t.Fatal("expected error for nil plan")
	}
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if _, _, err := ServeHLS(canceledCtx, &fmp4.Plan{}, HLSOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}

	var initBuf bytes.Buffer
	if err := mp4ff.CreateEmptyInit().Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	var (
		seg0Hits      atomic.Int32
		seg1VideoHits atomic.Int32
		seg1AudioHits atomic.Int32
		prefetchStart = make(chan struct{}, 2)
		releaseSeg1   = make(chan struct{})
		blockedStart  = make(chan struct{}, maxConcurrentCDNReads+4)
	)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init":
			_, _ = w.Write(initBuf.Bytes())
		case "/v0", "/a0":
			seg0Hits.Add(1)
			_, _ = w.Write([]byte("seg0"))
		case "/v1":
			seg1VideoHits.Add(1)
			prefetchStart <- struct{}{}
			<-releaseSeg1
			_, _ = w.Write([]byte("video-seg1"))
		case "/a1":
			seg1AudioHits.Add(1)
			prefetchStart <- struct{}{}
			<-releaseSeg1
			_, _ = w.Write([]byte("audio-seg1"))
		case "/blocked":
			blockedStart <- struct{}{}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdn.Close()

	plan := &fmp4.Plan{
		Bandwidth: 4_000_000,
		Video: fmp4.Track{
			Codec: "hvc1.1.6.L120.90",
			Init:  fmp4.Piece{URL: cdn.URL + "/init"},
			Segments: []fmp4.Piece{
				{URL: cdn.URL + "/v0", Duration: 6},
				{URL: cdn.URL + "/v1", Duration: 6},
			},
		},
		Audio: fmp4.Track{
			Codec: "mp4a.40.2",
			Init:  fmp4.Piece{URL: cdn.URL + "/init"},
			Segments: []fmp4.Piece{
				{URL: cdn.URL + "/a0", Duration: 6},
				{URL: cdn.URL + "/a1", Duration: 6},
				{URL: cdn.URL + "/blocked", Duration: 6},
				{URL: cdn.URL + "/blocked", Duration: 6},
				{URL: cdn.URL + "/blocked", Duration: 6},
				{URL: cdn.URL + "/blocked", Duration: 6},
				{URL: cdn.URL + "/blocked", Duration: 6},
				{URL: cdn.URL + "/blocked", Duration: 6},
			},
		},
	}

	u, stop, err := ServeHLS(t.Context(), plan, HLSOptions{
		HTTPClient: cdn.Client(),
		StartAt:    7500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	for range 2 {
		select {
		case <-prefetchStart:
		case <-time.After(3 * time.Second):
			t.Fatal("target segments were not prefetched")
		}
	}

	hc := &http.Client{Timeout: 5 * time.Second}
	get := func(target string) string {
		t.Helper()
		resp, err := hc.Get(target)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status=%d err=%v", target, resp.StatusCode, err)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s Cache-Control = %q, want no-store", target, cc)
		}
		if bytes.Contains(b, []byte(cdn.URL)) {
			t.Fatalf("GET %s leaked CDN URL", target)
		}
		return string(b)
	}

	masterBody := get(u)
	if !strings.Contains(masterBody, "#EXT-X-START:TIME-OFFSET=7.500,PRECISE=YES") {
		t.Fatalf("master missing #EXT-X-START:\n%s", masterBody)
	}
	masterPL, err := hls.ParseMasterPlaylist(masterBody, u)
	if err != nil || len(masterPL.Variants) != 1 || len(masterPL.AudioRenditions("")) != 1 {
		t.Fatalf("ParseMasterPlaylist: %v (%+v)", err, masterPL)
	}

	base := strings.TrimSuffix(u, "master.m3u8")
	videoBody := get(base + "video/index.m3u8")
	for _, want := range []string{
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:6",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-START:TIME-OFFSET=7.500,PRECISE=YES",
		`#EXT-X-MAP:URI="init.mp4"`,
		"0.m4s",
		"1.m4s",
		"#EXT-X-ENDLIST",
	} {
		if !strings.Contains(videoBody, want) {
			t.Fatalf("video playlist missing %q:\n%s", want, videoBody)
		}
	}
	if len(get(base+"video/init.mp4")) == 0 || len(get(base+"audio/init.mp4")) == 0 {
		t.Fatal("init.mp4 returned empty body")
	}

	// Singleflight across background prefetch + 3 concurrent clients.
	var wg sync.WaitGroup
	got := make([]string, 3)
	for i := range got {
		idx := i
		wg.Go(func() {
			got[idx] = get(base + "video/1.m4s")
		})
	}
	time.Sleep(40 * time.Millisecond)
	close(releaseSeg1)
	wg.Wait()
	for i, body := range got {
		if body != "video-seg1" {
			t.Fatalf("caller %d got %q, want video-seg1", i, body)
		}
	}
	if gotAudio := get(base + "audio/1.m4s"); gotAudio != "audio-seg1" {
		t.Fatalf("audio/1.m4s = %q, want audio-seg1", gotAudio)
	}
	if seg0Hits.Load() != 0 {
		t.Fatalf("segment 0 fetched %d times during StartAt switch, want 0", seg0Hits.Load())
	}
	if seg1VideoHits.Load() != 1 || seg1AudioHits.Load() != 1 {
		t.Fatalf("singleflight broken: video=%d audio=%d, want 1 each", seg1VideoHits.Load(), seg1AudioHits.Load())
	}

	// Verify 4-slot CDN cap across 6 concurrent blocked segment fetches.
	var blockedWG sync.WaitGroup
	for _, segIdx := range []int{2, 3, 4, 5, 6, 7} {
		idx := segIdx
		blockedWG.Go(func() {
			resp, err := hc.Get(base + "audio/" + strconv.Itoa(idx) + ".m4s")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		})
	}
	for range maxConcurrentCDNReads {
		select {
		case <-blockedStart:
		case <-time.After(3 * time.Second):
			t.Fatal("did not fill 4 CDN slots")
		}
	}
	time.Sleep(30 * time.Millisecond)
	if len(blockedStart) != 0 {
		t.Fatalf("exceeded 4-slot CDN cap: %d extra concurrent requests", len(blockedStart))
	}

	stop()
	blockedWG.Wait()
	stop() // idempotent

	if resp, err := hc.Get(u); err == nil {
		resp.Body.Close()
		t.Fatal("loopback still open after stop()")
	}
}

func TestServeClassicLoopbackRangeAndPrefixCache(t *testing.T) {
	t.Parallel()

	vKey := bytes.Repeat([]byte{0x11}, 16)
	vIV := bytes.Repeat([]byte{0x22}, 16)
	aKey := bytes.Repeat([]byte{0x33}, 16)
	aIV := bytes.Repeat([]byte{0x44}, 16)
	keys := map[string]classic.TrackKey{
		"video": {Key: vKey, IV: vIV},
		"audio": {Key: aKey, IV: aIV},
	}

	// Validation errors.
	if _, _, err := ServeClassic(t.Context(), ClassicOptions{FileSize: 100, Keys: keys}); err == nil {
		t.Fatal("expected error for empty MediaURL")
	}
	if _, _, err := ServeClassic(t.Context(), ClassicOptions{MediaURL: "http://example.invalid/mv.m4v", FileSize: 0, Keys: keys}); err == nil {
		t.Fatal("expected error for non-positive FileSize")
	}
	if _, _, err := ServeClassic(t.Context(), ClassicOptions{MediaURL: "http://example.invalid/mv.m4v", FileSize: 100}); err == nil {
		t.Fatal("expected error for empty Keys")
	}
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if _, _, err := ServeClassic(canceledCtx, ClassicOptions{MediaURL: "http://example.invalid/mv.m4v", FileSize: 100, Keys: keys}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}

	enc := buildSyntheticClassicEncryptedMP4(t, vKey, vIV, aKey, aIV)
	wantClear, _, err := classic.DecryptMP4(enc, keys, true)
	if err != nil {
		t.Fatalf("classic.DecryptMP4: %v", err)
	}

	var prefixHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/classic.m4v" {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			prefixHits.Add(1)
		}
		http.ServeContent(w, r, "classic.m4v", time.Time{}, bytes.NewReader(enc))
	}))
	defer cdn.Close()

	var cache fmp4.InitCache
	u1, stop1, err := ServeClassic(t.Context(), ClassicOptions{
		MediaURL:   cdn.URL + "/classic.m4v",
		FileSize:   int64(len(enc)),
		Keys:       keys,
		HTTPClient: cdn.Client(),
		InitCache:  &cache,
	})
	if err != nil {
		t.Fatalf("ServeClassic 1: %v", err)
	}
	defer stop1()

	if prefixHits.Load() == 0 {
		t.Fatal("expected initial prefix Range read")
	}

	hc := &http.Client{Timeout: 5 * time.Second}
	fetchRange := func(target, rng string) (int, string, string, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("GET %s (%s): %v", target, rng, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"), b
	}

	// Prefix Range read (0..63).
	st, ct, cc, head := fetchRange(u1, "bytes=0-63")
	if st != http.StatusPartialContent || ct != "video/mp4" || cc != "no-store" || !bytes.Equal(head, wantClear[:64]) {
		t.Fatalf("prefix range: status=%d ct=%q cc=%q match=%v", st, ct, cc, bytes.Equal(head, wantClear[:64]))
	}

	// Mid-file Range read inside mdat.
	midStart := len(wantClear) / 2
	midEnd := min(len(wantClear)-1, midStart+1023)
	st, ct, cc, mid := fetchRange(u1, "bytes="+strconv.Itoa(midStart)+"-"+strconv.Itoa(midEnd))
	if st != http.StatusPartialContent || ct != "video/mp4" || cc != "no-store" || !bytes.Equal(mid, wantClear[midStart:midEnd+1]) {
		t.Fatalf("mid range: status=%d ct=%q cc=%q match=%v", st, ct, cc, bytes.Equal(mid, wantClear[midStart:midEnd+1]))
	}

	// Full GET matches classic.DecryptMP4 byte-for-byte.
	st, ct, cc, full := fetchRange(u1, "")
	if st != http.StatusOK || ct != "video/mp4" || cc != "no-store" || !bytes.Equal(full, wantClear) {
		t.Fatalf("full GET: status=%d ct=%q cc=%q len=%d want=%d match=%v", st, ct, cc, len(full), len(wantClear), bytes.Equal(full, wantClear))
	}

	// Second ServeClassic open with warm InitCache must reuse cached prefix (0 new upstream prefix reads).
	beforeReopen := prefixHits.Load()
	u2, stop2, err := ServeClassic(t.Context(), ClassicOptions{
		MediaURL:   cdn.URL + "/classic.m4v",
		FileSize:   int64(len(enc)),
		Keys:       keys,
		HTTPClient: cdn.Client(),
		InitCache:  &cache,
	})
	if err != nil {
		t.Fatalf("ServeClassic 2: %v", err)
	}
	if prefixHits.Load() != beforeReopen {
		t.Fatalf("InitCache missed on second ServeClassic open: prefix hits %d -> %d", beforeReopen, prefixHits.Load())
	}
	st, _, cc, head2 := fetchRange(u2, "bytes=0-127")
	if st != http.StatusPartialContent || cc != "no-store" || !bytes.Equal(head2, wantClear[:128]) {
		t.Fatalf("second loopback range failed: status=%d cc=%q match=%v", st, cc, bytes.Equal(head2, wantClear[:128]))
	}
	stop2()

	stop1()
	stop1() // idempotent
	if resp, err := hc.Get(u1); err == nil {
		resp.Body.Close()
		t.Fatal("classic loopback still open after stop()")
	}

	// Verify cachedPrefixRangeSource bypasses InitCache at offset >= 1 MiB.
	var beyondCalls atomic.Int32
	beyondSrc := cachedPrefixRangeSource{
		base: rangeSourceFunc(func(_ context.Context, offset, length int64) ([]byte, error) {
			beyondCalls.Add(1)
			return bytes.Repeat([]byte{0xAB}, int(length)), nil
		}),
		url:   "http://example.invalid/large.m4v",
		cache: &cache,
	}
	for range 2 {
		if _, err := beyondSrc.ReadRange(t.Context(), classicPrefixCacheLimit, 64); err != nil {
			t.Fatal(err)
		}
	}
	if beyondCalls.Load() != 2 {
		t.Fatalf("offset >= 1 MiB should bypass InitCache: calls=%d, want 2", beyondCalls.Load())
	}
}

type rangeSourceFunc func(ctx context.Context, offset, length int64) ([]byte, error)

func (f rangeSourceFunc) ReadRange(ctx context.Context, offset, length int64) ([]byte, error) {
	return f(ctx, offset, length)
}

// --- Test fixtures ---

func makeCdatSample(pairs ...[2]byte) []byte {
	body := make([]byte, 0, len(pairs)*2)
	for _, p := range pairs {
		body = append(body, p[0], p[1])
	}
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], "cdat")
	copy(out[8:], body)
	return out
}

func buildCC1VideoFMP4(t *testing.T, baseOrigin, segDur time.Duration, cueTexts []string) (initBytes []byte, segs [][]byte) {
	t.Helper()
	const (
		videTS uint32 = 24000
		clcpTS uint32 = 30000
	)
	init := mp4ff.CreateEmptyInit()
	init.AddEmptyTrack(videTS, "vide", "eng")
	avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
	vse := mp4ff.CreateVisualSampleEntryBox("avc1", 1920, 1080, avcC)
	init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AddChild(vse)

	init.AddEmptyTrack(clcpTS, "subt", "eng")
	init.Moov.Traks[1].Mdia.Hdlr.HandlerType = "clcp"
	c608Raw := []byte{0, 0, 0, 16, 'c', '6', '0', '8', 0, 0, 0, 0, 0, 0, 0, 1}
	c608, err := mp4ff.DecodeBox(0, bytes.NewReader(c608Raw))
	if err != nil {
		t.Fatal(err)
	}
	init.Moov.Traks[1].Mdia.Minf.Stbl.Stsd.AddChild(c608)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	durSec := segDur.Seconds()
	originSec := baseOrigin.Seconds()
	for i, text := range cueTexts {
		segStartSec := originSec + float64(i)*durSec

		vFrag, err := mp4ff.CreateFragment(uint32(i*2+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		vFrag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 1001, Size: 8},
			DecodeTime: uint64(segStartSec * float64(videTS)),
			Data:       []byte{0, 0, 0, 4, 0x65, 1, 2, byte(i)},
		})

		pairs := [][2]byte{
			{0x14, 0x20}, // RCL
			{0x14, 0x2E}, // ENM
			{0x14, 0x70}, // PAC row 15
		}
		for j := 0; j < len(text); j += 2 {
			b1 := text[j]
			var b2 byte
			if j+1 < len(text) {
				b2 = text[j+1]
			}
			pairs = append(pairs, [2]byte{b1, b2})
		}
		pairs = append(pairs, [2]byte{0x14, 0x2F}) // EOC

		cStart := makeCdatSample(pairs...)
		cClear := makeCdatSample([2]byte{0x14, 0x2C}) // EDM

		cFrag, err := mp4ff.CreateFragment(uint32(i*2+2), 2)
		if err != nil {
			t.Fatal(err)
		}
		ccStartTicks := uint64((segStartSec + 1.0) * float64(clcpTS))
		cFrag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: clcpTS, Size: uint32(len(cStart))},
			DecodeTime: ccStartTicks,
			Data:       cStart,
		})
		cFrag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: clcpTS, Size: uint32(len(cClear))},
			DecodeTime: ccStartTicks + uint64(clcpTS),
			Data:       cClear,
		})

		var sb bytes.Buffer
		if err := vFrag.Encode(&sb); err != nil {
			t.Fatal(err)
		}
		if err := cFrag.Encode(&sb); err != nil {
			t.Fatal(err)
		}
		segs = append(segs, sb.Bytes())
	}
	return initBuf.Bytes(), segs
}

func buildSyntheticClassicEncryptedMP4(t *testing.T, vKey, vIV, aKey, aIV []byte) []byte {
	t.Helper()

	encryptVideo := func(sample []byte) {
		blk, err := aes.NewCipher(vKey)
		if err != nil {
			t.Fatal(err)
		}
		type span struct{ pos, n int }
		var chunks []span
		total := 0
		for pos := 16; pos < len(sample); pos += 512 {
			rem := min(len(sample)-pos, 32)
			nblk := (rem / aes.BlockSize) * aes.BlockSize
			if nblk > 0 {
				chunks = append(chunks, span{pos, nblk})
				total += nblk
			}
		}
		if total == 0 {
			return
		}
		buf := make([]byte, total)
		cursor := 0
		for _, c := range chunks {
			copy(buf[cursor:cursor+c.n], sample[c.pos:c.pos+c.n])
			cursor += c.n
		}
		cipher.NewCBCEncrypter(blk, vIV).CryptBlocks(buf, buf)
		cursor = 0
		for _, c := range chunks {
			copy(sample[c.pos:c.pos+c.n], buf[cursor:cursor+c.n])
			cursor += c.n
		}
	}
	encryptAudio := func(sample []byte) {
		blk, err := aes.NewCipher(aKey)
		if err != nil {
			t.Fatal(err)
		}
		nblk := (len(sample) / aes.BlockSize) * aes.BlockSize
		if nblk > 0 {
			cipher.NewCBCEncrypter(blk, aIV).CryptBlocks(sample[:nblk], sample[:nblk])
		}
	}

	makeBox := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	makeFullBox := func(typ string, version byte, flags uint32, payload []byte) []byte {
		body := make([]byte, 4+len(payload))
		body[0] = version
		body[1] = byte(flags >> 16)
		body[2] = byte(flags >> 8)
		body[3] = byte(flags)
		copy(body[4:], payload)
		return makeBox(typ, body)
	}
	concat := func(parts ...[]byte) []byte {
		var b bytes.Buffer
		for _, p := range parts {
			b.Write(p)
		}
		return b.Bytes()
	}

	encVideo := make([][]byte, 6)
	for i := range encVideo {
		buf := make([]byte, 1200+i*128)
		for j := range buf {
			buf[j] = byte((i*31 + j*7 + 3) & 0xff)
		}
		encryptVideo(buf)
		encVideo[i] = buf
	}
	encAudio := make([][]byte, 8)
	for i := range encAudio {
		buf := make([]byte, 160+i*16)
		for j := range buf {
			buf[j] = byte((i*53 + j*11 + 9) & 0xff)
		}
		encryptAudio(buf)
		encAudio[i] = buf
	}

	var mdatPayload bytes.Buffer
	vRel := make([]int, len(encVideo))
	aRel := make([]int, len(encAudio))
	vSizes := make([]uint32, len(encVideo))
	aSizes := make([]uint32, len(encAudio))
	for i, s := range encVideo {
		vRel[i] = mdatPayload.Len()
		vSizes[i] = uint32(len(s))
		mdatPayload.Write(s)
	}
	for i, s := range encAudio {
		aRel[i] = mdatPayload.Len()
		aSizes[i] = uint32(len(s))
		mdatPayload.Write(s)
	}

	var ftypBody bytes.Buffer
	ftypBody.WriteString("M4V ")
	ftypBody.Write([]byte{0, 0, 0, 0})
	ftypBody.WriteString("M4P mp42isom")
	ftyp := makeBox("ftyp", ftypBody.Bytes())
	mdat := makeBox("mdat", mdatPayload.Bytes())

	makeStblCommon := func(stsd []byte, count, delta uint32, sizes, offsets []uint32) []byte {
		sttsP := make([]byte, 12)
		binary.BigEndian.PutUint32(sttsP[0:4], 1)
		binary.BigEndian.PutUint32(sttsP[4:8], count)
		binary.BigEndian.PutUint32(sttsP[8:12], delta)

		stscP := make([]byte, 16)
		binary.BigEndian.PutUint32(stscP[0:4], 1)
		binary.BigEndian.PutUint32(stscP[4:8], 1)
		binary.BigEndian.PutUint32(stscP[8:12], 1)
		binary.BigEndian.PutUint32(stscP[12:16], 1)

		stszP := make([]byte, 8+len(sizes)*4)
		binary.BigEndian.PutUint32(stszP[4:8], uint32(len(sizes)))
		for i, sz := range sizes {
			binary.BigEndian.PutUint32(stszP[8+i*4:12+i*4], sz)
		}

		stcoP := make([]byte, 4+len(offsets)*4)
		binary.BigEndian.PutUint32(stcoP[0:4], uint32(len(offsets)))
		for i, off := range offsets {
			binary.BigEndian.PutUint32(stcoP[4+i*4:8+i*4], off)
		}
		return makeBox("stbl", concat(
			stsd,
			makeFullBox("stts", 0, 0, sttsP),
			makeFullBox("stsc", 0, 0, stscP),
			makeFullBox("stsz", 0, 0, stszP),
			makeFullBox("stco", 0, 0, stcoP),
		))
	}

	makeDinf := func() []byte {
		urlBox := makeFullBox("url ", 0, 1, nil)
		drefP := make([]byte, 4+len(urlBox))
		binary.BigEndian.PutUint32(drefP[0:4], 1)
		copy(drefP[4:], urlBox)
		return makeBox("dinf", makeFullBox("dref", 0, 0, drefP))
	}

	makeTkhd := func(id, dur, w, h uint32, isAudio bool) []byte {
		p := make([]byte, 80)
		binary.BigEndian.PutUint32(p[8:12], id)
		binary.BigEndian.PutUint32(p[16:20], dur)
		if isAudio {
			binary.BigEndian.PutUint16(p[32:34], 0x0100)
		}
		binary.BigEndian.PutUint32(p[36:40], 0x00010000)
		binary.BigEndian.PutUint32(p[52:56], 0x00010000)
		binary.BigEndian.PutUint32(p[68:72], 0x40000000)
		binary.BigEndian.PutUint32(p[72:76], w<<16)
		binary.BigEndian.PutUint32(p[76:80], h<<16)
		return makeFullBox("tkhd", 0, 3, p)
	}

	makeMdhd := func(ts, dur uint32) []byte {
		p := make([]byte, 20)
		binary.BigEndian.PutUint32(p[8:12], ts)
		binary.BigEndian.PutUint32(p[12:16], dur)
		binary.BigEndian.PutUint16(p[16:18], 0x55c4)
		return makeFullBox("mdhd", 0, 0, p)
	}

	makeHdlr := func(handler string) []byte {
		p := make([]byte, 21)
		copy(p[4:8], handler)
		return makeFullBox("hdlr", 0, 0, p)
	}

	buildMoov := func(mdatDataStart int) []byte {
		vOffsets := make([]uint32, len(vRel))
		for i, rel := range vRel {
			vOffsets[i] = uint32(mdatDataStart + rel)
		}
		aOffsets := make([]uint32, len(aRel))
		for i, rel := range aRel {
			aOffsets[i] = uint32(mdatDataStart + rel)
		}

		mvhdP := make([]byte, 96)
		binary.BigEndian.PutUint32(mvhdP[8:12], 90000)
		binary.BigEndian.PutUint32(mvhdP[12:16], 3000*uint32(len(encVideo)))
		binary.BigEndian.PutUint32(mvhdP[16:20], 0x00010000)
		binary.BigEndian.PutUint16(mvhdP[20:22], 0x0100)
		binary.BigEndian.PutUint32(mvhdP[32:36], 0x00010000)
		binary.BigEndian.PutUint32(mvhdP[48:52], 0x00010000)
		binary.BigEndian.PutUint32(mvhdP[64:68], 0x40000000)
		binary.BigEndian.PutUint32(mvhdP[92:96], 3)
		mvhd := makeFullBox("mvhd", 0, 0, mvhdP)

		// Video trak (drmi + sinf/frma=avc1).
		vseHdr := make([]byte, 78)
		binary.BigEndian.PutUint16(vseHdr[6:8], 1)
		binary.BigEndian.PutUint16(vseHdr[24:26], 1920)
		binary.BigEndian.PutUint16(vseHdr[26:28], 1080)
		binary.BigEndian.PutUint32(vseHdr[28:32], 0x00480000)
		binary.BigEndian.PutUint32(vseHdr[32:36], 0x00480000)
		binary.BigEndian.PutUint16(vseHdr[40:42], 1)
		binary.BigEndian.PutUint16(vseHdr[74:76], 0x0018)
		binary.BigEndian.PutUint16(vseHdr[76:78], 0xffff)
		vEntry := makeBox("drmi", concat(vseHdr, makeBox("sinf", makeBox("frma", []byte("avc1")))))
		vStsdP := make([]byte, 4+len(vEntry))
		binary.BigEndian.PutUint32(vStsdP[0:4], 1)
		copy(vStsdP[4:], vEntry)
		vDur := uint32(len(encVideo)) * 3000
		vTrak := makeBox("trak", concat(
			makeTkhd(1, vDur, 1920, 1080, false),
			makeBox("mdia", concat(
				makeMdhd(90000, vDur),
				makeHdlr("vide"),
				makeBox("minf", concat(
					makeFullBox("vmhd", 0, 1, make([]byte, 8)),
					makeDinf(),
					makeStblCommon(makeFullBox("stsd", 0, 0, vStsdP), uint32(len(encVideo)), 3000, vSizes, vOffsets),
				)),
			)),
		))

		// Audio trak (drms + sinf/frma=mp4a).
		aseHdr := make([]byte, 28)
		binary.BigEndian.PutUint16(aseHdr[6:8], 1)
		binary.BigEndian.PutUint16(aseHdr[16:18], 2)
		binary.BigEndian.PutUint16(aseHdr[18:20], 16)
		binary.BigEndian.PutUint32(aseHdr[24:28], 48000<<16)
		aEntry := makeBox("drms", concat(aseHdr, makeBox("sinf", makeBox("frma", []byte("mp4a")))))
		aStsdP := make([]byte, 4+len(aEntry))
		binary.BigEndian.PutUint32(aStsdP[0:4], 1)
		copy(aStsdP[4:], aEntry)
		aDur := uint32(len(encAudio)) * 1024
		aTrak := makeBox("trak", concat(
			makeTkhd(2, aDur, 0, 0, true),
			makeBox("mdia", concat(
				makeMdhd(48000, aDur),
				makeHdlr("soun"),
				makeBox("minf", concat(
					makeFullBox("smhd", 0, 0, make([]byte, 4)),
					makeDinf(),
					makeStblCommon(makeFullBox("stsd", 0, 0, aStsdP), uint32(len(encAudio)), 1024, aSizes, aOffsets),
				)),
			)),
		))

		return makeBox("moov", concat(mvhd, vTrak, aTrak))
	}

	moovDummy := buildMoov(0)
	moov := buildMoov(len(ftyp) + len(moovDummy) + 8)
	return concat(ftyp, moov, mdat)
}
