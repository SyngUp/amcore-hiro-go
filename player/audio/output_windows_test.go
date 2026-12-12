//go:build windows && (amd64 || arm64)

package audio

import (
	"runtime"
	"syscall"
	"testing"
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
