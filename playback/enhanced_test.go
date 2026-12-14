package playback

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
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

func TestResolveEnhancedVariantsInventory(t *testing.T) {
	t.Parallel()
	const catalog = "https://cdn.example/catalog.m3u8"
	const device = "https://cdn.example/device.m3u8"
	master := makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "48.m3u8")
	hiRes := makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-96000-24"`, "96.m3u8")
	for _, tc := range []struct {
		name, deviceURL, wantSource string
		cap, wantRate, dispatches   int
	}{
		{"capped", device, "catalog", 48000, 48000, 0},
		{"higher tier", device, "device", 96000, 96000, 1},
		{"same URL", catalog, "device", 96000, 48000, 1},
		{"device absent", "", "catalog", 96000, 48000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls int
			hits := map[string]int{}
			set, err := ResolveEnhancedVariants(t.Context(), EnhancedSelectOptions{
				EnhancedHLS: catalog, HiResLossless: true, MaxSampleRate: tc.cap,
				FetchText: func(_ context.Context, uri string) (string, error) {
					hits[uri]++
					switch uri {
					case catalog:
						return master, nil
					case device:
						return hiRes, nil
					default:
						t.Fatalf("inventory fetched %s", uri)
						return "", nil
					}
				},
				DeviceManifest: func(context.Context) (string, error) {
					calls++
					if tc.deviceURL == "" {
						return "", fairplay.ErrNoHLSPlaylist
					}
					return tc.deviceURL, nil
				},
				WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) {
					t.Fatal("unexpected WebPlayback")
					return nil, nil
				},
			})
			if err != nil || set.Source != tc.wantSource || len(set.Variants) != 1 || set.Variants[0].SampleRate != tc.wantRate ||
				calls != tc.dispatches || hits[catalog] != 1 || hits[device] > 1 {
				t.Fatalf("set=%+v err=%v calls=%d hits=%v", set, err, calls, hits)
			}
		})
	}
}

func TestEnhancedMediaRejectionSwitchesSourceAndRefreshesOnce(t *testing.T) {
	t.Parallel()
	const base = "https://cdn.example/"
	for _, sameMedia := range []bool{false, true} {
		var devices, evictions int
		hits := map[string]int{}
		expired := errors.New("expired media URL")
		opts := EnhancedSelectOptions{
			Codec: "aac", EnhancedHLS: base + "catalog.m3u8",
			DeviceManifest: func(context.Context) (string, error) {
				devices++
				if devices == 1 {
					return base + "device.m3u8", nil
				}
				return base + "fresh.m3u8", nil
			},
			InvalidateDeviceManifest: func(context.Context) { evictions++ },
			FetchText: func(_ context.Context, uri string) (string, error) {
				hits[uri]++
				switch uri {
				case base + "catalog.m3u8", base + "device.m3u8", base + "fresh.m3u8":
					media := "expired.m3u8"
					if uri == base+"fresh.m3u8" && !sameMedia {
						media = "good.m3u8"
					}
					return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256"`, media), nil
				case base + "good.m3u8":
					return makeMediaPlaylist("init.mp4", "skd://test/c22"), nil
				default:
					return "", expired
				}
			},
		}
		sel, err := SelectEnhancedStream(t.Context(), opts)
		if sameMedia {
			if !errors.Is(err, expired) || evictions != 2 {
				t.Fatalf("stale refresh: err=%v evictions=%d", err, evictions)
			}
		} else if err != nil || sel.Source != "device" || sel.MediaURI != base+"init.mp4" || evictions != 1 {
			t.Fatalf("fresh refresh: sel=%+v err=%v evictions=%d", sel, err, evictions)
		}
		if devices != 2 || hits[base+"expired.m3u8"] != 1 || hits[base+"catalog.m3u8"] != 1 {
			t.Fatalf("unexpected retries: devices=%d hits=%v", devices, hits)
		}
	}
}

func TestEnhancedRejectsLegacyAssetsAndGuardsCodec(t *testing.T) {
	t.Parallel()
	const legacy = "https://cdn.example/track.M4P?token=legacy"
	variants := []hls.AudioVariant{
		{Audio: "audio-stereo-256", URI: legacy},
		{Audio: "audio-HE-stereo-64", URI: "https://cdn.example/low.m3u8"},
	}
	var wp int
	opts := EnhancedSelectOptions{
		EnhancedHLS:    legacy,
		DeviceManifest: func(context.Context) (string, error) { return legacy, nil },
		FetchText: func(context.Context, string) (string, error) {
			t.Fatal("inventory, .m4p or missing codec must not request a playlist")
			return "", nil
		},
		WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) {
			wp++
			return variants, nil
		},
	}
	set, err := ResolveEnhancedVariants(t.Context(), opts)
	if err != nil || set.Source != "webplayback" || len(set.Variants) != 1 || set.Variants[0] != variants[1] || variants[0].URI != legacy {
		t.Fatalf("set=%+v err=%v variants=%v", set, err, variants)
	}
	for _, codec := range []string{"alac", "xhe", "atmos", "aac-binaural", "unknown", "aac"} {
		opts.Codec = codec
		if _, err := SelectEnhancedStream(t.Context(), opts); !errors.Is(err, hls.ErrCodecNotFound) {
			t.Fatalf("%s: %v", codec, err)
		}
	}
	if wp != 2 {
		t.Fatalf("WebPlayback calls=%d, want inventory and AAC only", wp)
	}
}

func TestEnhancedDistinguishesRequestAndOperationTimeouts(t *testing.T) {
	t.Parallel()
	const catalog = "https://cdn.example/catalog"
	const device = "https://cdn.example/device"
	var dispatches int
	opts := EnhancedSelectOptions{
		EnhancedHLS: catalog, Codec: "aac",
		DeviceManifest: func(context.Context) (string, error) {
			dispatches++
			return device, nil
		},
		FetchText: func(ctx context.Context, uri string) (string, error) {
			switch uri {
			case catalog:
				request, cancel := context.WithTimeout(ctx, 0)
				defer cancel()
				return "", request.Err()
			case device:
				return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256"`, "audio.m3u8"), nil
			default:
				return makeMediaPlaylist("audio.mp4", "skd://itunes.apple.com/content"), nil
			}
		},
	}
	if set, err := ResolveEnhancedVariants(t.Context(), opts); err != nil || set.Source != "device" {
		t.Fatalf("inventory: %+v, %v", set, err)
	}
	if sel, err := SelectEnhancedStream(t.Context(), opts); err != nil || sel.Source != "device" {
		t.Fatalf("selection: %+v, %v", sel, err)
	}
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	if _, err := SelectEnhancedStream(expired, opts); !errors.Is(err, context.DeadlineExceeded) || dispatches != 2 {
		t.Fatalf("expired operation: %v, dispatches=%d", err, dispatches)
	}
}

func TestEnhancedPreservesFailuresAndCooldowns(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	var devices, evictions, wp int
	opts := EnhancedSelectOptions{
		HTTPClient: srv.Client(), EnhancedHLS: srv.URL + "/master?signature=private",
		DeviceManifest:           func(context.Context) (string, error) { devices++; return "", fairplay.ErrNoHLSPlaylist },
		InvalidateDeviceManifest: func(context.Context) { evictions++ },
		WebPlaybackFallback:      func(context.Context) ([]hls.AudioVariant, error) { wp++; return nil, nil },
	}
	_, err := ResolveEnhancedVariants(t.Context(), opts)
	d := Diagnose(err)
	if d.Status != 429 || d.RetryAfter != 17*time.Second || strings.Contains(err.Error(), "private") || devices != 0 || hits.Load() != 1 {
		t.Fatalf("catalog cooldown: %v (%+v), devices=%d hits=%d", err, d, devices, hits.Load())
	}
	opts.Codec = "aac"
	opts.EnhancedHLS = ""
	opts.WebPlaybackFallback = func(context.Context) ([]hls.AudioVariant, error) {
		wp++
		return []hls.AudioVariant{{Audio: "audio-stereo-256", URI: srv.URL}}, nil
	}
	_, err = SelectEnhancedStream(t.Context(), opts)
	if d := Diagnose(err); d.Status != 429 || d.RetryAfter != 17*time.Second || wp != 1 || evictions != 0 || hits.Load() != 2 {
		t.Fatalf("WebPlayback cooldown: %+v wp=%d evictions=%d hits=%d", d, wp, evictions, hits.Load())
	}
	opts.DeviceManifest = func(context.Context) (string, error) { devices++; return srv.URL, nil }
	opts.FetchText = func(context.Context, string) (string, error) {
		return "", ampapi.RequestError{StatusCode: 503, RetryAfter: time.Minute}
	}
	_, err = SelectEnhancedStream(t.Context(), opts)
	if d := Diagnose(err); d.RetryAfter != time.Minute || devices != 2 || evictions != 0 {
		t.Fatalf("device cooldown: %+v devices=%d evictions=%d", d, devices, evictions)
	}
}

func TestEnhancedInventoryRetainsCatalogFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("catalog fetch failed")
	for _, deviceURL := range []string{"", "https://cdn.example/master.m3u8"} {
		var hits int
		opts := EnhancedSelectOptions{
			EnhancedHLS: "https://cdn.example/master.m3u8", HiResLossless: true,
			FetchText:           func(context.Context, string) (string, error) { hits++; return "", want },
			DeviceManifest:      func(context.Context) (string, error) { return deviceURL, nil },
			WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) { return nil, nil },
		}
		if _, err := ResolveEnhancedVariants(t.Context(), opts); !errors.Is(err, want) || hits != 1 {
			t.Fatalf("err=%v requests=%d", err, hits)
		}
	}
}

func TestResolveEnhancedVariantsRequiresRequestedRenditionWithoutMedia(t *testing.T) {
	t.Parallel()
	const web = "https://cdn.example/web"
	const device = "https://cdn.example/device"
	var fetches []string
	opts := EnhancedSelectOptions{
		Codec: "aac", EnhancedHLS: web, MaxBitRate: 192_000,
		DeviceManifest: func(context.Context) (string, error) { return device, nil },
		FetchText: func(_ context.Context, uri string) (string, error) {
			fetches = append(fetches, uri)
			if uri == web {
				return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256"`, "high.m3u8"), nil
			}
			return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-192"`, "low.m3u8"), nil
		},
	}
	set, err := ResolveEnhancedVariants(t.Context(), opts)
	if err != nil || set.MasterURL != device || !slices.Equal(fetches, []string{web, device}) {
		t.Fatalf("set=%+v err=%v fetches=%v", set, err, fetches)
	}
	opts.MaxBitRate = 128_000
	if _, err := ResolveEnhancedVariants(t.Context(), opts); !errors.Is(err, hls.ErrCodecNotFound) {
		t.Fatalf("expected strict rejection, got %v", err)
	}
}

func TestEnhancedRefreshesWebPlaybackMediaWithoutRedispatch(t *testing.T) {
	t.Parallel()
	var dispatches, web, invalidated int
	const stale = "https://cdn.example/expired"
	const fresh = "https://cdn.example/refreshed"
	sel, err := SelectEnhancedStream(t.Context(), EnhancedSelectOptions{
		Codec: "he-aac",
		DeviceManifest: func(context.Context) (string, error) {
			dispatches++
			return "", fairplay.ErrNoHLSPlaylist
		},
		InvalidateDeviceManifest: func(context.Context) { invalidated++ },
		WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) {
			web++
			uri := stale
			if invalidated != 0 {
				uri = fresh
			}
			return []hls.AudioVariant{{URI: uri, Audio: "audio-HE-stereo-64"}}, nil
		},
		FetchText: func(_ context.Context, uri string) (string, error) {
			if uri == stale {
				return "", ampapi.RequestError{StatusCode: http.StatusForbidden}
			}
			return makeMediaPlaylist("low.mp4", "skd://example/afs_test"), nil
		},
	})
	if err != nil || sel.Variant.URI != fresh || web != 2 || invalidated != 1 || dispatches != 1 {
		t.Fatalf("sel=%+v err=%v dispatch=%d web=%d invalidated=%d", sel, err, dispatches, web, invalidated)
	}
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

func TestCatalogALACSurvivesMissingDeviceMaster(t *testing.T) {
	const base = "https://cdn.example/"
	for _, tc := range []struct {
		name, url string
		err       error
	}{
		{"no HLS", "", fairplay.ErrNoHLSPlaylist},
		{"empty", "  ", nil},
		{"legacy", base + "asset.M4P?sig=1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dispatch, media int
			opts := EnhancedSelectOptions{
				EnhancedHLS: base + "catalog", Codec: "alac", HiResLossless: true,
				DeviceManifest: func(context.Context) (string, error) {
					dispatch++
					return tc.url, tc.err
				},
				FetchText: func(_ context.Context, uri string) (string, error) {
					switch uri {
					case base + "catalog":
						return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "48.m3u8"), nil
					case base + "48.m3u8":
						media++
						return makeMediaPlaylist("48.mp4", "skd://test/c23"), nil
					}
					t.Fatalf("unexpected fetch %s", uri)
					return "", nil
				},
				WebPlaybackFallback: func(context.Context) ([]hls.AudioVariant, error) {
					t.Fatal("unnecessary WebPlayback")
					return nil, nil
				},
			}
			sel, err := SelectEnhancedStream(t.Context(), opts)
			if err != nil || sel.Source != "catalog" || sel.Variant.SampleRate != 48000 || sel.MediaURI != base+"48.mp4" || !slices.Equal(sel.Keys, []string{hls.PrefetchKey, "skd://test/c23"}) {
				t.Fatalf("selection=%+v err=%v", sel, err)
			}
			for _, codec := range []string{"alac", ""} {
				opts.Codec = codec
				set, err := ResolveEnhancedVariants(t.Context(), opts)
				if err != nil || set.Source != "catalog" || set.Variants[0].SampleRate != 48000 {
					t.Fatalf("inventory=%+v err=%v", set, err)
				}
			}
			if dispatch != 3 || media != 1 {
				t.Fatalf("dispatch=%d media=%d", dispatch, media)
			}
		})
	}
}

func TestInventoryEvictsWithoutRetryAndCancellationStopsRefresh(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancel    bool
		wantErr   error
		evictions int
	}{
		{"expired", false, ampapi.RequestError{StatusCode: http.StatusGone}, 1},
		{"DNS failure", false, &net.DNSError{Err: "no such host", Name: "cdn.example"}, 0},
		{"dropped connection", false, io.ErrUnexpectedEOF, 0},
		{"request timeout", false, context.DeadlineExceeded, 0},
		{"outage", false, ampapi.RequestError{StatusCode: http.StatusServiceUnavailable}, 0},
		{"canceled", true, context.Canceled, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var devices, evictions int
			opts := EnhancedSelectOptions{
				DeviceManifest:           func(context.Context) (string, error) { devices++; return "https://cdn.example/master", nil },
				InvalidateDeviceManifest: func(context.Context) { evictions++ },
				FetchText: func(context.Context, string) (string, error) {
					if tc.cancel {
						cancel()
						return "", io.ErrUnexpectedEOF
					}
					return "", tc.wantErr
				},
			}
			_, err := ResolveEnhancedVariants(ctx, opts)
			if !errors.Is(err, tc.wantErr) || devices != 1 || evictions != tc.evictions {
				t.Fatalf("devices=%d evictions=%d err=%v", devices, evictions, err)
			}
		})
	}
}
