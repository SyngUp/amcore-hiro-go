// Package pcm aligns decoded audio across renditions without depending on a
// decoder, mixer or output device.
package pcm

import "math"

// Mono preview geometry. Window and MaxLag are in preview samples.
const (
	PreviewHz = 4000
	Window    = PreviewHz * 400 / 1000
	MaxLag    = PreviewHz * 180 / 1000
)

// Match locates the first Window samples of ref in target, searching up to
// MaxLag either side of the expected start index center. Both previews must
// be mono at PreviewHz. The result is a fractional index into target, not a
// delay. Silence and unrelated audio return ok=false: keep timeline sync.
func Match(ref, target []float32, center int) (index, correlation float64, ok bool) {
	if len(ref) < Window || len(target) < Window || center < -MaxLag || center > len(target)-Window+MaxLag {
		return 0, 0, false
	}
	ref = ref[:Window]
	var power float64
	for _, v := range ref {
		power += float64(v) * float64(v)
	}
	if power < 1e-4 {
		return 0, 0, false
	}
	score := func(start int) float64 {
		var dot, energy float64
		for i, v := range target[start : start+Window] {
			dot += float64(ref[i]) * float64(v)
			energy += float64(v) * float64(v)
		}
		if energy < 1e-6 {
			return 0
		}
		return dot / math.Sqrt(power*energy)
	}
	lo, hi := max(0, center-MaxLag), min(center+MaxLag, len(target)-Window)
	best, peak := center, 0.0
	for i := lo; i <= hi; i++ {
		if v := score(i); v > peak {
			best, peak = i, v
		}
	}
	if peak < .45 {
		return 0, peak, false
	}
	// Fit a parabola through the peak for sub-sample precision.
	result := float64(best)
	if best > lo && best < hi {
		l, r := score(best-1), score(best+1)
		if den := l - 2*peak + r; math.Abs(den) > 1e-9 {
			result += .5 * (l - r) / den
		}
	}
	return result, peak, true
}
