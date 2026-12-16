package playback

import (
	"slices"
	"testing"
)

func TestQualityHelpers(t *testing.T) {
	wantQualities := []string{"efficient", "high", "lossless", "hires"}
	if !slices.Equal(Qualities, wantQualities) {
		t.Fatalf("Qualities = %v, want %v", Qualities, wantQualities)
	}

	if !IsLossless("lossless") || !IsLossless("hires") {
		t.Fatal("IsLossless should be true for lossless and hires")
	}
	for _, q := range []string{"", "efficient", "high", "atmos-binaural", "atmos-downmix"} {
		if IsLossless(q) {
			t.Errorf("IsLossless(%q) = true, want false", q)
		}
	}

	if !IsAtmos(AtmosQualities[AtmosHeadphones]) || !IsAtmos(AtmosQualities[AtmosSpeakers]) {
		t.Fatal("IsAtmos should be true for AtmosQualities values")
	}
	for _, q := range []string{"", "high", "lossless", "headphones", "speakers"} {
		if IsAtmos(q) {
			t.Errorf("IsAtmos(%q) = true, want false", q)
		}
	}

	if got := Ask("hires", AtmosOff); got != "hires" {
		t.Fatalf("Ask(hires, AtmosOff) = %q, want hires", got)
	}
	if got := Ask("hires", AtmosHeadphones); got != "hires+headphones" {
		t.Fatalf("Ask(hires, headphones) = %q, want hires+headphones", got)
	}
	if lvl, atm := SplitAsk("lossless+speakers"); lvl != "lossless" || atm != AtmosSpeakers {
		t.Fatalf("SplitAsk(lossless+speakers) = (%q, %q)", lvl, atm)
	}
	if lvl, atm := SplitAsk("high+unknown"); lvl != "high" || atm != AtmosOff {
		t.Fatalf("SplitAsk(high+unknown) = (%q, %q), want (high, %q)", lvl, atm, AtmosOff)
	}
	if lvl, atm := SplitAsk("efficient"); lvl != "efficient" || atm != AtmosOff {
		t.Fatalf("SplitAsk(efficient) = (%q, %q)", lvl, atm)
	}
}

func TestIsCodecDowngradeAndDisplayName(t *testing.T) {
	downgradeCases := []struct {
		req, act string
		want     bool
	}{
		{"alac", "alac", false},
		{"alac", "flac", false},
		{"flac", "alac", false},
		{"alac", "aac", true},
		{"alac", "he", true},
		{"flac", "aac", true},
		{"ec3", "aac", true},
		{"ec3", "aac-classic", true},
		{"ec3", "aac-binaural", true},
		{"ac3", "aac-classic", true},
		{"ac3", "he-downmix", true},
		{"ec3", "alac", false},
		{"aac", "aac-classic", false},
		{"aac-classic", "aac", false},
		{"aac-classic", "he", true},
		{"aac-classic", "xhe", true},
		{"aac", "he", true},
		{"aac", "xhe", true},
		{"aac", "alac", false},
		{"he", "aac-lc", true},
		{"", "aac", false},
		{"alac", "", false},
	}
	for _, tc := range downgradeCases {
		if got := IsCodecDowngrade(tc.req, tc.act); got != tc.want {
			t.Errorf("IsCodecDowngrade(%q, %q) = %v, want %v", tc.req, tc.act, got, tc.want)
		}
	}

	displayCases := []struct {
		codec string
		want  string
	}{
		{"alac", "ALAC"},
		{"flac", "FLAC"},
		{"ec3", "Dolby Atmos"},
		{"ac3", "Dolby Digital"},
		{"aac", "AAC"},
		{"aac-classic", "AAC Classic"},
		{"he", "HE-AAC"},
		{"xhe", "xHE-AAC"},
		{"aac-binaural", "AAC Binaural"},
		{"aac-downmix", "AAC Downmix"},
		{"he-binaural", "HE-AAC Binaural"},
		{"he-downmix", "HE-AAC Downmix"},
		{"aac-lc", "AAC-LC"},
		{" opus ", "OPUS"},
	}
	for _, tc := range displayCases {
		if got := CodecDisplayName(tc.codec); got != tc.want {
			t.Errorf("CodecDisplayName(%q) = %q, want %q", tc.codec, got, tc.want)
		}
	}
}
