package audio

import (
	"context"
	"testing"
	"time"
)

// A device write, a flush and the decoder may all be in flight at a cut.
// No old audio or silence may get in front of the replacement cursor.
func TestSeekRetiresQueuedOutput(t *testing.T) {
	dev := newHaltingDevice()
	outputTo(t, func(int) device { return dev })
	d := &cutDecoder{calls: make(chan int64, 8), release: make(chan struct{})}
	p := NewPlayer(d)
	defer p.Close()
	p.Play()
	dev.waitWrites(t, 4)
	<-dev.park
	if !p.SeekAtOnce(time.Second) {
		dev.resume <- struct{}{}
		t.Fatal("open device can flush")
	}
	dev.resume <- struct{}{}
	at := waitFor(t, "the first cut", dev.flushed)
	if got := waitFor(t, "the first seek", d.calls); got != defaultRate {
		t.Fatalf("seek to %d", got)
	}
	if !p.SeekAtOnce(2 * time.Second) {
		t.Fatal("second cut while stalled failed")
	}
	if got := waitFor(t, "the replacement seek", d.calls); got != 2*defaultRate {
		t.Fatalf("unexpected seek to %d, possibly rewound a new cursor", got)
	}
	if n := waitFor(t, "the second cut", dev.flushed); n != at {
		t.Fatalf("queued %d writes of silence while waiting for the new cursor", n-at)
	}
	close(d.release)
	dev.waitWrites(t, at+1)
	first := dev.all()[at]
	if first[0] >= .01 || first[2*(rampFrames+1)] != .75 {
		t.Fatalf("first write should ramp into the last requested audio: %v -> %v", first[0], first[2*(rampFrames+1)])
	}
	select {
	case f := <-d.calls:
		t.Fatalf("duplicate decoder seek: %d", f)
	default:
	}
}

func TestSeekDoesNotFlushAnotherVoice(t *testing.T) {
	dev := newHaltingDevice()
	outputTo(t, func(int) device { return dev })
	sound := NewSound(defaultRate, 1, rising(defaultRate))
	a, b := sound.NewPlayer(), sound.NewPlayer()
	defer a.Close()
	defer b.Close()
	a.Play()
	b.Play()
	dev.waitWrites(t, 2)
	<-dev.park
	defer func() { dev.resume <- struct{}{} }()
	before := a.Position()
	if a.SeekAtOnce(time.Second/2) || a.Position() != before {
		t.Fatal("a shared device was cut instead of leaving both voices alone")
	}
}

// One good packet after a cut must not enable a queue of zero writes.
// While waiting, a running device drains; a prefilling one has played nothing.
func TestSeekWaitDrainsOnlyStartedOutput(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		n, writes, available int
		started              bool
	}{
		{"worklet", 1024, 19, 19*1024 + 5, true},
		{"native", 3072, 1, 4096, true},
		{"prefill", 3072, 1, 4096, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			const rate = 48000
			s := &stream{channels: 2, keep: 2, ring: make([]float32, rate*2), seekTo: -1}
			s.cond.L = &s.mu
			p := newPlayer(s, rate, 2, rate*100)
			p.Play()
			p.Seek(time.Second)
			defer func() {
				mu.Lock()
				flushes, smoothClock, draining = false, false, false
				mu.Unlock()
				setup(t)
			}()
			mu.Lock()
			sampleRate, outChannels, outLayout = rate, 2, stereoLayout
			flushes, smoothClock, p.v.cut = true, true, true
			s.seekTo, s.n = -1, tc.available*2
			held = int64((tc.writes + 1) * tc.n)
			buf := make([]float32, 2*tc.n)
			for i := 0; i < tc.writes; i++ {
				if _, why := mixIfReadyLocked(buf, tc.started, nil, time.Time{}); why != mixing {
					mu.Unlock()
					t.Fatalf("write %d: %v", i, why)
				}
			}
			_, why := mixIfReadyLocked(buf, tc.started, nil, time.Time{})
			mixAt = time.Now().Add(-time.Second)
			mu.Unlock()
			if why != waitForPCM {
				t.Fatalf("submitted a write without enough PCM: %v", why)
			}
			rewindHeard(0)
			want := int64(rate)
			if tc.started {
				want += int64(tc.n * tc.writes)
			}
			if s.seekTo != want {
				t.Fatalf("resume at %d, want %d", s.seekTo, want)
			}
		})
	}
}

func TestWriteReadinessKeepsShortTail(t *testing.T) {
	t.Parallel()
	s := newStream(&genDecoder{ch: 2, length: 13}, 0, 0)
	defer s.close()
	deadline := time.Now().Add(time.Second)
	for !s.readyForWrite(1024) {
		if time.Now().After(deadline) {
			t.Fatal("waiting for an entire device write at EOF")
		}
		time.Sleep(time.Millisecond)
	}
	if n, ended := s.read(make([]float32, 2048)); n != 13 || !ended {
		t.Fatalf("short tail: %d frames, ended=%t", n, ended)
	}
}

type cutDecoder struct {
	ctx     context.Context
	calls   chan int64
	release chan struct{}
	value   float32
}

func (d *cutDecoder) SetReadContext(ctx context.Context) { d.ctx = ctx }
func (*cutDecoder) SampleRate() int                      { return defaultRate }
func (*cutDecoder) Channels() int                        { return 2 }
func (*cutDecoder) Len() int64                           { return 4 * defaultRate }
func (d *cutDecoder) SetPosition(f int64) error {
	d.calls <- f
	select {
	case <-d.ctx.Done():
		return d.ctx.Err()
	case <-d.release:
		d.value = float32(f/defaultRate+1) / 4
		return nil
	}
}
func (d *cutDecoder) Read(b []float32) (int, error) {
	for i := range b {
		b[i] = d.value
	}
	return len(b), nil
}
