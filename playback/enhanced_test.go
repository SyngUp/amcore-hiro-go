package playback

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

func TestWantsDeviceManifestAndALACSatisfiesCeiling(t *testing.T) {
	if WantsDeviceManifest("aac", 0, 0) {
		t.Fatal("AAC should never require device manifest")
	}
	if WantsDeviceManifest("ec3", 0, 0) || WantsDeviceManifest("atmos", 0, 0) || WantsDeviceManifest("binaural", 0, 0) {
		t.Fatal("Atmos/spatial should never require device manifest")
	}
	if WantsDeviceManifest("alac", 48000, 24) {
		t.Fatal("ALAC capped at 48 kHz should not require device manifest")
	}
	if !WantsDeviceManifest("alac", 0, 0) {
		t.Fatal("uncapped ALAC should want device manifest check")
	}
	if !WantsDeviceManifest("alac", 96000, 24) {
		t.Fatal("ALAC capped at 96 kHz should want device manifest check")
	}

	alac48 := []hls.AudioVariant{{URI: "u1", Audio: "audio-alac-stereo-48000-24", SampleRate: 48000, BitDepth: 24, Bandwidth: 2_000_000}}
	alac96 := append(slices.Clone(alac48), hls.AudioVariant{URI: "u2", Audio: "audio-alac-stereo-96000-24", SampleRate: 96000, BitDepth: 24, Bandwidth: 4_000_000})
	alac192 := append(slices.Clone(alac96), hls.AudioVariant{URI: "u3", Audio: "audio-alac-stereo-192000-24", SampleRate: 192000, BitDepth: 24, Bandwidth: 8_000_000})

	if !ALACSatisfiesCeiling(alac48, 48000, 24) {
		t.Fatal("48k/24 should satisfy 48k/24 ceiling")
	}
	if ALACSatisfiesCeiling(alac48, 96000, 24) {
		t.Fatal("48k/24 should NOT satisfy 96k/24 ceiling")
	}
	if !ALACSatisfiesCeiling(alac96, 96000, 24) {
		t.Fatal("96k/24 should satisfy 96k/24 ceiling")
	}
	if ALACSatisfiesCeiling(alac96, 0, 0) {
		t.Fatal("96k/24 should NOT satisfy uncapped 192k/24 ceiling")
	}
	if !ALACSatisfiesCeiling(alac192, 0, 0) {
		t.Fatal("192k/24 should satisfy uncapped ceiling")
	}
}

func makeMasterPlaylist(variants ...string) string {
	lines := []string{"#EXTM3U"}
	lines = append(lines, variants...)
	return strings.Join(lines, "\n") + "\n"
}

func makeMediaPlaylist(mapURI string, keyURIs ...string) string {
	lines := []string{"#EXTM3U", "#EXT-X-TARGETDURATION:4"}
	for _, k := range keyURIs {
		lines = append(lines, `#EXT-X-KEY:METHOD=SAMPLE-AES,URI="`+k+`",KEYFORMAT="com.apple.streamingkeydelivery"`)
	}
	lines = append(lines, `#EXT-X-MAP:URI="`+mapURI+`",BYTERANGE="1024@0"`, "#EXTINF:4.0,", mapURI, "#EXT-X-ENDLIST")
	return strings.Join(lines, "\n") + "\n"
}

func TestSelectEnhancedStreamFastPathsEscalationAndRetry(t *testing.T) {
	kC22 := "skd://itunes.apple.com/P999/s1/c22"
	kC23 := "skd://itunes.apple.com/P999/s1/c23"

	webMaster48 := makeMasterPlaylist(
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="AAC",CHANNELS="2"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=260000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"`,
		`aac.m3u8`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC 48",SAMPLE-RATE=48000,BIT-DEPTH=24`,
		`#EXT-X-STREAM-INF:BANDWIDTH=2200000,CODECS="alac",AUDIO="audio-alac-stereo-48000-24"`,
		`alac48.m3u8`,
	)
	webMaster96 := webMaster48 + strings.Join([]string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",NAME="ALAC 96",SAMPLE-RATE=96000,BIT-DEPTH=24`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4500000,CODECS="alac",AUDIO="audio-alac-stereo-96000-24"`,
		`alac96.m3u8`,
	}, "\n") + "\n"
	deviceMaster192 := webMaster96 + strings.Join([]string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-192000-24",NAME="ALAC 192",SAMPLE-RATE=192000,BIT-DEPTH=24`,
		`#EXT-X-STREAM-INF:BANDWIDTH=9000000,CODECS="alac",AUDIO="audio-alac-stereo-192000-24"`,
		`alac192.m3u8`,
	}, "\n") + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/web48/master.m3u8":
			_, _ = io.WriteString(w, webMaster48)
		case "/web96/master.m3u8":
			_, _ = io.WriteString(w, webMaster96)
		case "/device/stale.m3u8":
			http.Error(w, "expired", http.StatusGone)
		case "/device/fresh.m3u8":
			_, _ = io.WriteString(w, deviceMaster192)
		case "/web48/aac.m3u8", "/web96/aac.m3u8", "/device/aac.m3u8":
			_, _ = io.WriteString(w, makeMediaPlaylist("aac.mp4", kC22, kC23))
		case "/web48/alac48.m3u8", "/web96/alac48.m3u8", "/device/alac48.m3u8":
			_, _ = io.WriteString(w, makeMediaPlaylist("alac48.mp4", kC22, kC23))
		case "/web96/alac96.m3u8", "/device/alac96.m3u8":
			_, _ = io.WriteString(w, makeMediaPlaylist("alac96.mp4", kC22, kC23))
		case "/device/alac192.m3u8":
			_, _ = io.WriteString(w, makeMediaPlaylist("alac192.mp4", kC22, kC23))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Non-Hi-Res catalog fast path skips DeviceManifest completely and filters keys.
	var deviceCalls atomic.Int32
	sel, err := SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:        "123",
		Codec:         "alac",
		EnhancedHLS:   srv.URL + "/web48/master.m3u8",
		HiResLossless: false,
		HTTPClient:    srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			deviceCalls.Add(1)
			return srv.URL + "/device/fresh.m3u8", nil
		},
	})
	if err != nil {
		t.Fatalf("catalog fast path: %v", err)
	}
	if sel.Source != "catalog" || sel.Variant.SampleRate != 48000 || deviceCalls.Load() != 0 {
		t.Fatalf("unexpected fast path result: source=%q rate=%d deviceCalls=%d", sel.Source, sel.Variant.SampleRate, deviceCalls.Load())
	}
	if !slices.Equal(sel.Keys, []string{hls.PrefetchKey, kC23}) {
		t.Fatalf("filtered keys = %v, want [%s %s]", sel.Keys, hls.PrefetchKey, kC23)
	}

	// 2. Hi-Res catalog satisfies 96 kHz ceiling -> skips DeviceManifest!
	sel, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:        "123",
		Codec:         "alac",
		EnhancedHLS:   srv.URL + "/web96/master.m3u8",
		HiResLossless: true,
		MaxSampleRate: 96000,
		MaxBitDepth:   24,
		HTTPClient:    srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			deviceCalls.Add(1)
			return srv.URL + "/device/fresh.m3u8", nil
		},
	})
	if err != nil {
		t.Fatalf("hi-res ceiling fast path: %v", err)
	}
	if sel.Source != "catalog" || sel.Variant.SampleRate != 96000 || deviceCalls.Load() != 0 {
		t.Fatalf("unexpected hi-res fast path result: source=%q rate=%d deviceCalls=%d", sel.Source, sel.Variant.SampleRate, deviceCalls.Load())
	}

	// 3. Hi-Res uncapped where catalog only has 48 kHz -> escalates to DeviceManifest,
	//    encounters stale cached URL (410 Gone), invalidates once, and retries to fresh 192 kHz!
	var invalidated atomic.Int32
	sel, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:        "123",
		Codec:         "alac",
		EnhancedHLS:   srv.URL + "/web48/master.m3u8",
		HiResLossless: true,
		MaxSampleRate: 0,
		HTTPClient:    srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			if deviceCalls.Add(1) == 1 {
				return srv.URL + "/device/stale.m3u8", nil
			}
			return srv.URL + "/device/fresh.m3u8", nil
		},
		InvalidateDeviceManifest: func(context.Context) {
			invalidated.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("hi-res escalation + stale retry: %v", err)
	}
	if sel.Source != "device" || sel.Variant.SampleRate != 192000 || deviceCalls.Load() != 2 || invalidated.Load() != 1 {
		t.Fatalf("unexpected escalation result: source=%q rate=%d deviceCalls=%d invalidated=%d",
			sel.Source, sel.Variant.SampleRate, deviceCalls.Load(), invalidated.Load())
	}

	// 4. Catalog 404 falls back to DeviceManifest.
	deviceCalls.Store(0)
	sel, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:      "123",
		Codec:       "aac",
		EnhancedHLS: srv.URL + "/missing/master.m3u8",
		HTTPClient:  srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			deviceCalls.Add(1)
			return srv.URL + "/device/fresh.m3u8", nil
		},
	})
	if err != nil {
		t.Fatalf("catalog 404 fallback: %v", err)
	}
	if sel.Source != "device" || deviceCalls.Load() != 1 || !slices.Equal(sel.Keys, []string{hls.PrefetchKey, kC22}) {
		t.Fatalf("unexpected fallback result: source=%q calls=%d keys=%v", sel.Source, deviceCalls.Load(), sel.Keys)
	}

	// 5. CodecNotFound from device manifest does NOT trigger stale-cache invalidation.
	invalidated.Store(0)
	_, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:     "123",
		Codec:      "ec3",
		HTTPClient: srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			return srv.URL + "/device/fresh.m3u8", nil
		},
		InvalidateDeviceManifest: func(context.Context) {
			invalidated.Add(1)
		},
	})
	if !errors.Is(err, hls.ErrCodecNotFound) || invalidated.Load() != 0 {
		t.Fatalf("CodecNotFound err=%v invalidated=%d, want ErrCodecNotFound / 0", err, invalidated.Load())
	}

	// 6. Missing both EnhancedHLS and DeviceManifest returns ErrNoEnhancedHLS.
	_, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID: "123",
		Codec:  "alac",
	})
	if !errors.Is(err, ErrNoEnhancedHLS) {
		t.Fatalf("missing manifest err = %v, want ErrNoEnhancedHLS", err)
	}
}

func TestSelectEnhancedStreamWebPlaybackFallback(t *testing.T) {
	t.Parallel()
	const afsKey = "skd://itunes.apple.com/afs_1436643507_31_a_Music128/v4/50/3f/ae/id"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wp/aac.m3u8":
			_, _ = io.WriteString(w, makeMediaPlaylist("mzaf.cmhq.aac.wa.mp4", afsKey))
		case "/wp/he.m3u8":
			_, _ = io.WriteString(w, makeMediaPlaylist("mzaf.cmsl.aac.wa.mp4", afsKey))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wpVariants := []hls.AudioVariant{
		{URI: srv.URL + "/wp/aac.m3u8", Audio: "audio-stereo-192", Codecs: "mp4a.40.2", Bandwidth: 192_000, SampleRate: 44100, Channels: "2"},
		{URI: srv.URL + "/wp/he.m3u8", Audio: "audio-HE-stereo-56", Codecs: "mp4a.40.5", Bandwidth: 56_000, SampleRate: 44100, Channels: "2"},
	}

	var wpCalls atomic.Int32
	deviceNoHLS := func(context.Context) (string, error) {
		return "", fairplay.ErrNoHLSPlaylist
	}
	wpFallback := func(context.Context) ([]hls.AudioVariant, error) {
		wpCalls.Add(1)
		return wpVariants, nil
	}

	// 1. ALAC returns ErrCodecNotFound without invoking WebPlaybackFallback.
	_, err := SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:              "1436643507",
		Codec:               "alac",
		HTTPClient:          srv.Client(),
		DeviceManifest:      deviceNoHLS,
		WebPlaybackFallback: wpFallback,
	})
	if !errors.Is(err, hls.ErrCodecNotFound) || wpCalls.Load() != 0 {
		t.Fatalf("alac on legacy track: err=%v wpCalls=%d, want ErrCodecNotFound / 0", err, wpCalls.Load())
	}

	// 2. AAC falls back to WebPlayback, strips PrefetchKey so descIndex 1 uses afsKey.
	sel, err := SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:              "1436643507",
		Codec:               "aac",
		HTTPClient:          srv.Client(),
		DeviceManifest:      deviceNoHLS,
		WebPlaybackFallback: wpFallback,
	})
	if err != nil {
		t.Fatalf("aac webplayback fallback: %v", err)
	}
	if sel.Source != "webplayback" || sel.Variant.Audio != "audio-stereo-192" || !strings.HasSuffix(sel.MediaURI, "mzaf.cmhq.aac.wa.mp4") {
		t.Fatalf("unexpected webplayback selection: %+v", sel)
	}
	if !slices.Equal(sel.Keys, []string{afsKey}) {
		t.Fatalf("webplayback keys = %v, want [%s] (no PrefetchKey)", sel.Keys, afsKey)
	}

	// 3. HE-AAC selects 34:cbcp64 variant.
	selHE, err := SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:              "1436643507",
		Codec:               "he",
		HTTPClient:          srv.Client(),
		DeviceManifest:      deviceNoHLS,
		WebPlaybackFallback: wpFallback,
	})
	if err != nil {
		t.Fatalf("he webplayback fallback: %v", err)
	}
	if selHE.Source != "webplayback" || selHE.Variant.Audio != "audio-HE-stereo-56" || !slices.Equal(selHE.Keys, []string{afsKey}) {
		t.Fatalf("unexpected he webplayback selection: %+v", selHE)
	}

	// 4. Without WebPlaybackFallback, ErrNoHLSPlaylist maps to ErrNoEnhancedHLS.
	_, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:         "1436643507",
		Codec:          "aac",
		HTTPClient:     srv.Client(),
		DeviceManifest: deviceNoHLS,
	})
	if !errors.Is(err, ErrNoEnhancedHLS) {
		t.Fatalf("without WebPlaybackFallback err = %v, want ErrNoEnhancedHLS", err)
	}
}

func TestSelectEnhancedStreamWebPlaybackGuardsAndRefresh(t *testing.T) {
	t.Parallel()
	const afsKey = "skd://itunes.apple.com/afs_1436643507_31"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nokey.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.0,\nseg0.m4s\n"))
		case "/expired.m3u8":
			w.WriteHeader(http.StatusForbidden)
		case "/wp.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n" +
				"#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"" + afsKey + "\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n" +
				"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.0,\nseg0.m4s\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. WebPlayback playlist without real FairPlay key must fail instead of falling back to PrefetchKey.
	_, err := SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:     "1436643507",
		Codec:      "aac",
		HTTPClient: srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			return "", fairplay.ErrNoHLSPlaylist
		},
		WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) {
			return []hls.AudioVariant{{Audio: "audio-stereo-192", URI: srv.URL + "/nokey.m3u8"}}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "missing FairPlay content key") {
		t.Fatalf("expected missing FairPlay content key error, got %v", err)
	}

	// 2. Refreshing an expired device manifest that now returns ErrNoHLSPlaylist falls back to WebPlayback.
	var deviceCalls atomic.Int32
	sel, err := SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:     "1436643507",
		Codec:      "aac",
		HTTPClient: srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			if deviceCalls.Add(1) == 1 {
				return srv.URL + "/expired.m3u8", nil
			}
			return "", fairplay.ErrNoHLSPlaylist
		},
		InvalidateDeviceManifest: func(context.Context) {},
		WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) {
			return []hls.AudioVariant{{Audio: "audio-stereo-192", URI: srv.URL + "/wp.m3u8"}}, nil
		},
	})
	if err != nil {
		t.Fatalf("refresh->webplayback fallback err = %v", err)
	}
	if sel.Source != "webplayback" || !slices.Equal(sel.Keys, []string{afsKey}) {
		t.Fatalf("unexpected selection: %+v", sel)
	}

	// 3. Refresh error is surfaced rather than swallowed behind the old 403.
	refreshErr := errors.New("session expired")
	deviceCalls.Store(0)
	_, err = SelectEnhancedStream(context.Background(), EnhancedSelectOptions{
		SongID:     "1436643507",
		Codec:      "aac",
		HTTPClient: srv.Client(),
		DeviceManifest: func(context.Context) (string, error) {
			if deviceCalls.Add(1) == 1 {
				return srv.URL + "/expired.m3u8", nil
			}
			return "", refreshErr
		},
		InvalidateDeviceManifest: func(context.Context) {},
	})
	if !errors.Is(err, refreshErr) {
		t.Fatalf("refresh err = %v, want %v", err, refreshErr)
	}
}
