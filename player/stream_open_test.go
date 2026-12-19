package player

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/playback"
)

type localSong struct {
	*songSession
	opens atomic.Int32
}

func (s *localSong) Resolve(_ context.Context, req playback.Request) (*playback.Stream, error) {
	// The second resolve must replace the original opener, not just its URL.
	expired := s.opens.Load() == 0
	return &playback.Stream{Quality: req.Quality, Codec: "alac", Type: "m4a", Open: func(ctx context.Context, h http.Header) (*http.Response, error) {
		if ctx.Err() != nil || h.Get("Accept-Encoding") != "identity" {
			return nil, errors.New("missing transfer context or headers")
		}
		s.opens.Add(1)
		if expired {
			return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
		}
		f, err := os.Open("testdata/seek.m4a")
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Body: f, ContentLength: -1}, nil
	}}, nil
}

func TestPrepareSongWithoutURL(t *testing.T) {
	t.Parallel()
	for _, disk := range []bool{true, false} {
		s := &localSong{songSession: &songSession{done: make(chan struct{})}}
		var opts []EngineOption
		if disk {
			opts = append(opts, WithCache(NewCache(t.TempDir(), 4<<20)))
		}
		e := NewEngine(Events{}, opts...)
		h, err := e.PrepareSong(t.Context(), t.Context(), s, "a", playback.Request{ID: "1", Quality: "high"})
		if err != nil {
			e.Close()
			t.Fatal(err)
		}
		h.Close()
		e.Close()
		if n := s.opens.Load(); n != 2 {
			t.Fatalf("got %d opens, want one renewal", n)
		}
	}
}

func TestSeekAcrossGrowingMemoryPages(t *testing.T) {
	t.Parallel()
	var d Download
	d.cond.L = &d.mu
	// Many unaligned writes with no known Content-Length, as in a browser.
	src := make([]byte, (2<<20)+139)
	for i := range src {
		src[i] = byte((i*i + 37*i) >> 7)
	}
	for left := src; len(left) > 0; {
		n := min(len(left), 31703)
		d.write(left[:n])
		left = left[n:]
	}
	buf := make([]byte, (1<<20)+73)
	for _, off := range []int{1 << 20, 123, 0, len(src) - 61} {
		n, err := d.readAt(buf, int64(off))
		want := src[off:min(len(src), off+len(buf))]
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("read at %d: %d bytes: %v", off, n, err)
		}
	}
}
