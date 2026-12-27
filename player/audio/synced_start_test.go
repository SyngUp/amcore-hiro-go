package audio

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestSyncFirstWriteUsesPrimedPCMOnce(t *testing.T) {
	setup(t)
	dec := &delayedSeekDecoder{rate: 44100, ch: 2, length: 441000}
	p := NewPlayerWithBuffer(dec, 13230, 44100)
	t.Cleanup(p.Close)
	p.Seek(time.Second)
	if err := p.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if err := p.StartSynced(0, at); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	s := v.src.(*stream)
	v.alignStart(at.Add(120 * time.Millisecond))
	v.alignStart(at.Add(350 * time.Millisecond))
	if got := v.at(); got != 49392 {
		t.Fatalf("mixed cursor = %v, want frame 49392 at speaker time", got)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seekTo >= 0 || s.r != 2*5292 || s.priming || dec.seeks.Load() != 1 {
		t.Fatalf("not ready at first write: seek=%d ring cursor=%d priming=%t seeks=%d", s.seekTo, s.r, s.priming, dec.seeks.Load())
	}
}

type clockedDevice struct {
	*loggedDevice
	when   time.Time
	before func()
	calls  atomic.Int32
}

func (d *clockedDevice) nextWriteTime(_ []float32) (time.Time, error) {
	d.calls.Add(1)
	if d.before != nil {
		d.before()
	}
	return d.when, nil
}

// Inspect actual output samples, including a seek while the device starts.
// A clockless device must retain the old behavior even with a live anchor.
func TestSyncAtFirstDeviceWrite(t *testing.T) {
	for _, tc := range []struct {
		name              string
		clock, live, seek bool
		wantMS            int
		calls             int32
	}{
		{"live", true, true, false, 370, 1},
		{"static", true, false, false, 250, 0},
		{"clockless", false, true, false, 250, 0},
		{"repositioned", true, true, true, 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now()
			d := &clockedDevice{loggedDevice: newLoggedDevice(), when: at.Add(120 * time.Millisecond)}
			outputTo(t, func(int) device {
				if tc.clock {
					return d
				}
				return d.loggedDevice
			})
			samples := rising(defaultRate)
			p := NewSound(defaultRate, 1, samples).NewPlayer()
			defer p.Close()
			p.Seek(250 * time.Millisecond)
			if tc.seek {
				d.before = func() { p.Seek(500 * time.Millisecond) }
			}
			if !tc.live {
				at = time.Time{}
			}
			if err := p.StartSynced(0, at); err != nil {
				t.Fatal(err)
			}
			d.waitWrites(t, 2)
			if got := d.calls.Load(); got != tc.calls {
				t.Fatalf("clock used %d times, want %d", got, tc.calls)
			}
			for i, b := range d.all()[:2] {
				n := len(b) / 2
				last := tc.wantMS*defaultRate/1000 + (i+1)*n - 1
				if got, want := b[len(b)-2], samples[last]; got != want {
					t.Fatalf("write %d: %.7f, want source frame %d (%.7f)", i, got, last, want)
				}
			}
		})
	}
}

func TestSyncStartSurvivesPreviousFlush(t *testing.T) {
	setup(t)
	p := NewSound(defaultRate, 1, rising(defaultRate)).NewPlayer()
	defer p.Close()
	p.Seek(200 * time.Millisecond)
	at := time.Now()
	if err := p.StartSynced(0, at); err != nil {
		t.Fatal(err)
	}
	rewindHeard(0)
	mu.Lock()
	defer mu.Unlock()
	p.v.alignStart(at.Add(100 * time.Millisecond))
	if got := p.v.at(); got != defaultRate*3/10 {
		t.Fatalf("first frame after old output flush = %v", got)
	}
}

type resetClockDevice struct{ *clockedDevice }

func (d resetClockDevice) flush() (time.Duration, error) { return 0, nil }

func TestSyncStartReopensResetTimeline(t *testing.T) {
	at := time.Now()
	reset := &clockedDevice{loggedDevice: newLoggedDevice()}
	fresh := &clockedDevice{loggedDevice: newLoggedDevice(), when: at.Add(100 * time.Millisecond)}
	var opens atomic.Int32
	outputTo(t, func(int) device {
		if opens.Add(1) == 1 {
			return resetClockDevice{reset}
		}
		return fresh
	})
	samples := rising(defaultRate)
	clear(samples[defaultRate*3/10-3 : defaultRate*3/10+3])
	p := NewSound(defaultRate, 1, samples).NewPlayer()
	defer p.Close()
	// Pause the old voice during the last write. A stale timeline drops
	// the old device buffer, so its fade must not leak into the fresh one.
	old := NewSound(defaultRate, 1, samples).NewPlayer()
	defer old.Close()
	old.Play()
	reset.waitWrites(t, 3)
	<-reset.park
	old.Pause()
	p.Seek(200 * time.Millisecond)
	err := p.StartSynced(0, at)
	reset.resume <- struct{}{}
	if err != nil {
		t.Fatal(err)
	}
	fresh.waitWrites(t, 1)
	if reset.calls.Load() != 1 || fresh.calls.Load() != 1 {
		t.Fatalf("stale writes=%d clock calls=%d/%d", reset.count(), reset.calls.Load(), fresh.calls.Load())
	}
	b := fresh.first()
	if b[0] != 0 {
		t.Fatalf("old fade leaked into first frame after a queue reset: %g", b[0])
	}
	want := samples[defaultRate*3/10+len(b)/2-1]
	if got := b[len(b)-2]; got != want {
		t.Fatalf("reopened at %v, want %v", got, want)
	}
}

func TestSyncClockWaitsForFirstPacket(t *testing.T) {
	setup(t)
	defer setup(t)
	s := &stream{channels: 2, keep: 2, ring: make([]float32, defaultRate*2), seekTo: -1}
	s.cond.L = &s.mu
	p := newPlayer(s, defaultRate, 2, defaultRate)
	at := time.Now()
	if err := p.StartSynced(0, at); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	prior := flushes
	flushes = true
	defer func() { flushes = prior }()
	buf := make([]float32, 1024*outChannels)
	clock := &clockedDevice{}
	if _, why := mixIfReadyLocked(buf, false, clock, time.Time{}); why != waitForPCM || p.v.syncAt.IsZero() {
		t.Fatalf("empty ring requested a clock or lost the anchor: reason=%v", why)
	}
	s.n = len(s.ring)
	if _, why := mixIfReadyLocked(buf, false, clock, time.Time{}); why != needClock {
		t.Fatalf("no clock requested for primed start: reason=%v", why)
	}
}
