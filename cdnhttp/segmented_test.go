package cdnhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func deterministicPayload(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((i*31 + 17) & 0xff)
	}
	return out
}

func TestByteBudgetFIFOAndCancelNoLeak(t *testing.T) {
	t.Parallel()

	b := NewByteBudget(100)
	held, ok := b.TryAcquire(80)
	if !ok || held != 80 || b.Available() != 20 {
		t.Fatalf("TryAcquire(80) = (%d, %v), avail=%d", held, ok, b.Available())
	}
	if _, ok := b.TryAcquire(30); ok {
		t.Fatal("expected TryAcquire(30) to fail with only 20 available")
	}

	// Oversized request is clamped to Capacity().
	ctx1, cancel1 := context.WithCancel(context.Background())
	waiter1Done := make(chan int64, 1)
	go func() {
		n, err := b.Acquire(ctx1, 500)
		if err != nil {
			waiter1Done <- -1
			return
		}
		waiter1Done <- n
	}()

	// Wait until waiter1 is queued, then cancel it and verify no leak.
	for {
		b.mu.Lock()
		nWait := len(b.waiters)
		b.mu.Unlock()
		if nWait == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel1()
	if got := <-waiter1Done; got != -1 {
		t.Fatalf("expected canceled waiter1 to fail, got %d", got)
	}

	// Queue waiter2 for 60 bytes, release 80 bytes -> waiter2 wakes with 60 bytes.
	waiter2Done := make(chan int64, 1)
	go func() {
		n, err := b.Acquire(context.Background(), 60)
		if err != nil {
			waiter2Done <- -1
			return
		}
		waiter2Done <- n
	}()
	for {
		b.mu.Lock()
		nWait := len(b.waiters)
		b.mu.Unlock()
		if nWait == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	b.Release(80)
	if got := <-waiter2Done; got != 60 {
		t.Fatalf("waiter2 got %d, want 60", got)
	}
	b.Release(60)
	if b.Available() != 100 {
		t.Fatalf("final Available = %d, want 100", b.Available())
	}
}

func TestSourceFingerprintIgnoresQueryAndFragment(t *testing.T) {
	t.Parallel()

	fp1 := SourceFingerprint("https://aod-ssl.itunes.apple.com/media/track.m4a?token=abc&exp=111#frag1")
	fp2 := SourceFingerprint("https://aod-ssl.itunes.apple.com/media/track.m4a?token=xyz&exp=999")
	fp3 := SourceFingerprint("https://aod-ssl.itunes.apple.com/media/other.m4a?token=xyz&exp=999")

	if fp1 != fp2 {
		t.Fatalf("expected identical fingerprint for rotating query signatures: %s vs %s", fp1, fp2)
	}
	if fp1 == fp3 {
		t.Fatalf("expected different fingerprint for different path")
	}
}

func TestResumeStateCrashTruncateAndValidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dataPath := filepath.Join(dir, "track.mp4")
	metaPath := dataPath + ".json"
	rawURL := "https://aod.itunes.apple.com/a/b/track.mp4?sig=1"

	// Write 1000 bytes on disk, but metadata says only 600 bytes were fsynced.
	if err := os.WriteFile(dataPath, deterministicPayload(1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveResumeState(metaPath, ResumeState{
		SourceHash: SourceFingerprint(rawURL),
		ETag:       `"etag-v1"`,
		Total:      2000,
		Synced:     600,
	}); err != nil {
		t.Fatal(err)
	}

	offset, st := LoadResumeState(dataPath, metaPath, "https://aod.itunes.apple.com/a/b/track.mp4?sig=2")
	if offset != 600 || st.ETag != `"etag-v1"` {
		t.Fatalf("LoadResumeState = (%d, %+v), want (600, etag-v1)", offset, st)
	}
	info, err := os.Stat(dataPath)
	if err != nil || info.Size() != 600 {
		t.Fatalf("expected file truncated to 600 bytes, got size=%d err=%v", info.Size(), err)
	}

	// File size == Total with Complete==false must be rejected and cleaned up.
	if err := os.WriteFile(dataPath, deterministicPayload(2000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveResumeState(metaPath, ResumeState{
		SourceHash: SourceFingerprint(rawURL),
		ETag:       `"etag-v1"`,
		Total:      2000,
		Synced:     2000,
		Complete:   false,
	}); err != nil {
		t.Fatal(err)
	}
	offset, _ = LoadResumeState(dataPath, metaPath, rawURL)
	if offset != 0 {
		t.Fatalf("expected unclean size==Total checkpoint to reset to 0, got %d", offset)
	}
	if _, err := os.Stat(dataPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unclean checkpoint file to be removed, err=%v", err)
	}
}

func TestSegmentedDownloaderSmallSingleStream(t *testing.T) {
	t.Parallel()

	payload := deterministicPayload(128 << 10) // 128 KiB < 16 MiB default
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("expected Accept-Encoding: identity, got %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"small-v1"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dl := NewSegmentedDownloader(SegmentedOptions{
		Client: srv.Client(),
	})
	dest := filepath.Join(t.TempDir(), "small.mp4")
	res, err := dl.DownloadToFile(context.Background(), srv.URL+"/small.mp4", dest, DownloadOptions{})
	if err != nil {
		t.Fatalf("DownloadToFile: %v", err)
	}
	if res.Segmented || reqCount.Load() != 1 {
		t.Fatalf("expected single stream with 1 request, got Segmented=%v reqs=%d", res.Segmented, reqCount.Load())
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded content mismatch (len=%d err=%v)", len(got), err)
	}
}

// The primary GET can stream every unclaimed chunk on its own. For tests that
// need a Range worker, flush the headers but hold the body until one arrives.
// Range requests pass through to the test's own handler.
func primaryAfterRange(t *testing.T, payload []byte) func(http.ResponseWriter, *http.Request) bool {
	started := make(chan struct{})
	signal := sync.OnceFunc(func() { close(started) })
	return func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" {
			signal()
			return false
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-started:
			_, _ = w.Write(payload)
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for a Range worker")
		}
		return true
	}
}

func TestSegmentedDownloaderMultiSegmentAndAdaptiveChunkSize(t *testing.T) {
	t.Parallel()

	// Verify adaptive chunk size tiers: 16-32 MiB -> 4 MiB, >= 32 MiB -> 8 MiB.
	defaultDL := NewSegmentedDownloader(SegmentedOptions{})
	if got := defaultDL.chunkSizeFor(20 << 20); got != SmallSegmentChunkBytes {
		t.Fatalf("chunkSizeFor(20MiB) = %d, want %d", got, SmallSegmentChunkBytes)
	}
	if got := defaultDL.chunkSizeFor(40 << 20); got != DefaultSegmentChunkBytes {
		t.Fatalf("chunkSizeFor(40MiB) = %d, want %d", got, DefaultSegmentChunkBytes)
	}

	payload := deterministicPayload(256 << 10) // 256 KiB split into 4 x 64 KiB chunks
	var rangeReqs atomic.Int32
	servePrimary := primaryAfterRange(t, payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("missing Accept-Encoding: identity")
		}
		w.Header().Set("ETag", `"seg-v1"`)
		if servePrimary(w, r) {
			return
		}
		rng := r.Header.Get("Range")
		rangeReqs.Add(1)
		if r.Header.Get("If-Range") != `"seg-v1"` {
			t.Errorf("expected strong If-Range=\"seg-v1\", got %q", r.Header.Get("If-Range"))
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		slice := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	dl := NewSegmentedDownloader(SegmentedOptions{
		Client:     srv.Client(),
		PerTrack:   4,
		MinBytes:   128 << 10,
		ChunkBytes: 64 << 10,
		ExtraConns: schedule.NewSemaphore(4),
		HedgeConns: schedule.NewSemaphore(2),
		ByteBudget: NewByteBudget(128 << 10),
	})

	var lastDone, lastTotal int64
	dest := filepath.Join(t.TempDir(), "multi.mp4")
	res, err := dl.DownloadToFile(context.Background(), srv.URL+"/multi.mp4", dest, DownloadOptions{
		OnProgress: func(done, total int64) {
			if done < lastDone {
				t.Errorf("non-monotonic progress: %d < %d", done, lastDone)
			}
			lastDone = done
			lastTotal = total
		},
	})
	if err != nil {
		t.Fatalf("DownloadToFile: %v", err)
	}
	if !res.Segmented || rangeReqs.Load() == 0 {
		t.Fatalf("expected segmented download with Range requests, got Segmented=%v rangeReqs=%d", res.Segmented, rangeReqs.Load())
	}
	if lastDone != int64(len(payload)) || lastTotal != int64(len(payload)) {
		t.Fatalf("final progress = (%d, %d), want (%d, %d)", lastDone, lastTotal, len(payload), len(payload))
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("segmented payload mismatch (len=%d err=%v)", len(got), err)
	}
}

func TestSegmentedDownloaderTailHedgeWinsAnd429Suppresses(t *testing.T) {
	t.Parallel()

	payload := deterministicPayload(256 << 10) // 4 chunks of 64 KiB
	var tailChunkHits atomic.Int32
	servePrimary := primaryAfterRange(t, payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"hedge-v1"`)
		if servePrimary(w, r) {
			return
		}
		rng := r.Header.Get("Range")
		var start, end int
		_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
		slice := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)

		// Stall the first attempt for the final chunk (offset >= 192 KiB) so
		// Channel 2 tail hedge fires and rescues it!
		if start == 192<<10 && tailChunkHits.Add(1) == 1 {
			_, _ = w.Write(slice[:1024])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	dl := NewSegmentedDownloader(SegmentedOptions{
		Client:       srv.Client(),
		PerTrack:     4,
		MinBytes:     128 << 10,
		ChunkBytes:   64 << 10,
		StallTimeout: 5 * time.Second,
		Hedge: HedgePolicy{
			PollInterval:  15 * time.Millisecond,
			SilentGap:     50 * time.Millisecond,
			TrickleWindow: 100 * time.Millisecond,
			MinAge:        50 * time.Millisecond,
			RateWindow:    40 * time.Millisecond,
			MinRemaining:  1024,
		},
	})
	dest := filepath.Join(t.TempDir(), "hedged.mp4")
	res, err := dl.DownloadToFile(context.Background(), srv.URL+"/hedged.mp4", dest, DownloadOptions{})
	if err != nil {
		t.Fatalf("DownloadToFile: %v", err)
	}
	if res.HedgesStarted < 1 || res.HedgesWon < 1 {
		t.Fatalf("expected tail hedge to start and win, got started=%d won=%d", res.HedgesStarted, res.HedgesWon)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("hedged payload mismatch")
	}

	// Verify 429 suppresses subsequent hedges.
	// Use PerTrack=2 and gate chunk 0's body until RetryBackoff confirms chunk 1
	// observed 429 and armed hedge suppression. While waiting, only chunks 0 and
	// 1 are claimed (nextClaim=2 < 4, len(ready)=0, no completed baseline), so
	// neither channel can trigger a hedge before 429 is recorded; chunks 2 and 3
	// then run deterministically after suppression is active.
	var chunk1Reqs atomic.Int32
	backpressureApplied := make(chan struct{})
	var backpressureOnce sync.Once
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"bp-v1"`)
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-backpressureApplied:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
		if start == 64<<10 && chunk1Reqs.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		slice := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		if start == 192<<10 {
			// Pause longer than SilentGap; because 429 already suppressed hedging,
			// no hedge should be launched.
			time.Sleep(120 * time.Millisecond)
		}
		_, _ = w.Write(slice)
	}))
	defer srv429.Close()

	dl429 := NewSegmentedDownloader(SegmentedOptions{
		Client:     srv429.Client(),
		PerTrack:   2,
		MinBytes:   128 << 10,
		ChunkBytes: 64 << 10,
		RetryBackoff: func(int, time.Duration) time.Duration {
			backpressureOnce.Do(func() { close(backpressureApplied) })
			return 5 * time.Millisecond
		},
		Hedge: HedgePolicy{
			PollInterval:  15 * time.Millisecond,
			SilentGap:     40 * time.Millisecond,
			TrickleWindow: 80 * time.Millisecond,
		},
	})
	dest429 := filepath.Join(t.TempDir(), "bp.mp4")
	res429, err := dl429.DownloadToFile(context.Background(), srv429.URL+"/bp.mp4", dest429, DownloadOptions{})
	if err != nil {
		t.Fatalf("DownloadToFile(429): %v", err)
	}
	if res429.HedgesStarted != 0 {
		t.Fatalf("expected 429 to suppress hedges, got HedgesStarted=%d", res429.HedgesStarted)
	}
	if res429.ChunkRetries < 1 {
		t.Fatalf("expected at least 1 chunk retry after 429, got %d", res429.ChunkRetries)
	}
}

func TestSegmentedDownloaderResumeAndIfRangeMismatchRestart(t *testing.T) {
	t.Parallel()

	payloadV1 := deterministicPayload(128 << 10)
	payloadV2 := bytes.Repeat([]byte{0xAB}, 128<<10)

	var currentETag atomic.Value
	currentETag.Store(`"v1"`)
	var currentPayload atomic.Value
	currentPayload.Store(payloadV1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		etag := currentETag.Load().(string)
		body := currentPayload.Load().([]byte)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", etag)

		rng := r.Header.Get("Range")
		ifRng := r.Header.Get("If-Range")
		if rng != "" && (ifRng == "" || ifRng == etag) {
			var start int
			if strings.HasSuffix(rng, "-") {
				_, _ = fmt.Sscanf(rng, "bytes=%d-", &start)
				slice := body[start:]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return
			}
		}
		// Full 200 OK (either no Range or If-Range mismatch).
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "resume.mp4")
	metaPath := dest + ".json"
	rawURL := srv.URL + "/resume.mp4?sig=1"

	// 1. Seed a valid partial checkpoint at 32 KiB synced (with 40 KiB on disk).
	if err := os.WriteFile(dest, payloadV1[:40<<10], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveResumeState(metaPath, ResumeState{
		SourceHash: SourceFingerprint(rawURL),
		ETag:       `"v1"`,
		Total:      int64(len(payloadV1)),
		Synced:     32 << 10,
	}); err != nil {
		t.Fatal(err)
	}

	dl := NewSegmentedDownloader(SegmentedOptions{
		Client:   srv.Client(),
		PerTrack: 1,
	})
	res, err := dl.DownloadToFile(context.Background(), srv.URL+"/resume.mp4?sig=2", dest, DownloadOptions{})
	if err != nil {
		t.Fatalf("resume DownloadToFile: %v", err)
	}
	if res.ResumedFrom != 32<<10 || res.Written != 96<<10 {
		t.Fatalf("resume result = (ResumedFrom=%d, Written=%d), want (32KiB, 96KiB)", res.ResumedFrom, res.Written)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payloadV1) {
		t.Fatal("resumed file content mismatch")
	}

	// 2. Now simulate stale checkpoint while upstream rotated to v2 (If-Range mismatch -> 200 OK clean restart).
	currentETag.Store(`"v2"`)
	currentPayload.Store(payloadV2)
	if err := os.WriteFile(dest, payloadV1[:32<<10], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveResumeState(metaPath, ResumeState{
		SourceHash: SourceFingerprint(rawURL),
		ETag:       `"v1"`,
		Total:      int64(len(payloadV1)),
		Synced:     32 << 10,
	}); err != nil {
		t.Fatal(err)
	}

	_, err = dl.DownloadToFile(context.Background(), rawURL, dest, DownloadOptions{})
	if err != nil {
		t.Fatalf("If-Range mismatch restart failed: %v", err)
	}
	got2, _ := os.ReadFile(dest)
	if !bytes.Equal(got2, payloadV2) {
		t.Fatal("expected clean v2 content after If-Range mismatch, got spliced bytes")
	}
}

func TestCheckpointStreamYieldsPermitOnCatchUp(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "live.mp4")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	part1 := []byte("HELLO-")
	part2 := []byte("WORLD!")
	if _, err := f.Write(part1); err != nil {
		t.Fatal(err)
	}

	stream := NewCheckpointStream(path, int64(len(part1)), int64(len(part1)+len(part2)))
	sem := schedule.NewSemaphore(1)

	reader, err := stream.OpenReader(context.Background(), sem.Acquire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	// Read part1: reader acquires the single permit and reads 6 bytes.
	buf := make([]byte, 16)
	n, err := reader.Read(buf)
	if err != nil || string(buf[:n]) != "HELLO-" {
		t.Fatalf("first Read = (%q, %v), want (HELLO-, nil)", buf[:n], err)
	}

	// Next Read catches up to published offset -> must drop permit before blocking!
	var readDone sync.WaitGroup
	var rest []byte
	var readErr error
	readDone.Add(1)
	go func() {
		defer readDone.Done()
		rest, readErr = io.ReadAll(reader)
	}()

	// Because reader yielded its permit while waiting for part2, we MUST be able
	// to acquire the 1-slot semaphore immediately!
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rel, acqErr := sem.Acquire(ctx)
	if acqErr != nil {
		t.Fatalf("expected CheckpointTailReader to yield semaphore permit while waiting: %v", acqErr)
	}
	// Release permit, then publish part2 and EOF.
	rel()

	if _, err := f.Write(part2); err != nil {
		t.Fatal(err)
	}
	stream.Publish(int64(len(part2)))
	stream.MarkEOF()

	readDone.Wait()
	if readErr != nil || string(rest) != "WORLD!" {
		t.Fatalf("remaining ReadAll = (%q, %v), want (WORLD!, nil)", rest, readErr)
	}
	if reader.Offset() != int64(len(part1)+len(part2)) {
		t.Fatalf("Offset = %d, want %d", reader.Offset(), len(part1)+len(part2))
	}
}

func TestSegmentRetryCap(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		ctx  context.Context
		want int
	}{
		{t.Context(), 3},
		{schedule.WithMaxRetries(t.Context(), 0), 0},
		{schedule.WithMaxRetries(t.Context(), 1), 1},
	} {
		calls.Store(0)
		backoffs := 0
		tr := rangeTransfer{uri: srv.URL, client: srv.Client(), dl: &SegmentedDownloader{
			retryBackoff: func(attempt int, delay time.Duration) time.Duration {
				if attempt != backoffs || delay != 7*time.Second {
					t.Errorf("backoff attempt=%d delay=%v", attempt, delay)
				}
				backoffs++
				return 0
			},
		}}
		env := &segmentHedgeEnv{policy: HedgePolicy{Disabled: true}, stats: newSegmentTransferStats(), suppress: new(atomic.Bool)}
		_, _, err := tr.fetchSegmentWithRetry(tc.ctx, 0, 0, 9, 10, env, nil)
		if err == nil || !strings.Contains(err.Error(), "429") || !env.suppress.Load() {
			t.Fatalf("backpressure=%t err=%v", env.suppress.Load(), err)
		}
		if int(calls.Load()) != tc.want+1 || backoffs != tc.want || env.stats.chunkRetries != tc.want {
			t.Fatalf("want %d retries: calls=%d backoffs=%d retries=%d", tc.want, calls.Load(), backoffs, env.stats.chunkRetries)
		}
	}
}

func TestSegmentedDownloaderPreservesChunkRetriesOnExhaustedError(t *testing.T) {
	t.Parallel()
	payload := deterministicPayload(2 << 20)
	servePrimary := primaryAfterRange(t, payload)
	modTime := time.Unix(1700000000, 0).UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", modTime.Format(http.TimeFormat))
		if servePrimary(w, r) {
			return
		}
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			http.ServeContent(w, r, "track.mp4", modTime, bytes.NewReader(payload))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	dl := NewSegmentedDownloader(SegmentedOptions{
		Client:       srv.Client(),
		PerTrack:     4,
		MinBytes:     256 << 10,
		ChunkBytes:   512 << 10,
		Hedge:        HedgePolicy{Disabled: true},
		RetryBackoff: func(int, time.Duration) time.Duration { return 0 },
	})
	res, err := dl.DownloadToFile(schedule.WithMaxRetries(t.Context(), 2), srv.URL+"/track.mp4", filepath.Join(t.TempDir(), "out.mp4"), DownloadOptions{})
	if err == nil {
		t.Fatal("expected exhausted 503 Range chunk to fail")
	}
	if res.ChunkRetries < 2 {
		t.Fatalf("ChunkRetries on failed transfer = %d, want >= 2", res.ChunkRetries)
	}
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable || he.RangeStart < 0 {
		t.Fatalf("expected typed *HTTPError 503 with range, got %T: %v", err, err)
	}
}

func TestSegmentedDownloaderRedactedHTTPErrors(t *testing.T) {
	t.Parallel()

	const secret = "SECRET_SIGNED_ACCESS_KEY_XYZ"
	payload := deterministicPayload(256 << 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/primary-403":
			w.Header().Set("Retry-After", "8")
			w.WriteHeader(http.StatusForbidden)
		case "/resume-429":
			if r.Header.Get("Range") != "" {
				w.Header().Set("Retry-After", "13")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/oversize":
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/truncated":
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:1024])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dl := NewSegmentedDownloader(SegmentedOptions{
		Client:   srv.Client(),
		PerTrack: 1,
	})

	// 1) Primary non-2xx returns *HTTPError without leaking signed query string.
	_, err := dl.DownloadToFile(t.Context(), srv.URL+"/primary-403?accessKey="+secret, filepath.Join(t.TempDir(), "p403.mp4"), DownloadOptions{})
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != http.StatusForbidden || he.RetryAfter != 8*time.Second || he.RangeStart != -1 {
		t.Fatalf("primary 403 err = %v (%+v)", err, he)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "accessKey") {
		t.Fatalf("primary 403 leaked signed URL: %v", err)
	}

	// 2) Resume Range non-2xx returns *HTTPError with offset RangeStart and RetryAfter.
	dest := filepath.Join(t.TempDir(), "resume.mp4")
	resumeURL := srv.URL + "/resume-429?accessKey=" + secret
	if err := os.WriteFile(dest, payload[:4096], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveResumeState(dest+".json", ResumeState{
		SourceHash: SourceFingerprint(resumeURL),
		ETag:       `"v1"`,
		Total:      int64(len(payload)),
		Synced:     4096,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = dl.DownloadToFile(t.Context(), resumeURL, dest, DownloadOptions{})
	he = nil
	if !errors.As(err, &he) || he.StatusCode != http.StatusTooManyRequests || he.RetryAfter != 13*time.Second || he.RangeStart != 4096 || he.RangeEnd != -1 {
		t.Fatalf("resume 429 err = %v (%+v)", err, he)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "accessKey") {
		t.Fatalf("resume 429 leaked signed URL: %v", err)
	}

	// 3) DownloadToMemory max-size & truncated body errors also redact URL to host only.
	if _, err := dl.DownloadToMemory(t.Context(), srv.URL+"/oversize?accessKey="+secret, 1024, nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("oversize error leaked or nil: %v", err)
	}
	if _, err := dl.DownloadToMemory(t.Context(), srv.URL+"/truncated?accessKey="+secret, int64(len(payload)), nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("truncated error leaked or nil: %v", err)
	}

	// 4) Transport errors from client.Do must redact signed URLs while preserving the error chain.
	eofClient := &http.Client{
		Transport: segmentedRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}),
	}
	eofDL := NewSegmentedDownloader(SegmentedOptions{Client: eofClient})
	_, err = eofDL.DownloadToMemory(t.Context(), "https://cdn.example.invalid/audio.m4a?accessKey="+secret, 0, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "accessKey") {
		t.Fatalf("transport error = %v, want io.ErrUnexpectedEOF without secret", err)
	}
}

type segmentedRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn segmentedRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}
