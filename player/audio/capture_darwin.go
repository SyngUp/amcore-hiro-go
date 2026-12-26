//go:build darwin

package audio

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/SyngUp/amcore-hiro-go/recognize"
	"github.com/ebitengine/purego"
)

const (
	aqFormatFlagIsSignedInteger uint32 = 1 << 2
	aqFormatFlagIsPacked        uint32 = 1 << 3
	aqCapBuffers                       = 4
	aqCapChunkSamples                  = recognize.TargetSampleRate / 20 // 50 ms
	aqCapChunkBytes                    = aqCapChunkSamples * 2
)

var (
	aqCapOnce sync.Once
	aqCapErr  error

	aqCapNewInput       func(format *audioStreamBasicDescription, callback, user, runLoop, runLoopMode uintptr, flags uint32, out *uintptr) int32
	aqCapAllocateBuffer func(q uintptr, size uint32, out **audioQueueBuffer) int32
	aqCapEnqueueBuffer  func(q uintptr, b *audioQueueBuffer, n uint32, descs uintptr) int32
	aqCapStart          func(q uintptr, at uintptr) int32
	aqCapStop           func(q uintptr, immediate bool) int32
	aqCapDispose        func(q uintptr, immediate bool) int32

	aqCapCallback uintptr
	aqCapActive   atomic.Pointer[aqCapSession]
)

type aqCapSession struct {
	q       uintptr
	bufs    []*audioQueueBuffer
	stopped atomic.Bool
	chunks  chan []int16
}

func loadDarwinMicCapture() error {
	aqCapOnce.Do(func() {
		lib, err := purego.Dlopen("/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			aqCapErr = fmt.Errorf("microphone unavailable (AudioToolbox): %w", err)
			return
		}
		purego.RegisterLibFunc(&aqCapNewInput, lib, "AudioQueueNewInput")
		purego.RegisterLibFunc(&aqCapAllocateBuffer, lib, "AudioQueueAllocateBuffer")
		purego.RegisterLibFunc(&aqCapEnqueueBuffer, lib, "AudioQueueEnqueueBuffer")
		purego.RegisterLibFunc(&aqCapStart, lib, "AudioQueueStart")
		purego.RegisterLibFunc(&aqCapStop, lib, "AudioQueueStop")
		purego.RegisterLibFunc(&aqCapDispose, lib, "AudioQueueDispose")

		// Real-time AudioQueue callback: copy 16-bit PCM into a buffered
		// channel without blocking so host OnChunk handlers never stall audio.
		aqCapCallback = purego.NewCallback(func(user, q, bufPtr, startTime, numPackets, packetDescs uintptr) {
			sess := aqCapActive.Load()
			if sess == nil || sess.q != q || sess.stopped.Load() {
				return
			}
			var matched *audioQueueBuffer
			for _, b := range sess.bufs {
				if uintptr(unsafe.Pointer(b)) == bufPtr {
					matched = b
					break
				}
			}
			if matched == nil {
				return
			}
			byteLen := int(matched.audioDataByteSize)
			if byteLen >= 2 && matched.audioData != nil {
				raw := unsafe.Slice((*byte)(matched.audioData), byteLen)
				n := byteLen / 2
				pcm := make([]int16, n)
				for i := range n {
					pcm[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
				}
				select {
				case sess.chunks <- pcm:
				default:
				}
			}
			if !sess.stopped.Load() {
				aqCapEnqueueBuffer(q, matched, 0, 0)
			}
		})
	})
	return aqCapErr
}

func systemAudioIsTabOnly() bool { return false }

func startCapture(opts CaptureOptions) (func(), error) {
	if opts.Source == CaptureSystem {
		return startDarwinSystemAudioTap(opts)
	}
	return startDarwinMicCapture(opts)
}

func startDarwinMicCapture(opts CaptureOptions) (func(), error) {
	if err := loadDarwinMicCapture(); err != nil {
		return nil, err
	}
	asbd := audioStreamBasicDescription{
		sampleRate:       float64(recognize.TargetSampleRate),
		formatID:         kAudioFormatLinearPCM,
		formatFlags:      aqFormatFlagIsSignedInteger | aqFormatFlagIsPacked,
		bytesPerPacket:   2,
		framesPerPacket:  1,
		bytesPerFrame:    2,
		channelsPerFrame: 1,
		bitsPerChannel:   16,
	}
	var q uintptr
	if status := aqCapNewInput(&asbd, aqCapCallback, 0, 0, 0, 0, &q); status != 0 || q == 0 {
		return nil, fmt.Errorf("microphone unavailable (AudioQueueNewInput status %d)", status)
	}

	sess := &aqCapSession{
		q:      q,
		bufs:   make([]*audioQueueBuffer, 0, aqCapBuffers),
		chunks: make(chan []int16, 64),
	}
	for range aqCapBuffers {
		var buf *audioQueueBuffer
		if status := aqCapAllocateBuffer(q, aqCapChunkBytes, &buf); status != 0 || buf == nil {
			aqCapDispose(q, true)
			return nil, fmt.Errorf("microphone buffer allocation failed (status %d)", status)
		}
		if status := aqCapEnqueueBuffer(q, buf, 0, 0); status != 0 {
			aqCapDispose(q, true)
			return nil, fmt.Errorf("microphone buffer enqueue failed (status %d)", status)
		}
		sess.bufs = append(sess.bufs, buf)
	}

	aqCapActive.Store(sess)
	if status := aqCapStart(q, 0); status != 0 {
		sess.stopped.Store(true)
		aqCapActive.CompareAndSwap(sess, nil)
		aqCapDispose(q, true)
		return nil, fmt.Errorf("microphone start failed (check macOS microphone permission, status %d)", status)
	}

	started := newCaptureStartGate(opts.OnStarted)
	startDone := make(chan struct{})
	stopCh := make(chan struct{})
	workerDone := make(chan struct{})

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			sess.stopped.Store(true)
			started.markStopped()
			aqCapActive.CompareAndSwap(sess, nil)
			aqCapStop(q, true)
			aqCapDispose(q, true)
			close(stopCh)
			<-workerDone
		})
	}

	if opts.OnStarted != nil {
		go func() {
			defer close(startDone)
			started.fire(stop)
		}()
	} else {
		close(startDone)
	}

	go func() {
		defer close(workerDone)
		select {
		case <-startDone:
		case <-stopCh:
			return
		}
		for {
			select {
			case <-stopCh:
				return
			case pcm := <-sess.chunks:
				if !sess.stopped.Load() && opts.OnChunk != nil {
					opts.OnChunk(pcm, recognize.PCMLevel(pcm))
				}
			}
		}
	}()

	return stop, nil
}
