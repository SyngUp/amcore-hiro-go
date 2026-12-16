package playback

import "testing"

func TestAtmosEC3QualityAndCandidates(t *testing.T) {
	if !IsAtmos("atmos-ec3") {
		t.Fatal("IsAtmos(atmos-ec3) = false, want true")
	}
	for _, tc := range []struct {
		ask       string
		wantLevel string
		wantAtmos string
	}{
		{"ec3", "high", AtmosEC3},
		{"ec-3", "high", AtmosEC3},
		{"atmos-ec3", "high", AtmosEC3},
		{"atmos-native", "high", AtmosEC3},
		{"hires+ec3", "hires", AtmosEC3},
		{"lossless+ec3", "lossless", AtmosEC3},
	} {
		lvl, atm := SplitAsk(tc.ask)
		if lvl != tc.wantLevel || atm != tc.wantAtmos {
			t.Errorf("SplitAsk(%q) = (%q, %q), want (%q, %q)", tc.ask, lvl, atm, tc.wantLevel, tc.wantAtmos)
		}
	}

	strict := QualityPolicy{Mode: Strict}
	for _, q := range []string{"ec3", "atmos-ec3", "hires+ec3", "lossless+ec3"} {
		if err := strict.validate(q); err != nil {
			t.Errorf("Strict.validate(%q) = %v, want nil", q, err)
		}
	}

	cs := candidatesFor(splitQuality("hires+ec3"), audioInfo{atmos: true, lossless: true}, true)
	if len(cs) < 2 {
		t.Fatalf("candidatesFor(hires+ec3) = %+v, want >= 2", cs)
	}
	if cs[0].quality != "atmos-ec3" || cs[0].hlsKind != "ec3" || cs[0].codec != "ec3" || !cs[0].atmos {
		t.Fatalf("first candidate = %+v, want atmos-ec3 / ec3", cs[0])
	}
	if cs[1].quality != "hires" || cs[1].codec != "alac" {
		t.Fatalf("fallback candidate = %+v, want hires alac", cs[1])
	}
}
