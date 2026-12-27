//go:build windows && (amd64 || arm64)

package audio

import (
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Model the native ABI, including an alignment error from the original
// IAudioClient and the fresh client returned by IMMDevice.Activate.
func TestWASAPIAlignedRetry(t *testing.T) {
	type object struct{ methods *[5]uintptr }
	var pin runtime.Pinner
	defer pin.Unpin()
	makeObject := func() *object {
		o := &object{new([5]uintptr)}
		pin.Pin(o)
		pin.Pin(o.methods)
		return o
	}
	dev, client, replacement := makeObject(), makeObject(), makeObject()
	var released, activated, initialized int
	var duration, period, mode, flags uintptr
	var actual waveFormatExtensible
	client.methods[2] = syscall.NewCallback(func(this uintptr) uintptr { released++; return 0 })
	client.methods[3] = syscall.NewCallback(func(this, m, f, d, p, fmt, session uintptr) uintptr {
		return audclntBufferSizeNotAligned
	})
	client.methods[4] = syscall.NewCallback(func(this, frames uintptr) uintptr {
		*(*uint32)(native(frames)) = 512
		return 0
	})
	dev.methods[3] = syscall.NewCallback(func(this, iid, cls, params, out uintptr) uintptr {
		activated++
		*(*uintptr)(native(out)) = uintptr(unsafe.Pointer(replacement))
		return 0
	})
	replacement.methods[3] = syscall.NewCallback(func(this, m, f, d, p, fmt, session uintptr) uintptr {
		initialized++
		duration, period, mode, flags = d, p, m, f
		actual = *(*waveFormatExtensible)(native(fmt))
		return 0
	})
	d := &wasapiDevice{client: uintptr(unsafe.Pointer(client))}
	format := waveFormatExtensible{samplesPerSec: 44100, validBits: 24, bitsPerSample: 32}
	if err := d.initializeClient(uintptr(unsafe.Pointer(dev)), audclntShareModeShared, 0, 100000, &format); err == nil || released != 0 || activated != 0 {
		t.Fatal("unexpected retry for shared mode")
	}
	if err := d.initializeClient(uintptr(unsafe.Pointer(dev)), audclntShareModeExclusive, 0, 100000, &format); err != nil {
		t.Fatal(err)
	}
	if released != 1 || activated != 1 || initialized != 1 || duration != 116100 || period != 0 || mode != 1 || flags != 0 || actual != format {
		t.Fatalf("releases=%d opens=%d calls=%d duration=%d period=%d mode=%d flags=%d format=%+v", released, activated, initialized, duration, period, mode, flags, actual)
	}
}

func TestWASAPIPacketClock(t *testing.T) {
	t.Parallel()
	now := time.Now()
	// 24 MHz after 100 days, with a 25 ms backlog and a 10 ms packet.
	const ticks = uint64(100*86400)*24_000_000 + 600000
	const stamp = uint64(100*86400) * 10_000_000
	if end := packetEnd(qpcAt(now, ticks, 24_000_000, stamp), 160, 0); end.Sub(now) != -15*time.Millisecond {
		t.Fatalf("end offset %s", end.Sub(now))
	}
	for _, s := range []uint64{0, stamp - 40_000_000, stamp + 300000} {
		if !packetEnd(qpcAt(now, ticks, 24_000_000, s), 160, 0).IsZero() {
			t.Fatal("accepted invalid QPC")
		}
	}
	if !packetEnd(qpcAt(now, ticks, 24_000_000, stamp), 160, 4).IsZero() {
		t.Fatal("accepted timestamp error")
	}
}

func TestWASAPIQueuedTime(t *testing.T) {
	t.Parallel()
	type object struct{ methods *[7]uintptr }
	c := &object{new([7]uintptr)}
	var pin runtime.Pinner
	pin.Pin(c)
	pin.Pin(c.methods)
	defer pin.Unpin()
	c.methods[6] = syscall.NewCallback(func(this, ptr uintptr) uintptr { *(*uint32)(native(ptr)) = 1440; return 0 })
	d := &wasapiDevice{client: uintptr(unsafe.Pointer(c)), frames: 12000, rate: 48000}
	clock, ok := any(d).(presentationClock)
	if !ok {
		t.Fatal("no WASAPI clock")
	}
	before := time.Now()
	at, err := clock.nextWriteTime(nil)
	if err != nil || at.Before(before.Add(30*time.Millisecond)) || at.After(time.Now().Add(30*time.Millisecond)) {
		t.Fatalf("presentation %v, %v", at.Sub(before), err)
	}
}

func TestWASAPIDeviceClockProjection(t *testing.T) {
	t.Parallel()
	now := time.Now()
	fallback := now.Add(40 * time.Millisecond)
	// 48 kHz stereo float, position in bytes. A 5 ms old reading puts
	// the audible boundary 75 ms ahead, including the 40 ms of padding.
	at := wasapiPresentation(fallback, now.Add(-5*time.Millisecond), 48000, 48000, 353280, 384000)
	if delta := at.Sub(now) - 75*time.Millisecond; delta < -time.Nanosecond || delta > time.Nanosecond {
		t.Fatalf("error %s", delta)
	}
	if at := wasapiPresentation(fallback, now, 48000, 48000, 400000, 384000); !at.Equal(fallback) {
		t.Fatal("an underrun discarded the padding estimate")
	}
}

// Model a shared endpoint that starts consuming audio before its device
// clock becomes available. The first music buffer must still fit and the
// fallback has to use the remaining padding at the end of the probe.
func TestWASAPIColdClockFallback(t *testing.T) {
	type object struct{ methods *[15]uintptr }
	var pin runtime.Pinner
	defer pin.Unpin()
	makeObject := func() uintptr {
		o := &object{new([15]uintptr)}
		pin.Pin(o)
		pin.Pin(o.methods)
		return uintptr(unsafe.Pointer(o))
	}
	client, render, clock := makeObject(), makeObject(), makeObject()
	methods := func(p uintptr) *[15]uintptr { return (*object)(native(p)).methods }
	const block = 480
	var buf [block * 2]float32
	pin.Pin(&buf)
	var pending, writes, queries int
	var sampled time.Time
	methods(client)[6] = syscall.NewCallback(func(this, dst uintptr) uintptr {
		*(*uint32)(native(dst)) = uint32(pending)
		sampled = time.Now()
		return 0
	})
	methods(client)[14] = syscall.NewCallback(func(this, iid, dst uintptr) uintptr {
		*(*uintptr)(native(dst)) = clock
		return 0
	})
	methods(render)[3] = syscall.NewCallback(func(this, count, dst uintptr) uintptr {
		*(*uintptr)(native(dst)) = uintptr(unsafe.Pointer(&buf[0]))
		return 0
	})
	methods(render)[4] = syscall.NewCallback(func(this, count, flags uintptr) uintptr {
		writes++
		pending += int(count)
		return 0
	})
	methods(clock)[2] = syscall.NewCallback(func(uintptr) uintptr { return 0 })
	methods(clock)[3] = syscall.NewCallback(func(this, dst uintptr) uintptr {
		*(*uint64)(native(dst)) = 48000
		return 0
	})
	methods(clock)[4] = syscall.NewCallback(func(this, pos, stamp uintptr) uintptr {
		queries++
		pending = block
		if queries == 1 {
			return 0 // still at position zero
		}
		return 0x80004005 // no usable clock
	})
	for _, blocks := range []int{1, 4, 25} {
		pending, writes, queries = 0, 0, 0
		d := &wasapiDevice{client: client, render: render, pinned: true, ch: 2, rate: 48000, frames: uint32(blocks * block)}
		at, err := d.nextWriteTime(make([]float32, block*2))
		if err != nil || writes >= blocks {
			t.Errorf("%d blocks: silent writes=%d, err=%v", blocks, writes, err)
			continue
		}
		if blocks > 1 && queries == 0 {
			t.Errorf("%d blocks: skipped device clock", blocks)
		}
		delay := frames(int64(pending), d.rate)
		if at.Before(sampled.Add(delay)) || at.After(time.Now().Add(delay)) {
			t.Errorf("%d blocks: used stale padding, projected %v for %v queued", blocks, at.Sub(sampled), delay)
		}
	}
}
