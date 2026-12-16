package player

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenMP4StreamEC3AndAC3Multichannel(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		wantCodec string
	}{
		{"eac3_5p1", filepath.Join("..", "eac3", "testdata", "tones_48k_5p1_384k.eac3.mp4"), "ec3"},
		{"ac3_5p1", filepath.Join("..", "eac3", "testdata", "tone_48k_5p1_448k.ac3.mp4"), "ac3"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			s, err := OpenMP4Stream(downloaded(raw))
			if err != nil {
				t.Fatalf("OpenMP4Stream(%s): %v", tc.name, err)
			}
			defer s.Close()

			if s.SampleRate() != 48000 {
				t.Fatalf("SampleRate = %d, want 48000", s.SampleRate())
			}
			if s.Channels() != 6 {
				t.Fatalf("Channels = %d, want 6 (discrete 5.1)", s.Channels())
			}

			var full []float32
			buf := make([]float32, 4096*6)
			for {
				n, err := s.Read(buf)
				if n > 0 {
					full = append(full, buf[:n]...)
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
			}
			totalFrames := len(full) / 6
			if totalFrames == 0 {
				t.Fatal("decoded zero frames")
			}

			// Verify spectrum captured without panicking on 6ch input.
			_, spec := s.Source()
			if spec == nil {
				t.Fatal("expected non-nil Spectrum")
			}
			bands, ok := spec.At(0)
			if !ok || len(bands) != Bands {
				t.Fatalf("spectrum At(0) = (%d bands, %v), want (%d, true)", len(bands), ok, Bands)
			}

			// Verify SetPosition seeks cleanly on 6ch stream.
			target := int64(totalFrames / 2)
			if err := s.SetPosition(target); err != nil {
				t.Fatalf("SetPosition(%d): %v", target, err)
			}
			n, err := s.Read(buf[:512*6])
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("Read after seek: %v", err)
			}
			if n == 0 {
				t.Fatal("zero samples after seek")
			}
			want := full[int(target)*6 : int(target)*6+n]
			var maxD float64
			for i := range n {
				if d := math.Abs(float64(buf[i] - want[i])); d > maxD {
					maxD = d
				}
			}
			if maxD > 0.05 {
				t.Fatalf("seek to %d differed by %.4f", target, maxD)
			}

			// Verify Engine.OpenFile reports discrete 6ch format and codec label.
			eng := NewEngine(Events{})
			defer eng.Close()
			h, err := eng.OpenFile(context.Background(), FileRequest{Path: tc.path, TrackID: tc.name, Key: tc.name})
			if err != nil {
				t.Fatalf("Engine.OpenFile: %v", err)
			}
			defer h.Close()
			if h.Format.Codec != tc.wantCodec || h.Format.Channels != 6 || h.Format.SampleRate != 48000 {
				t.Fatalf("TrackHandle.Format = %+v, want codec=%s ch=6 rate=48000", h.Format, tc.wantCodec)
			}
		})
	}
}
