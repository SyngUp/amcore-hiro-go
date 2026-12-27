//go:build linux && (amd64 || arm64)

package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/SyngUp/amcore-hiro-go/recognize"
	"github.com/ebitengine/purego"
)

const (
	paSampleS16LE  int32 = 3
	paStreamRecord int32 = 2
)

var (
	capPulseOnce sync.Once
	capPulseErr  error

	paCapNew      func(server, name *byte, dir int32, dev, streamName *byte, ss *paSampleSpec, cmap, attr unsafe.Pointer, errCode *int32) uintptr
	paCapRead     func(s uintptr, data unsafe.Pointer, n uintptr, errCode *int32) int32
	paCapLatency  func(uintptr, *int32) uint64
	paCapFree     func(s uintptr)
	paCapStrerror func(code int32) string
)

func loadPulseCapture() error {
	capPulseOnce.Do(func() {
		lib, err := purego.Dlopen("libpulse-simple.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			capPulseErr = fmt.Errorf("audio: capture unavailable (libpulse-simple.so.0 not found): %w", err)
			return
		}
		purego.RegisterLibFunc(&paCapNew, lib, "pa_simple_new")
		purego.RegisterLibFunc(&paCapLatency, lib, "pa_simple_get_latency")
		purego.RegisterLibFunc(&paCapRead, lib, "pa_simple_read")
		purego.RegisterLibFunc(&paCapFree, lib, "pa_simple_free")
		purego.RegisterLibFunc(&paCapStrerror, lib, "pa_strerror")
	})
	return capPulseErr
}

func canCaptureSystemAudio() bool {
	return loadPulseCapture() == nil
}

func systemAudioIsTabOnly() bool { return false }

var (
	capPulseLoader = loadPulseCapture
	capPulseOpen   = func(server, name *byte, dir int32, dev, streamName *byte, ss *paSampleSpec, cmap, attr unsafe.Pointer, errCode *int32) uintptr {
		return paCapNew(server, name, dir, dev, streamName, ss, cmap, attr, errCode)
	}
	capPulseRead = func(s uintptr, data unsafe.Pointer, n uintptr, errCode *int32) int32 {
		return paCapRead(s, data, n, errCode)
	}
	capPulseLatency = func(s uintptr, errCode *int32) uint64 {
		return paCapLatency(s, errCode)
	}
	capPulseClose = func(s uintptr) {
		paCapFree(s)
	}
	capPulseStrerror = func(code int32) string {
		return paCapStrerror(code)
	}
)

func startCapture(opts CaptureOptions) (func(), error) {
	if err := capPulseLoader(); err != nil {
		return nil, err
	}
	const chunkSamples = recognize.TargetSampleRate / 20 // 50 ms = 800 samples
	const chunkBytes = chunkSamples * 2

	spec := paSampleSpec{
		format:   paSampleS16LE,
		rate:     recognize.TargetSampleRate,
		channels: 1,
	}
	attr := paBufferAttr{
		maxLength: ^uint32(0),
		tLength:   ^uint32(0),
		preBuf:    ^uint32(0),
		minReq:    ^uint32(0),
		fragSize:  chunkBytes,
	}
	var (
		devPtr     *byte
		streamName = "Audio Capture"
	)
	// Ask the server for 10 ms fragments without changing the 50 ms
	// recognition window. A large fragment can also raise the PipeWire quantum.
	if opts.OnTimedChunk != nil {
		attr.fragSize = 2 * recognize.TargetSampleRate / 100
	}
	if opts.Source == CaptureSystem {
		// PipeWire and PulseAudio 15+ route @DEFAULT_MONITOR@ to the active
		// default output sink's loopback monitor without extra permissions.
		devPtr = cstr("@DEFAULT_MONITOR@")
		streamName = "System Audio Capture"
	}

	var errCode int32
	appC := cstr(opts.appName())
	streamC := cstr(streamName)
	handle := capPulseOpen(nil, appC, paStreamRecord, devPtr, streamC, &spec, nil, unsafe.Pointer(&attr), &errCode)
	if handle == 0 {
		msg := capPulseStrerror(errCode)
		if msg == "" {
			msg = fmt.Sprintf("pulse error %d", errCode)
		}
		if opts.Source == CaptureSystem {
			return nil, errors.New("system audio capture failed: " + msg)
		}
		return nil, errors.New("microphone open failed: " + msg)
	}

	started := newCaptureStartGate(opts.OnStarted)
	var stopped atomic.Bool
	stopCh := make(chan struct{})
	startDone := make(chan struct{})
	done := make(chan struct{})
	var closeOnce sync.Once
	stop := func() {
		closeOnce.Do(func() {
			stopped.Store(true)
			started.markStopped()
			close(stopCh)
			<-done
		})
	}

	// Notify OnStarted asynchronously after StartCapture returns stop, while
	// holding the read loop on startDone so OnStarted strictly precedes any
	// OnChunk/OnError and calling stop() inside OnStarted cannot deadlock.
	if opts.OnStarted != nil {
		go func() {
			defer close(startDone)
			started.fire(stop)
		}()
	} else {
		close(startDone)
	}

	go func() {
		defer close(done)
		defer capPulseClose(handle)
		select {
		case <-startDone:
		case <-stopCh:
			return
		}
		if stopped.Load() {
			return
		}
		raw := make([]byte, chunkBytes)
		for !stopped.Load() {
			var code int32
			if rc := capPulseRead(handle, unsafe.Pointer(&raw[0]), uintptr(len(raw)), &code); rc < 0 {
				if !stopped.Load() && opts.OnError != nil {
					msg := capPulseStrerror(code)
					if msg == "" {
						msg = fmt.Sprintf("pulse read error %d", code)
					}
					opts.OnError(errors.New(msg))
				}
				return
			}
			if stopped.Load() {
				return
			}
			pcm := make([]int16, chunkSamples)
			for i := range chunkSamples {
				pcm[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
			}
			if opts.OnTimedChunk != nil {
				// Record latency after read excludes samples already returned.
				var end time.Time
				// The simple API also reports zero for monitor audio that
				// has not played yet. Leave its presentation time unknown.
				us := capPulseLatency(handle, &code)
				if us <= uint64(latencyMost.Microseconds()) && (us != 0 || opts.Source != CaptureSystem) {
					end = time.Now().Add(-time.Duration(us) * time.Microsecond)
				}
				opts.OnTimedChunk(CaptureChunk{PCM: pcm, Level: recognize.PCMLevel(pcm), End: end})
			} else if opts.OnChunk != nil {
				opts.OnChunk(pcm, recognize.PCMLevel(pcm))
			}
		}
	}()

	return stop, nil
}
