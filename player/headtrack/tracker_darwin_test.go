//go:build darwin

package headtrack

import (
	"errors"
	"runtime"
	"testing"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// TestHasMotionUsageDescriptionSurvivesAutoreleasePoolDrain reproduces the
// macOS AppKit crash where loadCoreMotion() ran inside a frame's autorelease
// pool (via Supported()) and cached an autoreleased NSMotionUsageDescription
// NSString key. Once that pool drained, calling hasMotionUsageDescription()
// (via Tracker.Start()) passed a freed NSString* to NSDictionary and crashed
// with SIGSEGV.
func TestHasMotionUsageDescriptionSurvivesAutoreleasePoolDrain(t *testing.T) {
	// NSAutoreleasePool is thread-local, so pin this goroutine to one OS thread
	// while pushing and draining pools.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
		t.Fatalf("dlopen Foundation: %v", err)
	}
	poolCls := objc.GetClass("NSAutoreleasePool")
	if poolCls == 0 {
		t.Fatal("NSAutoreleasePool class missing")
	}
	allocSel := objc.RegisterName("alloc")
	initSel := objc.RegisterName("init")
	drainSel := objc.RegisterName("drain")
	utf8Sel := objc.RegisterName("stringWithUTF8String:")

	// Create and drain an explicit autorelease pool around the first
	// loadCoreMotion() call so any autoreleased objects created during cmOnce.Do
	// are immediately released.
	pool := objc.Send[objc.ID](objc.Send[objc.ID](objc.ID(poolCls), allocSel), initSel)
	supported := Supported()
	objc.Send[uintptr](pool, drainSel)
	if !supported {
		t.Skip("CoreMotion headphone motion unsupported on this macOS version")
	}

	// Churn heap-allocated NSStrings inside another pool so any freed memory
	// left behind from the drained pool is reused.
	churnPool := objc.Send[objc.ID](objc.Send[objc.ID](objc.ID(poolCls), allocSel), initSel)
	churn := append([]byte("NSMotionUsageDescription_churn_pad"), 0)
	for range 256 {
		_ = objc.Send[objc.ID](objc.ID(clsNSString), utf8Sel, &churn[0])
	}
	objc.Send[uintptr](churnPool, drainSel)

	if motionUsageKeyNS == 0 {
		t.Fatal("motionUsageKeyNS was not initialized")
	}
	if !objc.Send[bool](motionUsageKeyNS, selIsKindOfClass, clsNSString) {
		t.Fatal("motionUsageKeyNS is not a live NSString after pool drain")
	}
	if got := objc.Send[uint64](motionUsageKeyNS, selLength); got != uint64(len("NSMotionUsageDescription")) {
		t.Fatalf("motionUsageKeyNS length = %d, want %d", got, len("NSMotionUsageDescription"))
	}

	if hasMotionUsageDescription() {
		t.Fatal("go test binary unexpectedly has NSMotionUsageDescription")
	}
	tr := New()
	defer tr.Close()
	if err := tr.Start(); !errors.Is(err, ErrMissingUsageDescription) {
		t.Fatalf("Tracker.Start() = %v, want ErrMissingUsageDescription", err)
	}
}
