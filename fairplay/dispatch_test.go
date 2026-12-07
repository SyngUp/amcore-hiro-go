package fairplay

import (
	"strings"
	"testing"
)

func TestIsAMDClockRetryable(t *testing.T) {
	t.Parallel()
	retryable := map[string]any{
		"m-allowed":       false,
		"customerMessage": "AMD-Action:subPlaybackDispatch:SM",
	}
	if !IsAMDClockRetryable(retryable) {
		t.Fatal("expected AMD-Action:subPlaybackDispatch:SM with m-allowed=false to be retryable")
	}
	if IsAMDClockRetryable(map[string]any{
		"m-allowed":       false,
		"failureType":     "5113",
		"customerMessage": "AMD-Action:subPlaybackDispatch:SM",
	}) {
		t.Fatal("expected non-empty failureType not to be treated as clock-retryable")
	}
	if IsAMDClockRetryable(map[string]any{
		"m-allowed":       true,
		"customerMessage": "AMD-Action:subPlaybackDispatch:SM",
	}) {
		t.Fatal("expected m-allowed=true not to be clock-retryable")
	}
	if IsAMDClockRetryable(map[string]any{
		"m-allowed":       false,
		"customerMessage": "AMD-Action:subPlaybackDispatch:SM",
		"songList":        []any{map[string]any{"hls-playlist-url": "https://example/master.m3u8"}},
	}) {
		t.Fatal("expected document with songList not to be clock-retryable")
	}
}

func TestFormatDispatchFailure(t *testing.T) {
	t.Parallel()
	msg := FormatDispatchFailure(map[string]any{
		"m-allowed":       false,
		"customerMessage": "AMD-Action:subPlaybackDispatch:SM",
	}, "no url")
	for _, want := range []string{"m-allowed=false", "customerMessage=AMD-Action:subPlaybackDispatch:SM", "clock synchronization"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("FormatDispatchFailure = %q, missing %q", msg, want)
		}
	}

	msg5113 := FormatDispatchFailure(map[string]any{
		"failureType": "5113",
		"dialog": map[string]any{
			"message":     "Subscription Required",
			"explanation": "Join Apple Music to listen.",
		},
	}, "no url")
	for _, want := range []string{"failureType=5113", "dialog=Subscription Required — Join Apple Music to listen.", "active subscription"} {
		if !strings.Contains(msg5113, want) {
			t.Fatalf("FormatDispatchFailure(5113) = %q, missing %q", msg5113, want)
		}
	}

	if got := FormatDispatchFailure(map[string]any{"status": 0}, "fallback msg"); got != "fallback msg" {
		t.Fatalf("FormatDispatchFailure(status=0) = %q, want fallback msg", got)
	}
}
