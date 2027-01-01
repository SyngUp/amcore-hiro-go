package ampapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func makeTestJWT(kid string, exp time.Time) string {
	hdr, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256", "kid": kid})
	pay, _ := json.Marshal(map[string]any{"iss": "AMPWebPlay", "exp": exp.Unix()})
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig-bytes-placeholder"))
}

func TestCheckRedirectBlocksDisallowedHostHTTPAndLimit(t *testing.T) {
	allowed := map[string]struct{}{
		"amp-api.music.apple.com": {},
		"play.music.apple.com":    {},
	}
	check := makeCheckRedirect(allowed, false)

	origAuthed, _ := http.NewRequest("GET", "https://amp-api.music.apple.com/v1/me/storefront", nil)
	origAuthed.Header.Set("Authorization", "Bearer tok")
	origAuthed.Header.Set("Media-User-Token", "secret-mut")

	// 1. Non-HTTPS redirect blocked and credentials stripped.
	httpReq, _ := http.NewRequest("GET", "http://amp-api.music.apple.com/v1/me/storefront", nil)
	httpReq.Header = origAuthed.Header.Clone()
	if err := check(httpReq, []*http.Request{origAuthed}); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("non-HTTPS redirect err = %v, want ErrRedirectDisallowed", err)
	}
	if httpReq.Header.Get("Authorization") != "" || httpReq.Header.Get("Media-User-Token") != "" {
		t.Fatalf("credentials were not stripped on blocked HTTP redirect: %v", httpReq.Header)
	}

	// 2. Redirect off allowed Apple API hosts blocked and credentials stripped.
	evilReq, _ := http.NewRequest("GET", "https://evil.example/steal", nil)
	evilReq.Header = origAuthed.Header.Clone()
	if err := check(evilReq, []*http.Request{origAuthed}); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("disallowed host redirect err = %v, want ErrRedirectDisallowed", err)
	}
	if evilReq.Header.Get("Authorization") != "" || evilReq.Header.Get("Media-User-Token") != "" {
		t.Fatalf("credentials leaked on disallowed host redirect: %v", evilReq.Header)
	}

	// 3. Redirect between two allowed Apple API hosts preserves auth.
	okReq, _ := http.NewRequest("GET", "https://play.music.apple.com/redirected", nil)
	if err := check(okReq, []*http.Request{origAuthed}); err != nil {
		t.Fatalf("allowed Apple API redirect failed: %v", err)
	}
	if okReq.Header.Get("Authorization") != "Bearer tok" || okReq.Header.Get("Media-User-Token") != "secret-mut" {
		t.Fatalf("auth headers missing after allowed redirect: %v", okReq.Header)
	}

	// 4. Exceeding 5 redirects fails with ErrRedirectLimit.
	via := []*http.Request{origAuthed, origAuthed, origAuthed, origAuthed, origAuthed}
	if err := check(okReq, via); !errors.Is(err, ErrRedirectLimit) {
		t.Fatalf("redirect limit err = %v, want ErrRedirectLimit", err)
	}

	// 5. End-to-end TLS server redirecting to an unallowed host blocks the request.
	evilSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("evil server should never be contacted, got auth=%q", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	apiSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect to localhost while allowed host is 127.0.0.1.
		target := strings.Replace(evilSrv.URL, "127.0.0.1", "localhost", 1)
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer apiSrv.Close()

	c := NewClient(Config{
		HTTPClient: apiSrv.Client(),
		APIBase:    apiSrv.URL,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})
	if _, err := c.AccountStorefront(context.Background(), "mut-secret"); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("end-to-end disallowed redirect err = %v, want ErrRedirectDisallowed", err)
	}
}

func TestRequestGate429CooldownAndRetry(t *testing.T) {
	var hits atomic.Int32
	var receivedBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedBodies = append(receivedBodies, string(b))
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"songList":[{"assets":[{"URL":"https://aod-blobstore.apple.com/upload.m4a","metadata":{"fileExtension":"m4a"}}]}]}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		WebPlaybackURL:    srv.URL,
		AllowInsecureHTTP: true,
		RetryDelay:        func(http.Header) time.Duration { return 25 * time.Millisecond },
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	start := time.Now()
	assetURL, err := c.UploadAsset(context.Background(), "user-tok", "i.12345")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("UploadAsset after 429 retry failed: %v", err)
	}
	if assetURL != "https://aod-blobstore.apple.com/upload.m4a" {
		t.Fatalf("assetURL = %q", assetURL)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}
	if elapsed < 20*time.Millisecond {
		t.Fatalf("429 cooldown was not honored (elapsed %v)", elapsed)
	}
	// Verify POST body was rewound via GetBody on the 429 retry.
	if len(receivedBodies) != 2 || receivedBodies[0] != receivedBodies[1] || !strings.Contains(receivedBodies[1], `"i.12345"`) {
		t.Fatalf("POST bodies across 429 retry = %q", receivedBodies)
	}

	// Verify Penalize clamps oversized Retry-After to MaxCooldown (60s).
	gate := NewRequestGate(2, 10, 10)
	gate.Penalize(10 * time.Minute)
	remaining := gate.CooldownRemaining("")
	if remaining > MaxCooldown+time.Second || remaining < MaxCooldown-2*time.Second {
		t.Fatalf("clamped cooldown = %v, want ~%v", remaining, MaxCooldown)
	}
}

func TestCatalogGateRecoveryAfter429(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, adaptive := range []bool{false, true} {
			gate := NewRequestGate(1, 10, 1)
			if adaptive {
				gate.EnableAdaptiveRate(1, 10)
			}
			first := true
			status := http.StatusOK
			transport := storefrontTransport(func(req *http.Request) (*http.Response, error) {
				if first {
					first = false
					return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"2"}}}, nil
				}
				return &http.Response{StatusCode: status, Request: req, Body: http.NoBody}, nil
			})
			c := NewClient(Config{
				Gate:       gate,
				HTTPClient: &http.Client{Transport: transport},
				DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
					return "dev", time.Time{}, nil
				},
			})
			// The retry is the first healthy sample. Fast storefront misses
			// still count for pacing, but must remain 404s to the caller.
			for n := 1; n <= 80; n++ {
				status = http.StatusOK
				if n%2 == 0 {
					status = http.StatusNotFound
				}
				_, _, err := c.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/us/songs/1"})
				if (status == 200 && err != nil) || (status == 404 && !IsNotFound(err)) {
					t.Fatalf("status %d: unexpected error %v", status, err)
				}
				want := 10.0
				if adaptive {
					want = 5 + 0.5*float64(n/8)
				}
				if got := gate.CurrentRate(); got != want {
					t.Fatalf("adaptive=%t after %d responses: rate=%v, want %v", adaptive, n, got, want)
				}
			}
		}
	})
}

func TestScrapeWebTokenIndexDashAndWebPlayKidAnd401Retry(t *testing.T) {
	decoyJWT := makeTestJWT("OtherKid", time.Now().Add(2*time.Hour))
	token1 := makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour))
	token2 := makeTestJWT("WebPlayKid", time.Now().Add(8*time.Hour))
	var scrapeCount atomic.Int32
	var apiCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			// Includes both index- and index~ scripts; first bundle has no JWT, second has decoy + WebPlayKid.
			_, _ = w.Write([]byte(`<script src="/assets/index-empty123.js"></script><script src="/assets/index~main456.js"></script>`))
		case "/assets/index-empty123.js":
			_, _ = w.Write([]byte(`console.log("no token here");`))
		case "/assets/index~main456.js":
			n := scrapeCount.Add(1)
			tok := token1
			if n >= 2 {
				tok = token2
			}
			_, _ = fmt.Fprintf(w, `const build="2644.9.0-external"; const decoy="%s"; const real="%s";`, decoyJWT, tok)
		case "/v1/me/storefront":
			n := apiCalls.Add(1)
			if n == 1 {
				if r.Header.Get("Authorization") != "Bearer "+token1 {
					t.Errorf("first call auth = %q, want token1", r.Header.Get("Authorization"))
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+token2 {
				t.Errorf("retry auth = %q, want token2", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"jp"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		WebPlayerBase:     srv.URL,
		AllowInsecureHTTP: true,
	})

	sf, err := c.AccountStorefront(context.Background(), "mut-1")
	if err != nil {
		t.Fatalf("AccountStorefront failed: %v", err)
	}
	if sf != "jp" {
		t.Fatalf("storefront = %q, want jp", sf)
	}
	if scrapeCount.Load() != 2 || apiCalls.Load() != 2 {
		t.Fatalf("scrapes=%d apiCalls=%d, want 2 and 2", scrapeCount.Load(), apiCalls.Load())
	}
	if got := c.WebBuild(); got != "2644.9.0-external" {
		t.Fatalf("WebBuild() = %q, want 2644.9.0-external", got)
	}
	if exp, ok := ParseJWTExpiry(token1); !ok || time.Until(exp) < 5*time.Hour {
		t.Fatalf("ParseJWTExpiry = %v, %v", exp, ok)
	}
}

func TestAccountStorefrontMultiAccountMapIsolation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.Header.Get("Media-User-Token") {
		case "token-us":
			_, _ = w.Write([]byte(`{"data":[{"id":"us"}]}`))
		case "token-jp":
			_, _ = w.Write([]byte(`{"data":[{"id":"jp"}]}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// Interleave two accounts repeatedly; each should only call Apple once.
	for i := 0; i < 4; i++ {
		if sf, err := c.AccountStorefront(context.Background(), "token-us"); err != nil || sf != "us" {
			t.Fatalf("iter %d us = %q, %v", i, sf, err)
		}
		if sf, err := c.AccountStorefront(context.Background(), "token-jp"); err != nil || sf != "jp" {
			t.Fatalf("iter %d jp = %q, %v", i, sf, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("storefront HTTP hits = %d, want 2 (no single-slot cache thrashing)", hits.Load())
	}
}

func TestUploadAssetFailureTypeSemantics(t *testing.T) {
	var responseBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Apple-Music-User-Token") != "mut" {
			t.Errorf("missing X-Apple-Music-User-Token")
		}
		_, _ = w.Write([]byte(responseBody))
	}))
	defer srv.Close()

	c := NewClient(Config{
		WebPlaybackURL:    srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 2002 => token rejected, NOT region unavailable.
	responseBody = `{"failureType":"2002","customerMessage":"Session expired"}`
	_, err := c.UploadAsset(context.Background(), "mut", "i.111")
	if !IsUserTokenRejected(err) || IsRegionUnavailable(err) || !strings.Contains(err.Error(), "Session expired") {
		t.Fatalf("2002 err = %v (rejected=%v region=%v)", err, IsUserTokenRejected(err), IsRegionUnavailable(err))
	}

	// 3076 & 3077 => region unavailable, NOT token rejected!
	for _, ft := range []string{`3076`, `"3077"`} {
		responseBody = fmt.Sprintf(`{"failureType":%s,"customerMessage":"Not available in this storefront"}`, ft)
		_, err = c.UploadAsset(context.Background(), "mut", "i.111")
		if IsUserTokenRejected(err) {
			t.Fatalf("failureType %s must NOT be classified as UserTokenRejected: %v", ft, err)
		}
		if !IsRegionUnavailable(err) || !strings.Contains(err.Error(), "Not available in this storefront") {
			t.Fatalf("failureType %s err = %v (region=%v)", ft, err, IsRegionUnavailable(err))
		}
	}

	// Unencrypted m4a blobstore asset succeeds.
	responseBody = `{"songList":[{"artworkURL":"https://store-035.blobstore.apple.com/art/image","assets":[{"URL":"https://aod-blobstore.apple.com/drm.m4p","metadata":{"fileExtension":"m4p"}},{"URL":"https://aod-blobstore.apple.com/track.m4a","metadata":{"fileExtension":"m4a","itemName":"Track 1","artistName":"Artist","playlistName":"Album","playlistArtistName":"Album Artist","genre":"Electronic","trackNumber":1,"trackCount":7,"discNumber":1,"discCount":1,"year":2026,"duration":16000,"bitRate":256,"sampleRate":44100}}]}]}`
	got, err := c.UploadAsset(context.Background(), "mut", "i.111")
	if err != nil || got != "https://aod-blobstore.apple.com/track.m4a" {
		t.Fatalf("UploadAsset = %q, %v", got, err)
	}
	info, err := c.UploadAssetInfo(context.Background(), "mut", "i.111")
	if err != nil {
		t.Fatalf("UploadAssetInfo: %v", err)
	}
	if info.URL != "https://aod-blobstore.apple.com/track.m4a" || info.FileExtension != "m4a" ||
		info.ArtworkURL != "https://store-035.blobstore.apple.com/art/image" ||
		info.Name != "Track 1" || info.AlbumName != "Album" || info.AlbumArtist != "Album Artist" ||
		info.DurationMS != 16000 || info.BitRate != 256000 || info.SampleRate != 44100 || info.Year != 2026 {
		t.Fatalf("UploadAssetInfo = %+v", info)
	}

	// Non-m4p uploaded asset (e.g. mp3) is also accepted while m4p is skipped.
	responseBody = `{"songList":[{"assets":[{"URL":"https://store-035.blobstore.apple.com/track.mp3","metadata":{"fileExtension":"mp3","bitRate":320,"sampleRate":44100}}]}]}`
	info, err = c.UploadAssetInfo(context.Background(), "mut", "i.222")
	if err != nil || info.FileExtension != "mp3" || info.BitRate != 320000 {
		t.Fatalf("UploadAssetInfo(mp3) = %+v, %v", info, err)
	}

	if !IsLibraryAlbumID("l.abc123") || IsLibraryAlbumID("l.") || IsLibraryAlbumID("12345") {
		t.Fatal("IsLibraryAlbumID mismatch")
	}
	if !IsLibraryPlaylistID("p.abc123") || IsLibraryPlaylistID("p.") || IsLibraryPlaylistID("pl.u-abc123") {
		t.Fatal("IsLibraryPlaylistID mismatch")
	}
}

func TestSongLyricsSyllableFallbackAndConfigurableScript(t *testing.T) {
	var seenQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/v1/catalog/jp/songs/100/syllable-lyrics":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/catalog/jp/songs/100/lyrics":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"ttml":"<tt><body><p begin=\"1\">fallback</p></body></tt>"}}]}`))
		case "/v1/catalog/jp/songs/200/syllable-lyrics":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"ttmlLocalizations":"<tt><body><p begin=\"1\">word</p></body></tt>"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 1. Syllable 404 falls back automatically to /lyrics, honoring custom lang + script.
	doc, err := c.SongLyrics(context.Background(), "mut", "jp", "100", LyricsOptions{Language: "zh-Hans-CN", Script: "ja-Latn"})
	if err != nil || !strings.Contains(doc, "fallback") {
		t.Fatalf("fallback SongLyrics = %q, %v", doc, err)
	}
	if len(seenQueries) != 2 || !strings.Contains(seenQueries[0], "l%5Bscript%5D=ja-Latn") || !strings.Contains(seenQueries[1], "/lyrics?") {
		t.Fatalf("queries = %q", seenQueries)
	}

	// 2. Empty script omits l[script].
	seenQueries = nil
	doc, err = c.SongLyrics(context.Background(), "mut", "jp", "200", LyricsOptions{Language: "en-US"})
	if err != nil || !strings.Contains(doc, "word") {
		t.Fatalf("direct syllable SongLyrics = %q, %v", doc, err)
	}
	if len(seenQueries) != 1 || strings.Contains(seenQueries[0], "script") {
		t.Fatalf("empty script should omit l[script], got %q", seenQueries)
	}
}

func TestSongLyricsFallbackErrorHandling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/songs/1/syllable-lyrics":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/catalog/us/songs/1/lyrics":
			w.WriteHeader(http.StatusForbidden)
		case "/v1/catalog/us/songs/2/syllable-lyrics":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/catalog/us/songs/2/lyrics":
			w.WriteHeader(http.StatusInternalServerError)
		case "/v1/catalog/us/songs/3/syllable-lyrics":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/catalog/us/songs/3/lyrics":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/catalog/us/songs/4/syllable-lyrics":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/catalog/us/songs/4/lyrics":
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 404 on syllable-lyrics + 403 on lyrics -> return 403 (token rejected), not 404.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "1", LyricsOptions{}); !IsUserTokenRejected(err) || IsNotFound(err) {
		t.Fatalf("404->403 err = %v, want token-rejected 403", err)
	}

	// Empty on syllable-lyrics + 500 on lyrics -> return 500, not ErrNoLyrics.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "2", LyricsOptions{}); err == nil || errors.Is(err, ErrNoLyrics) {
		t.Fatalf("empty->500 err = %v, want 500 error", err)
	}

	// 404 on syllable-lyrics + empty on lyrics -> preserve original 404.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "3", LyricsOptions{}); !IsNotFound(err) {
		t.Fatalf("404->empty err = %v, want original 404", err)
	}

	// Empty on syllable-lyrics + 404 on lyrics -> preserve original ErrNoLyrics.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "4", LyricsOptions{}); !errors.Is(err, ErrNoLyrics) {
		t.Fatalf("empty->404 err = %v, want original ErrNoLyrics", err)
	}
}

func TestSongsBatchChunkingCatalogAndMotionArtwork(t *testing.T) {
	var batchCounts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/songs":
			ids := strings.Split(r.URL.Query().Get("ids"), ",")
			batchCounts = append(batchCounts, len(ids))
			data := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				data = append(data, map[string]any{
					"id":   id,
					"type": "songs",
					"attributes": map[string]any{
						"name":        "Song " + id,
						"audioTraits": []string{"lossless"},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/v1/catalog/us/albums/99":
			if r.URL.Query().Get("extend") == "editorialVideo" {
				_, _ = w.Write([]byte(`{"data":[{"attributes":{"editorialVideo":{"motionDetailSquare":{"video":"https://mvod.example/sq.m3u8","previewFrame":{"bgColor":"112233"}},"motionTallVideo3x4":{"video":"https://mvod.example/tall.m3u8"}}}}]}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 305 unique IDs (+ 1 duplicate) -> 2 requests of 300 and 5.
	ids := make([]string, 0, 306)
	for i := 1; i <= 305; i++ {
		ids = append(ids, fmt.Sprintf("%d", i))
	}
	ids = append(ids, "1") // duplicate
	songs, err := c.SongsBatch(context.Background(), "us", ids)
	if err != nil {
		t.Fatalf("SongsBatch failed: %v", err)
	}
	if len(songs) != 305 || len(batchCounts) != 2 || batchCounts[0] != 300 || batchCounts[1] != 5 {
		t.Fatalf("songs=%d batchCounts=%v", len(songs), batchCounts)
	}
	if songs[0].ID != "1" || songs[304].ID != "305" {
		t.Fatalf("order not preserved: first=%q last=%q", songs[0].ID, songs[304].ID)
	}

	motion, err := c.MotionArtwork(context.Background(), "us", "99")
	if err != nil || motion.Square != "https://mvod.example/sq.m3u8" || motion.Tall != "https://mvod.example/tall.m3u8" || motion.SquareColors.BgColor != "112233" {
		t.Fatalf("MotionArtwork = %+v, %v", motion, err)
	}

	// ParseURL & FormatArtworkURL checks.
	parsed, err := ParseURL("https://music.apple.com/jp/album/my-album/100?i=200", "song")
	if err != nil || parsed.Storefront != "jp" || parsed.Type != TypeSong || parsed.ID != "200" || parsed.TrackID != "200" {
		t.Fatalf("ParseURL = %+v, %v", parsed, err)
	}
	if got := FormatArtworkURL("https://is1.mzstatic.com/{w}x{h}bb.jpg", "png", "1400x1400"); got != "https://is1.mzstatic.com/1400x1400bb.png" {
		t.Fatalf("FormatArtworkURL = %q", got)
	}
}

func TestFormatArtworkURLSourceSizeAndQuality(t *testing.T) {
	t.Parallel()
	const (
		bbTpl  = "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/{w}x{h}bb.jpg"
		acTpl  = "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/{w}x{h}ac.jpg"
		acTok  = "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/{w}x{h}ac.{f}"
		ccTpl  = "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/{w}x{h}cc.jpg"
		scTpl  = "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/file.png/{w}x{h}SC.FPSL03.{f}?l=zh-Hans"
		tokTpl = "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/{w}x{h}{c}.{f}"
		qTpl   = "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/{w}x{h}{c}-{q}.{f}"
	)
	cases := []struct {
		name   string
		raw    string
		format string
		size   string
		want   string
	}{
		{"bb default jpg", bbTpl, "jpg", "5000x5000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/5000x5000bb.jpg"},
		{"bb jpg-100", bbTpl, "jpg-100", "5000x5000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/5000x5000bb-100.jpg"},
		{"bb original png", bbTpl, "png", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss.png"},
		{"bb original jpg-100", bbTpl, "jpg-100", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss-100.jpg"},
		{"bb original jpg", bbTpl, "jpg", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss.jpg"},
		{"bb 0x0ss alias", bbTpl, "png", "0x0ss", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss.png"},
		{"bb 0x0 alias", bbTpl, "jpg-100", "0x0", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss-100.jpg"},
		{"bb png ignores quality", bbTpl, "png-100", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss.png"},
		{"ac clamps 5000 to 2000", acTpl, "jpg", "5000x5000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.jpg"},
		{"ac clamps 3000 to 2000", acTpl, "jpg", "3000x3000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.jpg"},
		{"ac preserves smaller size", acTpl, "jpg", "1400x1400", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/1400x1400ac.jpg"},
		{"ac default empty size", acTpl, "jpg", "", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/600x600ac.jpg"},
		{"ac png rewrites ext", acTpl, "png", "5000x5000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.png"},
		{"ac jpg-100 quality", acTpl, "jpg-100", "5000x5000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac-100.jpg"},
		{"ac original stays ac at 2000", acTpl, "jpg", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.jpg"},
		{"ac original png", acTpl, "png", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.png"},
		{"ac non-square scales proportionally", acTpl, "jpg", "3000x1500", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x1000ac.jpg"},
		{"ac tokenized ext", acTok, "jpg-100", "5000x5000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac-100.jpg"},
		{"cc png rewrites ext", ccTpl, "png", "1400x1400", "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/1400x1400cc.png"},
		{"cc jpg-100 quality", ccTpl, "jpg-100", "3000x3000", "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/3000x3000cc-100.jpg"},
		{"cc original uses 0x0ss", ccTpl, "png", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/0x0ss.png"},
		{"cc tokenized original uses 0x0ss", "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/{w}x{h}cc.{f}", "png", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/0x0ss.png"},
		{"bf tokenized quality original uses 0x0ss", "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/{w}x{h}bf-{q}.{f}", "jpg-100", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/0x0ss-100.jpg"},
		{"ac unicode multiplication separator", acTpl, "jpg", "1400 × 1400", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/1400x1400ac.jpg"},
		{"ac asterisk separator clamped", acTpl, "jpg", "3000 * 3000", "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.jpg"},
		{"SC playlist keeps query and crop", scTpl, "png", "1400x1400", "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/file.png/1400x1400SC.FPSL03.png?l=zh-Hans"},
		{"tok original jpg-100", tokTpl, "jpg-100", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss-100.jpg"},
		{"tok original png", tokTpl, "png", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss.png"},
		{"qTpl original jpg-100", qTpl, "jpg-100", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss-100.jpg"},
		{"qTpl original default jpg", qTpl, "jpg", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/source/0x0ss.jpg"},
		{"literal url untouched", "https://is1-ssl.mzstatic.com/image/thumb/a.jpg", "jpg-100", ArtworkSizeOriginal, "https://is1-ssl.mzstatic.com/image/thumb/a.jpg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatArtworkURL(tc.raw, tc.format, tc.size); got != tc.want {
				t.Fatalf("FormatArtworkURL(%q, %q, %q) = %q, want %q", tc.raw, tc.format, tc.size, got, tc.want)
			}
		})
	}
}

func TestClampArtworkSize(t *testing.T) {
	t.Parallel()
	const (
		acTpl = "https://is1-ssl.mzstatic.com/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/{w}x{h}ac.jpg"
		bbTpl = "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/v4/aa/bb/cc/id/portrait.png/{w}x{h}bb.jpg"
	)
	cases := []struct {
		name       string
		url        string
		size       string
		srcW, srcH int
		want       string
	}{
		{"ac 3000px source caps at 2000", acTpl, "5000x5000", 3000, 3000, "2000x2000"},
		{"ac 1400px source caps at 2000", acTpl, "5000x5000", 1400, 1400, "2000x2000"},
		{"ac 1000px source caps at 1600", acTpl, "5000x5000", 1000, 1000, "1600x1600"},
		{"ac 600px source caps at 960", acTpl, "5000x5000", 600, 600, "960x960"},
		{"ac 600px unicode separator caps at 960", acTpl, "1400 × 1400", 600, 600, "960x960"},
		{"ac 600px empty size caps at 960", acTpl, "", 600, 600, "960x960"},
		{"ac 600px original caps at 960", acTpl, ArtworkSizeOriginal, 600, 600, "960x960"},
		{"ac preserves smaller requested size", acTpl, "600x600", 600, 600, "600x600"},
		{"ac unknown source caps at 2000", acTpl, "5000x5000", 0, 0, "2000x2000"},
		{"bb passthrough", bbTpl, "5000x5000", 600, 600, "5000x5000"},
		{"bb original passthrough", bbTpl, ArtworkSizeOriginal, 600, 600, ArtworkSizeOriginal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampArtworkSize(tc.url, tc.size, tc.srcW, tc.srcH); got != tc.want {
				t.Fatalf("ClampArtworkSize(%q, %q, %d, %d) = %q, want %q", tc.url, tc.size, tc.srcW, tc.srcH, got, tc.want)
			}
		})
	}
}

func TestFetchCoverDeduplicatesClampedArtistCompositeCandidates(t *testing.T) {
	t.Parallel()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if strings.Contains(r.URL.Path, "1400x1400ac.jpg") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok-ac"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := NewClient(Config{
		AllowInsecureHTTP: true,
		HTTPClient:        srv.Client(),
	})
	data, err := c.FetchCover(context.Background(), []string{
		srv.URL + "/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/{w}x{h}ac.jpg",
	}, "jpg", "5000x5000")
	if err != nil {
		t.Fatalf("FetchCover: %v", err)
	}
	if string(data) != "ok-ac" {
		t.Fatalf("FetchCover data = %q, want ok-ac", data)
	}
	want := []string{
		"/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/2000x2000ac.jpg",
		"/image/thumb/Music221/v4/aa/bb/cc/id/jacket.jpg/1400x1400ac.jpg",
	}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked = %v, want %v", asked, want)
	}

	// Clamped source cap (e.g. 960x960 for a 600px ac source) must never
	// fall back UP to 2000x2000/1400x1400 on 404.
	asked = nil
	srvSmall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/600x600ac.jpg") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok-600"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srvSmall.Close()
	cSmall := NewClient(Config{AllowInsecureHTTP: true, HTTPClient: srvSmall.Client()})
	data, err = cSmall.FetchCover(context.Background(), []string{
		srvSmall.URL + "/image/thumb/Music/jacket.jpg/{w}x{h}ac.jpg",
	}, "jpg", "960x960")
	if err != nil || string(data) != "ok-600" {
		t.Fatalf("FetchCover(960x960) = (%q, %v), want ok-600", data, err)
	}
	wantSmall := []string{
		"/image/thumb/Music/jacket.jpg/960x960ac.jpg",
		"/image/thumb/Music/jacket.jpg/600x600ac.jpg",
	}
	if !slices.Equal(asked, wantSmall) {
		t.Fatalf("small fallback asked = %v, want %v", asked, wantSmall)
	}
}

func TestAlbumAndArtistPreserveArtworkDimensions(t *testing.T) {
	t.Parallel()
	staticToken := func(context.Context, bool) (string, time.Time, error) {
		return makeTestJWT("WebPlayKid", time.Now().Add(time.Hour)), time.Now().Add(time.Hour), nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/catalog/cn/albums/6826052955":
			_, _ = w.Write([]byte(`{"data":[{"id":"6826052955","type":"albums","attributes":{"name":"ACE COMBAT 8","artistName":"PROJECT ACES","artwork":{"url":"https://is1-ssl.mzstatic.com/album/{w}x{h}bb.jpg","width":3000,"height":3000},"trackCount":1},"relationships":{"artists":{"data":[{"id":"1706238853","type":"artists","attributes":{"name":"PROJECT ACES","artwork":{"url":"https://is1-ssl.mzstatic.com/artist/{w}x{h}ac.jpg","width":600,"height":600}}}]},"tracks":{"data":[{"id":"6826052961","type":"songs","attributes":{"name":"Shadows","artistName":"PROJECT ACES","trackNumber":1,"discNumber":1},"relationships":{"artists":{"data":[{"id":"1706238853","type":"artists","attributes":{"name":"PROJECT ACES","artwork":{"url":"https://is1-ssl.mzstatic.com/artist/{w}x{h}ac.jpg","width":600,"height":600}}}]}}}]}}}]}`))
		case "/v1/catalog/cn/artists/1706238853":
			_, _ = w.Write([]byte(`{"data":[{"id":"1706238853","type":"artists","attributes":{"name":"PROJECT ACES","artwork":{"url":"https://is1-ssl.mzstatic.com/artist/{w}x{h}ac.jpg","width":1400,"height":1400}}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	c := NewClient(Config{
		APIBase:                srv.URL,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: staticToken,
		HTTPClient:             srv.Client(),
	})
	alb, err := c.Album(context.Background(), "cn", "6826052955")
	if err != nil {
		t.Fatalf("Album: %v", err)
	}
	if alb.ArtistArtworkWidth != 600 || alb.ArtistArtworkHeight != 600 {
		t.Fatalf("album artist artwork dims = %dx%d, want 600x600", alb.ArtistArtworkWidth, alb.ArtistArtworkHeight)
	}
	if len(alb.Tracks) != 1 || alb.Tracks[0].AlbumArtistArtworkWidth != 600 || alb.Tracks[0].AlbumArtistArtworkHeight != 600 ||
		alb.Tracks[0].ArtistArtworkWidth != 600 || alb.Tracks[0].ArtistArtworkHeight != 600 {
		t.Fatalf("track artist artwork dims = %+v, want 600x600", alb.Tracks)
	}
	ar, err := c.Artist(context.Background(), "cn", "1706238853")
	if err != nil {
		t.Fatalf("Artist: %v", err)
	}
	if ar.ArtworkWidth != 1400 || ar.ArtworkHeight != 1400 {
		t.Fatalf("artist artwork dims = %dx%d, want 1400x1400", ar.ArtworkWidth, ar.ArtworkHeight)
	}
}

func TestResolveNextURLAndInitialHopSecurity(t *testing.T) {
	var evilHit atomic.Bool
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	staticToken := func(context.Context, bool) (string, time.Time, error) {
		return makeTestJWT("WebPlayKid", time.Now().Add(time.Hour)), time.Now().Add(time.Hour), nil
	}

	// Production-like HTTPS client (AllowInsecureHTTP=false).
	strictClient := NewClient(Config{
		DeveloperTokenProvider: staticToken,
	})

	// Relative path resolves against DefaultAPIBase (allowed HTTPS host).
	got, err := strictClient.resolveNextURL("/v1/catalog/us/albums/1/tracks?offset=100")
	if err != nil {
		t.Fatalf("relative next URL rejected: %v", err)
	}
	if got != DefaultAPIBase+"/v1/catalog/us/albums/1/tracks?offset=100" {
		t.Fatalf("relative next URL = %q", got)
	}

	// Absolute HTTPS URL on an allowed Apple API host succeeds.
	if _, err := strictClient.resolveNextURL("https://api.music.apple.com/v1/catalog/us/albums/1/tracks?offset=100"); err != nil {
		t.Fatalf("allowed HTTPS host rejected: %v", err)
	}

	// Non-HTTPS scheme on allowed host is blocked when AllowInsecureHTTP is false.
	if _, err := strictClient.resolveNextURL("http://amp-api.music.apple.com/v1/catalog/us/albums/1/tracks?offset=100"); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("plaintext HTTP next URL err = %v, want ErrDisallowedURL", err)
	}

	// Absolute HTTPS URL to a disallowed host is blocked before any credentials leave the process.
	if _, err := strictClient.resolveNextURL("https://evil.example.com/v1/steal"); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("off-host HTTPS next URL err = %v, want ErrDisallowedURL", err)
	}

	// Scheme-relative URL is blocked.
	if _, err := strictClient.resolveNextURL("//evil.example.com/v1/steal"); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("scheme-relative next URL err = %v, want ErrDisallowedURL", err)
	}

	// End-to-end pagination test: page 1 returns a poisoned absolute `next` pointing to evilSrv.
	// Use a dedicated API host (localhost vs 127.0.0.1) so evilSrv is outside AllowedAPIHosts.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"1","type":"albums","attributes":{"name":"A"},"relationships":{"tracks":{"data":[{"id":"10","type":"songs","attributes":{"name":"T1"}}],"next":%q}}}]}`, evilSrv.URL+"/steal")
	}))
	defer apiSrv.Close()

	// Override APIBase to localhost (allowed) while evilSrv runs on 127.0.0.1 (disallowed).
	localBase := strings.Replace(apiSrv.URL, "127.0.0.1", "localhost", 1)
	c := NewClient(Config{
		APIBase:                localBase,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: staticToken,
		HTTPClient:             apiSrv.Client(),
	})

	_, err = c.Album(context.Background(), "us", "1")
	if !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("Album with poisoned pagination next err = %v, want ErrDisallowedURL", err)
	}
	if evilHit.Load() {
		t.Fatal("disallowed pagination host was contacted with credentials")
	}
}

func TestRefreshDeveloperToken(t *testing.T) {
	var calls atomic.Int32
	c := NewClient(Config{
		DeveloperTokenProvider: func(_ context.Context, forceRefresh bool) (string, time.Time, error) {
			n := calls.Add(1)
			if n == 1 && !forceRefresh {
				return "tok-v1", time.Now().Add(time.Hour), nil
			}
			return "tok-v2", time.Now().Add(time.Hour), nil
		},
	})
	tok1, err := c.DeveloperToken(context.Background())
	if err != nil || tok1 != "tok-v1" {
		t.Fatalf("DeveloperToken() = (%q, %v), want tok-v1", tok1, err)
	}
	tok2, err := c.RefreshDeveloperToken(context.Background(), tok1)
	if err != nil || tok2 != "tok-v2" {
		t.Fatalf("RefreshDeveloperToken() = (%q, %v), want tok-v2", tok2, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want 2", calls.Load())
	}
}

func TestAccountStorefrontCachesOnlyTheTokenThatSucceeded(t *testing.T) {
	t.Parallel()
	var old, newer atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Media-User-Token") == "new" {
			newer.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"id":"jp"}]}`)
			return
		}
		old.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c := NewClient(Config{APIBase: srv.URL, AllowInsecureHTTP: true, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
		return "dev", time.Time{}, nil
	}})
	ctx := WithUserTokenRefresh(t.Context(), "old", func(context.Context) (string, error) { return "new", nil })
	if sf, err := c.AccountStorefront(ctx, "old"); err != nil || sf != "jp" {
		t.Fatalf("renewed lookup: %q, %v", sf, err)
	}
	if _, err := c.AccountStorefront(t.Context(), "old"); !IsUserTokenRejected(err) {
		t.Fatalf("a rejected token inherited the new account's storefront: %v", err)
	}
	if sf, err := c.AccountStorefront(t.Context(), "new"); err != nil || sf != "jp" || old.Load() != 2 || newer.Load() != 1 {
		t.Fatalf("fresh lookup: %q, %v, reads old=%d new=%d", sf, err, old.Load(), newer.Load())
	}
}

type storefrontTransport func(*http.Request) (*http.Response, error)

func (fn storefrontTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestAccountStorefrontRenewsOnlyForRemainingWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var requests, renewals atomic.Int32
		transport := storefrontTransport(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			code := http.StatusOK
			if r.Header.Get("Media-User-Token") == "old" {
				<-release
				code = http.StatusForbidden
			}
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"jp"}]}`))}, nil
		})
		c := NewClient(Config{HTTPClient: &http.Client{Transport: transport}, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "dev", time.Time{}, nil }})
		start := func() (context.CancelFunc, <-chan error) {
			ctx, cancel := context.WithCancel(t.Context())
			ctx = WithUserTokenRefresh(ctx, "old", func(ctx context.Context) (string, error) { renewals.Add(1); return "new", ctx.Err() })
			done := make(chan error, 1)
			go func() { _, err := c.AccountStorefront(ctx, "old"); done <- err }()
			synctest.Wait()
			return cancel, done
		}
		cancel, first := start()
		stop, second := start()
		defer stop()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("first waiter: %v", err)
		}
		close(release)
		if err := <-second; err != nil || renewals.Load() != 1 || requests.Load() != 2 {
			t.Fatalf("second waiter: %v, renewals=%d, GETs=%d", err, renewals.Load(), requests.Load())
		}
	})
}

func TestWebPlayerReleasesPageBeforeBundle(t *testing.T) {
	t.Parallel()
	gate := NewRequestGate(1, 10, 1)
	var paths []string
	transport := storefrontTransport(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		body := `<script src="/assets/index-test.js"></script>`
		if len(paths) == 2 {
			body = makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	c := NewClient(Config{Gate: gate, HTTPClient: &http.Client{Transport: transport}})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := c.DeveloperToken(ctx); err != nil || len(paths) != 2 || gate.InFlight() != 0 {
		t.Fatalf("paths=%v, err=%v, in flight=%d", paths, err, gate.InFlight())
	}
}

func TestRequestTimingsSeparateReadinessAdmissionAndAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(1, 100, 1)
		var calls int
		c := NewClient(Config{
			DisableEdge: true, Gate: gate,
			DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
				time.Sleep(30 * time.Millisecond)
				return "test", time.Time{}, nil
			},
			RetryDelay: func(http.Header) time.Duration { return 100 * time.Millisecond },
			HTTPClient: &http.Client{Transport: storefrontTransport(func(*http.Request) (*http.Response, error) {
				time.Sleep(20 * time.Millisecond)
				calls++
				status := http.StatusOK
				if calls == 1 {
					status = http.StatusTooManyRequests
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})},
		})
		ctx, snapshot := WithRequestTimings(t.Context())
		if _, _, err := c.DoRaw(ctx, RequestOptions{PathOrURL: "/v1/catalog/us/songs/1"}); err != nil {
			t.Fatal(err)
		}
		got := snapshot()
		if got.Ready != 30*time.Millisecond || got.GateWait != 100*time.Millisecond || got.Request != 40*time.Millisecond || got.Attempts != 2 || got.RateLimited != 1 {
			t.Fatalf("timings=%+v", got)
		}
	})
}

func TestWebPlayerOverlapsRequiredBundleAndHTTP2PageTail(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(2, 10, 1)
		var bundles atomic.Int32
		transport := storefrontTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "" || req.URL.Path == "/" {
				reader, writer := io.Pipe()
				go func() {
					defer writer.Close()
					_, _ = io.WriteString(writer, `<script src="/assets/index-test.js"></script>`+strings.Repeat(" ", 64<<10))
					time.Sleep(300 * time.Millisecond)
					_, _ = io.WriteString(writer, `<script src="/assets/index-test.js"></script>`)
				}()
				return &http.Response{StatusCode: 200, ProtoMajor: 2, Body: reader}, nil
			}
			bundles.Add(1)
			time.Sleep(500 * time.Millisecond)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour))))}, nil
		})
		c := NewClient(Config{Gate: gate, HTTPClient: &http.Client{Transport: transport}})
		start := time.Now()
		if _, err := c.DeveloperToken(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 500*time.Millisecond || bundles.Load() != 1 || gate.InFlight() != 0 {
			t.Fatalf("elapsed=%v, bundle requests=%d, in flight=%d", elapsed, bundles.Load(), gate.InFlight())
		}
	})
}

func TestWebPlayerPageReadErrorCancelsAndJoinsBundle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := NewRequestGate(2, 10, 1)
		started := make(chan struct{})
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, `<script src="/assets/index-test.js"></script>`+strings.Repeat(" ", 64<<10))
			<-started
			writer.CloseWithError(io.ErrUnexpectedEOF)
		}()
		transport := storefrontTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "" || req.URL.Path == "/" {
				return &http.Response{StatusCode: 200, ProtoMajor: 2, Body: reader}, nil
			}
			close(started)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		c := NewClient(Config{Gate: gate, HTTPClient: &http.Client{Transport: transport}})
		if _, err := c.DeveloperToken(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) || gate.InFlight() != 0 {
			t.Fatalf("page error=%v, in flight=%d", err, gate.InFlight())
		}
	})
}
