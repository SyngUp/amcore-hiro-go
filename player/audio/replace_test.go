package audio

import (
	"math"
	"math/rand/v2"
	"testing"
	"testing/synctest"
)

func TestMatchPreview(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(20, 26))
	ref := make([]float32, window)
	for i := range ref {
		ref[i] = r.Float32() - .5
	}
	target := make([]float32, window+2*lag)
	for _, shift := range []int{-277, 0, 491} {
		for i := range target {
			target[i] = .05 * (r.Float32() - .5)
		}
		if _, ok := matchPreview(ref, target, lag); ok {
			t.Fatal("aligned unrelated audio")
		}
		for i, v := range ref {
			target[i+lag+shift] += .6 * v
		}
		if got, ok := matchPreview(ref, target, lag); !ok || math.Abs(got-float64(lag+shift)) > .02 {
			t.Fatalf("shift %d: match = %f, %t", shift, got-lag, ok)
		}
	}
	clear(ref)
	if _, ok := matchPreview(ref, target, lag); ok {
		t.Fatal("aligned silence")
	}
}

// The replacement may arrive well after the old voice has advanced. Use a
// ramp, not silence, to detect repeated, skipped and zero-filled frames.
func TestReplaceBufferedFollowsMixer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup(t)
		hold(3 * heldFrames)
		const length = 4 * defaultRate
		a := NewPlayer(&genDecoder{ch: 1, length: length})
		b := NewPlayer(&genDecoder{ch: 1, length: length})
		c := constantTrack(defaultRate, 4096, .5)
		defer a.Close()
		defer b.Close()
		defer c.Close()
		link, err := a.QueueNext(c, 0)
		if err != nil {
			t.Fatal(err)
		}
		a.Play()
		synctest.Wait()
		render(18000)
		synctest.Wait()
		b.Seek(a.Position())
		render(7000)
		synctest.Wait()
		if ok, err := a.ReplaceBuffered(b, true, 0); !ok || err != nil {
			t.Fatalf("handoff: %v, %v", ok, err)
		}
		for i := 25000; i < length; {
			synctest.Wait()
			block := render(min(length-i, 4096))
			for j := 0; j < len(block); j += 2 {
				want := float64(i%1000) / 1000
				if math.Abs(float64(block[j])-want) > 5e-5 {
					t.Fatalf("frame %d: sample %v, want %v", i, block[j], want)
				}
				i++
			}
		}
		if got := render(64); got[0] != .5 {
			t.Fatalf("lost scheduled successor: %v", got[0])
		}
		if ok, _ := link.Promoted(); !ok {
			t.Fatal("transition did not transfer")
		}
	})
}

func TestReplaceBufferedRebasesSmallRingAndKeepsDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup(t)
		const length = 5 * defaultRate
		a := NewPlayer(&genDecoder{ch: 2, length: length})
		b := NewPlayerWithBuffer(&genDecoder{ch: 6, length: length}, 0, 3000)
		defer a.Close()
		defer b.Close()
		a.Play()
		synctest.Wait()
		render(defaultRate / 2)
		synctest.Wait()
		const shift = defaultRate * 17 / 100
		if ok, err := a.ReplaceBuffered(b, true, shift); ok || err != nil {
			t.Fatalf("committed before seek: %v, %v", ok, err)
		}
		synctest.Wait()
		if ok, err := a.ReplaceBuffered(b, true, shift); !ok || err != nil {
			t.Fatalf("could not catch up: %v, %v", ok, err)
		}
		if _, layout := wantedFormat(); layout != stereoLayout {
			t.Fatalf("reopened device with layout %v", layout)
		}
		render(defaultRate / 25)
		atFrame(t, b, defaultRate/2+shift+defaultRate/25, "after advancing")
	})
}
