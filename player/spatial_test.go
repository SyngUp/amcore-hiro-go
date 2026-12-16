package player

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

func TestSpatialSelectionAndOrdinaryFallback(t *testing.T) {
	for _, tc := range []struct {
		options []Option
		want    string
	}{
		{[]Option{WithSpatial(spatial.Binaural)}, "ec3"},
		{[]Option{WithQuality("atmos-binaural", playback.QualityPolicy{}), WithSpatial(spatial.Surround714)}, "atmos-binaural"},
		{[]Option{WithSpatial(spatial.Surround512), WithQuality("lossless+ec3", playback.QualityPolicy{})}, "lossless+ec3"},
	} {
		session := newSongSession(t)
		session.resolve = func(_ context.Context, r playback.Request) error {
			if r.Quality != tc.want {
				t.Errorf("quality %s, want %s", r.Quality, tc.want)
			}
			return nil
		}
		p := newTestPlayer(t, session, tc.options...)
		h, err := p.prepare(t.Context(), "track", amsdk.SongFromID("42"), false)
		if err != nil {
			t.Fatal(err)
		}
		if h.Format.Spatial != "" || h.Format.ChannelMask != 0 {
			t.Fatal("source fallback mislabeled", h.Format)
		}
		if _, err := p.Engine().Activate(h, ActivationRequest{Paused: true}); err != nil {
			t.Fatal(err)
		}
		if path := p.Engine().SignalPath(); path.SpatialRequested == "" || !path.SpatialFallback || path.Decoded.Spatial != "" {
			t.Fatal("source fallback missing from signal path", path)
		}
		p.Close()
	}
	if p, err := New(newSongSession(t), WithSpatial("bad-layout")); p != nil || !errors.Is(err, spatial.ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestSpatialPreservesFLAC(t *testing.T) {
	raw, _ := makeTestFLAC(t, testFLACSpec{sampleRate: 48000, channels: 2, bitDepth: 24, frames: 48000})
	path := filepath.Join(t.TempDir(), "stereo.flac")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(Events{}, WithSpatialOutput(spatial.Surround714))
	defer e.Close()
	h, err := e.OpenFile(t.Context(), FileRequest{Path: path, TrackID: "stereo"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if !h.directEligible() || h.Format.Spatial != "" {
		t.Fatal("spatial selection altered stereo FLAC", h.Format)
	}
	if _, err := e.Activate(h, ActivationRequest{Paused: true}); err != nil {
		t.Fatal(err)
	}
	p := e.SignalPath()
	if !p.Verified || p.Decoded.Codec != "flac" || p.Decoded.Channels != 2 ||
		p.SpatialRequested != spatial.Surround714 || !p.SpatialFallback {
		t.Fatal("unexpected FLAC signal path", p)
	}
}

func TestSpatialRequiresMetadata(t *testing.T) {
	b, err := os.ReadFile("../eac3/testdata/tones_48k_5p1_384k.eac3.mp4")
	if err != nil {
		t.Fatal(err)
	}
	d := downloaded(b)
	defer d.Close()
	if _, err = OpenSpatialMP4Stream(d, spatial.Binaural); !errors.Is(err, spatial.ErrNoJOC) {
		t.Fatal(err)
	}
	core, err := OpenMP4Stream(d)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if core.Channels() != 6 {
		t.Fatal(core.Channels())
	}
}
