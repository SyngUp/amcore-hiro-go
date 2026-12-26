//go:build darwin

package audio

import (
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/SyngUp/amcore-hiro-go/recognize"
	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// Core Audio Process Tap (macOS 14.2+) zero-CGO system audio loopback capture.
// Uses AudioHardwareCreateProcessTap + a private Aggregate Device so macOS only
// prompts for System Audio Recording (NSAudioCaptureUsageDescription), never
// Screen Recording permission.

const (
	caTapSystemObject uint32 = 1
	caTapScopeGlobal  uint32 = 0x676c6f62 // 'glob'
	caTapScopeInput   uint32 = 0x696e7074 // 'inpt'
	caTapElementMain  uint32 = 0

	caTapPropDefaultOutputDevice       uint32 = 0x644f7574 // 'dOut'
	caTapPropDefaultSystemOutputDevice uint32 = 0x734f7574 // 'sOut'
	caTapPropTranslatePIDToProcessObj  uint32 = 0x69643270 // 'id2p'
	caTapPropDeviceUID                 uint32 = 0x75696420 // 'uid '
	caTapPropNominalSampleRate         uint32 = 0x6e737274 // 'nsrt'
	caTapPropStreamConfiguration       uint32 = 0x736c6179 // 'slay'
	caTapPropTapFormat                 uint32 = 0x74666d74 // 'tfmt'

	caTapFormatFlagIsFloat          uint32 = 1 << 0
	caTapFormatFlagIsNonInterleaved uint32 = 1 << 5

	caTapRateRefreshInterval = 150 * time.Millisecond
)

type caTapPropAddress struct {
	selector uint32
	scope    uint32
	element  uint32
}

type caTapAudioBuffer struct {
	numberChannels uint32
	dataByteSize   uint32
	data           unsafe.Pointer
}

type caTapAudioBufferListHeader struct {
	numberBuffers uint32
	_             uint32 // 64-bit alignment padding before mBuffers[0]
}

var (
	caTapOnce sync.Once
	caTapErr  error

	caCreateProcessTap       func(desc uintptr, outTapID *uint32) int32
	caDestroyProcessTap      func(tapID uint32) int32
	caCreateAggregateDevice  func(desc uintptr, outDeviceID *uint32) int32
	caDestroyAggregateDevice func(deviceID uint32) int32
	caDeviceCreateIOProcID   func(deviceID uint32, proc, clientData uintptr, outProcID *uintptr) int32
	caDeviceDestroyIOProcID  func(deviceID uint32, procID uintptr) int32
	caDeviceStart            func(deviceID uint32, procID uintptr) int32
	caDeviceStop             func(deviceID uint32, procID uintptr) int32
	caTapGetPropertyData     func(objectID uint32, addr *caTapPropAddress, qualSize uint32, qual unsafe.Pointer, dataSize *uint32, outData unsafe.Pointer) int32
	caTapGetPropertyDataSize func(objectID uint32, addr *caTapPropAddress, qualSize uint32, qual unsafe.Pointer, outSize *uint32) int32

	clsCATapDescription    objc.Class
	clsNSUUID              objc.Class
	clsNSString            objc.Class
	clsNSNumber            objc.Class
	clsNSMutableArray      objc.Class
	clsNSMutableDictionary objc.Class

	caTapIOProc uintptr
	caTapActive atomic.Pointer[caTapSession]
)

type caTapSession struct {
	aggDevID      uint32
	procID        uintptr
	tapID         uint32
	asbd          audioStreamBasicDescription
	skipInputBufs int
	stopped       atomic.Bool
	framesCh      chan []float32
}

func loadDarwinSystemTap() error {
	caTapOnce.Do(func() {
		if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
			caTapErr = err
			return
		}
		if err := loadStrings(); err != nil {
			caTapErr = err
			return
		}

		caLib, err := purego.Dlopen("/System/Library/Frameworks/CoreAudio.framework/CoreAudio", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			caTapErr = err
			return
		}
		if _, err := purego.Dlsym(caLib, "AudioHardwareCreateProcessTap"); err != nil {
			caTapErr = errors.New("system audio capture requires macOS 14.2 or later")
			return
		}
		clsCATapDescription = objc.GetClass("CATapDescription")
		if clsCATapDescription == 0 {
			caTapErr = errors.New("system audio capture requires macOS 14.2 or later")
			return
		}
		clsNSUUID = objc.GetClass("NSUUID")
		clsNSString = objc.GetClass("NSString")
		clsNSNumber = objc.GetClass("NSNumber")
		clsNSMutableArray = objc.GetClass("NSMutableArray")
		clsNSMutableDictionary = objc.GetClass("NSMutableDictionary")

		purego.RegisterLibFunc(&caCreateProcessTap, caLib, "AudioHardwareCreateProcessTap")
		purego.RegisterLibFunc(&caDestroyProcessTap, caLib, "AudioHardwareDestroyProcessTap")
		purego.RegisterLibFunc(&caCreateAggregateDevice, caLib, "AudioHardwareCreateAggregateDevice")
		purego.RegisterLibFunc(&caDestroyAggregateDevice, caLib, "AudioHardwareDestroyAggregateDevice")
		purego.RegisterLibFunc(&caDeviceCreateIOProcID, caLib, "AudioDeviceCreateIOProcID")
		purego.RegisterLibFunc(&caDeviceDestroyIOProcID, caLib, "AudioDeviceDestroyIOProcID")
		purego.RegisterLibFunc(&caDeviceStart, caLib, "AudioDeviceStart")
		purego.RegisterLibFunc(&caDeviceStop, caLib, "AudioDeviceStop")
		purego.RegisterLibFunc(&caTapGetPropertyData, caLib, "AudioObjectGetPropertyData")
		purego.RegisterLibFunc(&caTapGetPropertyDataSize, caLib, "AudioObjectGetPropertyDataSize")

		// Real-time Core Audio I/O callback: copy float32 mono samples without
		// blocking, locking, or making Objective-C calls.
		caTapIOProc = purego.NewCallback(func(inDevice, inNow, inInputData, inInputTime, outOutputData, inOutputTime, inClientData uintptr) uintptr {
			sess := caTapActive.Load()
			if sess == nil || sess.stopped.Load() || inInputData == 0 || uint32(inDevice) != sess.aggDevID {
				return 0
			}
			hdr := (*caTapAudioBufferListHeader)(*(*unsafe.Pointer)(unsafe.Pointer(&inInputData)))
			nBufs := int(hdr.numberBuffers)
			if nBufs <= 0 || nBufs > 64 {
				return 0
			}
			baseBufPtr := unsafe.Add(*(*unsafe.Pointer)(unsafe.Pointer(&inInputData)), unsafe.Sizeof(caTapAudioBufferListHeader{}))
			bufs := unsafe.Slice((*caTapAudioBuffer)(baseBufPtr), nBufs)
			mono := extractTapMonoFloat32(bufs, sess.asbd, sess.skipInputBufs)
			if len(mono) > 0 {
				select {
				case sess.framesCh <- mono:
				default:
				}
			}
			return 0
		})
	})
	return caTapErr
}

func extractTapMonoFloat32(bufs []caTapAudioBuffer, asbd audioStreamBasicDescription, skipInputBufs int) []float32 {
	if skipInputBufs > 0 && len(bufs) > skipInputBufs {
		bufs = bufs[skipInputBufs:]
	}
	if len(bufs) == 0 {
		return nil
	}
	isFloat := asbd.formatFlags&caTapFormatFlagIsFloat != 0
	nonInterleaved := asbd.formatFlags&caTapFormatFlagIsNonInterleaved != 0

	// Only treat the buffer list as non-interleaved when Core Audio actually
	// delivered separate single-channel buffers. If a single buffer carries
	// multiple interleaved channels, fall through to the interleaved downmix
	// path so stereo frames are never misread at half speed as mono.
	if nonInterleaved && len(bufs) >= 1 && (len(bufs) > 1 || bufs[0].numberChannels <= 1) {
		b0 := bufs[0]
		if b0.data == nil || b0.dataByteSize < 4 {
			return nil
		}
		if isFloat {
			frames := int(b0.dataByteSize) / 4
			out := make([]float32, frames)
			validBufs := 0
			for _, b := range bufs {
				if b.data == nil || int(b.dataByteSize)/4 < frames {
					continue
				}
				src := unsafe.Slice((*float32)(b.data), frames)
				for i := range frames {
					out[i] += src[i]
				}
				validBufs++
			}
			if validBufs > 1 {
				inv := float32(1.0 / float64(validBufs))
				for i := range out {
					out[i] *= inv
				}
			}
			return out
		}
	}

	b0 := bufs[0]
	if b0.data == nil || b0.dataByteSize == 0 {
		return nil
	}
	ch := int(b0.numberChannels)
	if ch <= 0 {
		ch = max(1, int(asbd.channelsPerFrame))
	}
	if isFloat {
		total := int(b0.dataByteSize) / 4
		frames := total / ch
		if frames <= 0 {
			return nil
		}
		src := unsafe.Slice((*float32)(b0.data), total)
		out := make([]float32, frames)
		if ch == 1 {
			copy(out, src)
			return out
		}
		inv := float32(1.0 / float64(ch))
		for i := range frames {
			var sum float32
			base := i * ch
			for c := range ch {
				sum += src[base+c]
			}
			out[i] = sum * inv
		}
		return out
	}

	// Fallback for 16-bit integer PCM if a tap ever negotiates integer format.
	if asbd.bitsPerChannel == 16 {
		total := int(b0.dataByteSize) / 2
		frames := total / ch
		if frames <= 0 {
			return nil
		}
		src := unsafe.Slice((*int16)(b0.data), total)
		out := make([]float32, frames)
		inv := float32(1.0 / (32768.0 * float64(ch)))
		for i := range frames {
			var sum float32
			base := i * ch
			for c := range ch {
				sum += float32(src[base+c])
			}
			out[i] = sum * inv
		}
		return out
	}
	return nil
}

func nsStringNew(s string) objc.ID {
	b := append([]byte(s), 0)
	alloc := objc.ID(clsNSString).Send(objc.RegisterName("alloc"))
	return alloc.Send(objc.RegisterName("initWithUTF8String:"), &b[0])
}

func nsBoolNew(v bool) objc.ID {
	return objc.ID(clsNSNumber).Send(objc.RegisterName("numberWithBool:"), v)
}

func nsUint32New(v uint32) objc.ID {
	return objc.ID(clsNSNumber).Send(objc.RegisterName("numberWithUnsignedInt:"), v)
}

func nsMutableDictSet(dict objc.ID, key string, val objc.ID) {
	k := nsStringNew(key)
	dict.Send(objc.RegisterName("setObject:forKey:"), val, k)
	k.Send(objc.RegisterName("release"))
}

func caReadDefaultOutputDevice() (uint32, objc.ID, error) {
	var devID uint32
	size := uint32(unsafe.Sizeof(devID))
	for _, sel := range []uint32{caTapPropDefaultOutputDevice, caTapPropDefaultSystemOutputDevice} {
		addr := caTapPropAddress{selector: sel, scope: caTapScopeGlobal, element: caTapElementMain}
		if st := caTapGetPropertyData(caTapSystemObject, &addr, 0, nil, &size, unsafe.Pointer(&devID)); st == 0 && devID != 0 {
			break
		}
	}
	if devID == 0 {
		return 0, 0, errors.New("no default macOS audio output device found")
	}
	var uidCF uintptr
	uidSize := uint32(unsafe.Sizeof(uidCF))
	addr := caTapPropAddress{selector: caTapPropDeviceUID, scope: caTapScopeGlobal, element: caTapElementMain}
	if st := caTapGetPropertyData(devID, &addr, 0, nil, &uidSize, unsafe.Pointer(&uidCF)); st != 0 || uidCF == 0 {
		return 0, 0, fmt.Errorf("failed to read default output UID (status %d)", st)
	}
	return devID, objc.ID(uidCF), nil
}

func caReadNominalSampleRate(devID uint32) int {
	if devID == 0 {
		return 0
	}
	var rate float64
	size := uint32(unsafe.Sizeof(rate))
	addr := caTapPropAddress{selector: caTapPropNominalSampleRate, scope: caTapScopeGlobal, element: caTapElementMain}
	if st := caTapGetPropertyData(devID, &addr, 0, nil, &size, unsafe.Pointer(&rate)); st != 0 || rate <= 0 {
		return 0
	}
	return int(math.Round(rate))
}

func caReadInputBufferCount(devID uint32) int {
	if devID == 0 {
		return 0
	}
	addr := caTapPropAddress{selector: caTapPropStreamConfiguration, scope: caTapScopeInput, element: caTapElementMain}
	var size uint32
	if st := caTapGetPropertyDataSize(devID, &addr, 0, nil, &size); st != 0 || size < uint32(unsafe.Sizeof(uint32(0))) {
		return 0
	}
	raw := make([]byte, size)
	if st := caTapGetPropertyData(devID, &addr, 0, nil, &size, unsafe.Pointer(&raw[0])); st != 0 {
		return 0
	}
	return int(*(*uint32)(unsafe.Pointer(&raw[0])))
}

func caSelfProcessObjectID() (uint32, bool) {
	pid := int32(os.Getpid())
	var objID uint32
	size := uint32(unsafe.Sizeof(objID))
	addr := caTapPropAddress{selector: caTapPropTranslatePIDToProcessObj, scope: caTapScopeGlobal, element: caTapElementMain}
	if st := caTapGetPropertyData(caTapSystemObject, &addr, uint32(unsafe.Sizeof(pid)), unsafe.Pointer(&pid), &size, unsafe.Pointer(&objID)); st == 0 && objID != 0 {
		return objID, true
	}
	return 0, false
}

func canCaptureSystemAudio() bool {
	return loadDarwinSystemTap() == nil
}

func startDarwinSystemAudioTap(opts CaptureOptions) (func(), error) {
	if err := loadDarwinSystemTap(); err != nil {
		return nil, err
	}

	outputDevID, outputUID, err := caReadDefaultOutputDevice()
	if err != nil {
		return nil, err
	}
	defer cfRelease(uintptr(outputUID))
	outDevInBufs := caReadInputBufferCount(outputDevID)

	// Build exclude list containing our own process AudioObjectID (if known)
	// so the host never captures its own playback audio.
	excludeArr := objc.ID(clsNSMutableArray).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer excludeArr.Send(objc.RegisterName("release"))
	if selfObj, ok := caSelfProcessObjectID(); ok {
		excludeArr.Send(objc.RegisterName("addObject:"), nsUint32New(selfObj))
	}

	tapDesc := objc.ID(clsCATapDescription).Send(objc.RegisterName("alloc")).
		Send(objc.RegisterName("initMonoGlobalTapButExcludeProcesses:"), excludeArr)
	if tapDesc == 0 {
		tapDesc = objc.ID(clsCATapDescription).Send(objc.RegisterName("alloc")).
			Send(objc.RegisterName("initStereoGlobalTapButExcludeProcesses:"), excludeArr)
	}
	if tapDesc == 0 {
		return nil, errors.New("failed to initialize CATapDescription")
	}
	defer tapDesc.Send(objc.RegisterName("release"))

	tapUUID := objc.ID(clsNSUUID).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer tapUUID.Send(objc.RegisterName("release"))
	tapUUIDStr := tapUUID.Send(objc.RegisterName("UUIDString"))

	appLabel := opts.appName()
	tapName := nsStringNew(appLabel + " System Audio Tap")
	defer tapName.Send(objc.RegisterName("release"))

	tapDesc.Send(objc.RegisterName("setUUID:"), tapUUID)
	tapDesc.Send(objc.RegisterName("setName:"), tapName)
	tapDesc.Send(objc.RegisterName("setPrivate:"), true)
	tapDesc.Send(objc.RegisterName("setMuteBehavior:"), int64(0)) // CATapUnmuted

	var tapID uint32
	if st := caCreateProcessTap(uintptr(tapDesc), &tapID); st != 0 || tapID == 0 {
		return nil, fmt.Errorf("system audio capture denied or unavailable (AudioHardwareCreateProcessTap status %d)", st)
	}

	// Read the tap's negotiated stream format (typically 48 kHz Float32).
	var asbd audioStreamBasicDescription
	asbdSize := uint32(unsafe.Sizeof(asbd))
	fmtAddr := caTapPropAddress{selector: caTapPropTapFormat, scope: caTapScopeGlobal, element: caTapElementMain}
	if st := caTapGetPropertyData(tapID, &fmtAddr, 0, nil, &asbdSize, unsafe.Pointer(&asbd)); st != 0 || asbd.sampleRate <= 0 {
		asbd = audioStreamBasicDescription{
			sampleRate:       48000,
			formatID:         kAudioFormatLinearPCM,
			formatFlags:      caTapFormatFlagIsFloat,
			channelsPerFrame: 1,
			bitsPerChannel:   32,
		}
	}

	// Build private Aggregate Device dictionary wrapping the default output
	// (clock master) and the newly created Process Tap.
	subDev := objc.ID(clsNSMutableDictionary).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer subDev.Send(objc.RegisterName("release"))
	nsMutableDictSet(subDev, "uid", outputUID)

	subDevs := objc.ID(clsNSMutableArray).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer subDevs.Send(objc.RegisterName("release"))
	subDevs.Send(objc.RegisterName("addObject:"), subDev)

	subTap := objc.ID(clsNSMutableDictionary).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer subTap.Send(objc.RegisterName("release"))
	nsMutableDictSet(subTap, "uid", tapUUIDStr)
	nsMutableDictSet(subTap, "drift", nsBoolNew(true))

	subTaps := objc.ID(clsNSMutableArray).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer subTaps.Send(objc.RegisterName("release"))
	subTaps.Send(objc.RegisterName("addObject:"), subTap)

	aggUUID := objc.ID(clsNSUUID).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer aggUUID.Send(objc.RegisterName("release"))
	aggName := nsStringNew(appLabel + " System Audio Aggregate")
	defer aggName.Send(objc.RegisterName("release"))

	aggDesc := objc.ID(clsNSMutableDictionary).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("init"))
	defer aggDesc.Send(objc.RegisterName("release"))
	nsMutableDictSet(aggDesc, "name", aggName)
	nsMutableDictSet(aggDesc, "uid", aggUUID.Send(objc.RegisterName("UUIDString")))
	nsMutableDictSet(aggDesc, "master", outputUID)
	nsMutableDictSet(aggDesc, "private", nsBoolNew(true))
	nsMutableDictSet(aggDesc, "stacked", nsBoolNew(false))
	nsMutableDictSet(aggDesc, "tapautostart", nsBoolNew(true))
	nsMutableDictSet(aggDesc, "subdevices", subDevs)
	nsMutableDictSet(aggDesc, "taps", subTaps)

	var aggDevID uint32
	if st := caCreateAggregateDevice(uintptr(aggDesc), &aggDevID); st != 0 || aggDevID == 0 {
		caDestroyProcessTap(tapID)
		return nil, fmt.Errorf("failed to create system audio aggregate device (status %d)", st)
	}

	skipInputBufs := selectTapBufferOffset(outDevInBufs, caReadInputBufferCount(aggDevID))
	sess := &caTapSession{
		aggDevID:      aggDevID,
		tapID:         tapID,
		asbd:          asbd,
		skipInputBufs: skipInputBufs,
		framesCh:      make(chan []float32, 64),
	}

	var procID uintptr
	if st := caDeviceCreateIOProcID(aggDevID, caTapIOProc, 0, &procID); st != 0 || procID == 0 {
		caDestroyAggregateDevice(aggDevID)
		caDestroyProcessTap(tapID)
		return nil, fmt.Errorf("failed to bind system audio IO proc (status %d)", st)
	}
	sess.procID = procID

	caTapActive.Store(sess)
	if st := caDeviceStart(aggDevID, procID); st != 0 {
		sess.stopped.Store(true)
		caTapActive.CompareAndSwap(sess, nil)
		caDeviceDestroyIOProcID(aggDevID, procID)
		caDestroyAggregateDevice(aggDevID)
		caDestroyProcessTap(tapID)
		return nil, fmt.Errorf("failed to start system audio tap (check macOS System Audio Recording permission, status %d)", st)
	}

	started := newCaptureStartGate(opts.OnStarted)
	startDone := make(chan struct{})
	workerDone := make(chan struct{})
	stopCh := make(chan struct{})
	srcRate := resolveTapSampleRate(caReadNominalSampleRate(aggDevID), caReadNominalSampleRate(outputDevID), asbd.sampleRate)
	resampler := newTapResampler(srcRate)
	const outChunkTarget = recognize.TargetSampleRate / 20 // 50 ms batches at 16 kHz

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			sess.stopped.Store(true)
			started.markStopped()
			caTapActive.CompareAndSwap(sess, nil)
			caDeviceStop(aggDevID, procID)
			close(stopCh)
			<-workerDone
			caDeviceDestroyIOProcID(aggDevID, procID)
			caDestroyAggregateDevice(aggDevID)
			caDestroyProcessTap(tapID)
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
		var (
			outAccum      []int16
			lastRateCheck time.Time
		)
		for {
			select {
			case <-stopCh:
				return
			case buf := <-sess.framesCh:
				if lastRateCheck.IsZero() || time.Since(lastRateCheck) >= caTapRateRefreshInterval {
					lastRateCheck = time.Now()
					if liveRate := caReadNominalSampleRate(aggDevID); liveRate > 0 && liveRate != srcRate {
						srcRate = liveRate
						resampler.SetRate(srcRate)
					}
				}
				pcm := resampler.Push(buf)
				if len(pcm) == 0 {
					continue
				}
				outAccum = append(outAccum, pcm...)
				if len(outAccum) < outChunkTarget {
					continue
				}
				emit := make([]int16, len(outAccum))
				copy(emit, outAccum)
				outAccum = outAccum[:0]
				if !sess.stopped.Load() && opts.OnChunk != nil {
					opts.OnChunk(emit, recognize.PCMLevel(emit))
				}
			}
		}
	}()

	return stop, nil
}
