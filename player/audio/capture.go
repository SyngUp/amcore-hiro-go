package audio

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// CaptureSource selects the live audio input source.
type CaptureSource int

const (
	// CaptureMic captures from the default microphone input device.
	CaptureMic CaptureSource = iota
	// CaptureSystem captures system loopback audio (or browser tab audio on
	// browsers where full-system loopback is unavailable).
	CaptureSystem
)

// CaptureChunk contains 16 kHz mono PCM and its normalized level. End is
// the capture time just past the last sample, or zero if the input has
// no device timestamp. It excludes callback and dispatch delays.
type CaptureChunk struct {
	PCM   []int16
	Level float32
	End   time.Time
}

// CaptureOptions configures live 16 kHz mono signed 16-bit PCM audio capture.
type CaptureOptions struct {
	// Source selects microphone or system/tab loopback capture.
	Source CaptureSource
	// AppName identifies the application in OS audio mixers (such as PulseAudio
	// or macOS Core Audio). Defaults to "amcore" when empty.
	AppName string
	// OnStarted is invoked at most once when capture has genuinely acquired its
	// input stream and is actively recording, before any OnChunk, OnTimedChunk
	// or OnError callback. It receives the same idempotent stop function
	// returned by StartCapture. OnStarted may run concurrently with StartCapture
	// returning, so callers that want to stop capture from inside OnStarted
	// should invoke the provided stop parameter directly (or synchronize with
	// their own lock). On js/wasm it fires asynchronously only after
	// getDisplayMedia/getUserMedia resolves, AudioContext reaches "running",
	// and either the Web Audio pipeline is connected or the microphone
	// reader has assembled its first timed chunk. It is never called on
	// startup failure, permission denial, or if stop() was called before
	// startup completed.
	OnStarted func(stop func())
	// OnChunk receives 16 kHz mono signed 16-bit PCM chunks together with a
	// normalized visual loudness level in [0, 1].
	OnChunk func(pcm []int16, level float32)
	// OnTimedChunk replaces OnChunk when set. Check End.IsZero
	// before using sample time. Some devices report only an estimate.
	OnTimedChunk func(CaptureChunk)
	// OnError receives asynchronous stream errors (such as device disconnect,
	// permission denial, or user-stopped browser audio sharing).
	OnError func(err error)
}

// captureStartGate ensures CaptureOptions.OnStarted is invoked at most once
// and never after the capture session has been stopped.
type captureStartGate struct {
	mu      sync.Mutex
	stopped bool
	started bool
	fn      func(func())
}

func newCaptureStartGate(fn func(func())) *captureStartGate {
	return &captureStartGate{fn: fn}
}

func (g *captureStartGate) markStopped() {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
}

func (g *captureStartGate) fire(stop func()) bool {
	g.mu.Lock()
	if g.stopped || g.started {
		g.mu.Unlock()
		return false
	}
	g.started = true
	fn := g.fn
	g.mu.Unlock()
	if fn != nil {
		fn(stop)
	}
	return true
}

func (o CaptureOptions) appName() string {
	if s := strings.TrimSpace(o.AppName); s != "" {
		return s
	}
	return "amcore"
}

// ErrCaptureUnsupported reports that live audio capture is unavailable on the
// current OS/architecture target.
var ErrCaptureUnsupported = errors.New("audio: live capture is not supported on this platform")

// CanCaptureSystemAudio reports whether system (or browser tab) audio loopback
// capture is supported on the current platform/OS version without prompting
// for OS permissions.
func CanCaptureSystemAudio() bool {
	return canCaptureSystemAudio()
}

// SystemAudioIsTabOnly reports whether browser system audio capture primarily
// targets a browser tab (macOS/Linux Chromium) rather than whole-OS audio.
func SystemAudioIsTabOnly() bool {
	return systemAudioIsTabOnly()
}

// StartCapture begins live 16 kHz mono signed 16-bit PCM capture and returns an
// idempotent stop function that immediately releases the underlying input
// device or browser media tracks.
func StartCapture(opts CaptureOptions) (stop func(), err error) {
	if cb := opts.OnTimedChunk; cb != nil {
		opts.OnChunk = func(pcm []int16, level float32) {
			cb(CaptureChunk{PCM: pcm, Level: level})
		}
	}
	return startCapture(opts)
}
