package audio

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

func TestCaptureOptionsAppNameDefault(t *testing.T) {
	t.Parallel()
	if got := (CaptureOptions{}).appName(); got != "amcore" {
		t.Fatalf("empty AppName=%q, want amcore", got)
	}
	if got := (CaptureOptions{AppName: "  AMDL  "}).appName(); got != "AMDL" {
		t.Fatalf("trimmed AppName=%q, want AMDL", got)
	}
}

func TestResolveTapSampleRate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		aggNominal int
		outNominal int
		asbdRate   float64
		want       int
	}{
		{"agg_overrides_stale_48k_asbd_at_44k1", 44100, 44100, 48000, 44100},
		{"agg_overrides_stale_48k_asbd_at_96k", 96000, 96000, 48000, 96000},
		{"agg_preferred_over_out_and_asbd", 88200, 44100, 48000, 88200},
		{"fallback_to_out_nominal", 0, 44100, 48000, 44100},
		{"fallback_to_asbd", 0, 0, 44100.4, 44100},
		{"fallback_to_48k_default", 0, 0, 0, 48000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveTapSampleRate(tc.aggNominal, tc.outNominal, tc.asbdRate); got != tc.want {
				t.Fatalf("resolveTapSampleRate(%d, %d, %.1f)=%d, want %d", tc.aggNominal, tc.outNominal, tc.asbdRate, got, tc.want)
			}
		})
	}
}

func TestSelectTapBufferOffset(t *testing.T) {
	t.Parallel()
	cases := []struct {
		outIn int
		aggIn int
		want  int
	}{
		{0, 1, 0}, // Output-only speakers + mono tap
		{1, 2, 1}, // Duplex 2in/2out output + mono tap
		{2, 4, 2}, // Non-interleaved stereo duplex + stereo tap
		{1, 1, 0}, // Defensive: never skip the tap's only buffer
		{2, 1, 0}, // Defensive: aggregate has fewer buffers than output reported
	}
	for _, tc := range cases {
		if got := selectTapBufferOffset(tc.outIn, tc.aggIn); got != tc.want {
			t.Fatalf("selectTapBufferOffset(%d, %d)=%d, want %d", tc.outIn, tc.aggIn, got, tc.want)
		}
	}
}

func TestTapResamplerStreamingMatchesWholeClip(t *testing.T) {
	t.Parallel()
	rates := []int{16000, 44100, 48000, 88200, 96000, 192000}
	for _, sr := range rates {
		t.Run(fmt.Sprintf("%dHz", sr), func(t *testing.T) {
			t.Parallel()
			const durSec = 4
			src := make([]float32, sr*durSec)
			for i := range src {
				ts := float64(i) / float64(sr)
				src[i] = float32(
					0.35*math.Sin(2*math.Pi*440*ts) +
						0.30*math.Sin(2*math.Pi*1100*ts) +
						0.25*math.Sin(2*math.Pi*2400*ts),
				)
			}

			whole := recognize.ResampleMonoTo16k(src, sr)

			resampler := newTapResampler(sr)
			var streamed []int16
			const cbFrames = 512
			for off := 0; off < len(src); off += cbFrames {
				end := min(off+cbFrames, len(src))
				streamed = append(streamed, resampler.Push(src[off:end])...)
			}

			// Streaming retains at most halfWidth source samples (< 5 ms), so
			// total output length must match within 64 samples (4 ms) with zero
			// cumulative drift.
			wantMin := len(whole) - 64
			if len(streamed) < wantMin || len(streamed) > len(whole)+2 {
				t.Fatalf("rate %d: streamed len=%d, whole len=%d", sr, len(streamed), len(whole))
			}

			// Interior samples (away from initial/final filter edge) must match
			// whole-buffer ResampleMonoTo16k within 1 LSB.
			maxDiff := 0
			checkStart := 128
			checkEnd := min(len(streamed), len(whole)) - 128
			for i := checkStart; i < checkEnd; i++ {
				d := int(streamed[i]) - int(whole[i])
				if d < 0 {
					d = -d
				}
				if d > maxDiff {
					maxDiff = d
				}
			}
			if maxDiff > 1 {
				t.Fatalf("rate %d: max sample diff vs whole-buffer resample = %d, want <= 1", sr, maxDiff)
			}
		})
	}
}

func TestTapResamplerLiveRateSwitch(t *testing.T) {
	t.Parallel()
	r := newTapResampler(44100)
	makeTone := func(sr, frames int, freq float64) []float32 {
		out := make([]float32, frames)
		for i := range frames {
			out[i] = float32(0.6 * math.Sin(2*math.Pi*freq*float64(i)/float64(sr)))
		}
		return out
	}

	first := r.Push(makeTone(44100, 44100, 1000))
	if len(first) < 15900 || len(first) > 16005 {
		t.Fatalf("initial 44.1kHz output len=%d, want ~16000", len(first))
	}

	// Switch mid-stream to 96 kHz and verify zero-crossing rate matches 1000 Hz
	// at 16 kHz output (~2000 zero crossings/sec).
	r.SetRate(96000)
	second := r.Push(makeTone(96000, 96000, 1000))
	if len(second) < 15900 || len(second) > 16005 {
		t.Fatalf("post-switch 96kHz output len=%d, want ~16000", len(second))
	}
	crossings := 0
	for i := 1; i < len(second); i++ {
		if (second[i-1] < 0 && second[i] >= 0) || (second[i-1] >= 0 && second[i] < 0) {
			crossings++
		}
	}
	if crossings < 1950 || crossings > 2050 {
		t.Fatalf("post-switch 1000 Hz tone zero crossings=%d, want ~2000", crossings)
	}
}

func TestCaptureStartGateSemantics(t *testing.T) {
	t.Parallel()

	t.Run("fires exactly once with stop parameter", func(t *testing.T) {
		t.Parallel()
		var calls, stopCalls atomic.Int32
		stopFn := func() { stopCalls.Add(1) }
		g := newCaptureStartGate(func(stop func()) {
			calls.Add(1)
			if stop == nil {
				t.Error("OnStarted received nil stop")
				return
			}
			stop()
		})
		if !g.fire(stopFn) {
			t.Fatal("first fire() = false, want true")
		}
		if g.fire(stopFn) {
			t.Fatal("second fire() = true, want false")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("OnStarted calls = %d, want 1", got)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("stop calls = %d, want 1", got)
		}
	})

	t.Run("cancelled before start never fires", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		g := newCaptureStartGate(func(func()) { calls.Add(1) })
		g.markStopped()
		if g.fire(func() {}) {
			t.Fatal("fire() after markStopped() = true, want false")
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("OnStarted calls after stop = %d, want 0", got)
		}
	})

	t.Run("nil callback is safe", func(t *testing.T) {
		t.Parallel()
		g := newCaptureStartGate(nil)
		if !g.fire(func() {}) {
			t.Fatal("first fire() with nil callback = false, want true")
		}
		if g.fire(func() {}) {
			t.Fatal("second fire() with nil callback = true, want false")
		}
	})

	t.Run("reentrant stop inside OnStarted does not deadlock", func(t *testing.T) {
		t.Parallel()
		var g *captureStartGate
		var calls atomic.Int32
		g = newCaptureStartGate(func(stop func()) {
			calls.Add(1)
			stop()
		})
		stopFn := func() { g.markStopped() }
		if !g.fire(stopFn) {
			t.Fatal("fire() = false, want true")
		}
		if g.fire(stopFn) {
			t.Fatal("second fire() = true, want false")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("OnStarted calls = %d, want 1", got)
		}
	})

	t.Run("concurrent fire and markStopped invoke at most once", func(t *testing.T) {
		t.Parallel()
		for range 100 {
			var calls atomic.Int32
			g := newCaptureStartGate(func(func()) { calls.Add(1) })
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					if id%2 == 0 {
						g.fire(func() {})
					} else {
						g.markStopped()
					}
				}(i)
			}
			wg.Wait()
			if got := calls.Load(); got > 1 {
				t.Fatalf("OnStarted called %d times concurrently, want <= 1", got)
			}
		}
	})
}
