package fairplay

import (
	"errors"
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

func TestDispatchPlaylistURLRejectsLegacyM4PAssets(t *testing.T) {
	t.Parallel()
	legacyM4PDoc := map[string]any{
		"songList": []any{
			map[string]any{
				"songId": "1436643507",
				"assets": []any{
					map[string]any{
						"flavor": "HQ",
						"URL":    "https://streamingaudio.itunes.apple.com/itunes-assets/Music118/v4/3d/f5/7c/mzaf_6892543655868673103.plus.aac.a.m4p?token=abc",
					},
				},
			},
		},
	}
	u, err := DispatchPlaylistURL(legacyM4PDoc)
	if !errors.Is(err, ErrNoHLSPlaylist) || u != "" {
		t.Fatalf("DispatchPlaylistURL(legacy .m4p) = (%q, %v), want empty URL and ErrNoHLSPlaylist", u, err)
	}

	assetM3U8Doc := map[string]any{
		"songList": []any{
			map[string]any{
				"assets": []any{
					map[string]any{"URL": "https://cdn.example/track.m4p"},
					map[string]any{"URL": "https://cdn.example/master.m3u8?sig=1"},
				},
			},
		},
	}
	u, err = DispatchPlaylistURL(assetM3U8Doc)
	if err != nil || u != "https://cdn.example/master.m3u8?sig=1" {
		t.Fatalf("DispatchPlaylistURL(asset .m3u8) = (%q, %v), want master.m3u8", u, err)
	}
}
