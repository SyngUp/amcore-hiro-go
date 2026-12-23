package classic

import (
	"bytes"
	"slices"
	"testing"
)

func TestPreDerivedClassicAssetSelectionAndDescription(t *testing.T) {
	t.Parallel()

	audioKey := TrackKey{
		Key: bytes.Repeat([]byte{0x11}, 16),
		IV:  bytes.Repeat([]byte{0x22}, 16),
	}
	videoKey := TrackKey{
		Key: bytes.Repeat([]byte{0x33}, 16),
		IV:  bytes.Repeat([]byte{0x44}, 16),
	}
	subKey := TrackKey{
		Key: bytes.Repeat([]byte{0x55}, 16),
		IV:  bytes.Repeat([]byte{0x66}, 16),
	}

	audioLow := ClassicAsset{
		Flavor:        "aac",
		URL:           "https://cdn.example/low.m4p",
		FileExtension: "m4p",
		Kind:          "song",
		Metadata:      map[string]any{"bitRate": 128, "sampleRate": 44100},
		TrackKeys:     map[string]TrackKey{"audio": audioKey},
	}
	audioHigh := ClassicAsset{
		Flavor:        "hq",
		URL:           "https://cdn.example/high.m4p",
		FileExtension: "m4p",
		Kind:          "song",
		Metadata:      map[string]any{"bitRate": 256, "sampleRate": 44100},
		TrackKeys:     map[string]TrackKey{"audio": audioKey},
	}
	noKeys := ClassicAsset{
		Flavor:        "hq",
		URL:           "https://cdn.example/empty.m4p",
		FileExtension: "m4p",
		Kind:          "song",
		Metadata:      map[string]any{"bitRate": 256},
	}

	if !audioHigh.HasKeyMaterial() {
		t.Fatal("audioHigh.HasKeyMaterial() = false, want true")
	}
	if noKeys.HasKeyMaterial() {
		t.Fatal("noKeys.HasKeyMaterial() = true, want false")
	}

	ordered, err := OrderClassicAudioAssets([]ClassicAsset{noKeys, audioLow, audioHigh}, 0)
	if err != nil {
		t.Fatalf("OrderClassicAudioAssets: %v", err)
	}
	if len(ordered) != 2 || ordered[0].URL != audioHigh.URL || ordered[1].URL != audioLow.URL {
		t.Fatalf("ordered audio = %+v, want [high, low]", ordered)
	}

	video := ClassicAsset{
		Flavor:        "1080p",
		URL:           "https://cdn.example/mv.m4v",
		FileExtension: "m4v",
		Kind:          "music-video",
		FileSize:      123456,
		TrackKeys: map[string]TrackKey{
			"subtitle": subKey,
			"audio":    audioKey,
			"video":    videoKey,
		},
	}
	if !video.HasKeyMaterial() {
		t.Fatal("video.HasKeyMaterial() = false, want true")
	}
	desc := DescribeClassicAsset(video)
	if desc.QualityTier != "1080p" {
		t.Fatalf("QualityTier = %q, want 1080p", desc.QualityTier)
	}
	if !slices.Equal(desc.Tracks, []string{"video", "audio", "subtitle"}) {
		t.Fatalf("Tracks = %v, want [video audio subtitle]", desc.Tracks)
	}
}
