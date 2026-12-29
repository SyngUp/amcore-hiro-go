package stream

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPauseAheadRestartsAtMissingByte(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("abcdef"), 8192)
	started, cancelled := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			close(started)
			<-r.Context().Done()
			close(cancelled)
			return
		case 2:
			if r.Header.Get("Range") != fmt.Sprintf("bytes=8-%d", len(data)-1) {
				t.Error("restart lost its prefix")
			}
		default:
			t.Error("unexpected retry")
		}
		http.ServeContent(w, r, "media", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	body, _, err := Open(ctx, srv.Client(), srv.URL, "", &Prefix{Data: data[:8], Total: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("prefetch did not start")
	}
	unpause := body.(Reader).PauseAhead()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("seek did not preempt prefetch")
	}
	unpause()
	unpause()
	got, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(got, data) || calls.Load() != 2 {
		t.Fatalf("resume: %d bytes, %d calls, %v", len(got), calls.Load(), err)
	}
}

func TestPreviewStreamsLandingSegmentWithoutPreemptingPlayback(t *testing.T) {
	t.Parallel()
	const offset = 256 << 10
	data := bytes.Repeat([]byte("abcd"), 800<<10)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	var primary atomic.Int32
	var streamed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case fmt.Sprintf("bytes=%d-%d", offset, len(data)-1):
			streamed.Store(true)
			// The decoder can use bytes across the 1 MiB boundary even
			// though the remainder of this segment has not arrived yet.
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[offset : offset+(1<<20)+64])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case fmt.Sprintf("bytes=4-%d", 3+prefetchChunkSize):
			if primary.Add(1) == 1 {
				close(started)
				<-r.Context().Done()
				close(stopped)
				return
			}
			fallthrough
		default:
			http.ServeContent(w, r, "audio", time.Time{}, bytes.NewReader(data))
		}
	}))
	defer srv.Close()
	m := IndexedMedia{Client: srv.Client(), URL: srv.URL, Init: Prefix{Data: data[:4], Total: int64(len(data))},
		Segments:  []MediaSegment{{4, offset - 4, 1}, {offset, int64(len(data)) - offset, 15}},
		Transform: func(_ context.Context, w io.Writer, r io.Reader) error { _, err := io.Copy(w, r); return err }}
	main, _, err := Open(ctx, srv.Client(), srv.URL, "", &m.Init)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	_, index := m.Bind(ctx, main)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	preview, err := index.OpenPreview(ctx, offset)
	if err != nil {
		t.Fatal(err)
	}
	defer preview.Close()
	if _, err := io.CopyN(io.Discard, preview, (1<<20)+32); err != nil {
		t.Fatal(err)
	}
	if !streamed.Load() {
		t.Fatal("landing segment was split into whole-chunk waits")
	}
	select {
	case <-stopped:
		t.Fatal("a hint canceled playback")
	default:
	}
	resume := index.PrioritizeWindow()
	defer resume()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("confirmed seek did not take priority")
	}
}

func TestIndexedFallbackAndValidator(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"ignored", "hidden", "changed", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			const data = "INIT-first-second"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"A"`)
				if r.Header.Get("Range") == "" || mode == "ignored" {
					io.WriteString(w, data)
					return
				}
				if mode == "changed" {
					w.Header().Set("ETag", `"B"`)
				}
				if mode == "truncated" && r.Header.Get("Range") == "bytes=4-16" {
					w.Header().Set("Content-Range", "bytes 4-16/17")
					w.Header().Set("Content-Length", "13")
					w.WriteHeader(206)
					io.WriteString(w, data[4:7])
					return
				}
				if mode == "truncated" && r.Header.Get("Range") != "bytes=7-16" {
					t.Error("did not resume at absolute offset")
				}
				// Simulate a browser which cannot send If-Range.
				r.Header.Del("If-Range")
				if mode == "hidden" {
					w.WriteHeader(206)
					io.WriteString(w, data[4:])
					return
				}
				http.ServeContent(w, r, "media", time.Time{}, bytes.NewReader([]byte(data)))
			}))
			defer srv.Close()
			m := IndexedMedia{Client: srv.Client(), URL: srv.URL, Init: Prefix{Data: []byte(data[:4]), Total: int64(len(data)), ETag: `"A"`},
				Segments:  []MediaSegment{{Offset: 4, Length: 13, Duration: 1}},
				Transform: func(_ context.Context, w io.Writer, r io.Reader) error { _, err := io.Copy(w, r); return err }}
			res, err := m.OpenStream()(t.Context(), nil)
			if mode == "changed" {
				if err == nil {
					res.Body.Close()
					t.Fatal("accepted changed representation")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			got, err := io.ReadAll(res.Body)
			if err != nil || string(got) != data {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestBindPrefixedRestoresIndexWithoutCachedPrefix(t *testing.T) {
	t.Parallel()
	const (
		initLen = 16
		seg1Len = 32
		seg2Len = 32
	)
	data := bytes.Repeat([]byte("0123456789abcdef"), 5) // 80 bytes = 16 + 32 + 32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"V1"`)
		// Cap the initial chunk so Open(..., nil) starts a parallelRangeBody
		// even for a small fixture, mirroring >1 MiB production streams.
		if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", prefetchChunkSize-1) {
			r.Header.Set("Range", "bytes=0-31")
		}
		http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	body, _, err := Open(ctx, srv.Client(), srv.URL, "bind-prefixed", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()

	m := IndexedMedia{
		Client: srv.Client(),
		URL:    srv.URL,
		Segments: []MediaSegment{
			{Offset: initLen, Length: seg1Len, Duration: 1},
			{Offset: initLen + seg1Len, Length: seg2Len, Duration: 1},
		},
		Transform: func(_ context.Context, w io.Writer, r io.Reader) error { _, err := io.Copy(w, r); return err },
	}
	r, idx, err := m.BindPrefixed(ctx, body)
	if err != nil {
		t.Fatalf("BindPrefixed: %v", err)
	}
	if idx == nil {
		t.Fatal("BindPrefixed returned nil index")
	}

	// Auxiliary seek window must prepend the exact init bytes before segment 2.
	preview, err := idx.OpenPreview(ctx, initLen+seg1Len)
	if err != nil {
		t.Fatalf("OpenPreview: %v", err)
	}
	gotPreview, err := io.ReadAll(preview)
	_ = preview.Close()
	wantPreview := append(bytes.Clone(data[:initLen]), data[initLen+seg1Len:]...)
	if err != nil || !bytes.Equal(gotPreview, wantPreview) {
		t.Fatalf("preview = %q (%v), want %q", gotPreview, err, wantPreview)
	}

	// Primary reader must yield the complete file from byte 0 and reach 100% progress.
	gotAll, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(gotAll, data) {
		t.Fatalf("primary = %q (%v), want %q", gotAll, err, data)
	}
	if got := idx.Progress(); got != 1 {
		t.Fatalf("Progress() = %v, want 1", got)
	}

	// Non-range streams and mismatched totals must be returned untouched.
	plain := bytes.NewReader(data)
	out, nilIdx, err := m.BindPrefixed(ctx, plain)
	if err != nil || nilIdx != nil || out != plain {
		t.Fatalf("plain BindPrefixed = (%v, %v, %v), want untouched reader", out, nilIdx, err)
	}
}
