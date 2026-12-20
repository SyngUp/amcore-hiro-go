//go:build darwin

package headtrack

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	cmOnce  sync.Once
	cmErr   error
	cmClass objc.Class

	selAlloc            objc.SEL
	selInit             objc.SEL
	selRelease          objc.SEL
	selAuthStatus       objc.SEL
	selIsAvailable      objc.SEL
	selStartUpdates     objc.SEL
	selStopUpdates      objc.SEL
	selSetMaxConcurrent objc.SEL
	selTimestamp        objc.SEL
	selSensorLocation   objc.SEL
	selAttitude         objc.SEL
	selQuaternion       objc.SEL
	selLocalizedDesc    objc.SEL
	selUTF8String       objc.SEL
	selMainBundle       objc.SEL
	selInfoDict         objc.SEL
	selObjectForKey     objc.SEL
	selInitWithUTF8     objc.SEL
	selIsKindOfClass    objc.SEL
	selLength           objc.SEL
	clsNSOperationQueue objc.Class
	clsNSBundle         objc.Class
	clsNSString         objc.Class
	motionUsageKeyNS    objc.ID
)

func loadCoreMotion() error {
	cmOnce.Do(func() {
		if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
			cmErr = err
			return
		}
		if _, err := purego.Dlopen("/System/Library/Frameworks/CoreMotion.framework/CoreMotion", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
			cmErr = err
			return
		}
		cmClass = objc.GetClass("CMHeadphoneMotionManager")
		if cmClass == 0 {
			cmErr = ErrUnsupported
			return
		}
		clsNSOperationQueue = objc.GetClass("NSOperationQueue")
		clsNSBundle = objc.GetClass("NSBundle")
		clsNSString = objc.GetClass("NSString")

		selAlloc = objc.RegisterName("alloc")
		selInit = objc.RegisterName("init")
		selRelease = objc.RegisterName("release")
		selAuthStatus = objc.RegisterName("authorizationStatus")
		selIsAvailable = objc.RegisterName("isDeviceMotionAvailable")
		selStartUpdates = objc.RegisterName("startDeviceMotionUpdatesToQueue:withHandler:")
		selStopUpdates = objc.RegisterName("stopDeviceMotionUpdates")
		selSetMaxConcurrent = objc.RegisterName("setMaxConcurrentOperationCount:")
		selTimestamp = objc.RegisterName("timestamp")
		selSensorLocation = objc.RegisterName("sensorLocation")
		selAttitude = objc.RegisterName("attitude")
		selQuaternion = objc.RegisterName("quaternion")
		selLocalizedDesc = objc.RegisterName("localizedDescription")
		selUTF8String = objc.RegisterName("UTF8String")
		selMainBundle = objc.RegisterName("mainBundle")
		selInfoDict = objc.RegisterName("infoDictionary")
		selObjectForKey = objc.RegisterName("objectForKey:")
		selInitWithUTF8 = objc.RegisterName("initWithUTF8String:")
		selIsKindOfClass = objc.RegisterName("isKindOfClass:")
		selLength = objc.RegisterName("length")

		// Allocate an owned (+1) NSString instead of autoreleased
		// +[NSString stringWithUTF8String:]. loadCoreMotion commonly runs
		// inside AppKit's per-frame autorelease pool (e.g. via Supported());
		// an autoreleased key would be freed when that pool drains and later
		// SIGSEGV inside hasMotionUsageDescription().
		key := append([]byte("NSMotionUsageDescription"), 0)
		if alloc := objc.Send[objc.ID](objc.ID(clsNSString), selAlloc); alloc != 0 {
			motionUsageKeyNS = objc.Send[objc.ID](alloc, selInitWithUTF8, &key[0])
		}
	})
	return cmErr
}

func hasMotionUsageDescription() bool {
	if loadCoreMotion() != nil || clsNSBundle == 0 || clsNSString == 0 || motionUsageKeyNS == 0 {
		return false
	}
	bundle := objc.Send[objc.ID](objc.ID(clsNSBundle), selMainBundle)
	if bundle == 0 {
		return false
	}
	dict := objc.Send[objc.ID](bundle, selInfoDict)
	if dict == 0 {
		return false
	}
	val := objc.Send[objc.ID](dict, selObjectForKey, motionUsageKeyNS)
	if val == 0 || !objc.Send[bool](val, selIsKindOfClass, clsNSString) {
		return false
	}
	return objc.Send[uint64](val, selLength) > 0
}

func platformSupported() bool {
	return loadCoreMotion() == nil
}

func platformAuthStatus() AuthStatus {
	if loadCoreMotion() != nil {
		return AuthUnsupported
	}
	switch objc.Send[int64](objc.ID(cmClass), selAuthStatus) {
	case 0:
		return AuthNotDetermined
	case 1:
		return AuthRestricted
	case 2:
		return AuthDenied
	case 3:
		return AuthAuthorized
	default:
		return AuthUnsupported
	}
}

func platformAvailable() bool {
	if loadCoreMotion() != nil {
		return false
	}
	mgr := objc.Send[objc.ID](objc.Send[objc.ID](objc.ID(cmClass), selAlloc), selInit)
	if mgr == 0 {
		return false
	}
	defer objc.Send[uintptr](mgr, selRelease)
	return objc.Send[bool](mgr, selIsAvailable)
}

type nativeTracker struct {
	mgr     objc.ID
	queue   objc.ID
	block   objc.Block
	stopped atomic.Bool
	once    sync.Once
}

func startNativeTracker(
	onSample func(Quaternion, SensorLocation, time.Time),
	onErr func(error),
) (*nativeTracker, error) {
	if err := loadCoreMotion(); err != nil {
		return nil, ErrUnsupported
	}
	if !hasMotionUsageDescription() {
		return nil, ErrMissingUsageDescription
	}
	mgr := objc.Send[objc.ID](objc.Send[objc.ID](objc.ID(cmClass), selAlloc), selInit)
	if mgr == 0 {
		return nil, ErrUnsupported
	}
	if !objc.Send[bool](mgr, selIsAvailable) {
		objc.Send[uintptr](mgr, selRelease)
		return nil, ErrUnavailable
	}
	queue := objc.Send[objc.ID](objc.Send[objc.ID](objc.ID(clsNSOperationQueue), selAlloc), selInit)
	if queue == 0 {
		objc.Send[uintptr](mgr, selRelease)
		return nil, ErrUnsupported
	}
	// Serialize handler invocations so CoreMotion timestamps arrive strictly
	// monotonically even under high Bluetooth delivery jitter.
	objc.Send[uintptr](queue, selSetMaxConcurrent, int64(1))

	nt := &nativeTracker{mgr: mgr, queue: queue}
	var baseTS float64
	var baseTime time.Time

	nt.block = objc.NewBlock(func(_ objc.Block, motion, nsErr objc.ID) {
		if nt.stopped.Load() {
			return
		}
		if nsErr != 0 {
			if onErr != nil {
				onErr(fmt.Errorf("headtrack: CoreMotion: %s", nsErrorString(nsErr)))
			}
			return
		}
		if motion == 0 {
			return
		}
		att := objc.Send[objc.ID](motion, selAttitude)
		if att == 0 {
			return
		}
		q := objc.Send[Quaternion](att, selQuaternion)
		ts := objc.Send[float64](motion, selTimestamp)
		now := time.Now()
		sampleAt := now
		if ts > 0 {
			if baseTime.IsZero() {
				baseTS = ts
				baseTime = now
			} else if d := ts - baseTS; d >= 0 && d < 3600*24 {
				sampleAt = baseTime.Add(time.Duration(d * float64(time.Second)))
			}
		}
		loc := SensorUnknown
		switch objc.Send[int64](motion, selSensorLocation) {
		case 1:
			loc = SensorLeft
		case 2:
			loc = SensorRight
		}
		onSample(q, loc, sampleAt)
	})

	objc.Send[uintptr](mgr, selStartUpdates, queue, nt.block)
	return nt, nil
}

func (n *nativeTracker) stop() {
	n.once.Do(func() {
		n.stopped.Store(true)
		if n.mgr != 0 {
			objc.Send[uintptr](n.mgr, selStopUpdates)
			objc.Send[uintptr](n.mgr, selRelease)
			n.mgr = 0
		}
		if n.queue != 0 {
			objc.Send[uintptr](n.queue, selRelease)
			n.queue = 0
		}
		if n.block != 0 {
			n.block.Release()
			n.block = 0
		}
	})
}

func nsErrorString(nsErr objc.ID) string {
	desc := objc.Send[objc.ID](nsErr, selLocalizedDesc)
	if desc == 0 {
		return "unknown error"
	}
	cstr := objc.Send[*byte](desc, selUTF8String)
	if cstr == nil {
		return "unknown error"
	}
	var buf []byte
	for i := 0; i < 512; i++ {
		b := *(*byte)(unsafe.Add(unsafe.Pointer(cstr), i))
		if b == 0 {
			break
		}
		buf = append(buf, b)
	}
	return string(buf)
}
