//go:build linux && (amd64 || arm64)

package audio

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func resetLinuxCaptureHooks(t *testing.T) {
	t.Helper()
	origLoader := capPulseLoader
	origOpen := capPulseOpen
	origRead := capPulseRead
	origClose := capPulseClose
	origStrerror := capPulseStrerror
	t.Cleanup(func() {
		capPulseLoader = origLoader
		capPulseOpen = origOpen
		capPulseRead = origRead
		capPulseClose = origClose
		capPulseStrerror = origStrerror
	})
}

func TestLinuxStartCaptureOnStartedOrderingAndErrorSuppression(t *testing.T) {
	resetLinuxCaptureHooks(t)

	t.Run("open failure never invokes OnStarted", func(t *testing.T) {
		capPulseLoader = func() error { return nil }
		capPulseOpen = func(*byte, *byte, int32, *byte, *byte, *paSampleSpec, unsafe.Pointer, unsafe.Pointer, *int32) uintptr {
			return 0
		}
		capPulseStrerror = func(int32) string { return "Connection refused" }

		var startedCalls atomic.Int32
		stop, err := StartCapture(CaptureOptions{
			Source:    CaptureMic,
			OnStarted: func() { startedCalls.Add(1) },
		})
		if err == nil || stop != nil {
			t.Fatalf("StartCapture = (stop!=nil:%v, %v), want nil stop and error", stop != nil, err)
		}
		if got := startedCalls.Load(); got != 0 {
			t.Fatalf("OnStarted called %d times on open failure, want 0", got)
		}
	})

	t.Run("loader failure never invokes OnStarted", func(t *testing.T) {
		capPulseLoader = func() error { return errors.New("libpulse missing") }
		var startedCalls atomic.Int32
		stop, err := StartCapture(CaptureOptions{
			Source:    CaptureSystem,
			OnStarted: func() { startedCalls.Add(1) },
		})
		if err == nil || stop != nil {
			t.Fatalf("StartCapture = (stop!=nil:%v, %v), want nil stop and error", stop != nil, err)
		}
		if got := startedCalls.Load(); got != 0 {
			t.Fatalf("OnStarted called %d times on loader failure, want 0", got)
		}
	})

	t.Run("success invokes OnStarted once strictly before first OnChunk", func(t *testing.T) {
		var (
			startedCount atomic.Int32
			chunkBefore  atomic.Bool
			closedHandle atomic.Bool
			firstChunk   = make(chan struct{}, 1)
			readCount    atomic.Int32
		)
		capPulseLoader = func() error { return nil }
		capPulseOpen = func(*byte, *byte, int32, *byte, *byte, *paSampleSpec, unsafe.Pointer, unsafe.Pointer, *int32) uintptr {
			return 0x1234
		}
		capPulseRead = func(_ uintptr, data unsafe.Pointer, n uintptr, _ *int32) int32 {
			if readCount.Add(1) > 1 {
				time.Sleep(5 * time.Millisecond)
			}
			buf := unsafe.Slice((*byte)(data), int(n))
			for i := range buf {
				buf[i] = 0
			}
			return 0
		}
		capPulseClose = func(h uintptr) {
			if h == 0x1234 {
				closedHandle.Store(true)
			}
		}

		stop, err := StartCapture(CaptureOptions{
			Source: CaptureSystem,
			OnStarted: func() {
				startedCount.Add(1)
			},
			OnChunk: func(pcm []int16, _ float32) {
				if startedCount.Load() != 1 {
					chunkBefore.Store(true)
				}
				if len(pcm) > 0 {
					select {
					case firstChunk <- struct{}{}:
					default:
					}
				}
			},
		})
		if err != nil || stop == nil {
			t.Fatalf("StartCapture = (stop!=nil:%v, %v), want success", stop != nil, err)
		}
		if got := startedCount.Load(); got != 1 {
			t.Fatalf("OnStarted count immediately after StartCapture = %d, want 1", got)
		}
		waitFor(t, "first audio chunk", firstChunk)
		stop()
		stop() // idempotent
		if chunkBefore.Load() {
			t.Fatal("OnChunk fired before OnStarted completed")
		}
		if got := startedCount.Load(); got != 1 {
			t.Fatalf("OnStarted final count = %d, want 1", got)
		}
		if !closedHandle.Load() {
			t.Fatal("capture handle was not closed on stop()")
		}
	})
}
