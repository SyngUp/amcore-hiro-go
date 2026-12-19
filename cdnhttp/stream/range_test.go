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
