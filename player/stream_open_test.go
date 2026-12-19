package player

import (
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
