package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func nativeTestAudio(t *testing.T) (*bytes.Buffer, int) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	track := init.AddEmptyTrack(44100, "audio", "und")
	if err := track.SetAACDescriptor(2, 44100); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	if err := init.Encode(&body); err != nil {
		t.Fatal(err)
	}
	header := body.Len()
	for i := range 2 {
		frag, err := mp4ff.CreateFragment(uint32(i+1), track.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.AddFullSample(mp4ff.FullSample{Sample: mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, 8, 0), DecodeTime: uint64(i) * 1024, Data: make([]byte, 8)})
		if err := frag.Encode(&body); err != nil {
			t.Fatal(err)
		}
	}
	return &body, header
}

// Even a complete moof/mdat pair at EOF is insufficient when the manifest
// promised another one. A failed save must preserve the previous file.
func TestNativeShortFileAtFragmentBoundary(t *testing.T) {
	body, header := nativeTestAudio(t)
	size := (body.Len() - header) / 2
	for _, mode := range []string{"complete", "partial", "short", "chunked"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := body.Len()
				if mode != "complete" {
					n -= size
				}
				if mode == "partial" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", n-1, body.Len()))
					w.WriteHeader(http.StatusPartialContent)
				}
				if mode == "chunked" {
					w.(http.Flusher).Flush()
				}
				w.Write(body.Bytes()[:n])
			}))
			defer srv.Close()
			media := hls.MediaPlaylist{MediaURI: srv.URL, MapRange: &hls.ByteRange{Length: int64(header)}}
			for i := range 2 {
				media.Segments = append(media.Segments, hls.Segment{URI: srv.URL, ByteRange: &hls.ByteRange{Offset: int64(header + i*size), HasOffset: true, Length: int64(size)}})
			}
			dst := File{Path: filepath.Join(t.TempDir(), "song.m4a"), Overwrite: true}
			if err := os.WriteFile(dst.Path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := dst.save(t.Context(), func(out *os.File) error {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := openHLSByteStream(ctx, srv.Client(), media, nil)
				defer r.Close()
				return mp4.DecryptStream(ctx, r, out, func(int, bool) (mp4.SampleDecrypter, error) {
					return mp4.SampleDecrypterFunc(func([]byte, mp4.SampleEncryption) error { return nil }), nil
				}, mp4.StreamOptions{Mode: mp4.OutputPassthrough})
			})
			installed, readErr := os.ReadFile(dst.Path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if mode == "complete" {
				if err != nil || len(installed) <= header+size {
					t.Fatalf("full download failed: %d bytes, %v", len(installed), err)
				}
			} else if err == nil || string(installed) != "original" {
				t.Fatalf("committed a short file: %d bytes, %v", len(installed), err)
			}
		})
	}
}

type nativeTestClient struct {
	*http.Client
	master   string
	dispatch int
	keys     []string
	keyErr   error
}

func (c *nativeTestClient) HTTPClient() *http.Client { return c.Client }
func (c *nativeTestClient) CDNHeaders() map[string]string {
	return map[string]string{"User-Agent": "test", "Cookie": "store=fake", "Authorization": "fake"}
}

func (c *nativeTestClient) Dispatch(context.Context, string) (*amcore.DispatchResult, error) {
	c.dispatch++
	if c.master == "" {
		return nil, amcore.ErrNoHLSPlaylist
	}
	return &amcore.DispatchResult{Title: "Track", MasterURL: c.master}, nil
}

func (c *nativeTestClient) FetchKey(_ context.Context, id, uri string) (*amcore.KeyMaterial, error) {
	c.keys = append(c.keys, id+":"+uri)
	if c.keyErr != nil {
		return nil, c.keyErr
	}
	key, err := fairplay.NewKey(make([]byte, 16), make([]byte, 16))
	return &amcore.KeyMaterial{Key: key}, err
}

func TestNativeSelectionTransferAndCancellation(t *testing.T) {
	t.Parallel()
	audio, initLen := nativeTestAudio(t)
	const contentKey = "skd://itunes.apple.com/P123/s1/e1/c22"
	var master, media, files atomic.Int32
	checkHeaders := func(r *http.Request) {
		if r.UserAgent() != "test" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("%s: expected user agent without account credentials", r.URL.Path)
		}
	}
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(r)
		files.Add(1)
		w.Write(audio.Bytes())
	}))
	defer content.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(r)
		switch r.URL.Path {
		case "/master.m3u8":
			master.Add(1)
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-stereo-256\"\nmedia.m3u8\n#EXT-X-STREAM-INF:AUDIO=\"audio-HE-stereo-64\"\nmedia.m3u8\n")
		case "/media.m3u8":
			media.Add(1)
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s"
#EXT-X-MAP:URI="%s/file.mp4",BYTERANGE="%d@0"
#EXTINF:1,
#EXT-X-BYTERANGE:%d@%d
%s/file.mp4
`, contentKey, content.URL, initLen, audio.Len()-initLen, initLen, content.URL)
		default:
			t.Errorf("unexpected URL: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(req.URL, []*http.Cookie{{Name: "session", Value: "fake"}})
	srv.Client().Jar = jar
	for _, tc := range []struct {
		quality, title string
		cancel         bool
	}{
		{"aac", "Track", false},
		{"he", "Track", false},
		{"aac", "Track", true},
	} {
		c := &nativeTestClient{Client: srv.Client(), master: srv.URL + "/master.m3u8"}
		ctx, cancel := context.WithCancel(t.Context())
		var written int64
		dst := File{Path: filepath.Join(t.TempDir(), "track.m4a"), Progress: func(n, total int64) {
			written = n
			if tc.cancel {
				cancel()
			}
		}}
		res, err := native(ctx, c, "123", tc.quality, dst)
		cancel()
		if tc.cancel {
			if _, statErr := os.Stat(dst.Path); !errors.Is(err, context.Canceled) || !os.IsNotExist(statErr) {
				t.Fatalf("cancel: err=%v stat=%v", err, statErr)
			}
		} else if err != nil || res.Title != tc.title || res.Selection.Codec != tc.quality || res.Bytes != written || written == 0 {
			t.Fatalf("res=%+v err=%v progress=%d", res, err, written)
		}
		if c.dispatch != 1 || !slices.Equal(c.keys, []string{"123:" + contentKey}) {
			t.Fatalf("unexpected requests: %+v", c)
		}
	}
	if master.Load() != 3 || media.Load() != 3 || files.Load() != 3 {
		t.Fatalf("requests master=%d media=%d files=%d", master.Load(), media.Load(), files.Load())
	}
	if srv.Client().Jar != jar {
		t.Fatal("media transfer modified the account client")
	}
}

func TestNativeStrictCodecAndPrefetchCooldown(t *testing.T) {
	t.Parallel()
	c := &nativeTestClient{master: "https://cdn.example/track.m4p?signature=test"}
	if _, err := native(t.Context(), c, "123", "lossless", File{}); !errors.Is(err, playback.ErrNoEnhancedHLS) {
		t.Fatalf("legacy ALAC: err=%v, want ErrNoEnhancedHLS", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/master") {
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-alac-stereo-48000-24\"\nmedia.m3u8\n")
			return
		}
		io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"file.mp4\"\n")
	}))
	defer srv.Close()
	c.Client, c.master, c.keyErr = srv.Client(), srv.URL+"/master", ampapi.RequestError{StatusCode: 429}
	_, err := native(t.Context(), c, "123", "lossless", File{})
	if !errors.Is(err, c.keyErr) || len(c.keys) != 1 {
		t.Fatalf("cooldown: err=%v key requests=%d", err, len(c.keys))
	}
}

func TestNativeChecksRequestedByteRange(t *testing.T) {
	for _, mode := range []string{"ok", "short", "extra", "invalid-total", "ignored"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=4-7" {
					t.Error("wrong range")
				}
				if mode == "ignored" {
					io.WriteString(w, "0000data")
					return
				}
				total := "8"
				if mode == "invalid-total" {
					total = "7"
				}
				w.Header().Set("Content-Range", "bytes 4-7/"+total)
				w.WriteHeader(206)
				w.(http.Flusher).Flush()
				switch mode {
				case "short":
					io.WriteString(w, "abc")
				case "extra":
					io.WriteString(w, "extra")
				default:
					io.WriteString(w, "data")
				}
			}))
			defer srv.Close()
			media := hls.MediaPlaylist{MediaURI: srv.URL, MapRange: &hls.ByteRange{Length: 4, Offset: 4, HasOffset: true}}
			var b bytes.Buffer
			err := streamHLS(t.Context(), srv.Client(), media, nil, &b)
			if (mode == "ok") != (err == nil) || mode == "ok" && b.String() != "data" {
				t.Fatalf("output=%q, err=%v", b.String(), err)
			}
		})
	}
}

type classicReviewClient struct {
	*nativeTestClient
	seed          *classic.ClassicSeedContext
	first, second *amcore.DispatchResult
	bootstrapErr  error
}

func (c *classicReviewClient) DispatchTrack(ctx context.Context, id string, o amcore.DispatchOptions) (*amcore.DispatchResult, error) {
	if o.Bootstrap {
		if c.bootstrapErr != nil {
			return nil, c.bootstrapErr
		}
		return c.second, nil
	}
	return c.first, nil
}

func (c *classicReviewClient) ClassicSeedContext() *classic.ClassicSeedContext { return c.seed }

func TestNativeClassicFallbackAndBootstrapHLS(t *testing.T) {
	audio, initLen := nativeTestAudio(t)
	var masterHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			masterHits.Add(1)
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-stereo-256\"\nmedia.m3u8\n")
		case "/media.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://itunes.apple.com/P123/s1/e1/c22\"\n#EXT-X-MAP:URI=\"file.mp4\",BYTERANGE=\"%d@0\"\n#EXTINF:1,\n#EXT-X-BYTERANGE:%d@%d\nfile.mp4\n", initLen, audio.Len()-initLen, initLen)
		default:
			w.Write(audio.Bytes())
		}
	}))
	defer srv.Close()
	seed, _ := classic.NewClassicSeedContext(classic.SeedContextOptions{})
	bad := []classic.ClassicAsset{{Flavor: "hdmv", Sinfs: []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}}}}
	master := srv.URL + "/master.m3u8"
	cases := []struct {
		name          string
		first, second *amcore.DispatchResult
		wantMaster    int32
	}{
		{"classic-only-then-hls", &amcore.DispatchResult{ClassicAssets: bad}, &amcore.DispatchResult{MasterURL: master}, 1},
		{"classic+hls-then-classic-only", &amcore.DispatchResult{ClassicAssets: bad, MasterURL: master}, &amcore.DispatchResult{ClassicAssets: bad}, 1},
		{"classic-only-then-classic+hls", &amcore.DispatchResult{ClassicAssets: bad}, &amcore.DispatchResult{ClassicAssets: bad, MasterURL: master}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &classicReviewClient{nativeTestClient: &nativeTestClient{Client: srv.Client()}, seed: seed, first: tc.first, second: tc.second}
			if _, err := native(t.Context(), c, "123", "aac", File{Path: t.TempDir() + "/out.m4a"}); err != nil {
				t.Fatal(err)
			}
			hits := masterHits.Swap(0)
			if hits != tc.wantMaster {
				t.Fatalf("master hits=%d, want %d", hits, tc.wantMaster)
			}
		})
	}
	// When Classic fails and no HLS fallback succeeds, preserve the Classic root cause.
	cFail := &classicReviewClient{nativeTestClient: &nativeTestClient{Client: srv.Client()}, seed: seed,
		first: &amcore.DispatchResult{ClassicAssets: bad}, second: &amcore.DispatchResult{ClassicAssets: bad}}
	_, err := native(t.Context(), cFail, "123", "alac", File{Path: filepath.Join(t.TempDir(), "out.m4v")})
	if err == nil || !strings.Contains(err.Error(), "sinf2") {
		t.Fatalf("expected classic sinf2 root cause in error, got %v", err)
	}
}

func TestFetchClassicAssetPreservesCooldown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	_, err := fetchClassicAsset(t.Context(), srv.Client(), srv.URL, map[string]string{"User-Agent": "test"}, 0, nil)
	if status, ok := mediahttp.Cooldown(err); !ok || status.StatusCode != http.StatusTooManyRequests || status.RetryAfter != 17*time.Second {
		t.Fatalf("cooldown lost: %+v %v", status, err)
	}
}

func TestClassicSelectionCodecReportsActualAudio(t *testing.T) {
	audio, _ := nativeTestAudio(t)
	if got := classicSelectionCodecFromMap(classic.InspectTrackCodecs(audio.Bytes())); got != "aac" {
		t.Fatalf("classicSelectionCodecFromMap = %q, want aac", got)
	}
}

func TestNativeStrictCodecDoesNotDowngradeClassicAudioOnly(t *testing.T) {
	t.Parallel()
	seed, err := classic.NewClassicSeedContext(classic.SeedContextOptions{
		FallbackSeed: bytes.Repeat([]byte{0x11}, 384),
	})
	if err != nil {
		t.Fatal(err)
	}
	audioOnly := []classic.ClassicAsset{{
		Flavor:        "HQ",
		FileExtension: "m4p",
		URL:           "https://cdn.example/hq.m4p",
		Sinfs:         []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}},
	}}
	for _, quality := range []string{"alac", "lossless", "hires", "ec3", "ac3"} {
		t.Run(quality, func(t *testing.T) {
			c := &classicReviewClient{
				nativeTestClient: &nativeTestClient{Client: http.DefaultClient},
				seed:             seed,
				first:            &amcore.DispatchResult{ClassicAssets: audioOnly},
			}
			_, err := native(t.Context(), c, "1436643507", quality, File{Path: filepath.Join(t.TempDir(), "out.m4a")})
			if !errors.Is(err, playback.ErrNoEnhancedHLS) {
				t.Fatalf("quality %q: err = %v, want ErrNoEnhancedHLS", quality, err)
			}
		})
	}
	// Explicit aac-classic must surface DispatchTrack errors cleanly.
	cErr := &classicReviewClient{
		nativeTestClient: &nativeTestClient{Client: http.DefaultClient},
		seed:             seed,
		bootstrapErr:     amcore.ErrSessionExpired,
	}
	cErr.seed, _ = classic.NewClassicSeedContext(classic.SeedContextOptions{})
	if _, err := native(t.Context(), cErr, "1436643507", "aac-classic", File{Path: filepath.Join(t.TempDir(), "out.m4a")}); !errors.Is(err, amcore.ErrSessionExpired) {
		t.Fatalf("explicit aac-classic dispatch err = %v, want ErrSessionExpired", err)
	}
}

func TestNativeClassicBootstrapSurfacesSessionExpiredAndCooldown(t *testing.T) {
	seed, _ := classic.NewClassicSeedContext(classic.SeedContextOptions{})
	asset := []classic.ClassicAsset{{Flavor: "hdmv", Sinfs: []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}}}}

	t.Run("session-expired", func(t *testing.T) {
		c := &classicReviewClient{
			nativeTestClient: &nativeTestClient{Client: http.DefaultClient},
			seed:             seed,
			first:            &amcore.DispatchResult{ClassicAssets: asset},
			bootstrapErr:     fmt.Errorf("wrapped: %w", amcore.ErrSessionExpired),
		}
		_, err := native(t.Context(), c, "123", "alac", File{Path: filepath.Join(t.TempDir(), "out.m4v")})
		if !errors.Is(err, amcore.ErrSessionExpired) {
			t.Fatalf("err = %v, want ErrSessionExpired", err)
		}
	})

	t.Run("cooldown-429", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		resp, err := srv.Client().Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		coolErr := mediahttp.Failure(resp)
		_ = resp.Body.Close()

		c := &classicReviewClient{
			nativeTestClient: &nativeTestClient{Client: srv.Client()},
			seed:             seed,
			first:            &amcore.DispatchResult{ClassicAssets: asset},
			bootstrapErr:     coolErr,
		}
		_, err = native(t.Context(), c, "123", "alac", File{Path: filepath.Join(t.TempDir(), "out.m4v")})
		if st, ok := mediahttp.Cooldown(err); !ok || st.StatusCode != http.StatusTooManyRequests || st.RetryAfter != 9*time.Second {
			t.Fatalf("err = %v, cooldown = (%+v, %v), want 429 RetryAfter=9s", err, st, ok)
		}
	})

	t.Run("device-limit-and-post-selection-fallback", func(t *testing.T) {
		// Bootstrap ErrDeviceLimitReached must surface immediately without being masked.
		cLimit := &classicReviewClient{
			nativeTestClient: &nativeTestClient{Client: http.DefaultClient},
			seed:             seed,
			first:            &amcore.DispatchResult{ClassicAssets: asset},
			bootstrapErr:     fmt.Errorf("wrapped: %w", amcore.ErrDeviceLimitReached),
		}
		_, err := native(t.Context(), cLimit, "123", "alac", File{Path: filepath.Join(t.TempDir(), "out.m4v")})
		if !errors.Is(err, amcore.ErrDeviceLimitReached) {
			t.Fatalf("err = %v, want ErrDeviceLimitReached", err)
		}

		// Non-terminating bootstrap error (e.g. 3076) must not be swallowed into "seed not configured".
		c3076 := &classicReviewClient{
			nativeTestClient: &nativeTestClient{Client: http.DefaultClient},
			seed:             seed,
			first:            &amcore.DispatchResult{ClassicAssets: asset},
			bootstrapErr:     errors.New("regional 3076 refused"),
		}
		_, err = native(t.Context(), c3076, "123", "alac", File{Path: filepath.Join(t.TempDir(), "out.m4v")})
		if err == nil || !strings.Contains(err.Error(), "regional 3076 refused") {
			t.Fatalf("bootstrap error lost: %v", err)
		}

		// Classic root cause must be preserved even when fallback stream selection succeeds and key fetch fails.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-alac-stereo-48000-24\"\nmedia.m3u8\n")
			default:
				io.WriteString(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://k/1\"\n#EXT-X-MAP:URI=\"f.mp4\"\n#EXTINF:1,\nf.mp4\n")
			}
		}))
		defer srv.Close()
		seedWithFB, _ := classic.NewClassicSeedContext(classic.SeedContextOptions{FallbackSeed: make([]byte, 384)})
		cPost := &classicReviewClient{
			nativeTestClient: &nativeTestClient{Client: srv.Client(), keyErr: errors.New("fixture key unavailable")},
			seed:             seedWithFB,
			first:            &amcore.DispatchResult{MasterURL: srv.URL + "/master.m3u8", ClassicAssets: asset},
		}
		_, err = native(t.Context(), cPost, "123", "alac", File{Path: filepath.Join(t.TempDir(), "out.m4v")})
		if err == nil || !strings.Contains(err.Error(), "classic path failed") || !strings.Contains(err.Error(), "fixture key unavailable") {
			t.Fatalf("post-selection fallback lost classic error: %v", err)
		}
	})
}

func TestFetchClassicAssetRetrySizeCapAndProgress(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/retry":
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte("0123456789"))
		case "/oversize":
			_, _ = w.Write([]byte("0123456789ABCDEF"))
		}
	}))
	defer srv.Close()

	var progressCalls int
	var lastWritten, lastTotal int64
	got, err := fetchClassicAsset(t.Context(), srv.Client(), srv.URL+"/retry", nil, 10, func(w, tot int64) {
		progressCalls++
		lastWritten, lastTotal = w, tot
	})
	if err != nil || string(got) != "0123456789" || attempts.Load() != 2 || progressCalls == 0 || lastWritten != 10 || lastTotal != 10 {
		t.Fatalf("retry/progress got=%q err=%v attempts=%d prog=(%d,%d/%d)", got, err, attempts.Load(), progressCalls, lastWritten, lastTotal)
	}
	if _, err := fetchClassicAsset(t.Context(), srv.Client(), srv.URL+"/oversize", nil, 10, nil); err == nil {
		t.Fatal("expected error when classic asset exceeds expectedSize")
	}
}

func TestNativeHLSBodyClearsClientTimeoutAndKeepsPlaylistAndContextTimeouts(t *testing.T) {
	t.Parallel()

	audio, initLen := nativeTestAudio(t)
	audioBytes := audio.Bytes()
	const contentKey = "skd://itunes.apple.com/P123/s1/e1/c22"

	var slowPlaylist atomic.Bool
	var slowMediaDelay atomic.Int64 // milliseconds
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			if slowPlaylist.Load() {
				select {
				case <-time.After(300 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AUDIO=\"audio-stereo-256\"\nmedia.m3u8\n")
		case "/media.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\"\n#EXT-X-MAP:URI=\"file.mp4\",BYTERANGE=\"%d@0\"\n#EXTINF:1,\n#EXT-X-BYTERANGE:%d@%d\nfile.mp4\n",
				contentKey, initLen, len(audioBytes)-initLen, initLen)
		case "/file.mp4":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(audioBytes)))
			w.WriteHeader(http.StatusOK)
			half := len(audioBytes) / 2
			_, _ = w.Write(audioBytes[:half])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if d := time.Duration(slowMediaDelay.Load()) * time.Millisecond; d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = w.Write(audioBytes[half:])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hc := srv.Client()
	hc.Timeout = 80 * time.Millisecond

	// 1) Slow media body (160ms > Client.Timeout 80ms) must SUCCEED because body client clears Timeout = 0.
	slowMediaDelay.Store(160)
	c := &nativeTestClient{Client: hc, master: srv.URL + "/master.m3u8"}
	dst := File{Path: filepath.Join(t.TempDir(), "slow-body.m4a")}
	if res, err := native(t.Context(), c, "123", "aac", dst); err != nil || res.Bytes == 0 {
		t.Fatalf("slow HLS body failed despite Timeout=0: res=%+v err=%v", res, err)
	}

	// 2) Caller ctx deadline (50ms) must still abort slow media body cleanly.
	slowMediaDelay.Store(400)
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelShort()
	if _, err := native(ctxShort, c, "123", "aac", File{Path: filepath.Join(t.TempDir(), "ctx-deadline.m4a")}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller ctx deadline err = %v, want context.DeadlineExceeded", err)
	}

	// 3) Playlist fetch keeps bounded Client.Timeout (80ms) and fails when playlist stalls 300ms.
	slowPlaylist.Store(true)
	slowMediaDelay.Store(0)
	if _, err := native(t.Context(), c, "123", "aac", File{Path: filepath.Join(t.TempDir(), "slow-pl.m4a")}); err == nil {
		t.Fatal("expected slow playlist fetch to hit Client.Timeout")
	}
}

func TestNativeClassicFallbackUsesErrDecryptNotStringMatch(t *testing.T) {
	t.Parallel()

	seed, err := classic.NewClassicSeedContext(classic.SeedContextOptions{
		FallbackSeed: bytes.Repeat([]byte{0x22}, 384),
	})
	if err != nil {
		t.Fatal(err)
	}
	vidKey := bytes.Repeat([]byte{0x11}, 16)
	vidIV := bytes.Repeat([]byte{0x22}, 16)
	trackKeys := map[string]classic.TrackKey{"video": {Key: vidKey, IV: vidIV}}
	classicPlain := append(bytes.Repeat([]byte("H"), 16), bytes.Repeat([]byte("V"), 64)...)
	validMP4 := makeEncryptedClassicMP4(t, vidKey, vidIV, classicPlain)
	corruptMP4 := []byte("corrupt-not-mp4-container")

	var hits1080, hits720 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-1080.m4v":
			hits1080.Add(1)
			_, _ = w.Write(corruptMP4)
		case "/good-720.m4v":
			hits720.Add(1)
			_, _ = w.Write(validMP4)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) 1080p fails decryption with classic.ErrDecrypt -> nativeClassic tries 720p and succeeds.
	disp := &amcore.DispatchResult{
		Title: "Native Classic",
		ClassicAssets: []classic.ClassicAsset{
			{Flavor: "1080p", URL: srv.URL + "/bad-1080.m4v", FileSize: int64(len(corruptMP4)), TrackKeys: trackKeys},
			{Flavor: "720p", URL: srv.URL + "/good-720.m4v", FileSize: int64(len(validMP4)), TrackKeys: trackKeys},
		},
	}
	cl := &classicReviewClient{
		nativeTestClient: &nativeTestClient{Client: srv.Client()},
		seed:             seed,
		first:            disp,
	}
	outPath := filepath.Join(t.TempDir(), "native-classic.m4v")
	res, err := native(t.Context(), cl, "123", "best", File{Path: outPath})
	if err != nil {
		t.Fatalf("nativeClassic ErrDecrypt fallback failed: %v", err)
	}
	if res.Bytes <= 0 || hits1080.Load() != 1 || hits720.Load() != 1 {
		t.Fatalf("fallback res=%+v hits=(%d,%d)", res, hits1080.Load(), hits720.Load())
	}

	// 2) File I/O error (os.ErrExist on a path containing "classic:") must abort immediately
	// without falling back to the second flavor.
	hits1080.Store(0)
	hits720.Store(0)
	dispTwo := &amcore.DispatchResult{
		Title: "Exist Classic",
		ClassicAssets: []classic.ClassicAsset{
			{Flavor: "1080p", URL: srv.URL + "/good-720.m4v", FileSize: int64(len(validMP4)), TrackKeys: trackKeys},
			{Flavor: "720p", URL: srv.URL + "/bad-1080.m4v", FileSize: int64(len(corruptMP4)), TrackKeys: trackKeys},
		},
	}
	clExist := &classicReviewClient{
		nativeTestClient: &nativeTestClient{Client: srv.Client()},
		seed:             seed,
		first:            dispTwo,
	}
	subDir := "classic:"
	if runtime.GOOS == "windows" {
		subDir = "classic-dir"
	}
	classicDir := filepath.Join(t.TempDir(), subDir)
	if err := os.MkdirAll(classicDir, 0o700); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(classicDir, "out.m4v")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := native(t.Context(), clExist, "123", "best", File{Path: existing}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing file err = %v, want os.ErrExist", err)
	}
	if hits720.Load() != 1 || hits1080.Load() != 0 {
		t.Fatalf("non-decrypt error must abort without fallback: hits720=%d hits1080=%d", hits720.Load(), hits1080.Load())
	}
}

type nonComparableRoundTripper func(*http.Request) (*http.Response, error)

func (fn nonComparableRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestClassicHTTPClientHandlesNonComparableRoundTripper(t *testing.T) {
	t.Parallel()
	// Function-typed http.RoundTripper values panic on == / != comparison.
	base := &http.Client{
		Timeout: 30 * time.Second,
		Transport: nonComparableRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}),
	}
	mediaHC, cleanup := classicHTTPClient(base)
	defer cleanup()
	if mediaHC.Timeout != 0 {
		t.Fatalf("mediaHC.Timeout = %v, want 0", mediaHC.Timeout)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid/media", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := mediaHC.Do(req)
	if err != nil {
		t.Fatalf("mediaHC.Do with non-comparable RoundTripper: %v", err)
	}
	_ = resp.Body.Close()
}
