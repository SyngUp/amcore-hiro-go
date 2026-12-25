package audio

import (
	"sync"
	"testing"
)

func TestBrowserAudioSessionPlaybackAndCaptureLifecycle(t *testing.T) {
	t.Parallel()

	var s browserAudioSession
	cur := "auto"
	apply := func(fn func(string) string) string {
		next := fn(cur)
		if next != "" {
			cur = next
		}
		return next
	}

	// Playback locks session into "playback" (bypassing iOS silent switch).
	if got := apply(s.requestPlayback); got != "playback" {
		t.Fatalf("requestPlayback from auto = %q, want playback", got)
	}
	if got := apply(s.requestPlayback); got != "" {
		t.Fatalf("redundant requestPlayback = %q, want empty", got)
	}

	// Starting mic capture must switch away from "playback" to "play-and-record".
	if got := apply(s.beginCapture); got != "play-and-record" || cur != "play-and-record" {
		t.Fatalf("beginCapture from playback = %q (cur=%q), want play-and-record", got, cur)
	}

	// Playback recovery hooks during active capture must not clobber the capture category.
	if got := apply(s.requestPlayback); got != "" || cur != "play-and-record" {
		t.Fatalf("requestPlayback during capture = %q (cur=%q), want no change", got, cur)
	}

	// Ending capture restores "playback" for subsequent music playback.
	if got := apply(s.endCapture); got != "playback" || cur != "playback" {
		t.Fatalf("endCapture with playback owner = %q (cur=%q), want playback", got, cur)
	}

	// Closing browser output yields "playback" back to "auto".
	if got := apply(s.releasePlayback); got != "auto" || cur != "auto" {
		t.Fatalf("releasePlayback = %q (cur=%q), want auto", got, cur)
	}
}

func TestBrowserAudioSessionCaptureWithoutPlaybackLeavesAuto(t *testing.T) {
	t.Parallel()

	var s browserAudioSession
	if got := s.beginCapture("auto"); got != "" {
		t.Fatalf("beginCapture from auto = %q, want empty", got)
	}
	if got := s.endCapture("auto"); got != "" {
		t.Fatalf("endCapture from auto = %q, want empty", got)
	}
}

func TestBrowserAudioSessionOverlappingCapturesAndCloseDuringCapture(t *testing.T) {
	t.Parallel()

	var s browserAudioSession
	cur := "auto"
	apply := func(fn func(string) string) string {
		next := fn(cur)
		if next != "" {
			cur = next
		}
		return next
	}

	apply(s.requestPlayback)
	if got := apply(s.beginCapture); got != "play-and-record" {
		t.Fatalf("first beginCapture = %q, want play-and-record", got)
	}
	if got := apply(s.beginCapture); got != "" {
		t.Fatalf("second overlapping beginCapture = %q, want empty", got)
	}

	// Releasing playback while capture is active must not clobber capture, and
	// finishing only the first capture must keep the second capture active.
	if got := apply(s.releasePlayback); got != "" || cur != "play-and-record" {
		t.Fatalf("releasePlayback during capture = %q (cur=%q), want no change", got, cur)
	}
	if got := apply(s.endCapture); got != "" || cur != "play-and-record" {
		t.Fatalf("first endCapture = %q (cur=%q), want no change", got, cur)
	}

	// Once the final capture ends after playback was released, return to "auto".
	if got := apply(s.endCapture); got != "auto" || cur != "auto" {
		t.Fatalf("final endCapture after releasePlayback = %q (cur=%q), want auto", got, cur)
	}
}

func TestBrowserAudioSessionPlaybackRequestedMidCaptureRestoresOnEnd(t *testing.T) {
	t.Parallel()

	var s browserAudioSession
	if got := s.beginCapture("auto"); got != "" {
		t.Fatalf("beginCapture = %q, want empty", got)
	}
	if got := s.requestPlayback("auto"); got != "" {
		t.Fatalf("requestPlayback during capture = %q, want empty", got)
	}
	if got := s.endCapture("auto"); got != "playback" {
		t.Fatalf("endCapture after mid-capture playback request = %q, want playback", got)
	}
}

func TestBrowserAudioSessionIncompatibleExternalCategoryRestored(t *testing.T) {
	t.Parallel()

	for _, cat := range []string{"ambient", "transient", "transient-solo"} {
		t.Run(cat, func(t *testing.T) {
			t.Parallel()
			var s browserAudioSession
			if got := s.beginCapture(cat); got != "play-and-record" {
				t.Fatalf("beginCapture(%q) = %q, want play-and-record", cat, got)
			}
			if got := s.endCapture("play-and-record"); got != cat {
				t.Fatalf("endCapture after %q = %q, want %q", cat, got, cat)
			}
		})
	}
}

func TestBrowserAudioSessionRestorePlaybackIfIdle(t *testing.T) {
	t.Parallel()

	var s browserAudioSession
	if got := s.restorePlaybackIfIdle("auto"); got != "" {
		t.Fatalf("without playback owner = %q, want empty", got)
	}
	s.requestPlayback("auto")
	s.beginCapture("playback")
	if got := s.restorePlaybackIfIdle("play-and-record"); got != "" {
		t.Fatalf("while capture active = %q, want empty", got)
	}
	s.endCapture("play-and-record")
	if got := s.restorePlaybackIfIdle("play-and-record"); got != "playback" {
		t.Fatalf("idle with playback owner = %q, want playback", got)
	}
}

func TestBrowserAudioSessionConcurrentSafety(t *testing.T) {
	t.Parallel()

	var s browserAudioSession
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				s.requestPlayback("auto")
				s.beginCapture("playback")
				s.restorePlaybackIfIdle("play-and-record")
				s.endCapture("play-and-record")
				s.releasePlayback("playback")
			}
		}()
	}
	wg.Wait()
}
