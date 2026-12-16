package spatial_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

func TestPlayerSignalPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.m4a")
	const prime, padding = 2160, 812
	if err := os.WriteFile(path, spatial.ToneMP4(t, prime, padding), 0600); err != nil {
		t.Fatal(err)
	}
	for _, l := range []spatial.Layout{"", spatial.Surround512, spatial.Surround714, spatial.Binaural} {
		e := player.NewEngine(player.Events{}, player.WithSpatialOutput(l), player.WithSpectrum())
		t.Cleanup(e.Close)
		if err := e.SetHeadOrientation(spatial.Orientation{Yaw: 15}); (err == nil) != (l == spatial.Binaural) {
			t.Fatalf("%s orientation: %v", l, err)
		}
		h, err := e.OpenFile(t.Context(), player.FileRequest{Path: path, TrackID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		expected := l.Channels()
		if l == "" {
			expected = 6
		}
		if h.Format.Spatial != l || h.Format.Channels != expected || h.Format.ChannelMask != l.ChannelMask() ||
			h.Format.Codec != "ec3" || audio.ChannelMask(h.Stream) != l.ChannelMask() {
			t.Fatalf("layout %q: %+v, stream mask %x", l, h.Format, audio.ChannelMask(h.Stream))
		}
		if _, err = e.Activate(h, player.ActivationRequest{Paused: true}); err != nil {
			t.Fatal(err)
		}
		p := e.SignalPath()
		if !p.Verified || p.Source.Channels != 6 || p.Source.Spatial != "" || p.Decoded != h.Format || p.BitPerfect {
			t.Fatalf("signal path: %+v", p)
		}
		if _, err = e.Seek(420 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		e.Stop()
	}
}

func TestPlayerStartsOnFirstFragment(t *testing.T) {
	data := spatial.ToneMP4(t, 2160, 0)
	next := bytes.Index(data, []byte("mdat")) + 4 + 4*1600
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data[:next])
		w.(http.Flusher).Flush()
		select {
		case <-gate:
			_, _ = w.Write(data[next:])
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d := player.StartDownload(ctx, server.URL, 0, nil, nil, player.DownloadOptions{})
	defer d.Close()
	s, err := player.OpenSpatialMP4Stream(d, spatial.Surround714)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Len() != -1 || d.Done() {
		t.Fatal("required entire download for open")
	}
	dst := make([]float32, 12*128)
	if n, err := s.Read(dst); n != len(dst) || err != nil {
		t.Fatal("first fragment", n, err)
	}
	close(gate)
	ref, err := spatial.OpenMP4(bytes.NewReader(data), spatial.Surround714)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]float32, len(dst))
	var total int
	for {
		n, x := ref.Read(want)
		if total > 0 {
			m, y := s.Read(dst)
			if m != n || !errors.Is(y, x) {
				t.Fatalf("sample %d: %d %v vs %d %v", total, m, y, n, x)
			}
		}
		if !slices.Equal(want[:n], dst[:n]) {
			t.Fatalf("PCM at %d", total)
		}
		total += n / 12
		if x == io.EOF {
			break
		}
		if x != nil {
			t.Fatal(x)
		}
	}
	if total != 32*spatial.Samples-2160 || s.Len() != int64(total) {
		t.Fatalf("premature end %d, length %d", total, s.Len())
	}
	if err = s.SetPosition(1023); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Read(dst); n != len(dst) || err != nil {
		t.Fatal(n, err)
	}
}
