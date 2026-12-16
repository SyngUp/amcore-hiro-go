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
	return openNamedDeviceChannels(r, ahead, rate, stereoLayout)
}

func openNamedDeviceChannels(r route, ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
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
			return openQueue(ahead, rate, layout, id, true)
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

// heightMapping checks the output device's preferred layout. An ordinary
// eight-channel device must never receive 5.1.2 by channel count alone.
func heightMapping(id uint32, want speakerLayout) (audioChannelLayout, bool) {
	const preferred = 0x73726e64 // kAudioDevicePropertyPreferredChannelLayout ('srnd')
	var layout audioChannelLayout
	if loadCoreAudio() != nil {
		return layout, false
	}
	addr := &audioObjectPropertyAddress{preferred, kAudioObjectPropertyScopeOutput, 0}
	// AudioChannelLayout header followed by AudioChannelDescriptions
	// (a label, flags and three float coordinates per speaker).
	var raw [3 + 5*64]uint32
	n := uint32(unsafe.Sizeof(raw))
	if audioObjectGetPropertyData(id, addr, 0, 0, &n, unsafe.Pointer(&raw[0])) != 0 || n < 12 {
		return layout, false
	}
	var have speakerLayout
	switch raw[0] {
	case kAudioChannelLayoutTagAtmos512:
		// Apple's native two-overhead tag locates the pair at top middle.
		layout.channelLayoutTag = raw[0]
		return layout, want == layout512
	case kAudioChannelLayoutTagAtmos714:
		if want == layout714 {
			layout.channelLayoutTag = raw[0]
			return layout, true
		}
		have = layout714
	case kAudioChannelLayoutTagBitmap:
		have = speakerLayout(raw[1])
	case 0: // kAudioChannelLayoutTag_UseChannelDescriptions
		if raw[2] > (n-12)/20 || raw[2] > 64 {
			return layout, false
		}
		for i := range raw[2] {
			label := raw[3+i*5]
			switch label {
			case 33, 34: // RearSurround (CoreAudio's LeftSurround is side)
				have |= 0x200 << (label - 33)
			case 52, 54: // LeftTopRear, RightTopRear
				have |= 0x8000 << (label - 52)
			default:
				if label >= 1 && label <= 18 {
					have |= 1 << (label - 1)
				}
			}
		}
		// A single pair of Ls/Rs labels denotes the 5.1 surrounds.
		if want == layout512 && have&0x30 == 0x30 {
			have |= 0x600
		}
	default:
		return layout, false
	}
	layout.channelLayoutTag = kAudioChannelLayoutTagBitmap
	layout.channelBitmap = uint32(want)
	return layout, have&want == want
}
