package playback

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func TestCatalogMasterCacheScopeAndLifetime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const catalog = "https://example.test/master?sig=one"
		master := makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "48.m3u8")
		var hits int
		opts := EnhancedSelectOptions{
			CatalogCache: NewCatalogMasterCache(), Storefront: "jp", SongID: "42", EnhancedHLS: catalog,
			FetchText: func(context.Context, string) (string, error) {
				hits++
				if hits == 1 {
					return "#EXTM3U\n", nil
				}
				return master, nil
			},
		}
		if _, err := ResolveEnhancedVariants(t.Context(), opts); !errors.Is(err, hls.ErrNoVariants) {
			t.Fatalf("invalid master: %v", err)
		}
		inventory := func(o EnhancedSelectOptions, want int) {
			t.Helper()
			set, err := ResolveEnhancedVariants(t.Context(), o)
			if err != nil || hits != want || len(set.Variants) != 1 || set.Variants[0].SampleRate != 48000 {
				t.Fatalf("set=%+v err=%v requests=%d want %d", set, err, hits, want)
			}
			set.Variants[0].SampleRate = 1
		}
		inventory(opts, 2)
		inventory(opts, 2)
		other := opts
		other.Storefront = "cn"
		inventory(other, 3)
		other = opts
		other.SongID = "43"
		inventory(other, 4)
		other = opts
		other.EnhancedHLS = "https://example.test/master?sig=two"
		inventory(other, 5)
		opts.CatalogCache.Forget(opts.Storefront, opts.SongID, catalog)
		inventory(opts, 6)
		time.Sleep(31 * time.Second)
		inventory(opts, 7)
	})
}

func TestCatalogMasterCacheHiResAndCodecFallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const base = "https://example.test/"
		var timings EnhancedTimings
		var dispatches int
		opts := EnhancedSelectOptions{
			CatalogCache: NewCatalogMasterCache(), Storefront: "jp", SongID: "42", EnhancedHLS: base + "catalog",
			HiResLossless: true, MaxSampleRate: 96000, Timings: &timings,
			DeviceManifest: func(context.Context) (string, error) {
				dispatches++
				time.Sleep(70 * time.Millisecond)
				return base + "device", nil
			},
			FetchText: func(_ context.Context, uri string) (string, error) {
				time.Sleep(40 * time.Millisecond)
				switch uri {
				case base + "catalog":
					return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "48.m3u8"), nil
				case base + "device":
					return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-96000-24"`, "96.m3u8"), nil
				case base + "48.m3u8", base + "96.m3u8":
					return makeMediaPlaylist("test.mp4"), nil
				default:
					return "", errors.New("unexpected fetch")
				}
			},
		}
		if _, err := ResolveEnhancedVariants(t.Context(), opts); err != nil {
			t.Fatal(err)
		}
		opts.Codec = "alac"
		sel, err := SelectEnhancedStream(t.Context(), opts)
		if err != nil || sel.Variant.SampleRate != 96000 || sel.Source != "device" {
			t.Fatalf("selection=%+v err=%v", sel, err)
		}
		opts.MaxSampleRate = 48000
		sel, err = SelectEnhancedStream(t.Context(), opts)
		if err != nil || sel.Source != "catalog" || dispatches != 2 || timings.CatalogHits != 2 ||
			timings.CatalogMaster != 40*time.Millisecond || timings.DeviceManifest != 140*time.Millisecond ||
			timings.DeviceMaster != 80*time.Millisecond || timings.MediaPlaylist != 80*time.Millisecond {
			t.Fatalf("selection=%+v err=%v dispatches=%d timings=%+v", sel, err, dispatches, timings)
		}
		opts.Codec, opts.DeviceManifest = "ec3", nil
		if _, err := SelectEnhancedStream(t.Context(), opts); !errors.Is(err, hls.ErrCodecNotFound) {
			t.Fatalf("missing codec: %v", err)
		}
		opts.Codec = "alac"
		if _, err := SelectEnhancedStream(t.Context(), opts); err != nil || timings.CatalogHits != 4 || timings.MediaPlaylist != 120*time.Millisecond {
			t.Fatalf("fallback: %v timings=%+v", err, timings)
		}
	})
}

func TestCatalogMasterCacheRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		status, retries int
		refresh         bool
	}{
		{"stale", http.StatusGone, 1, true},
		{"final attempt", http.StatusGone, 0, false},
		{"cooldown", http.StatusTooManyRequests, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const base = "https://example.test/"
			var masters, stale int
			opts := EnhancedSelectOptions{
				CatalogCache: NewCatalogMasterCache(), Storefront: "jp", SongID: "42", EnhancedHLS: base + "catalog", Codec: "alac",
				FetchText: func(_ context.Context, uri string) (string, error) {
					switch uri {
					case base + "catalog":
						masters++
						path := "stale"
						if masters > 1 {
							path = "fresh"
						}
						return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, path), nil
					case base + "stale":
						stale++
						return "", ampapi.RequestError{StatusCode: tc.status}
					default:
						return makeMediaPlaylist("test.mp4"), nil
					}
				},
			}
			if _, err := ResolveEnhancedVariants(t.Context(), opts); err != nil {
				t.Fatal(err)
			}
			_, err := SelectEnhancedStream(schedule.WithMaxRetries(t.Context(), tc.retries), opts)
			if (err == nil) != tc.refresh || stale != 1 || (masters == 2) != tc.refresh {
				t.Fatalf("err=%v masters=%d stale=%d", err, masters, stale)
			}
			if _, err := SelectEnhancedStream(t.Context(), opts); err != nil || masters != 2 || stale != 1 {
				t.Fatalf("stale master retained: err=%v masters=%d stale=%d", err, masters, stale)
			}
		})
	}
}

func TestCatalogMasterCacheIsolatesCanceledWaiter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		release := make(chan struct{})
		opts := EnhancedSelectOptions{
			CatalogCache: NewCatalogMasterCache(), Storefront: "jp", SongID: "42", EnhancedHLS: "https://example.test/catalog",
			FetchText: func(ctx context.Context, _ string) (string, error) {
				hits.Add(1)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-release:
					return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "48.m3u8"), nil
				}
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		results := make(chan error, 2)
		for _, waiter := range []context.Context{ctx, t.Context()} {
			go func() { _, err := ResolveEnhancedVariants(waiter, opts); results <- err }()
			synctest.Wait()
		}
		cancel()
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter: %v", err)
		}
		close(release)
		if err := <-results; err != nil || hits.Load() != 1 {
			t.Fatalf("remaining waiter: %v hits=%d", err, hits.Load())
		}
	})
}

func TestCatalogCacheDoesNotSupplyDeviceMasterFromPreviousSelection(t *testing.T) {
	t.Parallel()
	const url = "https://example.test/master"
	var masters, dispatches int
	opts := EnhancedSelectOptions{
		CatalogCache: NewCatalogMasterCache(), Storefront: "jp", SongID: "42", EnhancedHLS: url,
		HiResLossless: true, MaxSampleRate: 96000,
		DeviceManifest: func(context.Context) (string, error) {
			dispatches++
			return url, nil
		},
		FetchText: func(_ context.Context, uri string) (string, error) {
			if uri != url {
				return makeMediaPlaylist("test.mp4"), nil
			}
			masters++
			if masters == 1 {
				return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "48.m3u8"), nil
			}
			return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-96000-24"`, "96.m3u8"), nil
		},
	}
	if _, err := ResolveEnhancedVariants(t.Context(), opts); err != nil || masters != 1 {
		t.Fatalf("inventory should reuse a fresh fetch in the same selection: masters=%d err=%v", masters, err)
	}
	opts.Codec = "alac"
	sel, err := SelectEnhancedStream(t.Context(), opts)
	if err != nil || sel.Variant.SampleRate != 96000 || dispatches != 2 || masters != 2 {
		t.Fatalf("selection=%+v masters=%d dispatches=%d err=%v", sel, masters, dispatches, err)
	}
}

func TestCatalogCacheEvictsRefreshPointingAtFailedMedia(t *testing.T) {
	t.Parallel()
	const base = "https://example.test/"
	var masters, stale int
	opts := EnhancedSelectOptions{
		CatalogCache: NewCatalogMasterCache(), Storefront: "jp", SongID: "42", EnhancedHLS: base + "catalog", Codec: "alac",
		FetchText: func(_ context.Context, uri string) (string, error) {
			switch uri {
			case base + "catalog":
				masters++
				path := "old"
				if masters >= 3 {
					path = "new"
				}
				return makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, path), nil
			case base + "old":
				stale++
				return "", ampapi.RequestError{StatusCode: http.StatusGone}
			default:
				return makeMediaPlaylist("test.mp4"), nil
			}
		},
	}
	if _, err := ResolveEnhancedVariants(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if _, err := SelectEnhancedStream(t.Context(), opts); err == nil || stale != 1 || masters != 2 {
		t.Fatalf("stale URL fetched twice or refresh skipped: masters=%d stale=%d err=%v", masters, stale, err)
	}
	if _, err := SelectEnhancedStream(schedule.WithMaxRetries(t.Context(), 0), opts); err != nil || stale != 1 || masters != 3 {
		t.Fatalf("known failure survived refresh: masters=%d stale=%d err=%v", masters, stale, err)
	}
}
