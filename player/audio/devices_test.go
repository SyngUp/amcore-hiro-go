package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func TestSelectHeightBeforeFirstVoice(t *testing.T) {
	setup(t)
	mu.Lock()
	origStereo, origMulti := openNamed, openNamedChannels
	wantedLayout = stereoLayout
	testMode = false
	openNamed = func(route, time.Duration, int) (device, int, error) {
		return nil, 0, ErrDevice // no stereo format, like a fixed-width interface
	}
	openNamedChannels = func(r route, _ time.Duration, rate int, l speakerLayout) (device, int, error) {
		if r.id != "fixed" || l != layout714 || rate != 48000 {
			return nil, 0, ErrDevice
		}
		return newLoggedDevice(), nullFrames(rate), nil
	}
	mu.Unlock()
	defer func() {
		mu.Lock()
		testMode = true
		selected, previous, status = route{}, route{}, OutputStatus{}
		openNamed, openNamedChannels = origStereo, origMulti
		outChannels, outLayout, wantedLayout = channels, stereoLayout, stereoLayout
		mu.Unlock()
	}()
	var o Output
	if err := o.Select(t.Context(), "fixed"); !errors.Is(err, ErrDevice) {
		t.Fatalf("unexpected result for stereo probe: %v", err)
	}
	if err := o.SelectLayout(t.Context(), "fixed", uint32(layout714)); err != nil {
		t.Fatal(err)
	}
	if s := Status(); s.DeviceID != "fixed" || s.Channels != 12 || s.ChannelMask != uint32(layout714) {
		t.Fatalf("first open: %+v", s)
	}
	if err := o.SelectLayout(t.Context(), "missing", uint32(layout512)); !errors.Is(err, ErrDevice) {
		t.Fatal(err)
	}
	if _, layout, _ := outputFormat(); layout != layout714 {
		t.Fatalf("failed switch changed requested layout to %#x", layout)
	}
}

// A failing open rolls back to the previously selected endpoint. Its held
// frames stay accounted for, and cancellation cannot commit a late open.
func TestSelectedOutputRollbackAndCancellation(t *testing.T) {
	setup(t)
	type attempt struct {
		id string
		d  *loggedDevice
	}
	opened := make(chan attempt, 12)
	paused := make(chan struct{})
	unpause := make(chan struct{})
	mu.Lock()
	orig := openNamed
	openNamed = func(r route, ahead time.Duration, rate int) (device, int, error) {
		if r.id == "bad" {
			return nil, 0, ErrDevice
		}
		if r.id == "slow" {
			close(paused)
			<-unpause
		}
		d := newLoggedDevice()
		opened <- attempt{r.id, d}
		return d, rate / 100, nil
	}
	testMode = false
	mu.Unlock()
	defer func() {
		mu.Lock()
		testMode = true
		selected, previous, status = route{}, route{}, OutputStatus{}
		openNamed = orig
		mu.Unlock()
	}()
	var o Output
	if err := o.Select(t.Context(), "one"); err != nil {
		t.Fatal(err)
	}
	a := waitFor(t, "first device", opened)
	p := constantTrack(defaultRate, defaultRate*30, .2)
	defer p.Close()
	p.Play()
	a.d.waitWrites(t, 14)
	if err := o.Select(t.Context(), "two"); err != nil {
		t.Fatal(err)
	}
	b := waitFor(t, "second device", opened)
	if a.id != "one" || b.id != "two" || a.d.closedAfter() == 0 {
		t.Fatal("wrong handoff")
	}
	b.d.waitWrites(t, 12)
	before := p.Position()
	if err := o.Select(t.Context(), "bad"); !errors.Is(err, ErrDevice) {
		t.Fatalf("bad device: %v", err)
	}
	back := waitFor(t, "rollback", opened)
	back.d.waitWrites(t, 2)
	if back.id != "two" || p.Position() < before || !p.Playing() {
		t.Fatalf("rollback to %q at %v, was %v", back.id, p.Position(), before)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- o.Select(ctx, "slow") }()
	waitFor(t, "slow open", paused)
	cancel()
	got := waitFor(t, "cancellation", done)
	close(unpause)
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("cancel: %v", got)
	}
	late := waitFor(t, "late device", opened)
	restored := waitFor(t, "restored device", opened)
	restored.d.waitWrites(t, 1)
	if late.id != "slow" || restored.id != "two" || Status().DeviceID != "two" {
		t.Fatal("late commit after cancellation")
	}
}

func TestDirectPCMAtDeviceBoundary(t *testing.T) {
	for _, bits := range []int{16, 24} {
		setup(t)
		o := &Output{lease: true}
		mu.Lock()
		selected = route{id: "test", owner: o, rate: defaultRate, bits: bits}
		mu.Unlock()
		func() {
			defer func() { mu.Lock(); selected = route{}; mu.Unlock() }()
			data := make([]float32, 65536*2)
			originals := make([]int32, len(data))
			for i := range data {
				v := int32(i*19937) & ((1 << bits) - 1)
				if v >= 1<<(bits-1) {
					v -= 1 << bits
				}
				originals[i] = v
				data[i] = float32(v) / float32(int64(1)<<(bits-1))
			}
			p := NewSound(defaultRate, 2, data).NewPlayer()
			o.Bind(p, bits)
			p.SetPan(1).SetSpeed(2).SetVolume(.4)
			SetVolume(.25)
			if err := p.Start(0); err != nil {
				t.Fatal(err)
			}
			if err := constantTrack(defaultRate, 8, .1).Start(0); !errors.Is(err, ErrExclusive) {
				t.Fatal("second voice mixed into direct path")
			}
			q := constantTrack(defaultRate, 10, .1)
			o.Bind(q, bits)
			if _, err := p.QueueNext(q, time.Millisecond); !errors.Is(err, ErrExclusive) {
				t.Fatal("crossfade allowed")
			}
			if err := (&Output{}).Select(t.Context(), "other"); !errors.Is(err, ErrExclusive) {
				t.Fatal("other engine stole output")
			}
			samples := render(len(data) / 2)
			for _, format := range []pcmFormat{pcm16, pcm24Packed, pcm24, pcm32} {
				if bits > 16 && format == pcm16 {
					continue
				}
				raw := format.encode(nil, samples)
				for i, want := range originals {
					b := raw[i*format.width():]
					var v int32
					switch format {
					case pcm16:
						v = int32(int16(binary.LittleEndian.Uint16(b)))
					case pcm24Packed:
						v = (int32(b[0])<<8 | int32(b[1])<<16 | int32(b[2])<<24) >> 8
						v >>= 24 - bits
					case pcm24:
						v = int32(binary.LittleEndian.Uint32(b)) >> (24 - bits)
					case pcm32:
						v = int32(binary.LittleEndian.Uint32(b)) >> (32 - bits)
					}
					if v != want {
						t.Fatalf("%d-bit via %s at %d: got %d, want %d", bits, format, i, v, want)
					}
				}
			}
		}()
	}
}
