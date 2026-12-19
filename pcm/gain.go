package pcm

import "math"

// NormalizeGain is the linear gain of gainDB, limited so that a lift doesn't
// clip at peak. A peak past full scale only prevents a lift; it never turns
// the sound down further than its gain.
func NormalizeGain(gainDB, peak float64) float64 {
	if gainDB == 0 && peak == 0 {
		return 1
	}
	g := math.Pow(10, gainDB/20)
	if peak > 0 {
		g = min(g, max(1, 1/peak))
	}
	return g
}

// WebAudioGain applies the browser output's 1% peak headroom and bounded
// gain range after the same normalization as the native mixer.
func WebAudioGain(gainDB, peak float64, hasLoudness, enabled bool) float64 {
	if !enabled || !hasLoudness || math.IsNaN(gainDB) || math.IsInf(gainDB, 0) {
		return 1
	}
	if math.IsInf(peak, 0) || math.IsNaN(peak) {
		peak = 0
	}
	linear := NormalizeGain(gainDB, peak)
	if peak > 0 {
		linear = min(linear, 0.99/peak)
	}
	return min(4, max(0.05, linear))
}
