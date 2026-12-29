package download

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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestStreamCommitsOnlyCompleteAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "ok" {
			http.Error(w, "missing", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Length", "8")
		if r.URL.Path == "/short" {
			fmt.Fprint(w, "short")
			return
		}
		fmt.Fprint(w, "complete")
	}))
	defer srv.Close()
	dir := t.TempDir()
	dst := File{Path: filepath.Join(dir, "track.m4a")}
	st := &playback.Stream{URL: srv.URL, Quality: "high", Headers: http.Header{"X-Test": {"ok"}}}
	var n, total int64
	dst.Progress = func(written, size int64) { n, total = written, size }
	res, err := Stream(t.Context(), srv.Client(), st, dst)
	if err != nil || n != 8 || total != 8 || res.Bytes != 8 {
		t.Fatalf("got %+v, %v (%d/%d)", res, err, n, total)
	}
	if _, err := Stream(t.Context(), srv.Client(), st, dst); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	dst.Overwrite = true
	st.URL = srv.URL + "/short"
	if _, err := Stream(t.Context(), srv.Client(), st, dst); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short body: %v", err)
	}
	st.URL = srv.URL
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst.Progress = func(int64, int64) { cancel() }
	if _, err := Stream(ctx, srv.Client(), st, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("left partials: %v %v", files, err)
	}
	data, err := os.ReadFile(dst.Path)
	if err != nil || string(data) != "complete" {
		t.Fatalf("lost original file: %q %v", data, err)
	}
}

func TestExclusiveCommitRacingWriters(t *testing.T) {
	dst := File{Path: filepath.Join(t.TempDir(), "one.m4a")}
	var success atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := dst.save(t.Context(), func(f *os.File) error { _, err := f.WriteString("audio"); return err })
			if err == nil {
				success.Add(1)
			} else if !errors.Is(err, os.ErrExist) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatalf("committed %d writers", success.Load())
	}
}

func TestStreamHonorsOpenHook(t *testing.T) {
	t.Parallel()

	payload := []byte("opened-stream-audio")
	var gotHeader string
	var openCalls atomic.Int32
	st := &playback.Stream{
		Quality: "lossless",
		Headers: http.Header{"X-Custom": {"from-stream"}},
		Size:    int64(len(payload)),
		Open: func(ctx context.Context, hdr http.Header) (*http.Response, error) {
			openCalls.Add(1)
			gotHeader = hdr.Get("X-Custom")
			// Mutate cloned header to verify st.Headers is not aliased.
			hdr.Set("X-Custom", "mutated")
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(bytes.NewReader(payload)),
			}, nil
		},
	}

	var progWritten, progTotal int64
	dst := File{
		Path: filepath.Join(t.TempDir(), "open.m4a"),
		Progress: func(w, tot int64) {
			progWritten, progTotal = w, tot
		},
	}
	// Empty st.URL and nil http.Client must succeed when st.Open is provided.
	res, err := Stream(t.Context(), nil, st, dst)
	if err != nil {
		t.Fatalf("Stream(Open): %v", err)
	}
	if openCalls.Load() != 1 || gotHeader != "from-stream" || st.Headers.Get("X-Custom") != "from-stream" {
		t.Fatalf("Open header/call mismatch: calls=%d got=%q orig=%q", openCalls.Load(), gotHeader, st.Headers.Get("X-Custom"))
	}
	if res.Bytes != int64(len(payload)) || progWritten != int64(len(payload)) || progTotal != int64(len(payload)) {
		t.Fatalf("res=%+v prog=(%d/%d)", res, progWritten, progTotal)
	}
	got, err := os.ReadFile(dst.Path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("file content = %q, err=%v", got, err)
	}

	// Open takes precedence over URL when both are populated.
	var urlHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		urlHits.Add(1)
		_, _ = w.Write([]byte("wrong-url-body"))
	}))
	defer srv.Close()

	stBoth := &playback.Stream{
		URL:     srv.URL,
		Quality: "high",
		Size:    int64(len(payload)),
		Open: func(context.Context, http.Header) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(bytes.NewReader(payload)),
			}, nil
		},
	}
	dstBoth := File{Path: filepath.Join(t.TempDir(), "precedence.m4a")}
	if _, err := Stream(t.Context(), srv.Client(), stBoth, dstBoth); err != nil {
		t.Fatalf("Stream(Open+URL): %v", err)
	}
	if urlHits.Load() != 0 {
		t.Fatalf("Open must take precedence over URL, got %d URL hits", urlHits.Load())
	}

	// Non-200 from Open preserves mediahttp.Cooldown, and truncated body returns io.ErrUnexpectedEOF.
	st429 := &playback.Stream{
		Quality: "high",
		Open: func(context.Context, http.Header) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"11"}},
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		},
	}
	_, err = Stream(t.Context(), nil, st429, File{Path: filepath.Join(t.TempDir(), "cool.m4a")})
	if cool, ok := mediahttp.Cooldown(err); !ok || cool.StatusCode != http.StatusTooManyRequests || cool.RetryAfter != 11*time.Second {
		t.Fatalf("Open 429 cooldown = (%+v, %v), err=%v", cool, ok, err)
	}

	stShort := &playback.Stream{
		Quality: "high",
		Size:    10,
		Open: func(context.Context, http.Header) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 10,
				Body:          io.NopCloser(bytes.NewReader([]byte("short"))),
			}, nil
		},
	}
	if _, err := Stream(t.Context(), nil, stShort, File{Path: filepath.Join(t.TempDir(), "short.m4a")}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Open short body err = %v, want io.ErrUnexpectedEOF", err)
	}
}
