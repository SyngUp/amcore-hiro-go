package playback

import (
	"context"
	"errors"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/hls"
)

func TestStereoStreamsPicksHighestPerPlayableSlot(t *testing.T) {
	t.Parallel()
	variants := []hls.AudioVariant{
		{URI: "https://cdn/ec3.m3u8", Audio: "audio-atmos-2768", Codecs: "ec-3", Bandwidth: 768000},
		{URI: "https://cdn/ac3.m3u8", Audio: "audio-ac3-384", Codecs: "ac-3", Bandwidth: 384000},
		{URI: "https://cdn/xhe.m3u8", Audio: "audio-xhe-stereo-128", Codecs: "mp4a.40.42", Bandwidth: 128000},
		{URI: "https://cdn/alac192.m3u8", Audio: "audio-alac-stereo-192000-24", Codecs: "alac", Bandwidth: 4800000, SampleRate: 192000, BitDepth: 24},
		{URI: "https://cdn/alac96.m3u8", Audio: "audio-alac-stereo-96000-24", Codecs: "alac", Bandwidth: 2800000, SampleRate: 96000, BitDepth: 24},
		{URI: "https://cdn/alac48.m3u8", Audio: "audio-alac-stereo-48000-24", Codecs: "alac", Bandwidth: 1600000, SampleRate: 48000, BitDepth: 24},
		{URI: "https://cdn/alac44.m3u8", Audio: "audio-alac-stereo-44100-16", Codecs: "alac", Bandwidth: 900000, SampleRate: 44100, BitDepth: 16},
		{URI: "https://cdn/bin.m3u8", Audio: "audio-stereo-256-binaural", Codecs: "mp4a.40.2", Bandwidth: 270000},
		{URI: "https://cdn/dm.m3u8", Audio: "audio-stereo-256-downmix", Codecs: "mp4a.40.2", Bandwidth: 270000},
		{URI: "https://cdn/aac.m3u8", Audio: "audio-stereo-256", Codecs: "mp4a.40.2", Bandwidth: 270000},
		{URI: "https://cdn/he.m3u8", Audio: "audio-HE-stereo-64", Codecs: "mp4a.40.5", Bandwidth: 70000},
	}
	got := stereoStreams(variants, QualityPolicy{})
	wantSlots := []string{"hires", "lossless", "atmos-binaural", "atmos-downmix", "high", "efficient"}
	if len(got) != len(wantSlots) {
		t.Fatalf("got %d streams %+v, want %v", len(got), got, wantSlots)
	}
	for i, w := range wantSlots {
		if got[i].Slot != w {
			t.Fatalf("slot[%d] = %q, want %q (%+v)", i, got[i].Slot, w, got[i])
		}
	}
	if got[0].SampleRate != 192000 || got[0].BitDepth != 24 {
		t.Fatalf("hires = %+v, want 24/192", got[0])
	}
	if got[1].SampleRate != 48000 || got[1].BitDepth != 24 {
		t.Fatalf("lossless = %+v, want 24/48", got[1])
	}
	if got[2].BitRate != 256000 || got[5].BitRate != 64000 {
		t.Fatalf("bitrates = binaural:%d efficient:%d", got[2].BitRate, got[5].BitRate)
	}

	// Track with only 16/44.1 ALAC + AAC must NOT advertise hires or Atmos.
	stdOnly := stereoStreams([]hls.AudioVariant{
		{URI: "https://cdn/alac44.m3u8", Audio: "audio-alac-stereo-44100-16", Codecs: "alac", Bandwidth: 900000, SampleRate: 44100, BitDepth: 16},
		{URI: "https://cdn/aac.m3u8", Audio: "audio-stereo-256", Codecs: "mp4a.40.2", Bandwidth: 270000},
	}, QualityPolicy{})
	if len(stdOnly) != 2 || stdOnly[0].Slot != "lossless" || stdOnly[0].SampleRate != 44100 || stdOnly[1].Slot != "high" {
		t.Fatalf("stdOnly = %+v, want [lossless 16/44.1, high]", stdOnly)
	}
}

func TestStereoInventoryRoundTripsExactSlots(t *testing.T) {
	t.Parallel()
	const catalog = "https://audio.apple.com/master"
	master := makeMasterPlaylist(
		`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-192000-24",BANDWIDTH=4000000`, "192",
		`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24",BANDWIDTH=1000000`, "48",
		`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256-binaural"`, "bin",
		`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256-downmix"`, "mix",
		`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256"`, "aac",
		`#EXT-X-STREAM-INF:AUDIO="audio-HE-stereo-64"`, "he",
	)
	hints := AudioHints{MasterKnown: true, MasterURL: catalog, TraitsKnown: true}
	media := 0
	opts := EnhancedSelectOptions{
		FetchText: func(_ context.Context, uri string) (string, error) {
			if uri == catalog {
				return master, nil
			}
			media++
			return makeMediaPlaylist("audio.mp4"), nil
		},
	}
	streams, err := ResolveStereoStreams(t.Context(), hints, opts)
	if err != nil || len(streams) != 6 || media != 0 {
		t.Fatalf("inventory = %+v, err = %v, media fetches = %d", streams, err, media)
	}
	for _, s := range streams {
		req := StereoRequest{Slot: " " + s.Slot + " ", Mode: PreferStability, Atmos: AtmosSpeakers}
		selected, got, err := req.Select(t.Context(), hints, opts)
		if err != nil || selected.Source != "catalog" || selected.Variant.Audio != s.AudioGroup ||
			got.RequestedQuality != s.Slot || got.ActualQuality != s.Slot || got.Codec != s.Codec ||
			got.BitRate != s.BitRate || got.SampleRate != s.SampleRate || got.BitDepth != s.BitDepth || got.FallbackReason != "" {
			t.Fatalf("%+v resolved to %+v, err = %v", s, got, err)
		}
	}
	for _, slot := range []string{"ec3", "atmos-ec3", "ac3", "atmos", "xhe", "local", "high+speakers", "atmos-headphones"} {
		_, _, err := (StereoRequest{Slot: slot}).Select(t.Context(), hints, opts)
		if !errors.Is(err, ErrQualityUnavailable) {
			t.Errorf("slot %q: got %v, want unavailable", slot, err)
		}
	}
	hints.TraitsKnown = false
	for _, tc := range []struct {
		req          StereoRequest
		want, actual string
		reason       FallbackReason
	}{
		{StereoRequest{Level: "efficient"}, "efficient", "efficient", ""},
		{StereoRequest{Level: "hires", Atmos: " HEADPHONES "}, "atmos-binaural", "atmos-binaural", ""},
		{StereoRequest{Level: "efficient", Atmos: "speakers", Mode: PreferStability}, "atmos-downmix", "high", FallbackStability},
	} {
		_, got, err := tc.req.Select(t.Context(), hints, opts)
		if err != nil || got.RequestedQuality != tc.want || got.ActualQuality != tc.actual || got.FallbackReason != tc.reason {
			t.Errorf("%+v: %+v err=%v", tc.req, got, err)
		}
	}
}

func TestStereoLegacy64CannotSatisfyHigh(t *testing.T) {
	t.Parallel()
	const master = "https://audio.apple.com/master"
	opts := EnhancedSelectOptions{
		DeviceManifest: func(context.Context) (string, error) { return master, nil },
		FetchText: func(_ context.Context, uri string) (string, error) {
			if uri == master {
				return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-64",BANDWIDTH=70000`, "he"), nil
			}
			return makeMediaPlaylist("audio.mp4"), nil
		},
	}
	for _, req := range []StereoRequest{{Slot: "high"}, {Level: "high", Mode: Strict}} {
		if _, _, err := req.Select(t.Context(), AudioHints{}, opts); !errors.Is(err, ErrQualityUnavailable) {
			t.Errorf("%+v accepted legacy 64 kbps: %v", req, err)
		}
	}
	_, got, err := (StereoRequest{Level: "high"}).Select(t.Context(), AudioHints{}, opts)
	if err != nil || got.ActualQuality != "efficient" || got.FallbackReason != FallbackUnavailable {
		t.Fatalf("legacy fallback: %+v, %v", got, err)
	}
}

func TestStereoSelectionFallbackAndStrictHints(t *testing.T) {
	t.Parallel()
	const catalog, device = "https://audio.apple.com/master", "https://audio.apple.com/device"
	master := makeMasterPlaylist(
		`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24",BANDWIDTH=1000000`, "48",
		`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256",BANDWIDTH=270000`, "aac",
	)
	hints := AudioHints{MasterKnown: true, MasterURL: catalog, TraitsKnown: true, Traits: []string{"lossless"}}
	deviceCalls := 0
	opts := EnhancedSelectOptions{
		DeviceManifest: func(context.Context) (string, error) {
			deviceCalls++
			return device, nil
		},
		FetchText: func(_ context.Context, uri string) (string, error) {
			if uri == catalog || uri == device {
				return master, nil
			}
			return makeMediaPlaylist("audio.mp4"), nil
		},
	}
	for _, tc := range []struct {
		req          StereoRequest
		want, actual string
		reason       FallbackReason
	}{
		{StereoRequest{}, "hires", "lossless", FallbackUnavailable},
		{StereoRequest{Level: "bad", Atmos: "ec3"}, "hires", "lossless", FallbackUnavailable},
		{StereoRequest{Atmos: AtmosHeadphones}, "atmos-binaural", "lossless", FallbackUnavailable},
		{StereoRequest{Level: "lossless", Mode: PreferStability}, "lossless", "high", FallbackStability},
	} {
		_, got, err := tc.req.Select(t.Context(), hints, opts)
		if err != nil || got.RequestedQuality != tc.want || got.ActualQuality != tc.actual || got.FallbackReason != tc.reason || deviceCalls != 0 {
			t.Fatalf("%+v: %+v err=%v device=%d", tc.req, got, err, deviceCalls)
		}
	}
	for _, req := range []StereoRequest{{Mode: Strict}, {Slot: "HIRES"}} {
		deviceCalls = 0
		_, _, err := req.Select(t.Context(), hints, opts)
		if !errors.Is(err, ErrQualityUnavailable) || deviceCalls != 1 {
			t.Fatalf("%+v accepted 48 kHz or skipped device: err=%v device=%d", req, err, deviceCalls)
		}
	}
	// A missing ALAC group is a value-form CodecNotFoundError. It should
	// advance to AAC, but a source failure must not try the next candidate.
	master = makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256",BANDWIDTH=270000`, "aac")
	_, got, err := (StereoRequest{}).Select(t.Context(), AudioHints{}, opts)
	if err != nil || got.ActualQuality != "high" || got.BitRate != 256000 || got.FallbackReason != FallbackUnavailable {
		t.Fatalf("missing ALAC: %+v err=%v", got, err)
	}
	deviceCalls = 0
	opts.DeviceManifest = func(context.Context) (string, error) {
		deviceCalls++
		return "", context.DeadlineExceeded
	}
	if _, _, err := (StereoRequest{}).Select(t.Context(), AudioHints{}, opts); !errors.Is(err, context.DeadlineExceeded) || deviceCalls != 1 {
		t.Fatalf("timeout: err=%v device=%d", err, deviceCalls)
	}
}

func TestStereoInventoryLegacyHEAppearsOnce(t *testing.T) {
	t.Parallel()
	got := stereoStreams([]hls.AudioVariant{{Audio: "audio-stereo-64", Bandwidth: 73000}}, QualityPolicy{})
	if len(got) != 1 || got[0].Slot != "efficient" || got[0].Codec != "aac" || got[0].BitRate != 64000 {
		t.Fatalf("legacy HE inventory: %+v", got)
	}
}
