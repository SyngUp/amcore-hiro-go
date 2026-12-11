package audio

import (
	"math"
	"testing"
)

// playStereo1x1 must produce bit-identical output and voice state to playSlow
// across chunk boundaries, arbitrary frame counts, and EOF.
func TestPlayStereo1x1MatchesSlowPath(t *testing.T) {
	setup(t)
	const totalFrames = 4500
	samples := make([]float32, totalFrames*2)
	for i := range totalFrames {
		samples[2*i] = float32(0.7 * math.Sin(2*math.Pi*440*float64(i)/defaultRate))
		samples[2*i+1] = float32(0.6 * math.Cos(2*math.Pi*660*float64(i)/defaultRate))
	}

	makeVoice := func() *voice {
		src := &memSource{samples: samples, channels: 2}
		v := &voice{src: src, rate: defaultRate, length: totalFrames, volume: 0.75, speed: 1, playing: true, active: true, snap: true}
		v.reset(0)
		return v
	}

	vFast := makeVoice()
	vSlow := makeVoice()
	chunks := []int{17, 64, 512, 1024, 2048, 3, 777, 500}
	for ci, frames := range chunks {
		outFast := make([]float32, frames*2)
		outSlow := make([]float32, frames*2)
		vSlow.retarget(vSlow.gains(0.8))
		nFast, okFast := vFast.play(outFast, 0.8)
		nSlow, okSlow := vSlow.playSlow(outSlow, 1)
		if nFast != nSlow || okFast != okSlow {
			t.Fatalf("chunk %d (%d frames): fast=(%d, %v), slow=(%d, %v)", ci, frames, nFast, okFast, nSlow, okSlow)
		}
		for i := range outFast {
			if outFast[i] != outSlow[i] {
				t.Fatalf("chunk %d sample %d: fast=%v, slow=%v", ci, i, outFast[i], outSlow[i])
			}
		}
		if vFast.idx != vSlow.idx || vFast.phase != vSlow.phase || vFast.hist != vSlow.hist {
			t.Fatalf("chunk %d state mismatch: fast=(idx=%d phase=%v) slow=(idx=%d phase=%v)", ci, vFast.idx, vFast.phase, vSlow.idx, vSlow.phase)
		}
		if !okFast {
			break
		}
	}
}

func BenchmarkMixStereo1x1(b *testing.B) {
	samples := make([]float32, 48000*2)
	for i := range 48000 {
		samples[2*i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/48000))
		samples[2*i+1] = float32(0.5 * math.Cos(2*math.Pi*660*float64(i)/48000))
	}
	out := make([]float32, 3072*2)

	b.Run("fast", func(b *testing.B) {
		src := &memSource{samples: samples, channels: 2, loop: true}
		v := &voice{src: src, rate: defaultRate, length: 48000, volume: 0.8, speed: 1, playing: true, active: true, snap: true}
		v.reset(0)
		// Prime past initial phase=3 into steady-state phase=1.
		_, _ = v.play(out, 1)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			clear(out)
			_, _ = v.play(out, 1)
		}
	})

	b.Run("slow", func(b *testing.B) {
		src := &memSource{samples: samples, channels: 2, loop: true}
		v := &voice{src: src, rate: defaultRate, length: 48000, volume: 0.8, speed: 1, playing: true, active: true, snap: true}
		v.reset(0)
		v.retarget(v.gains(1))
		_, _ = v.playSlow(out, 1)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			clear(out)
			v.retarget(v.gains(1))
			_, _ = v.playSlow(out, 1)
		}
	})
}
