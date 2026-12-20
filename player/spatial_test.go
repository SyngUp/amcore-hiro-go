package player

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/headtrack"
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

func TestProbeDolbyFilesMatchesPlayback(t *testing.T) {
	for _, tc := range []struct{ file, codec string }{
		{"tone_48k_5p1_448k.ac3.mp4", "ac3"},
		{"tones_48k_5p1_384k.eac3.mp4", "ec3"},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			path := filepath.Join("..", "eac3", "testdata", tc.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := ProbeFile(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			e := NewEngine(Events{})
			defer e.Close()
			h, err := e.OpenFile(t.Context(), FileRequest{Path: path})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if info.Type != "m4a" || info.Codec != tc.codec || info.SampleRate != 48000 ||
				h.Format.Codec != info.Codec || h.Format.SampleRate != info.SampleRate || h.Format.Channels != 6 {
				t.Fatalf("probe %+v, opened %+v", info, h.Format)
			}
		})
	}
}

func TestEngineRuntimeSpatialAndHeadTracker(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()

	if err := e.SetSpatialOutput("invalid-layout"); !errors.Is(err, spatial.ErrUnsupported) {
		t.Fatalf("invalid layout = %v, want ErrUnsupported", err)
	}
	filter := headtrack.NewFilter(0)
	if err := e.SetHeadTracker(filter); !errors.Is(err, spatial.ErrUnsupported) {
		t.Fatalf("SetHeadTracker without binaural = %v, want ErrUnsupported", err)
	}

	// Switch to binaural at runtime and bind live head tracker.
	if err := e.SetSpatialOutput(spatial.Binaural); err != nil {
		t.Fatalf("SetSpatialOutput(Binaural): %v", err)
	}
	if got := e.SpatialOutput(); got != spatial.Binaural {
		t.Fatalf("SpatialOutput = %q, want binaural", got)
	}
	if err := e.SetHeadTracker(filter); err != nil {
		t.Fatalf("SetHeadTracker: %v", err)
	}
	if !e.HeadTracking() {
		t.Fatal("expected HeadTracking() == true")
	}
	if path := e.SignalPath(); !path.HeadTracking || path.SpatialRequested != spatial.Binaural {
		t.Fatalf("SignalPath = %+v, want HeadTracking=true SpatialRequested=binaural", path)
	}

	// SetHeadOrientation detaches the live tracker cleanly.
	if err := e.SetHeadOrientation(spatial.Orientation{Yaw: 20}); err != nil {
		t.Fatalf("SetHeadOrientation: %v", err)
	}
	if e.HeadTracking() {
		t.Fatal("SetHeadOrientation should detach live head tracker")
	}

	// Re-attach tracker, then switch layout away from binaural: tracker detaches.
	if err := e.SetHeadTracker(filter); err != nil {
		t.Fatal(err)
	}
	if err := e.SetSpatialOutput(spatial.Surround51); err != nil {
		t.Fatal(err)
	}
	if e.HeadTracking() {
		t.Fatal("switching away from binaural should detach head tracker")
	}
	if path := e.SignalPath(); path.HeadTracking || path.SpatialRequested != spatial.Surround51 {
		t.Fatalf("SignalPath = %+v, want HeadTracking=false SpatialRequested=5.1", path)
	}

	// Option order independence: WithHeadTracker before WithSpatialOutput works.
	e2 := NewEngine(Events{}, WithHeadTracker(filter), WithSpatialOutput(spatial.Binaural))
	defer e2.Close()
	if !e2.HeadTracking() {
		t.Fatal("WithHeadTracker + WithSpatialOutput should activate head tracking")
	}
}

func TestEngineBinauralOptionsAndValidation(t *testing.T) {
	e := NewEngine(Events{},
		WithSpatialOutput(spatial.Binaural),
		WithBinauralOptions(spatial.BinauralOptions{Head: "ku100", Room: spatial.RoomMid, Dynamics: true}),
	)
	defer e.Close()

	got := e.BinauralOptions()
	if got.Head != "D1" || got.Room != spatial.RoomMid || !got.Dynamics {
		t.Fatalf("initial BinauralOptions = %+v, want D1/mid/true", got)
	}
	if err := e.SetBinauralOptions(spatial.BinauralOptions{Head: "H99"}); !errors.Is(err, spatial.ErrUnsupported) {
		t.Fatalf("invalid head = %v, want ErrUnsupported", err)
	}
	if err := e.SetBinauralOptions(spatial.BinauralOptions{Room: "cathedral"}); !errors.Is(err, spatial.ErrUnsupported) {
		t.Fatalf("invalid room = %v, want ErrUnsupported", err)
	}
	if err := e.SetBinauralOptions(spatial.BinauralOptions{Head: "h12", Room: spatial.RoomFar, Dynamics: false}); err != nil {
		t.Fatalf("SetBinauralOptions(H12): %v", err)
	}
	got = e.BinauralOptions()
	if got.Head != "H12" || got.Room != spatial.RoomFar || got.Dynamics {
		t.Fatalf("updated BinauralOptions = %+v, want H12/far/false", got)
	}

	// CustomIR must be defensively cloned across both SetBinauralOptions and BinauralOptions.
	custom := make([]float32, spatial.CustomHRIRLen)
	custom[0] = 0.75
	if err := e.SetBinauralOptions(spatial.BinauralOptions{CustomIR: custom}); err != nil {
		t.Fatalf("SetBinauralOptions(CustomIR): %v", err)
	}
	custom[0] = 0.1
	readBack := e.BinauralOptions()
	if len(readBack.CustomIR) != spatial.CustomHRIRLen || readBack.CustomIR[0] != 0.75 {
		t.Fatalf("CustomIR not cloned on set: got %g", readBack.CustomIR[0])
	}
	readBack.CustomIR[0] = 0.2
	if e.BinauralOptions().CustomIR[0] != 0.75 {
		t.Fatal("CustomIR not cloned on get")
	}

	// OpenSpatialMP4StreamWithOptions validates options and rejects non-JOC files.
	b, err := os.ReadFile("../eac3/testdata/tones_48k_5p1_384k.eac3.mp4")
	if err != nil {
		t.Fatal(err)
	}
	d := downloaded(b)
	defer d.Close()
	if _, err := OpenSpatialMP4StreamWithOptions(d, spatial.Binaural, spatial.BinauralOptions{Head: "H12", Room: spatial.RoomNear, Dynamics: true}); !errors.Is(err, spatial.ErrNoJOC) {
		t.Fatalf("OpenSpatialMP4StreamWithOptions(non-JOC) = %v, want ErrNoJOC", err)
	}
}

func TestEngineSpatialInteractiveAndSignalPath(t *testing.T) {
	filter := headtrack.NewFilter(0)
	e := NewEngine(Events{},
		WithSpatialOutput(spatial.Binaural),
		WithSpatialInteractive(true),
		WithBinauralOptions(spatial.BinauralOptions{Head: "H12", Room: spatial.RoomMid, Dynamics: true}),
	)
	defer e.Close()

	if !e.SpatialInteractive() {
		t.Fatal("expected SpatialInteractive() == true")
	}
	if e.HeadTracking() {
		t.Fatal("expected HeadTracking() == false without head tracker")
	}
	// Interactive spatial UI alone must keep global output latency at
	// LatencyPlayback so switching UI panes never reopens the audio device.
	if got := audio.CurrentLatency(); got != audio.LatencyPlayback {
		t.Fatalf("audio.CurrentLatency() with SpatialInteractive only = %v, want LatencyPlayback", got)
	}
	path := e.SignalPath()
	if !path.SpatialInteractive || path.HeadTracking ||
		path.BinauralHead != "H12" || path.BinauralRoom != spatial.RoomMid || !path.BinauralDynamics {
		t.Fatalf("unexpected SignalPath: %+v", path)
	}
	if _, ok := e.SpatialScene(); ok {
		t.Fatal("expected SpatialScene() == false with no active track")
	}

	// Verify SetSpatialObjectMix and SetSpatialTuning validation/round-trip.
	mix := spatial.ObjectMix{SoloMask: 1 << 2, MuteMask: 1 << 5}
	e.SetSpatialObjectMix(mix)
	if got := e.SpatialObjectMix(); got != mix {
		t.Fatalf("SpatialObjectMix = %+v, want %+v", got, mix)
	}
	if err := e.SetSpatialTuning(spatial.Tuning{Focus: 2, HeightScale: 0, Offset: [3]float32{9, -9, 3}}); err != nil {
		t.Fatalf("SetSpatialTuning: %v", err)
	}
	wantTuning := spatial.Tuning{Offset: [3]float32{2.5, -2.5, 1}, HeightScale: 1, Focus: 1}
	if got := e.SpatialTuning(); got != wantTuning {
		t.Fatalf("SpatialTuning = %+v, want %+v", got, wantTuning)
	}
	if err := e.SetSpatialTuning(spatial.Tuning{Focus: float32(math.NaN())}); !errors.Is(err, spatial.ErrInvalid) {
		t.Fatalf("NaN Focus = %v, want ErrInvalid", err)
	}
	if err := e.SetSpatialTuning(spatial.Tuning{Offset: [3]float32{float32(math.Inf(1))}}); !errors.Is(err, spatial.ErrInvalid) {
		t.Fatalf("Inf Offset = %v, want ErrInvalid", err)
	}

	// HeadOrientation tracks both fixed poses and live tracker detachment while keeping SpatialInteractive.
	if err := e.SetHeadTracker(filter); err != nil {
		t.Fatal(err)
	}
	if !e.HeadTracking() || !e.SignalPath().HeadTracking {
		t.Fatal("expected HeadTracking() == true with tracker")
	}
	if got := audio.CurrentLatency(); got != audio.LatencyInteractive {
		t.Fatalf("audio.CurrentLatency() with hardware head tracker = %v, want LatencyInteractive", got)
	}
	if err := e.SetHeadOrientation(spatial.Orientation{Yaw: -30, Pitch: 10, Roll: -5}); err != nil {
		t.Fatal(err)
	}
	if got := audio.CurrentLatency(); got != audio.LatencyPlayback {
		t.Fatalf("audio.CurrentLatency() after detaching head tracker = %v, want LatencyPlayback", got)
	}
	if e.HeadTracking() || !e.SpatialInteractive() || !e.SignalPath().SpatialInteractive {
		t.Fatalf("SetHeadOrientation should detach tracker while keeping SpatialInteractive: tracking=%v interactive=%v",
			e.HeadTracking(), e.SpatialInteractive())
	}
	if got := e.HeadOrientation(); got != (spatial.Orientation{Yaw: -30, Pitch: 10, Roll: -5}) {
		t.Fatalf("HeadOrientation = %+v, want {-30 10 -5}", got)
	}

	// Switching spatial options updates SignalPath cleanly; non-binaural omits binaural fields.
	if err := e.SetBinauralOptions(spatial.BinauralOptions{Head: "D1", Room: spatial.RoomFar, Dynamics: false}); err != nil {
		t.Fatal(err)
	}
	path = e.SignalPath()
	if path.BinauralHead != "D1" || path.BinauralRoom != spatial.RoomFar || path.BinauralDynamics {
		t.Fatalf("SignalPath after SetBinauralOptions = %+v", path)
	}
	e.SetSpatialInteractive(false)
	if e.SpatialInteractive() || e.SignalPath().SpatialInteractive {
		t.Fatal("expected SpatialInteractive() == false after disable")
	}
	if err := e.SetSpatialOutput(spatial.Surround714); err != nil {
		t.Fatal(err)
	}
	path = e.SignalPath()
	if path.BinauralHead != "" || path.BinauralRoom != "" || path.BinauralDynamics {
		t.Fatalf("non-binaural SignalPath should omit binaural fields: %+v", path)
	}
}

func TestSpatialMaxAheadRespectsPlaybackLatency(t *testing.T) {
	prev := audio.CurrentLatency()
	t.Cleanup(func() { audio.SetLatency(prev) })

	audio.SetLatency(audio.LatencyPlayback)
	if got := spatialMaxAheadFrames(48000); got < 4000 {
		t.Fatalf("spatialMaxAheadFrames(48000) under LatencyPlayback = %d, want >= 4000", got)
	}
	if got := spatialMaxAheadFrames(44100); got < 3675 {
		t.Fatalf("spatialMaxAheadFrames(44100) under LatencyPlayback = %d, want >= 3675", got)
	}
	if got := spatialMaxAheadFrames(96000); got < 8000 {
		t.Fatalf("spatialMaxAheadFrames(96000) under LatencyPlayback = %d, want >= 8000", got)
	}

	audio.SetLatency(audio.LatencyInteractive)
	if got, want := spatialMaxAheadFrames(48000), headtrackMaxAheadFrames(48000); got != want {
		t.Fatalf("spatialMaxAheadFrames(48000) under LatencyInteractive = %d, want %d", got, want)
	}
}
