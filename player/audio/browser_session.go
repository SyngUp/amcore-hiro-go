package audio

import "sync"

// browserAudioSession coordinates navigator.audioSession.type transitions
// between Web Audio playback ("playback") and microphone capture
// ("play-and-record") on WebKit/Safari.
//
// Setting navigator.audioSession.type = "playback" lets iOS Safari bypass the
// hardware silent switch and keep background/Lock Screen playback alive, but
// WebKit rejects navigator.mediaDevices.getUserMedia with
// "InvalidStateError: AudioSession category is not compatible..." while the
// session remains in a playback-only category.
type browserAudioSession struct {
	mu             sync.Mutex
	wantPlayback   bool
	activeCaptures int
	restoreType    string
}

func audioSessionCaptureCompatible(sessionType string) bool {
	switch sessionType {
	case "", "auto", "play-and-record":
		return true
	default:
		return false
	}
}

// requestPlayback declares that the browser player wants "playback" routing.
// It returns the target navigator.audioSession.type to apply, or "" if no
// change should be made right now (for example while microphone capture is
// active or the session is already "playback").
func (s *browserAudioSession) requestPlayback(currentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wantPlayback = true
	if s.activeCaptures > 0 || currentType == "playback" {
		return ""
	}
	return "playback"
}

// releasePlayback clears playback ownership when CloseBrowser tears down the
// page's playback AudioContext. It returns "auto" when the session was held in
// "playback" and no capture is active.
func (s *browserAudioSession) releasePlayback(currentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	wasPlayback := s.wantPlayback
	s.wantPlayback = false
	if s.activeCaptures > 0 {
		if s.restoreType == "playback" {
			s.restoreType = "auto"
		}
		return ""
	}
	if wasPlayback && currentType == "playback" {
		return "auto"
	}
	return ""
}

// beginCapture acquires a capture lease before getUserMedia. If the current
// session type is incompatible with audio capture (such as "playback"), it
// remembers what to restore on endCapture and returns "play-and-record".
func (s *browserAudioSession) beginCapture(currentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := s.activeCaptures == 0
	s.activeCaptures++
	if first {
		s.restoreType = ""
	}
	if !audioSessionCaptureCompatible(currentType) {
		if s.restoreType == "" {
			s.restoreType = currentType
		}
		return "play-and-record"
	}
	return ""
}

// endCapture releases a capture lease after captured tracks have been stopped
// and the capture AudioContext closed. When the last capture ends, it returns
// the session type to restore (preferring "playback" when playback owns the
// page session), or "" if no change is needed.
func (s *browserAudioSession) endCapture(currentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeCaptures <= 0 {
		return ""
	}
	s.activeCaptures--
	if s.activeCaptures > 0 {
		return ""
	}
	restore := s.restoreType
	s.restoreType = ""
	if s.wantPlayback {
		if currentType == "playback" {
			return ""
		}
		return "playback"
	}
	if restore != "" && restore != currentType {
		return restore
	}
	return ""
}

// restorePlaybackIfIdle re-applies "playback" when playback owns the session
// and no capture is active (for example after stopping late-resolved tracks
// from a canceled getUserMedia request).
func (s *browserAudioSession) restorePlaybackIfIdle(currentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.wantPlayback || s.activeCaptures > 0 || currentType == "playback" {
		return ""
	}
	return "playback"
}
