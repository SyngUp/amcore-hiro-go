package player

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

type initialOutput struct {
	audio.Output
	mask uint32
}

func (o *initialOutput) SelectLayout(_ context.Context, _ string, mask uint32) error {
	o.mask = mask
	return nil
}

func TestSetOutputBeforeSpatialActivation(t *testing.T) {
	e := NewEngine(Events{}, WithSpatialOutput(spatial.Surround512))
	defer e.Close()
	o := new(initialOutput)
	e.output = o
	if err := e.SetOutput(t.Context(), OutputOptions{DeviceID: "fixed"}); err != nil {
		t.Fatal(err)
	}
	if o.mask != spatial.Surround512.ChannelMask() {
		t.Fatalf("initial speaker mask %#x", o.mask)
	}
}

// Metadata from a resolver cannot grant a lossy decoder an exclusive route.
func TestSignalPathDistinguishesSourceFromDecodedFormat(t *testing.T) {
	data := readFixture(t, "seek-aac.m4a")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	e := NewEngine(Events{})
	defer e.Close()
	h, err := e.OpenTrack(t.Context(), TrackRequest{URL: server.URL + "/not-for-logs", TrackID: "one", Info: &StreamInfo{Codec: "alac", BitDepth: 24, SampleRate: 96000, BitRate: 3200000, Quality: "lossless", RequestedQuality: "hires", FallbackReason: "rate"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Activate(h, ActivationRequest{Paused: true}); err != nil {
		t.Fatal(err)
	}
	path := e.SignalPath()
	if !path.Verified || path.Decoded.Codec != "aac" || path.Decoded.SampleRate != 44100 || path.Decoded.BitDepth != 0 || path.Source.SampleRate != 96000 || path.Source.BitRate != 3200000 ||
		path.Quality != "lossless" || path.RequestedQuality != "hires" || path.BitPerfect {
		t.Fatalf("unexpected path %+v", path)
	}
	if err := e.SetOutput(t.Context(), OutputOptions{DeviceID: "unverified", BitPerfect: true}); !errors.Is(err, ErrBitPerfect) {
		t.Fatalf("accepted AAC: %v", err)
	}
	raw, err := json.Marshal(path)
	if err != nil || strings.Contains(string(raw), "not-for-logs") || !strings.Contains(string(raw), `"bitRate":3200000`) {
		t.Fatalf("unsafe or incomplete diagnostic: %s %v", raw, err)
	}
}

func TestNewEngineNilOptionsAndSignalPathBitRate(t *testing.T) {
	e := NewEngine(Events{}, nil, WithFades(), nil)
	defer e.Close()
	if !e.fades {
		t.Fatal("expected non-nil option to apply alongside nil options")
	}
	h := silentHandle("br", 48000)
	h.Info = &StreamInfo{BitRate: 256000}
	if _, err := e.Activate(h, ActivationRequest{Paused: true}); err != nil {
		t.Fatal(err)
	}
	path := e.SignalPath()
	if path.Source.BitRate != 256000 {
		t.Fatalf("Source.BitRate = %d, want 256000", path.Source.BitRate)
	}
	// Zero BitRate must be omitted in JSON via omitempty.
	raw, err := json.Marshal(Format{Codec: "aac", SampleRate: 44100})
	if err != nil || strings.Contains(string(raw), "bitRate") {
		t.Fatalf("zero Format.BitRate should be omitted: %s %v", raw, err)
	}
}

func TestDirectModeRefusesSoftwareProcessing(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()
	cfg := DSPConfig{Equalizer: audio.Equalizer{PreampDB: -3}}
	if err := e.SetDSP(cfg); err != nil {
		t.Fatal(err)
	}
	if err := e.SetOutput(t.Context(), OutputOptions{DeviceID: "any", BitPerfect: true}); !errors.Is(err, ErrBitPerfect) {
		t.Fatal(err)
	}
	if err := e.SetDSP(DSPConfig{}); err != nil {
		t.Fatal(err)
	}
	e.directID = "test"
	if err := e.SetDSP(cfg); !errors.Is(err, ErrBitPerfect) {
		t.Fatal(err)
	}
	e.SetSoundCheck(true)
	if e.SetVolume(.4) != 1 || e.SignalPath().SoundCheck || e.SignalPath().BitPerfect {
		t.Fatal("accepted processing or claimed an inactive device")
	}
	h := silentHandle("faked", 12)
	h.Format = Format{Codec: "alac", Channels: 2, BitDepth: 16, SampleRate: 48000}
	if _, err := e.Activate(h, ActivationRequest{}); !errors.Is(err, ErrBitPerfect) {
		t.Fatal("unverified PCM claimed direct output")
	}
}

type testReservation struct {
	audio.Output
	current *audio.Player
	fail    bool
}

func (o *testReservation) Reserve(ctx context.Context, id string, rate, bits int) error {
	if o.fail {
		return audio.ErrDevice
	}
	if o.current.Volume() != 1 || o.current.Playing() || rate != 48000 || bits != 24 {
		return audio.ErrExclusive
	}
	return nil
}

// A paused non-zero position is normally silent until Resume fades in.
// Switching to exclusive output must release that gain before reservation.
func TestPausedDirectSwitchRestoresGain(t *testing.T) {
	e := NewEngine(Events{}, WithFades())
	defer e.Close()
	h := silentHandle("track", 48000*15)
	h.decoded = Format{Codec: "alac", SampleRate: 48000, Channels: 2, BitDepth: 24}
	h.verified = true
	o := &testReservation{current: h.Player, fail: true}
	e.output = o
	if _, err := e.Activate(h, ActivationRequest{Position: time.Second, Paused: true}); err != nil {
		t.Fatal(err)
	}
	opts := OutputOptions{BitPerfect: true, DeviceID: "test"}
	if err := e.SetOutput(t.Context(), opts); !errors.Is(err, audio.ErrDevice) || h.Player.Volume() != 0 || e.State().Playing || e.SignalPath().BitPerfectRequested {
		t.Fatalf("bad rollback: %v", err)
	}
	o.fail = false
	if err := e.SetOutput(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if state, err := e.Resume(); err != nil || !state.Playing || !h.Player.Playing() || h.Player.Volume() != 1 {
		t.Fatalf("resume failed: %+v, %v", state, err)
	}
}

// An unsuccessful start cannot be advertised to the host as audible playback.
func TestResumePropagatesStartFailure(t *testing.T) {
	for _, opt := range [][]EngineOption{nil, {WithFades()}} {
		e := NewEngine(Events{}, opt...)
		h := silentHandle("closed", 48000)
		if _, err := e.Activate(h, ActivationRequest{Position: time.Millisecond, Paused: true}); err != nil {
			t.Fatal(err)
		}
		h.Player.Close()
		if state, err := e.Resume(); err == nil || state.Playing || e.State().Playing {
			t.Fatalf("false resume: %+v, %v", state, err)
		}
		e.Close()
	}
}

func TestSnapshotAndEngineOutputErrorSubscription(t *testing.T) {
	t.Parallel()

	cleanRaw, err := json.Marshal(Snapshot{Playing: true, Device: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cleanRaw), "outputError") || strings.Contains(string(cleanRaw), "outputDegraded") {
		t.Fatalf("healthy Snapshot should omit output error fields: %s", cleanRaw)
	}

	degradedRaw, err := json.Marshal(Snapshot{
		Playing:        true,
		Device:         "default",
		OutputError:    "audio: PulseAudio: Connection refused",
		OutputDegraded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(degradedRaw), `"outputError":"audio: PulseAudio: Connection refused"`) ||
		!strings.Contains(string(degradedRaw), `"outputDegraded":true`) {
		t.Fatalf("degraded Snapshot missing expected JSON fields: %s", degradedRaw)
	}

	e := NewEngine(Events{
		OutputError: func(OutputErrorEvent) {},
	})
	if e.offOutputErr == nil {
		t.Fatal("expected NewEngine to subscribe to audio.OnOutputError when Events.OutputError is set")
	}
	e.Close()
	if e.offOutputErr != nil {
		t.Fatal("expected Engine.Close to unregister OutputError listener")
	}
}
