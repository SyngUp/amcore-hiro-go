package player

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Keep the first fragment playable while controlling exactly when each
// suffix gets its headers. No network, device or mixer clock is needed.
func stalledAAC(t *testing.T, suffix func(*http.Request)) (*Engine, *DecodedStream, chan struct{}) {
	t.Helper()
	b := readFixture(t, "seek-aac-frag.m4a")
	finish := make(chan struct{})
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=883-51511" {
			w.Header().Set("Content-Range", "bytes 883-51511/51512")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(b[883:8746])
			w.(http.Flusher).Flush()
			select {
			case <-finish:
				_, _ = w.Write(b[8746:])
			case <-r.Context().Done():
			}
			return
		}
		suffix(r)
		http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader(b))
	}))
	t.Cleanup(cdn.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	d := indexedAAC(t, ctx, cdn, b)
	t.Cleanup(d.Close)
	s, err := OpenMP4Stream(d)
	if err != nil {
		t.Fatal(err)
	}
	s.SetReadContext(ctx)
	e := &Engine{curToken: 2, cur: &TrackHandle{Download: d, Stream: Watch(s, nil, nil)}}
	t.Cleanup(e.Close)
	return e, s, finish
}

func seekTime(frame int64) time.Duration {
	return time.Duration(frame) * time.Second / 44100
}

func TestPrepareSeekReusesOpeningAndRecentWindows(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	release := make(chan struct{})
	e, s, _ := stalledAAC(t, func(r *http.Request) {
		if requests.Add(1) == 1 {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	})
	pcm := decodeAll(t, readFixture(t, "seek-aac-frag.m4a"))
	e.PrepareSeek(2, seekTime(99000))
	waitFor(t, "prediction", time.Second, func() bool { return requests.Load() == 1 })
	e.PrepareSeek(2, seekTime(100000))
	e.PrepareSeek(1, -1) // a late cancellation must not retire the current hint
	if _, err := e.SeekFor(1, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale seek: %v", err)
	}
	if s.pos != 0 || s.jump != nil {
		t.Fatal("hint moved the playback cursor")
	}
	e.cur.commitSeek(seekTime(100000))
	result := make(chan error, 1)
	go func() { result <- s.SetPosition(100000) }()
	c := &s.dl.seeks
	waitFor(t, "claim of pending window", time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.hint == nil && c.active != nil
	})
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if len(s.jump.primed) == 0 {
		t.Fatal("latest target's decoded packet was discarded")
	}
	for i, frame := range []int64{100000, 101000, 4000, 100000, 76000, 100000} {
		if i != 0 {
			if err := s.SetPosition(frame); err != nil {
				t.Fatal(err)
			}
		}
		buf := make([]float32, 4096)
		n, err := s.Read(buf)
		if err != nil || n == 0 || snr(buf[:n], pcm[frame*2:]) < 18 {
			t.Fatalf("bad audio at %d: n=%d err=%v", frame, n, err)
		}
	}
	if n := requests.Load(); n != 2 {
		t.Fatalf("got %d suffix requests for two segments", n)
	}
}

func TestPrepareSeekSupersedesAndReleases(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"cancel", "seek", "complete", "stop", "close", "expire", "starved"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			started := make(chan *http.Request, 2)
			e, s, finish := stalledAAC(t, func(r *http.Request) {
				started <- r
				<-r.Context().Done()
			})
			next := func() *http.Request {
				t.Helper()
				select {
				case r := <-started:
					return r
				case <-time.After(time.Second):
					t.Fatal("missing suffix request")
					return nil
				}
			}
			e.PrepareSeek(2, seekTime(76000))
			first := next()
			e.PrepareSeek(2, seekTime(100000))
			second := next()
			if first.Header.Get("Range") == second.Header.Get("Range") {
				t.Fatal("new hint did not replace target")
			}
			waitFor(t, "superseded hint cancellation", time.Second, func() bool { return first.Context().Err() != nil })
			switch action {
			case "cancel":
				e.PrepareSeek(2, -1)
			case "seek":
				e.cur.commitSeek(0)
			case "complete":
				close(finish)
			case "stop":
				e.Stop()
			case "close":
				e.Close()
			case "expire":
				c := &s.dl.seeks
				c.mu.Lock()
				c.hint.timer.Reset(0)
				c.mu.Unlock()
			case "starved":
				e.cur.Stream.(*Watched).since.Store(time.Now().Add(-time.Second).UnixNano())
				e.PrepareSeek(2, seekTime(100000))
			}
			waitFor(t, action, time.Second, func() bool { return second.Context().Err() != nil })
			if action == "complete" {
				if err := s.SetPosition(100000); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPrepareSeekClaimInterrupted(t *testing.T) {
	t.Parallel()
	started := make(chan *http.Request, 1)
	e, s, _ := stalledAAC(t, func(r *http.Request) {
		started <- r
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(s.file.ctx)
	defer cancel()
	s.SetReadContext(ctx)
	e.PrepareSeek(2, seekTime(100000))
	done := make(chan error, 1)
	go func() { done <- s.SetPosition(100000) }()
	select {
	case req := <-started:
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted claim: %v", err)
		}
		waitFor(t, "HTTP cancellation", time.Second, func() bool { return req.Context().Err() != nil })
	case <-ctx.Done():
		t.Fatal("missing seek request")
	}
}

func TestSeekWindowLosslessLookbehind(t *testing.T) {
	t.Parallel()
	// A large fragment's last packet can follow several MiB of media.
	// Priming it must not evict the first packet or read an unbounded suffix.
	data := make([]byte, windowBytes+1024)
	for i := range data {
		data[i] = byte(i % 251)
	}
	r := &windowReader{src: bytes.NewReader(data), speculative: true}
	w := &seekWindow{ctx: t.Context(), source: r}
	read := func(off int64) {
		t.Helper()
		buf := make([]byte, 128)
		if _, err := r.ReadAt(buf, off); err != nil || !bytes.Equal(buf, data[off:off+128]) {
			t.Fatalf("bad bytes at %d: %v", off, err)
		}
	}
	read(3584 << 10)
	read(memoryPage - 9)
	read(0)
	if !w.reusable() {
		t.Fatal("3.5 MiB segment lost before a return seek")
	}
	if _, err := r.ReadAt(make([]byte, 1), windowBytes); !errors.Is(err, errNotBuffered) {
		t.Fatalf("unbounded prediction: %v", err)
	}
	r.speculative = false
	read(windowBytes - 9)
	read(119)
	if _, err := r.ReadAt(make([]byte, 1), 118); !errors.Is(err, errNotBuffered) || w.reusable() {
		t.Fatalf("rolled window exposes overwritten bytes: %v", err)
	}
}
