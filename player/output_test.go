package player

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

// Metadata from a resolver cannot grant a lossy decoder an exclusive route.
func TestSignalPathDistinguishesSourceFromDecodedFormat(t *testing.T) {
	data := readFixture(t, "seek-aac.m4a")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	e := NewEngine(Events{})
	defer e.Close()
	h, err := e.OpenTrack(t.Context(), TrackRequest{URL: server.URL + "/not-for-logs", TrackID: "one", Info: &StreamInfo{Codec: "alac", BitDepth: 24, SampleRate: 96000, Quality: "lossless", RequestedQuality: "hires", FallbackReason: "rate"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Activate(h, ActivationRequest{Paused: true}); err != nil {
		t.Fatal(err)
	}
	path := e.SignalPath()
	if !path.Verified || path.Decoded.Codec != "aac" || path.Decoded.SampleRate != 44100 || path.Decoded.BitDepth != 0 || path.Source.SampleRate != 96000 ||
		path.Quality != "lossless" || path.RequestedQuality != "hires" || path.BitPerfect {
		t.Fatalf("unexpected path %+v", path)
	}
	if err := e.SetOutput(t.Context(), OutputOptions{DeviceID: "unverified", BitPerfect: true}); !errors.Is(err, ErrBitPerfect) {
		t.Fatalf("accepted AAC: %v", err)
	}
	raw, err := json.Marshal(path)
	if err != nil || strings.Contains(string(raw), "not-for-logs") {
		t.Fatalf("unsafe diagnostic: %s %v", raw, err)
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
