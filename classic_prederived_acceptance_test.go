package amcore

import (
	"bytes"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/classic"
)

func TestClassicDispatchPreDerivedTrackKeys(t *testing.T) {
	t.Parallel()

	vidKey := bytes.Repeat([]byte{0xaa}, 16)
	vidIV := bytes.Repeat([]byte{0xbb}, 16)
	audKey := bytes.Repeat([]byte{0xcc}, 16)
	audIV := bytes.Repeat([]byte{0xdd}, 16)
	subKey := bytes.Repeat([]byte{0xee}, 16)
	subIV := bytes.Repeat([]byte{0xff}, 16)

	asset := classic.ClassicAsset{
		Flavor:        "1080p",
		URL:           "https://cdn.example/video.m4v",
		FileExtension: "m4v",
		Kind:          "music-video",
		TrackKeys: map[string]classic.TrackKey{
			"video":    {Key: vidKey, IV: vidIV},
			"audio":    {Key: audKey, IV: audIV},
			"subtitle": {Key: subKey, IV: subIV},
		},
	}

	disp := NewClassicDispatch(ClassicDispatchConfig{
		Title:      "Remote MV",
		CDNHeaders: map[string]string{"User-Agent": "Music/5.0.2"},
		Assets:     []classic.ClassicAsset{asset},
	})

	if !disp.HasSeedMaterial() {
		t.Fatal("HasSeedMaterial() = false for pre-derived TrackKeys, want true")
	}

	// DeriveKeys with includeSubtitles=true returns all three tracks.
	withSubs, err := disp.DeriveKeys(disp.Assets[0], true)
	if err != nil {
		t.Fatalf("DeriveKeys(true): %v", err)
	}
	if len(withSubs) != 3 {
		t.Fatalf("len(withSubs) = %d, want 3", len(withSubs))
	}
	if !bytes.Equal(withSubs["video"].Key, vidKey) || !bytes.Equal(withSubs["audio"].IV, audIV) || !bytes.Equal(withSubs["subtitle"].Key, subKey) {
		t.Fatalf("derived track keys mismatch: %+v", withSubs)
	}

	// Mutating returned key bytes must not corrupt the cached ClassicDispatch.
	withSubs["video"].Key[0] ^= 0xff
	withoutSubs, err := disp.DeriveKeys(disp.Assets[0], false)
	if err != nil {
		t.Fatalf("DeriveKeys(false): %v", err)
	}
	if _, hasSub := withoutSubs["subtitle"]; hasSub {
		t.Fatal("DeriveKeys(false) unexpectedly included subtitle key")
	}
	if !bytes.Equal(withoutSubs["video"].Key, vidKey) {
		t.Fatal("mutating returned key corrupted ClassicDispatch asset keys")
	}

	// Clone must deep-copy TrackKeys so caller mutations stay isolated.
	cloned := disp.Clone()
	cloned.Assets[0].TrackKeys["video"].Key[0] ^= 0xff
	delete(cloned.Assets[0].TrackKeys, "audio")
	checkAgain, err := disp.DeriveKeys(disp.Assets[0], false)
	if err != nil {
		t.Fatalf("DeriveKeys after clone mutation: %v", err)
	}
	if !bytes.Equal(checkAgain["video"].Key, vidKey) || !bytes.Equal(checkAgain["audio"].Key, audKey) {
		t.Fatal("mutating Clone().Assets TrackKeys corrupted original ClassicDispatch")
	}

	// Custom DeriveKeys hook still takes precedence over pre-derived TrackKeys.
	overrideKey := bytes.Repeat([]byte{0x12}, 16)
	hooked := NewClassicDispatch(ClassicDispatchConfig{
		Assets: []classic.ClassicAsset{asset},
		DeriveKeys: func(classic.ClassicAsset, bool) (map[string]classic.TrackKey, error) {
			return map[string]classic.TrackKey{"audio": {Key: overrideKey, IV: overrideKey}}, nil
		},
	})
	gotHooked, err := hooked.DeriveKeys(hooked.Assets[0], true)
	if err != nil {
		t.Fatalf("hooked DeriveKeys: %v", err)
	}
	if !bytes.Equal(gotHooked["audio"].Key, overrideKey) {
		t.Fatal("custom DeriveKeys hook did not take precedence")
	}
}
