package audio

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	caDevices       = 0x64657623 // 'dev#'
	caUID           = 0x75696420 // 'uid '
	caName          = 0x6c6e616d // 'lnam'
	aqCurrentDevice = 0x61716364 // 'aqcd'
	utf8Encoding    = 0x08000100
)

var (
	cfOnce    sync.Once
	cfErr     error
	cfRelease func(uintptr)
	cfCString func(uintptr, *byte, int64, uint32) bool
)

func loadStrings() error {
	cfOnce.Do(func() {
		lib, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			cfErr = err
			return
		}
		purego.RegisterLibFunc(&cfRelease, lib, "CFRelease")
		purego.RegisterLibFunc(&cfCString, lib, "CFStringGetCString")
	})
	return cfErr
}

func deviceStringRef(id, property uint32) uintptr {
	var ref uintptr
	size := uint32(unsafe.Sizeof(ref))
	if audioObjectGetPropertyData(id, globalAddress(property), 0, 0, &size, unsafe.Pointer(&ref)) != 0 {
		return 0
	}
	return ref
}

func deviceString(id, property uint32) string {
	ref := deviceStringRef(id, property)
	if ref == 0 {
		return ""
	}
	defer cfRelease(ref)
	var buf [4096]byte
	if !cfCString(ref, &buf[0], int64(len(buf)), utf8Encoding) {
		return ""
	}
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i])
		}
	}
	return ""
}

func outputIDs() ([]uint32, error) {
	if err := loadCoreAudio(); err != nil {
		return nil, err
	}
	if err := loadStrings(); err != nil {
		return nil, err
	}
	var size uint32
	addr := globalAddress(caDevices)
	if st := audioObjectGetPropertyDataSize(kAudioObjectSystemObject, addr, 0, 0, &size); st != 0 {
		return nil, fmt.Errorf("audio: enumerate Core Audio devices (OSStatus %d)", st)
	}
	if size < 4 {
		return nil, nil
	}
	ids := make([]uint32, (size+3)/4)
	if st := audioObjectGetPropertyData(kAudioObjectSystemObject, addr, 0, 0, &size, unsafe.Pointer(&ids[0])); st != 0 {
		return nil, fmt.Errorf("audio: read Core Audio devices (OSStatus %d)", st)
	}
	out := ids[:0]
	streams := &audioObjectPropertyAddress{kAudioDevicePropertyStreams, kAudioObjectPropertyScopeOutput, 0}
	for _, id := range ids[:size/4] {
		var n uint32
		if audioObjectGetPropertyDataSize(id, streams, 0, 0, &n) == 0 && n >= 4 {
			out = append(out, id)
		}
	}
	return out, nil
}

func listDevices(ctx context.Context) ([]Device, error) {
	ids, err := outputIDs()
	if err != nil {
		return nil, err
	}
	var out []Device
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		uid := deviceString(id, caUID)
		if uid == "" {
			continue
		}
		name := deviceString(id, caName)
		if name == "" {
			name = uid
		}
		out = append(out, Device{ID: "coreaudio:" + uid, Name: name, Backend: "coreaudio", SampleRate: int(nominalRate(id))})
	}
	return out, nil
}

func openNamedDevice(r route, ahead time.Duration, rate int) (device, int, error) {
	return openNamedDeviceChannels(r, ahead, rate, channels)
}

func openNamedDeviceChannels(r route, ahead time.Duration, rate, ch int) (device, int, error) {
	if r.owner != nil {
		return nil, 0, ErrExclusive
	}
	uid, ok := strings.CutPrefix(r.id, "coreaudio:")
	if !ok || uid == "" {
		return nil, 0, ErrDevice
	}
	ids, err := outputIDs()
	if err != nil {
		return nil, 0, err
	}
	for _, id := range ids {
		if deviceString(id, caUID) == uid {
			return openQueue(ahead, rate, ch, id, true)
		}
	}
	return nil, 0, ErrDevice
}

func (d *aqDevice) outputStatus() OutputStatus {
	info := OutputStatus{Backend: "coreaudio", Format: "float32"}
	if d.id != 0 {
		info.HardwareRate = int(nominalRate(d.id))
	}
	return info
}
