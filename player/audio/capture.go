package audio

import (
	"errors"
	"strings"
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

// CaptureOptions configures live 16 kHz mono signed 16-bit PCM audio capture.
type CaptureOptions struct {
	// Source selects microphone or system/tab loopback capture.
	Source CaptureSource
	// AppName identifies the application in OS audio mixers (such as PulseAudio
	// or macOS Core Audio). Defaults to "amcore" when empty.
	AppName string
	// OnChunk receives 16 kHz mono signed 16-bit PCM chunks together with a
	// normalized visual loudness level in [0, 1].
	OnChunk func(pcm []int16, level float32)
	// OnError receives asynchronous stream errors (such as device disconnect,
	// permission denial, or user-stopped browser audio sharing).
	OnError func(err error)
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
	return startCapture(opts)
}
