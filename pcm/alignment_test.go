package pcm

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestMatchPreview(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(20, 26))
	ref := make([]float32, Window)
	for i := range ref {
		ref[i] = r.Float32() - .5
	}
	target := make([]float32, Window+2*MaxLag)
	for _, shift := range []int{-MaxLag, -277, 0, 491, MaxLag} {
		for i := range target {
			target[i] = .05 * (r.Float32() - .5)
		}
		if _, _, ok := Match(ref, target, MaxLag); ok {
			t.Fatal("aligned unrelated audio")
		}
		for i, v := range ref {
			target[i+MaxLag+shift] += .6 * v
		}
		if got, _, ok := Match(ref, target, MaxLag); !ok || math.Abs(got-float64(MaxLag+shift)) > .02 {
			t.Fatalf("shift %d: match = %f, %t", shift, got-MaxLag, ok)
		}
	}
	clear(ref)
	if _, _, ok := Match(ref, target, MaxLag); ok {
		t.Fatal("aligned silence")
	}
}

func TestMasterOffsetDetectsPositiveAndNegativeAtmosShift(t *testing.T) {
	t.Parallel()
	// Compare the same chirp sampled at two different rates.
	sig := func(tSec float64) float32 {
		if tSec < 0 {
			return 0
		}
		v := 0.4*math.Sin(2*math.Pi*(180*tSec+120*tSec*tSec)) +
			0.3*math.Sin(2*math.Pi*(510*tSec)) +
			0.3*math.Cos(2*math.Pi*(930*tSec+40*math.Sin(7*tSec)))
		return float32(v)
	}
	makePreview := func(startSec, durSec, shiftSec float64, sr int) *Timeline {
		p := &Timeline{}
		p.Reset(startSec)
		n := int(durSec * float64(sr))
		buf := make([]float32, n)
		for i := range n {
			ts := startSec + float64(i)/float64(sr) - shiftSec
			buf[i] = sig(ts)
		}
		// Feed in small chunks to verify fractional accumulator continuity.
		for off := 0; off < n; off += 1024 {
			end := min(n, off+1024)
			p.AppendPlanar([][]float32{buf[off:end]}, sr)
		}
		return p
	}

	// Stereo -> Atmos delayed by +68.06 ms (matches real YOASOBI Idol master).
	fromStereo := makePreview(18.0, 3.0, 0.0, 96000)
	toAtmos := makePreview(19.55, 1.4, +0.06806, 48000)
	delta, corr, ok := MasterOffset(fromStereo, toAtmos, 19.82)
	if !ok || corr < 0.9 || math.Abs(delta-0.06806) > 0.001 {
		t.Fatalf("stereo->atmos offset = %.5fs (corr=%.3f ok=%v), want +0.06806s", delta, corr, ok)
	}

	// Shifting Atmos onto the unified timeline brings subsequent alignment to ~0.
	toAtmos.Shift(-delta)
	deltaZero, corrZero, okZero := MasterOffset(fromStereo, toAtmos, 19.82)
	if !okZero || corrZero < 0.9 || math.Abs(deltaZero) > 0.001 {
		t.Fatalf("post-shift offset = %.5fs (corr=%.3f ok=%v), want ~0", deltaZero, corrZero, okZero)
	}

	// Reverse (Atmos -> Stereo): Stereo is 68.06 ms earlier (-0.06806s).
	fromAtmos := makePreview(18.0, 3.0, +0.06806, 48000)
	toStereo := makePreview(19.55, 1.4, 0.0, 48000)
	delta2, corr2, ok2 := MasterOffset(fromAtmos, toStereo, 19.82)
	if !ok2 || corr2 < 0.9 || math.Abs(delta2-(-0.06806)) > 0.001 {
		t.Fatalf("atmos->stereo offset = %.5fs (corr=%.3f ok=%v), want -0.06806s", delta2, corr2, ok2)
	}
}
