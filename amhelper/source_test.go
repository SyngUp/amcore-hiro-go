package amhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

type refreshEngine struct {
	hookEngine
	invalidations atomic.Int32
	webCalls      atomic.Int32
}

func (e *refreshEngine) InvalidateM3U8(context.Context, string) { e.invalidations.Add(1) }
func (e *refreshEngine) WebPlaybackVariants(context.Context, string) ([]hls.AudioVariant, error) {
	e.webCalls.Add(1)
	path := "expired"
	if e.invalidations.Load() > 0 {
		path = "good"
	}
	return []hls.AudioVariant{{Audio: "audio-stereo-256", URI: "https://aod.itunes.apple.com/" + path}}, nil
}

func TestPrepareCatalogFallbackAndStaleRefresh(t *testing.T) {
	fp, ct, _ := loadFairPlayGolden(t)
	mp4, head := buildEncryptedFairPlayMP4(t, ct, 4)
	const base = "https://aod.itunes.apple.com/"
	for _, tc := range []struct {
		name, device, source, query             string
		err                                     error
		dispatches, expired, web, invalidations int32
	}{
		{"no HLS", "", "catalog", "device=1&master=" + base + "catalog", amcore.ErrNoHLSPlaylist, 1, 0, 0, 0},
		{"empty", "", "catalog", "device=1&master=" + base + "catalog", nil, 1, 0, 0, 0},
		{"legacy", base + "track.M4P?token=old", "catalog", "device=1&master=" + base + "catalog", nil, 1, 0, 0, 0},
		{"expired master", base + "gone", "native", "", nil, 2, 0, 0, 1},
		{"same expired media", base + "device", "native", "master=" + base + "stale", nil, 2, 1, 0, 1},
		{"expired web", "", "webplayback", "kind=aac", amcore.ErrNoHLSPlaylist, 1, 1, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var expired, dispatches, good, probes atomic.Int32
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/catalog", "/fresh":
					io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-alac-stereo-48000-24\"\ngood\n")
				case "/device", "/stale":
					io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-alac-stereo-48000-24\"\nexpired\n")
				case "/gone":
					w.WriteHeader(410)
				case "/expired":
					expired.Add(1)
					w.WriteHeader(403)
				case "/good":
					good.Add(1)
					fmt.Fprintf(w, `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/42/c22",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXTINF:1.67,
song.mp4
#EXT-X-ENDLIST
`, head)
				case "/song.mp4":
					probes.Add(1)
					http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4))
				default:
					t.Errorf("unexpected fetch %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer cdn.Close()
			e := &refreshEngine{}
			e.fpKey = fp
			e.m3u8Fn = func(context.Context, string) (string, error) {
				dispatches.Add(1)
				if e.invalidations.Load() != 0 {
					return base + "fresh", nil
				}
				return tc.device, tc.err
			}
			s, err := StartInProcess(Config{Engine: e, Apple: cdn.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, source := range []string{tc.source, "cache"} {
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, httptest.NewRequest("GET", s.BaseURL()+"/prepare/42?"+tc.query, nil))
				var response struct {
					Track
					Timings Timings
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Timings.Source != source || (tc.web == 0 && response.SampleRate != 48000) {
					t.Fatalf("prepare %d %s", w.Code, w.Body.String())
				}
			}
			if dispatches.Load() != tc.dispatches || expired.Load() != tc.expired || good.Load() != 1 || probes.Load() != 1 || e.webCalls.Load() != tc.web || e.invalidations.Load() != tc.invalidations {
				t.Fatalf("dispatch=%d expired=%d good=%d probes=%d web=%d invalidations=%d", dispatches.Load(), expired.Load(), good.Load(), probes.Load(), e.webCalls.Load(), e.invalidations.Load())
			}
		})
	}
}

func TestAheadPrepareCapsGateRetries(t *testing.T) {
	for _, ahead := range []bool{true, false} {
		t.Run(fmt.Sprintf("ahead=%t", ahead), func(t *testing.T) {
			var hits atomic.Int32
			store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(429)
			}))
			defer store.Close()
			gate := schedule.NewRequestGate(1, 100, 2)
			e := &hookEngine{m3u8Fn: func(ctx context.Context, _ string) (string, error) {
				req, _ := http.NewRequestWithContext(ctx, "GET", store.URL, nil)
				res, err := gate.DoWith429Retry(ctx, store.Client(), req, false, func(http.Header) time.Duration {
					if ahead {
						return time.Minute
					}
					return 0
				})
				if err != nil {
					return "", err
				}
				res.Body.Close()
				return "", ampapi.RequestError{StatusCode: res.StatusCode}
			}}
			s, err := StartInProcess(Config{Engine: e})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			path := "/prepare/42"
			want := int32(2)
			if ahead {
				path += "?ahead=1"
				want = 1
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", s.BaseURL()+path, nil))
			if w.Code != 429 || hits.Load() != want || ahead && gate.CooldownRemaining("127.0.0.1") <= 0 {
				t.Fatalf("prepare=%d hits=%d cooldown=%v", w.Code, hits.Load(), gate.CooldownRemaining("127.0.0.1"))
			}
		})
	}
}

func TestAheadPrepareReusesAsyncKeyFailure(t *testing.T) {
	var keys atomic.Int32
	e := &hookEngine{keyFn: func(ctx context.Context, _, _ string) (*fairplay.Key, error) {
		keys.Add(1)
		if schedule.EffectiveMaxRetries(ctx, 2) != 0 {
			t.Error("lost retry cap")
		}
		return nil, ampapi.RequestError{StatusCode: 503}
	}}
	e.m3u8URL = "https://aod.itunes.apple.com/master"
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-alac-stereo-48000-24\"\nmedia\n")
		case "/media":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=%q,KEYFORMAT=\"com.apple.streamingkeydelivery\"\n#EXT-X-MAP:URI=\"a.mp4\"\n#EXTINF:1,\na.mp4\n", hls.PrefetchKey)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdn.Close()
	s, err := StartInProcess(Config{Engine: e, Apple: cdn.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", s.BaseURL()+"/prepare/42?ahead=1", nil))
	if w.Code != 502 || keys.Load() != 1 {
		t.Fatalf("prepare=%d keys=%d", w.Code, keys.Load())
	}
}
