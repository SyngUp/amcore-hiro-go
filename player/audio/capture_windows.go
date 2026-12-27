//go:build windows && (amd64 || arm64)

package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

var (
	iidIAudioCaptureClient = guid{0xc8adbd64, 0xe71e, 0x48a0, [8]byte{0xa4, 0xde, 0x18, 0x5c, 0x39, 0x5c, 0xd3, 0x17}}
	ksDataFormatSubtypePCM = guid{0x00000001, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}

	queryCounter               = kernel32.NewProc("QueryPerformanceCounter")
	queryFrequency             = kernel32.NewProc("QueryPerformanceFrequency")
	procCoUninitialize         = ole32.NewProc("CoUninitialize")
	procSetEvent               = kernel32.NewProc("SetEvent")
	procWaitForMultipleObjects = kernel32.NewProc("WaitForMultipleObjects")
)

const (
	eCapture                        = 1
	speakerFrontCenter              = 0x4
	audclntStreamFlagsLoopback      = 0x00020000
	audclntBufferFlagTimestampError = 0x4
	audclntBufferFlagSilent         = 0x2
	waitTimeout                     = 0x00000102
)

var counterFrequency = sync.OnceValue(func() uint64 {
	var hz uint64
	if ok, _, _ := queryFrequency.Call(uintptr(unsafe.Pointer(&hz))); ok == 0 {
		return 0
	}
	return hz
})

func qpcTime(stamp uint64) time.Time {
	hz := counterFrequency()
	var ticks uint64
	if ok, _, _ := queryCounter.Call(uintptr(unsafe.Pointer(&ticks))); ok == 0 {
		return time.Time{}
	}
	return qpcAt(time.Now(), ticks, hz, stamp)
}

// GetBuffer timestamps the first sample in 100 ns units, not raw QPC ticks.
// Split the conversion so long uptimes cannot overflow the product.
func qpcAt(now time.Time, ticks, frequency, stamp uint64) time.Time {
	if stamp == 0 || frequency == 0 {
		return time.Time{}
	}
	const units = 10_000_000
	current := ticks/frequency*units + ticks%frequency*units/frequency
	if stamp > current || current-stamp > uint64(latencyMost/(100*time.Nanosecond)) {
		return time.Time{}
	}
	return now.Add(-time.Duration(current-stamp) * 100 * time.Nanosecond)
}

func packetEnd(start time.Time, n, flags uint32) time.Time {
	if flags&audclntBufferFlagTimestampError != 0 || start.IsZero() {
		return time.Time{}
	}
	return start.Add(frames(int64(n), recognize.TargetSampleRate))
}

func canCaptureSystemAudio() bool { return true }

func systemAudioIsTabOnly() bool { return false }

func startCapture(opts CaptureOptions) (func(), error) {
	isLoopback := opts.Source == CaptureSystem
	ready := make(chan error, 1)
	startDone := make(chan struct{})
	stopCh := make(chan struct{})
	done := make(chan struct{})
	started := newCaptureStartGate(opts.OnStarted)
	var stopped atomic.Bool

	stopEv, _, err := procCreateEventW.Call(0, 1, 0, 0)
	if stopEv == 0 {
		return nil, fmt.Errorf("audio capture init failed (CreateEvent): %v", err)
	}

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			stopped.Store(true)
			started.markStopped()
			close(stopCh)
			procSetEvent.Call(stopEv)
			<-done
			procCloseHandle.Call(stopEv)
		})
	}

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)

		hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
		if failed(hr) {
			ready <- fmt.Errorf("WASAPI CoInitializeEx failed (0x%08x)", uint32(hr))
			return
		}
		defer procCoUninitialize.Call()

		var enumerator, dev, client, capture, dataEv uintptr
		defer func() {
			if client != 0 {
				comCall(client, 11) // Stop
			}
			release(capture)
			release(client)
			release(dev)
			release(enumerator)
			if dataEv != 0 {
				procCloseHandle.Call(dataEv)
			}
		}()

		if hr, _, _ := procCoCreateInstance.Call(
			uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
			uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enumerator)),
		); failed(hr) {
			ready <- fmt.Errorf("WASAPI enumerator failed (0x%08x)", uint32(hr))
			return
		}

		dataFlow := uintptr(eCapture)
		if isLoopback {
			dataFlow = eRender
		}
		if hr := comCall(enumerator, 4, dataFlow, eConsole, uintptr(unsafe.Pointer(&dev))); failed(hr) {
			if uint32(hr) == 0x80070490 {
				if isLoopback {
					ready <- errors.New("no system audio output device found")
				} else {
					ready <- errors.New("no microphone input device found")
				}
				return
			}
			ready <- fmt.Errorf("audio device unavailable (0x%08x)", uint32(hr))
			return
		}
		if hr := comCall(dev, 3, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client))); failed(hr) {
			ready <- fmt.Errorf("audio client activation failed (0x%08x)", uint32(hr))
			return
		}

		wf := waveFormatExtensible{
			formatTag:      waveFormatExtensibleTag,
			channels:       1,
			samplesPerSec:  recognize.TargetSampleRate,
			avgBytesPerSec: recognize.TargetSampleRate * 2,
			blockAlign:     2,
			bitsPerSample:  16,
			size:           22,
			validBits:      16,
			channelMask:    speakerFrontCenter,
			subFormat:      ksDataFormatSubtypePCM,
		}
		const bufDuration = 2_000_000 // 200 ms in 100ns units
		flags := uintptr(audclntStreamFlagsAutoConvert | audclntStreamFlagsSRCQuality)
		if isLoopback {
			// Loopback uses timer polling rather than EVENTCALLBACK so drivers
			// never reject the combination and silent outputs do not stall stop.
			flags |= audclntStreamFlagsLoopback
		} else {
			flags |= audclntStreamFlagsEventCB
		}
		if hr := comCall(client, 3, audclntShareModeShared, flags, bufDuration, 0, uintptr(unsafe.Pointer(&wf)), 0); failed(hr) {
			ready <- fmt.Errorf("WASAPI initialize failed (0x%08x)", uint32(hr))
			return
		}
		if hr := comCall(client, 14, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capture))); failed(hr) {
			ready <- fmt.Errorf("WASAPI capture service failed (0x%08x)", uint32(hr))
			return
		}

		if !isLoopback {
			ev, _, evErr := procCreateEventW.Call(0, 0, 0, 0)
			if ev == 0 {
				ready <- fmt.Errorf("microphone event failed: %v", evErr)
				return
			}
			dataEv = ev
			if hr := comCall(client, 13, dataEv); failed(hr) {
				ready <- fmt.Errorf("microphone event bind failed (0x%08x)", uint32(hr))
				return
			}
		}
		if hr := comCall(client, 10); failed(hr) {
			ready <- fmt.Errorf("WASAPI start failed (0x%08x)", uint32(hr))
			return
		}
		ready <- nil
		select {
		case <-startDone:
		case <-stopCh:
			return
		}
		if stopped.Load() {
			return
		}

		handles := [2]uintptr{stopEv, dataEv}
		for !stopped.Load() {
			if isLoopback {
				waitRes, _, _ := procWaitForSingleObject.Call(stopEv, 25)
				if waitRes == waitObject0 || stopped.Load() {
					return
				}
			} else {
				waitRes, _, _ := procWaitForMultipleObjects.Call(2, uintptr(unsafe.Pointer(&handles[0])), 0, 200)
				if waitRes == waitObject0 || stopped.Load() {
					return
				}
				if waitRes != waitObject0+1 && waitRes != waitTimeout {
					if !stopped.Load() && opts.OnError != nil {
						opts.OnError(errors.New("microphone wait failed"))
					}
					return
				}
			}

			for !stopped.Load() {
				var packetFrames uint32
				if hr := comCall(capture, 5, uintptr(unsafe.Pointer(&packetFrames))); failed(hr) {
					if !stopped.Load() && opts.OnError != nil {
						opts.OnError(fmt.Errorf("audio device disconnected (0x%08x)", uint32(hr)))
					}
					return
				}
				if packetFrames == 0 {
					break
				}
				var dataPtr uintptr
				var numFrames, bufFlags uint32
				var stamp uint64
				if hr := comCall(capture, 3, uintptr(unsafe.Pointer(&dataPtr)), uintptr(unsafe.Pointer(&numFrames)), uintptr(unsafe.Pointer(&bufFlags)), 0, uintptr(unsafe.Pointer(&stamp))); failed(hr) {
					if !stopped.Load() && opts.OnError != nil {
						opts.OnError(fmt.Errorf("audio read failed (0x%08x)", uint32(hr)))
					}
					return
				}
				pcm := make([]int16, numFrames)
				if bufFlags&audclntBufferFlagSilent == 0 && dataPtr != 0 && numFrames > 0 {
					raw := unsafe.Slice((*byte)(native(dataPtr)), int(numFrames)*2)
					for i := range int(numFrames) {
						pcm[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
					}
				}
				comCall(capture, 4, uintptr(numFrames))
				if len(pcm) > 0 && !stopped.Load() && opts.OnChunk != nil {
					level := recognize.PCMLevel(pcm)
					if opts.OnTimedChunk != nil {
						opts.OnTimedChunk(CaptureChunk{PCM: pcm, Level: level, End: packetEnd(qpcTime(stamp), numFrames, bufFlags)})
						continue
					}
					opts.OnChunk(pcm, level)
				}
			}
		}
	}()

	if initErr := <-ready; initErr != nil {
		stop()
		return nil, initErr
	}
	if opts.OnStarted != nil {
		go func() {
			defer close(startDone)
			started.fire(stop)
		}()
	} else {
		close(startDone)
	}
	return stop, nil
}
