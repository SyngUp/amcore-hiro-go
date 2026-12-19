package pcm

import (
	"math"
	"testing"
)

func TestPresentationSkip(t *testing.T) {
	t.Parallel()
	// AAC-LC 48kHz with 2112-tick elst (44ms) at start of song trims priming.
	aacElst := 2112.0 / 48000.0
	if got := SkipSeconds(0, aacElst, 0, 48000, 0); math.Abs(got-aacElst) > 1e-6 {
		t.Fatalf("AAC start skip = %v, want %v", got, aacElst)
	}
	// HE-AAC (mdhd timescale 24kHz, 2112 ticks = 88ms) mid-song aligns with ALAC.
	heElst := 2112.0 / 24000.0
	bmdt := uint64(149.7600 * 24000)
	if got := SkipSeconds(152.0, heElst, bmdt, 24000, 0); math.Abs(got-(152.0-(149.76-heElst))) > 1e-5 {
		t.Fatalf("HE-AAC mid-song skip = %v, want %v", got, 152.0-(149.76-heElst))
	}
	if got := SkipSeconds(0, 0, 1, 48000, 1); got != 0 {
		t.Fatalf("skip before first sample = %v, want 0", got)
	}
	if got := SkipSeconds(1, 0, 0, 0, .5); got != .5 {
		t.Fatalf("unknown time base skip = %v, want fallback", got)
	}
}

func TestAACSkipFrames(t *testing.T) {
	t.Parallel()
	if got := AACSkipFrames(0, "mp4a.40.5", 48000, 48000); got != 962 {
		t.Fatalf("HE-AAC explicit SBR delay = %d, want 962", got)
	}
	if got := AACSkipFrames(0, "mp4a.40.2", 24000, 48000); got != 962 {
		t.Fatalf("HE-AAC backwards-compat SBR delay = %d, want 962", got)
	}
	if got := AACSkipFrames(0, "mp4a.40.2", 48000, 48000); got != 0 {
		t.Fatalf("AAC-LC extra delay = %d, want 0", got)
	}
	if got := AACSkipFrames(.088, "mp4a.40.2", 24000, 48000); got != 4224+962 {
		t.Fatalf("HE-AAC priming plus SBR delay = %d, want 5186", got)
	}
	if got := AACSkipFrames(.044, "mp4a.40.29", 48000, 0); got != 2112+962 {
		t.Fatalf("HE-AAC v2 with unknown output rate = %d, want 3074", got)
	}
}
