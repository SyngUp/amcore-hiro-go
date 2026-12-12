package audio

import (
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func constantTrack(rate, n int, sample float32) *Player {
	data := make([]float32, n*2)
	for i := range data {
		data[i] = sample
	}
	return NewSound(rate, 2, data).NewPlayer()
}

type indexedDecoder struct {
	genDecoder
	indexFrames int64
}

func (d *indexedDecoder) Len() int64 { return d.indexFrames }

// A fragmented file's segment index can round either way. Its final packet
// determines the audible end, even for fades longer than the decode ring.
func TestStreamCrossfadeUsesDecodedEnd(t *testing.T) {
	const total, overlap = 4*defaultRate + 17, 3 * defaultRate
	for _, estimate := range []int64{total - 2, total + 2, -1} {
		synctest.Test(t, func(t *testing.T) {
			setup(t)
			p := NewPlayer(&indexedDecoder{genDecoder{ch: 1, length: total}, estimate})
			q := constantTrack(defaultRate, total, -.25)
			defer p.Close()
			defer q.Close()
			p.Play()
			synctest.Wait()
			// Let the decoder wrap its ring before the next song is ready.
			const before = 26000
			render(before)
			synctest.Wait()
			tr, err := p.QueueNext(q, 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			for i := before; i < total+64; {
				synctest.Wait()
				chunk := render(min(8192, total+64-i))
				for j := 0; j < len(chunk); j += channels {
					k := min(max(i-(total-overlap)+1, 0), overlap)
					w := float32(.5 - .5*math.Cos(math.Pi*float64(k)/overlap))
					want := float32(i%1000)/1000*(1-w) - .25*w
					if math.Abs(float64(chunk[j]-want)) > 1e-6 {
						t.Fatalf("index %d, frame %d: got %g, want %g", estimate, i, chunk[j], want)
					}
					i++
				}
			}
			if ok, d := tr.Promoted(); !ok || d != 3*time.Second || q.Position() != frames(overlap+64, defaultRate) {
				t.Fatalf("index %d, promoted=%t overlap=%v position=%v", estimate, ok, d, q.Position())
			}
		})
	}
}

// Gapless joins need no extra memory. A very long overlap still schedules
// against the reported duration without reserving an entire song of PCM.
func TestStreamTransitionBoundsReadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup(t)
		p := NewPlayer(&genDecoder{ch: 2, length: 10 * defaultRate})
		q := constantTrack(defaultRate, 10000, .25)
		defer p.Close()
		defer q.Close()
		s := p.v.src.(*stream)
		for _, d := range []time.Duration{0, time.Hour} {
			tr, err := p.QueueNext(q, d)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(s.ring) != 2*defaultRate || !tr.Cancel() {
				t.Fatalf("unexpected reservation or cancellation for %v", d)
			}
		}
		p.Play()
		if got := render(8); !near(got[14], .007) {
			t.Fatal("canceling the transition lost the outgoing samples")
		}
	})
}

// Includes a boundary at the first frame of a later write and two tracks
// short enough to end within one device write.
func TestGaplessPreservesEveryFrame(t *testing.T) {
	for _, n := range []int{1, 3, 254, 256, 257, 1500} {
		setup(t)
		a, b := ramp(n*2), ramp(113*2)
		p, q := NewSound(defaultRate, 2, a).NewPlayer(), NewSound(defaultRate, 2, b).NewPlayer()
		tr, err := p.QueueNext(q, 0)
		if err != nil {
			t.Fatal(err)
		}
		p.Play()
		got := render(n + 113 + 5)
		if !slices.Equal(got, append(append(a, b...), make([]float32, 10)...)) {
			t.Fatalf("wrong samples across frame %d", n)
		}
		if promoted, d := tr.Promoted(); !promoted || d != 0 || tr.Cancel() || p.Playing() || q.Playing() || len(voices) != 0 {
			t.Fatal("incorrect ownership after join")
		}
	}
}

func TestCrossfadeUsesFrameClockAcrossWrites(t *testing.T) {
	setup(t)
	p, q := constantTrack(defaultRate, 1210, .25), constantTrack(defaultRate, 2180, -.25)
	tr, err := p.QueueNext(q, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	p.Play()
	got := render(1210 + 10)
	for i := 0; i < len(got)/2; i++ {
		k := min(max(i-249, 0), 960)
		want := float32(.25 * math.Cos(math.Pi*float64(k)/960))
		if !near(got[i*2], want) || !near(got[i*2+1], want) {
			t.Fatalf("frame %d got %.6f want %.6f", i, got[i*2], want)
		}
	}
	if ok, d := tr.Promoted(); !ok || d != 20*time.Millisecond || q.Position() != frames(970, defaultRate) {
		t.Fatalf("handoff %v, %v, position %v", ok, d, q.Position())
	}
}

func TestGaplessKeepsDeviceClockAcrossRates(t *testing.T) {
	setup(t)
	p, q := constantTrack(44100, 441, .25), constantTrack(96000, 960, .5)
	if _, err := p.QueueNext(q, 0); err != nil {
		t.Fatal(err)
	}
	p.Play()
	sampleRate = 44100
	got := render(441 + 101)
	if wantedRate() != 44100 || !near(got[440*2], .25) || !near(got[441*2], .5) || !near(got[541*2], .5) {
		t.Fatal("output rate or first frame changed at boundary")
	}
}

type delayedSource struct {
	*memSource
	ready bool
}

func (s *delayedSource) read(buf []float32) (int, bool) {
	if !s.ready {
		return 0, false
	}
	return s.memSource.read(buf)
}

func TestCrossfadeWaitsForDecodedSamples(t *testing.T) {
	setup(t)
	p, q := constantTrack(defaultRate, 480, .25), constantTrack(defaultRate, 960, .5)
	src := &delayedSource{memSource: q.v.src.(*memSource)}
	q.v.src = src
	tr, err := p.QueueNext(q, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	p.Play()
	for i, s := range render(240) {
		if s != .25 {
			t.Fatalf("sample %d faded before ready", i)
		}
	}
	src.ready = true
	got := render(241)
	if !near(got[119*2], .375) || got[240*2] != .5 {
		t.Fatalf("late start %.4f %.4f", got[119*2], got[240*2])
	}
	if ok, d := tr.Promoted(); !ok || d != 5*time.Millisecond {
		t.Fatalf("handoff %v %v", ok, d)
	}
}

func TestTransitionSeekPauseCancelAndSkip(t *testing.T) {
	setup(t)
	p, q := constantTrack(defaultRate, 4800, .25), constantTrack(defaultRate, 4800, .5)
	tr, err := p.QueueNext(q, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	p.Play()
	render(3000)
	if q.Position() == 0 {
		t.Fatal("no overlap")
	}
	p.Pause()
	render(500)
	before := q.Position()
	render(500)
	if q.Position() != before {
		t.Fatal("paused successor advanced")
	}
	p.Seek(0)
	if q.Position() != 0 {
		t.Fatal("seek did not rewind successor")
	}
	p.Play()
	render(3000)
	if !tr.Cancel() || tr.Cancel() || q.Playing() || q.Position() != 0 {
		t.Fatal("failed to cancel overlap")
	}
	q.Play()
	p.Close()
	if got := render(128); got[0] != .5 || !q.Playing() {
		t.Fatal("manual skip lost successor")
	}
}
