package player

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenFileUsesTheSameDecoderAndClosesItsFile(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()
	e.SetVolume(0)
	cache := NewCache(t.TempDir(), 4<<20)
	e.SetCache(cache)
	for _, tc := range []struct{ name, codec string }{
		{"seek.m4a", "alac"}, {"seek-aac.m4a", "aac"}, {"seek-aac-frag.m4a", "aac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := e.OpenFile(t.Context(), FileRequest{Path: filepath.Join("testdata", tc.name), TrackID: "local", Key: "next"})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			f := h.Download.file
			if h.Key != "next" || h.TrackID != "local" || h.Info.URL != "" || h.Info.Size <= 0 || h.Info.Codec != tc.codec || h.Format.SampleRate != 44100 || h.Duration < time.Second {
				t.Fatalf("handle: %+v, %v %v", h.Info, h.Format, h.Duration)
			}
			if _, err := e.Activate(h, ActivationRequest{Paused: true, Position: 500 * time.Millisecond}); err != nil {
				t.Fatal(err)
			}
			if p := e.SignalPath(); !p.Verified || p.TrackID != "local" || p.Source.Codec != tc.codec || p.Decoded.SampleRate != 44100 {
				t.Fatalf("signal path: %+v", p)
			}
			if _, err := e.Seek(time.Second); err != nil {
				t.Fatal(err)
			}
			e.Stop()
			if cache.Size() != 0 {
				t.Fatal("local file copied to cache")
			}
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
				t.Fatal("track not released after stop")
			}
			if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("file still open: %v", err)
			}
		})
	}
}

func TestOpenFileRejectsBadOrCanceledInputs(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if h, err := e.OpenFile(ctx, FileRequest{Path: "testdata/seek.m4a"}); h != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "broken.m4a")
	if err := os.WriteFile(path, []byte("bad data"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, path, "https://invalid.example/track"} {
		if h, err := e.OpenFile(t.Context(), FileRequest{Path: path}); err == nil || h != nil {
			t.Fatal("accepted invalid media")
		}
	}
}
