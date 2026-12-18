package audio

import (
	"math"
	"testing"
	"testing/synctest"
)

func TestAlignmentUsesUnreadOriginsAndTargetRate(t *testing.T) {
	t.Parallel()
	// Put a single transient in a wrapped, one-second decoded ring.
	track := func(rate, start, pulse int) *Player {
		s := &stream{
			keep: 1, seekTo: -1, ring: make([]float32, rate),
			r: rate - 1, n: rate, pos: int64(start + rate), atEOF: true,
		}
		s.ring[(s.r+pulse)%rate] = 1
		return newPlayer(s, rate, 1, s.pos)
	}
	// The old ring starts six 96 kHz frames after 1s; the staged ring
	// starts at 750ms. Keep the fractional preview origin when rounding
	// the 60ms shift to the target's 48 kHz frames.
	from := track(96000, 96000+6, 9600)
	to := track(48000, 36000, 19680)
	if offset, ready, err := from.Alignment(to); err != nil || !ready || offset != 2880-3 {
		t.Fatalf("alignment = %d, ready=%t, err=%v; want 2877 frames", offset, ready, err)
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
