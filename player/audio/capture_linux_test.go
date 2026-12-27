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
	origLatency := capPulseLatency
	origClose := capPulseClose
	origStrerror := capPulseStrerror
	t.Cleanup(func() {
		capPulseLoader = origLoader
		capPulseOpen = origOpen
		capPulseRead = origRead
		capPulseLatency = origLatency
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
			OnStarted: func(func()) { startedCalls.Add(1) },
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
			OnStarted: func(func()) { startedCalls.Add(1) },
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
			startedCh    = make(chan struct{}, 1)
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
			OnStarted: func(cbStop func()) {
				if cbStop == nil {
					t.Error("OnStarted received nil stop")
				}
				startedCount.Add(1)
				startedCh <- struct{}{}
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
		waitFor(t, "OnStarted callback", startedCh)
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

	// Regression test for R3: 10,000 iterations verifying OnStarted(stop) ALWAYS
	// receives a non-nil stop and can synchronously invoke stop() directly inside
	// OnStarted with zero nil dereferences, zero deadlocks, zero OnChunk leaks,
	// and every native handle closed.
	t.Run("OnStarted(stop) stress 10k direct stop without nil race or deadlock", func(t *testing.T) {
		var (
			readCalls    atomic.Int64
			chunkCalls   atomic.Int64
			closedCount  atomic.Int64
			nilStopCount atomic.Int64
		)
		capPulseLoader = func() error { return nil }
		capPulseOpen = func(*byte, *byte, int32, *byte, *byte, *paSampleSpec, unsafe.Pointer, unsafe.Pointer, *int32) uintptr {
			return 0x5678
		}
		capPulseRead = func(_ uintptr, _ unsafe.Pointer, _ uintptr, _ *int32) int32 {
			readCalls.Add(1)
			return 0
		}
		capPulseClose = func(h uintptr) {
			if h == 0x5678 {
				closedCount.Add(1)
			}
		}

		const iters = 10_000
		for i := range iters {
			done := make(chan struct{})
			stop, err := StartCapture(CaptureOptions{
				Source: CaptureMic,
				OnStarted: func(cbStop func()) {
					if cbStop == nil {
						nilStopCount.Add(1)
					} else {
						cbStop()
					}
					close(done)
				},
				OnChunk: func([]int16, float32) {
					chunkCalls.Add(1)
				},
			})
			if err != nil || stop == nil {
				t.Fatalf("iter %d: StartCapture = (stop!=nil:%v, %v), want success", i, stop != nil, err)
			}
			<-done
			// Calling outer stop() too verifies idempotency with cbStop().
			stop()
		}
		if got := nilStopCount.Load(); got != 0 {
			t.Fatalf("OnStarted received nil stop %d/%d times, want 0", got, iters)
		}
		if got := closedCount.Load(); got != iters {
			t.Fatalf("closed handles = %d, want %d", got, iters)
		}
		if got := readCalls.Load(); got != 0 {
			t.Fatalf("capPulseRead called %d times after direct stop in OnStarted, want 0", got)
		}
		if got := chunkCalls.Load(); got != 0 {
			t.Fatalf("OnChunk called %d times after direct stop in OnStarted, want 0", got)
		}
	})
}

func mockTimedPulse(t *testing.T) {
	t.Helper()
	resetLinuxCaptureHooks(t)
	capPulseLoader = func() error { return nil }
	capPulseOpen = func(_, _ *byte, _ int32, _, _ *byte, _ *paSampleSpec, _, attr unsafe.Pointer, _ *int32) uintptr {
		if (*paBufferAttr)(attr).fragSize >= 1600 {
			t.Error("server still buffering an entire fingerprint chunk")
		}
		return 1
	}
	capPulseClose = func(uintptr) {}
	capPulseRead = func(uintptr, unsafe.Pointer, uintptr, *int32) int32 { return 0 }
}

// The record latency describes unconsumed audio after read, not a second
// copy of the 50 ms chunk. Invalid readings must keep the legacy fallback.
func TestPulseTimedCapture(t *testing.T) {
	mockTimedPulse(t)
	var readAt time.Time
	reads := 0
	capPulseLatency = func(uintptr, *int32) uint64 {
		reads++
		readAt = time.Now()
		if reads == 1 {
			return 32000
		}
		return ^uint64(0)
	}
	type result struct {
		chunk         CaptureChunk
		before, after time.Time
	}
	got := make(chan result, 2)
	stop, err := StartCapture(CaptureOptions{Source: CaptureMic, OnTimedChunk: func(c CaptureChunk) {
		if reads <= 2 {
			got <- result{c, readAt, time.Now()}
		} else {
			time.Sleep(time.Millisecond)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for i := range 2 {
		select {
		case r := <-got:
			if len(r.chunk.PCM) != 800 {
				t.Fatalf("got %d samples", len(r.chunk.PCM))
			}
			if i == 0 {
				if at := r.chunk.End.Add(32 * time.Millisecond); at.Before(r.before) || at.After(r.after) {
					t.Fatal("capture timestamp did not exclude server latency")
				}
			} else if !r.chunk.End.IsZero() {
				t.Fatal("invalid latency stamped PCM")
			}
		case <-time.After(time.Second):
			t.Fatal("no timed chunk")
		}
	}
}

// libpulse-simple maps negative monitor latency to zero. Such samples
// may still be queued for playback, so their presentation time is unknown.
func TestPulseMonitorClampedLatency(t *testing.T) {
	mockTimedPulse(t)
	capPulseLatency = func(uintptr, *int32) uint64 { return 0 }
	got := make(chan time.Time, 1)
	stop, err := StartCapture(CaptureOptions{Source: CaptureSystem, OnTimedChunk: func(c CaptureChunk) {
		select {
		case got <- c.End:
		default:
			time.Sleep(time.Millisecond)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case end := <-got:
		if !end.IsZero() {
			t.Fatalf("unexpected monitor timestamp %v", end)
		}
	case <-time.After(time.Second):
		t.Fatal("no timed chunk")
	}
}
