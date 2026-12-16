//go:build windows && (amd64 || arm64)

package audio

import (
	"context"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func listDevices(ctx context.Context) ([]Device, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded); failed(hr) {
		// An existing STA on a GUI thread is also usable for enumeration.
		if uint32(hr) != 0x80010106 {
			return nil, hresult("CoInitializeEx", hr)
		}
	} else {
		defer ole32.NewProc("CoUninitialize").Call()
	}
	var enumerator, collection uintptr
	if hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enumerator))); failed(hr) {
		return nil, hresult("CoCreateInstance(MMDeviceEnumerator)", hr)
	}
	defer release(enumerator)
	const active = 1
	if hr := comCall(enumerator, 3, eRender, active, uintptr(unsafe.Pointer(&collection))); failed(hr) {
		return nil, hresult("EnumAudioEndpoints", hr)
	}
	defer release(collection)
	var count uint32
	if hr := comCall(collection, 3, uintptr(unsafe.Pointer(&count))); failed(hr) {
		return nil, hresult("IMMDeviceCollection.GetCount", hr)
	}
	var out []Device
	for i := range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var dev uintptr
		if hr := comCall(collection, 4, uintptr(i), uintptr(unsafe.Pointer(&dev))); failed(hr) {
			return nil, hresult("IMMDeviceCollection.Item", hr)
		}
		id, err := endpointID(dev)
		name := friendlyName(dev)
		release(dev)
		if err != nil {
			return nil, err
		}
		if name == "" {
			name = id
		}
		out = append(out, Device{ID: "wasapi:" + id, Name: name, Backend: "wasapi", Exclusive: true})
	}
	return out, nil
}

func friendlyName(dev uintptr) string {
	var store uintptr
	if hr := comCall(dev, 4, 0, uintptr(unsafe.Pointer(&store))); failed(hr) {
		return ""
	}
	defer release(store)
	// PKEY_Device_FriendlyName. PROPVARIANT has an 8-byte header followed
	// by the value union (16 bytes on both supported Windows targets).
	key := struct {
		fmt guid
		pid uint32
	}{guid{0xa45c254e, 0xdf1c, 0x4efd, [8]byte{0x80, 0x20, 0x67, 0xd1, 0x46, 0xa8, 0x50, 0xe0}}, 14}
	var value struct {
		kind     uint16
		reserved [3]uint16
		data     *uint16
		tail     uintptr
	}
	if hr := comCall(store, 5, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&value))); failed(hr) {
		return ""
	}
	defer ole32.NewProc("PropVariantClear").Call(uintptr(unsafe.Pointer(&value)))
	if value.kind != 31 || value.data == nil {
		return ""
	}
	return wideString(value.data)
}

func wideString(p *uint16) string {
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}

func openNamedDevice(r route, ahead time.Duration, rate int) (device, int, error) {
	return openNamedDeviceChannels(r, ahead, rate, stereoLayout)
}

func openNamedDeviceChannels(r route, ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	id, ok := strings.CutPrefix(r.id, "wasapi:")
	if !ok || id == "" {
		return nil, 0, ErrDevice
	}
	return openWASAPI(ahead, rate, layout, id, r.bits)
}

// Exclusive streams use timer-driven padding, with no shared-mode SRC or
// engine effects. Accept only an exact device-supported integer format.
func (d *wasapiDevice) exclusiveFormat(rate int) (waveFormatExtensible, error) {
	formats := []pcmFormat{pcm24Packed, pcm32}
	if d.bits == 16 {
		formats = append([]pcmFormat{pcm16}, formats...)
	}
	pcm := ksDataFormatSubtypeFloat
	pcm.data1 = 1
	for _, encoding := range formats {
		width := encoding.width()
		f := waveFormatExtensible{
			formatTag: waveFormatExtensibleTag, channels: channels, samplesPerSec: uint32(rate),
			avgBytesPerSec: uint32(rate * channels * width), blockAlign: uint16(channels * width), bitsPerSample: uint16(width * 8),
			validBits: uint16(d.bits), size: 22, channelMask: speakerFrontLeft | speakerFrontRight, subFormat: pcm,
		}
		if hr := comCall(d.client, 7, audclntShareModeExclusive, uintptr(unsafe.Pointer(&f)), 0); hr == 0 {
			d.format = encoding
			return f, nil
		}
	}
	return waveFormatExtensible{}, ErrExclusive
}

func (d *wasapiDevice) outputStatus() OutputStatus {
	info := OutputStatus{Backend: "wasapi", Format: d.format.String()}
	if d.bits != 0 {
		info.Exclusive, info.BitPerfect, info.HardwareRate, info.BitDepth = true, true, d.rate, d.bits
	}
	return info
}
func (d *wasapiDevice) holds() (int64, bool) { return int64(d.frames), true }
