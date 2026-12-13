package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/playback"
)

// An endless, unindexed radio stream must play without waiting for EOF or
// accumulating the compressed history, including when the decoder is paused.
func TestLivePlaysBeforeEOF(t *testing.T) {
	b, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	initEnd := bytes.Index(b, []byte("sidx")) - 4
	first := bytes.Index(b, []byte("moof")) - 4
	last := bytes.Index(b, []byte("mfra")) - 4
	if initEnd <= 0 || first <= initEnd || last <= first {
		t.Fatal("missing fixture boxes")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(b[:initEnd])
		for r.Context().Err() == nil {
			if _, err := w.Write(b[first:last]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d := startLiveDownload(ctx, srv.URL, DownloadOptions{})
	defer d.Close()
	s, err := OpenMP4Stream(d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if Watch(s, nil, nil).Seekable() || s.Len() != -1 || s.SampleRate() != 44100 || s.Channels() != 2 {
		t.Fatalf("radio format %d %d %d", s.Len(), s.SampleRate(), s.Channels())
	}
	dst := make([]float32, 1500)
	for n := 0; n < 6*s.SampleRate()*s.Channels(); {
		got, err := s.Read(dst)
		if err != nil || got == 0 {
			t.Fatalf("live packet at %d: %d, %v", n, got, err)
		}
		n += got
	}
	waitFor(t, "backpressure", time.Second, func() bool { return len(d.live.packets) == cap(d.live.packets) })
	if d.Done() || d.data != nil || d.Progress() != 0 {
		t.Fatal("kept live history or stopped early")
	}
	cancel()
	waitFor(t, "producer cancellation", time.Second, d.Done)
	if !errors.Is(d.Err(), context.Canceled) {
		t.Fatal(d.Err())
	}
}

func TestLiveSkipsCacheSeekAndTransitions(t *testing.T) {
	srv, _, _ := m4aServer(t)
	dir := t.TempDir()
	e := NewEngine(Events{}, WithCache(NewCache(dir, 32<<20)))
	defer e.Close()
	e.SetVolume(0)
	req := TrackRequestFromStream("live", "ra.1", &playback.Stream{Quality: "live", URL: srv.URL})
	if req.Quality != "" || req.Recovery.Retries >= 0 {
		t.Fatal("radio enabled disk cache or byte recovery")
	}
	h, err := e.OpenTrack(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Activate(h, ActivationRequest{Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Seek(time.Second); !errors.Is(err, ErrLiveStream) {
		t.Fatal(err)
	}
	next, err := e.OpenTrack(t.Context(), TrackRequest{URL: srv.URL, TrackID: "song"})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := e.QueueNext(a.Token, next, 0); !errors.Is(err, ErrLiveStream) {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) > 0 {
		t.Fatalf("radio files %v %v", files, err)
	}
}

func TestLiveRejectsInvalidInput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "invalid") }))
	defer srv.Close()
	d := startLiveDownload(t.Context(), srv.URL, DownloadOptions{})
	defer d.Close()
	if _, err := OpenMP4Stream(d); err == nil {
		t.Fatal("missing init accepted")
	}
}
