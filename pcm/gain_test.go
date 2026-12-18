package pcm

import (
	"math"
	"testing"
)

func TestSoundCheckLinearGain(t *testing.T) {
	t.Parallel()
	if got := WebAudioGain(-6, 1.0, true, false); got != 1.0 {
		t.Fatalf("disabled soundcheck = %v, want 1", got)
	}
	if got := WebAudioGain(-6, 1.0, false, true); got != 1.0 {
		t.Fatalf("missing loudness = %v, want 1", got)
	}
	got := WebAudioGain(-6.0206, 0.95, true, true)
	if math.Abs(got-0.5) > 0.01 {
		t.Fatalf("-6 dB gain = %v, want ~0.5", got)
	}
	// Positive gain must be peak-limited so g*peak <= 0.99.
	limited := WebAudioGain(12.0, 0.99, true, true)
	if math.Abs(limited-1.0) > 0.01 {
		t.Fatalf("peak limited gain = %v, want ~1.0", limited)
	}
}
