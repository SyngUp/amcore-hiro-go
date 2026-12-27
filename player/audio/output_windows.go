//go:build windows && (amd64 || arm64)

package audio

import (
	"errors"
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// Windows plays through WASAPI in shared or exclusive mode,
// opened again when the default changes or the device goes. Every call
// runs on the output's thread, locked, in COM's multithreaded apartment.

type guid struct {
	data1 uint32
	data2 uint16
	data3 uint16
	data4 [8]byte
}

var (
	clsidMMDeviceEnumerator   = guid{0xbcde0395, 0xe52f, 0x467c, [8]byte{0x8e, 0x3d, 0xc4, 0x57, 0x92, 0x91, 0x69, 0x2e}}
	iidIMMDeviceEnumerator    = guid{0xa95664d2, 0x9614, 0x4f35, [8]byte{0xa7, 0x46, 0xde, 0x8d, 0xb6, 0x36, 0x17, 0xe6}}
	iidIAudioClient           = guid{0x1cb9ad4c, 0xdbfa, 0x4c32, [8]byte{0xb1, 0x78, 0xc2, 0xf5, 0x68, 0xa7, 0x03, 0xb2}}
	iidIAudioClock            = guid{0xcd63314f, 0x3fba, 0x4a1b, [8]byte{0x81, 0x2c, 0xef, 0x96, 0x35, 0x87, 0x28, 0xe7}}
	iidIAudioRenderClient     = guid{0xf294acfc, 0x3146, 0x4483, [8]byte{0xa7, 0xbf, 0xad, 0xdc, 0xa7, 0xc2, 0x60, 0xe2}}
	ksDataFormatSubtypeFloat  = guid{0x00000003, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	ole32                     = syscall.NewLazyDLL("ole32.dll")
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procCoInitializeEx        = ole32.NewProc("CoInitializeEx")
	procCoCreateInstance      = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree         = ole32.NewProc("CoTaskMemFree")
	procCreateEventW          = kernel32.NewProc("CreateEventW")
	procWaitForSingleObject   = kernel32.NewProc("WaitForSingleObject")
	procCloseHandle           = kernel32.NewProc("CloseHandle")
	comInitialized            bool
	errDefaultDeviceChanged   = errors.New("audio: the default output changed")
	errAudioClientUnresponded = errors.New("audio: the audio client stopped asking for frames")
)

type waveFormatExtensible struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	size           uint16
	validBits      uint16
	channelMask    uint32
	subFormat      guid
}

const (
	clsctxAll                     = 0x17
	coinitMultithreaded           = 0
	eRender                       = 0
	eConsole                      = 0
	waveFormatExtensibleTag       = 0xfffe
	speakerFrontLeft              = 0x1
	speakerFrontRight             = 0x2
	audclntShareModeShared        = 0
	audclntShareModeExclusive     = 1
	audclntBufferSizeNotAligned   = 0x88890019
	audclntStreamFlagsEventCB     = 0x00040000
	audclntStreamFlagsNoPersist   = 0x00080000
	audclntStreamFlagsAutoConvert = 0x80000000
	audclntStreamFlagsSRCQuality  = 0x08000000
	waitObject0                   = 0
)

// comCall calls method i of the COM interface obj. Pointers converted to
// uintptr in the call stay valid until it returns (go:uintptrescapes).
//
//go:uintptrescapes
func comCall(obj uintptr, i int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(native(obj))
	fn := *(*uintptr)(unsafe.Add(native(vtbl), i*int(unsafe.Sizeof(uintptr(0)))))
	var a [16]uintptr
	a[0] = obj
	n := copy(a[1:], args)
	r, _, _ := syscall.SyscallN(fn, a[:n+1]...)
	return r
}

// native converts a native address to a pointer.
func native(addr uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&addr)) }

func failed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hresult(what string, hr uintptr) error {
	return fmt.Errorf("audio: %s failed (HRESULT %#08x)", what, uint32(hr))
}

func release(obj uintptr) {
	if obj != 0 {
		comCall(obj, 2)
	}
}

type wasapiDevice struct {
	layout                     speakerLayout
	pinned                     bool
	rate, bits, ch             int
	format                     pcmFormat
	buffer                     []byte
	enumerator, client, render uintptr
	event                      uintptr
	sent                       int64
	frames                     uint32 // the client's buffer
	id                         string // the device's endpoint ID
	checked                    time.Time
}

// defaultID returns the endpoint ID of the default output.
func defaultID(enumerator uintptr) (string, error) {
	var dev uintptr
	if hr := comCall(enumerator, 4, eRender, eConsole, uintptr(unsafe.Pointer(&dev))); failed(hr) {
		if uint32(hr) == 0x80070490 { // E_NOTFOUND
			return "", errors.New("audio: no audio output")
		}
		return "", hresult("GetDefaultAudioEndpoint", hr)
	}
	defer release(dev)
	return endpointID(dev)
}

func endpointID(dev uintptr) (string, error) {
	var p *uint16
	if hr := comCall(dev, 5, uintptr(unsafe.Pointer(&p))); failed(hr) {
		return "", hresult("IMMDevice.GetId", hr)
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return wideString(p), nil
}

func openDevice(ahead time.Duration, rate int) (device, int, error) {
	return openWASAPI(ahead, rate, stereoLayout, "", 0)
}

func openDeviceChannels(ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	return openWASAPI(ahead, rate, layout, "", 0)
}

func openWASAPI(ahead time.Duration, rate int, layout speakerLayout, id string, bits int) (device, int, error) {
	if !comInitialized {
		// S_FALSE, already initialized, succeeds as well.
		if hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded); failed(hr) {
			return nil, 0, hresult("CoInitializeEx", hr)
		}
		comInitialized = true
	}
	ch := layout.channels()
	d := &wasapiDevice{layout: layout, id: id, pinned: id != "", rate: rate, bits: bits, ch: ch}
	if err := d.open(ahead, rate); err != nil {
		d.close()
		return nil, 0, err
	}
	return d, min(rate/100, int(d.frames)), nil // per write: 10 ms
}

func (d *wasapiDevice) open(ahead time.Duration, rate int) error {
	if hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&d.enumerator))); failed(hr) {
		return hresult("CoCreateInstance(MMDeviceEnumerator)", hr)
	}
	var dev uintptr
	if d.pinned {
		ptr, err := syscall.UTF16PtrFromString(d.id)
		if err != nil {
			return err
		}
		if hr := comCall(d.enumerator, 5, uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&dev))); failed(hr) {
			return hresult("IMMDeviceEnumerator.GetDevice", hr)
		}
	} else if hr := comCall(d.enumerator, 4, eRender, eConsole, uintptr(unsafe.Pointer(&dev))); failed(hr) {
		return hresult("GetDefaultAudioEndpoint", hr)
	}
	defer release(dev)
	id, err := endpointID(dev)
	if err != nil {
		return err
	}
	if d.pinned && id != d.id {
		return ErrDevice
	}
	d.id = id
	if err := d.activateClient(dev); err != nil {
		return err
	}
	// AUTOCONVERTPCM can accept eight channels on a 7.1 mix endpoint
	// even if the source requests height speakers. Check the shared mix
	// before allowing any automatic conversion.
	if d.layout.height() {
		var mix *waveFormatExtensible
		if hr := comCall(d.client, 8, uintptr(unsafe.Pointer(&mix))); failed(hr) {
			return hresult("IAudioClient.GetMixFormat", hr)
		}
		defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(mix)))
		if mix == nil || mix.formatTag != waveFormatExtensibleTag || mix.size < 22 ||
			int(mix.channels) < d.ch || speakerLayout(mix.channelMask)&d.layout != d.layout {
			return errSpeakerLayout
		}
	}
	ch := d.ch
	f := waveFormatExtensible{
		formatTag:      waveFormatExtensibleTag,
		channels:       uint16(ch),
		samplesPerSec:  uint32(rate),
		avgBytesPerSec: uint32(rate * ch * 4),
		blockAlign:     uint16(ch * 4),
		bitsPerSample:  32,
		size:           22,
		validBits:      32,
		channelMask:    uint32(d.layout),
		subFormat:      ksDataFormatSubtypeFloat,
	}
	// ahead, converted to the device's format by WASAPI's resampler.
	duration := uintptr(ahead / 100) // in 100 ns
	flags := uintptr(audclntStreamFlagsEventCB | audclntStreamFlagsNoPersist | audclntStreamFlagsAutoConvert | audclntStreamFlagsSRCQuality)
	mode := uintptr(audclntShareModeShared)
	if d.bits > 0 {
		f, err = d.exclusiveFormat(rate)
		if err != nil {
			return err
		}
		flags, mode = 0, audclntShareModeExclusive
	}
	if err := d.initializeClient(dev, mode, flags, duration, &f); err != nil {
		return err
	}
	if hr := comCall(d.client, 4, uintptr(unsafe.Pointer(&d.frames))); failed(hr) {
		return hresult("IAudioClient.GetBufferSize", hr)
	}
	if hr := comCall(d.client, 14, uintptr(unsafe.Pointer(&iidIAudioRenderClient)), uintptr(unsafe.Pointer(&d.render))); failed(hr) {
		return hresult("IAudioClient.GetService", hr)
	}
	if d.bits == 0 {
		ev, _, err := procCreateEventW.Call(0, 0, 0, 0)
		if ev == 0 {
			return fmt.Errorf("audio: CreateEvent failed: %v", err)
		}
		d.event = ev
		if hr := comCall(d.client, 13, d.event); failed(hr) {
			return hresult("IAudioClient.SetEventHandle", hr)
		}
	}
	if hr := comCall(d.client, 10); failed(hr) {
		return hresult("IAudioClient.Start", hr)
	}
	d.checked = time.Now()
	return nil
}

func (d *wasapiDevice) activateClient(dev uintptr) error {
	if hr := comCall(dev, 3, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&d.client))); failed(hr) {
		return hresult("IMMDevice.Activate", hr)
	}
	return nil
}

func (d *wasapiDevice) initializeClient(dev, mode, flags, duration uintptr, format *waveFormatExtensible) error {
	// Timer-driven streams use the driver's default periodicity, even when
	// the driver requires the buffer duration to be an aligned frame count.
	init := func() uintptr {
		return comCall(d.client, 3, mode, flags, duration, 0, uintptr(unsafe.Pointer(format)), 0)
	}
	hr := init()
	if mode == audclntShareModeExclusive && uint32(hr) == audclntBufferSizeNotAligned {
		var frames uint32
		if sizeHR := comCall(d.client, 4, uintptr(unsafe.Pointer(&frames))); failed(sizeHR) {
			return hresult("IAudioClient.GetBufferSize", sizeHR)
		}
		if frames == 0 || format.samplesPerSec == 0 {
			return hresult("IAudioClient.Initialize", hr)
		}
		rate := uint64(format.samplesPerSec)
		duration = uintptr((uint64(frames)*10_000_000 + rate/2) / rate)
		// A failed Initialize may not be retried on the same client. The
		// replacement must use the very same endpoint and exact PCM format.
		release(d.client)
		d.client = 0
		if err := d.activateClient(dev); err != nil {
			return err
		}
		hr = init()
	}
	if failed(hr) {
		return hresult("IAudioClient.Initialize", hr)
	}
	return nil
}

// A cold shared stream can report zero position until the first frames
// reach the endpoint. Keep its queue fed with silence while the clock
// starts. Never use the configured maximum latency as a measurement.
func (d *wasapiDevice) nextWriteTime(buf []float32) (time.Time, error) {
	cold := d.sent == 0 && len(buf) > 0 && d.bits == 0
	if cold {
		clear(buf)
		// Reserve space for the first music block even on small endpoints.
		block := len(buf) / d.ch
		for range min(6, int(d.frames)/block-1) {
			if err := d.write(buf); err != nil {
				return time.Time{}, err
			}
		}
	}
	at, err := d.paddingTime()
	if err != nil || d.sent == 0 {
		return at, err
	}
	var clock uintptr
	if hr := comCall(d.client, 14, uintptr(unsafe.Pointer(&iidIAudioClock)), uintptr(unsafe.Pointer(&clock))); failed(hr) || clock == 0 {
		return at, nil
	}
	defer release(clock)
	var freq, pos, stamp uint64
	if comCall(clock, 3, uintptr(unsafe.Pointer(&freq))) != 0 || freq == 0 {
		return at, nil
	}
	deadline := time.Now().Add(min(40*time.Millisecond, time.Until(at)-10*time.Millisecond))
	var hr uintptr
	for {
		hr = comCall(clock, 4, uintptr(unsafe.Pointer(&pos)), uintptr(unsafe.Pointer(&stamp)))
		if (hr == 0 && pos != 0) || failed(hr) || !cold || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// The endpoint may have stalled or drained during the clock probe.
	if cold {
		at, err = d.paddingTime()
		if err != nil {
			return time.Time{}, err
		}
	}
	if hr != 0 || pos == 0 {
		return at, nil
	}
	when := qpcTime(stamp)
	if when.IsZero() {
		return at, nil
	}
	// Position and frequency share device units, which may be bytes or frames.
	// After an underrun the device can have advanced beyond submitted PCM.
	return wasapiPresentation(at, when, d.sent, d.rate, pos, freq), nil
}

func (d *wasapiDevice) paddingTime() (time.Time, error) {
	var padding uint32
	if hr := comCall(d.client, 6, uintptr(unsafe.Pointer(&padding))); failed(hr) {
		return time.Time{}, hresult("IAudioClient.GetCurrentPadding", hr)
	}
	if padding > d.frames {
		return time.Now(), nil
	}
	return time.Now().Add(frames(int64(padding), d.rate)), nil
}

func wasapiPresentation(fallback, when time.Time, sent int64, rate int, pos, freq uint64) time.Time {
	ahead := float64(sent)/float64(rate) - float64(pos)/float64(freq)
	if ahead <= 0 || ahead > latencyMost.Seconds() {
		return fallback
	}
	at := when.Add(time.Duration(ahead * float64(time.Second)))
	if at.After(fallback) {
		return at
	}
	return fallback
}

func (d *wasapiDevice) write(samples []float32) error {
	ch := d.ch
	if ch <= 0 {
		ch = channels
	}
	n := uint32(len(samples) / ch)
	deadline := time.Now().Add(time.Second)
	for {
		var padding uint32
		if hr := comCall(d.client, 6, uintptr(unsafe.Pointer(&padding))); failed(hr) {
			return hresult("IAudioClient.GetCurrentPadding", hr)
		}
		if padding <= d.frames && d.frames-padding >= n {
			break
		}
		if time.Now().After(deadline) {
			return errAudioClientUnresponded
		}
		if d.event == 0 {
			time.Sleep(time.Millisecond)
		} else {
			procWaitForSingleObject.Call(d.event, 100)
		}
	}
	var p unsafe.Pointer
	if hr := comCall(d.render, 3, uintptr(n), uintptr(unsafe.Pointer(&p))); failed(hr) {
		return hresult("IAudioRenderClient.GetBuffer", hr)
	}
	if d.bits == 0 {
		copy(unsafe.Slice((*float32)(p), len(samples)), samples)
	} else {
		d.buffer = d.format.encode(d.buffer, samples)
		copy(unsafe.Slice((*byte)(p), len(d.buffer)), d.buffer)
	}
	if hr := comCall(d.render, 4, uintptr(n), 0); failed(hr) {
		return hresult("IAudioRenderClient.ReleaseBuffer", hr)
	}
	d.sent += int64(n)
	// The default output changing (headphones plugged in, a choice in
	// Settings) moves a shared stream nowhere: open the new one.
	if !d.pinned && time.Since(d.checked) > 500*time.Millisecond {
		d.checked = time.Now()
		if id, err := defaultID(d.enumerator); err != nil || id != d.id {
			return errDefaultDeviceChanged
		}
	}
	return nil
}

func (d *wasapiDevice) close() {
	if d.client != 0 {
		comCall(d.client, 11)
	}
	release(d.render)
	release(d.client)
	release(d.enumerator)
	d.render, d.client, d.enumerator = 0, 0, 0
	if d.event != 0 {
		procCloseHandle.Call(d.event)
		d.event = 0
	}
}

// restoreDeviceRate does nothing: only macOS sets the device's rate.
func restoreDeviceRate() {}

// outputDevice returns 0: only macOS sets the device's rate, so only there
// is a new device opened again.
func outputDevice() uint32 { return 0 }
