//go:build !js && !darwin && !(linux && (amd64 || arm64)) && !(windows && (amd64 || arm64))

package audio

func canCaptureSystemAudio() bool { return false }

func systemAudioIsTabOnly() bool { return false }

func startCapture(CaptureOptions) (func(), error) {
	return nil, ErrCaptureUnsupported
}
