package ampapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(tr.CloseIdleConnections)
	return NewClient(Config{
		HTTPClient:            &http.Client{Transport: tr},
		APIBase:               baseURL,
		WebPlaybackURL:        baseURL + "/webPlayback",
		WebPlaybackLicenseURL: baseURL + "/acquireWebPlaybackLicense",
		AllowInsecureHTTP:     true,
		RequestsPerSecond:     200,
		RequestBurst:          200,
		RetryDelay:            func(http.Header) time.Duration { return 5 * time.Millisecond },
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})
}

func TestDoRawDoJSONAuthRefreshCallbackAndErrors(t *testing.T) {
	var devRefresh atomic.Int32
	var userCalls atomic.Int32
	var gotMethods []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethods = append(gotMethods, r.Method+":"+r.URL.Path)
		switch r.URL.Path {
		case "/v1/me/test-refresh":
			if r.Header.Get("Authorization") == "Bearer dev-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Media-User-Token") == "stale-user-tok" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.Header.Get("Media-User-Token") != "fresh-user-tok" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/v1/catalog/us/fallback":
			if r.Header.Get("Media-User-Token") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"anon":true}`))
		case "/v1/catalog/us/err":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"title":"Invalid Parameter","detail":"sort key artistName not supported","code":"40007","status":"400"}]}`))
		case "/v1/me/mut":
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"meta":{"operation":{"songs":{"123":[{"id":"i.created"}]}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"method":"` + r.Method + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(_ context.Context, force bool) (string, time.Time, error) {
			if force || devRefresh.Add(1) > 1 {
				return "dev-2", time.Now().Add(time.Hour), nil
			}
			return "dev-1", time.Now().Add(time.Hour), nil
		},
	})

	// 1. 401 refreshes dev token, then 403 triggers OnUserTokenRejected callback.
	var res map[string]bool
	err := c.DoJSON(context.Background(), RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/test-refresh",
		MediaUserToken: "stale-user-tok",
		OnUserTokenRejected: func(_ context.Context, rejected string) (string, error) {
			userCalls.Add(1)
			if rejected != "stale-user-tok" {
				t.Errorf("rejected = %q, want stale-user-tok", rejected)
			}
			return "fresh-user-tok", nil
		},
	}, &res)
	if err != nil || !res["ok"] || userCalls.Load() != 1 {
		t.Fatalf("refresh flow failed: res=%v err=%v userCalls=%d", res, err, userCalls.Load())
	}

	// 2. AllowAnonymousFallback degrades on 403.
	var anon map[string]bool
	err = c.DoJSON(context.Background(), RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              "/v1/catalog/us/fallback",
		MediaUserToken:         "bad-user-tok",
		AllowAnonymousFallback: true,
	}, &anon)
	if err != nil || !anon["anon"] {
		t.Fatalf("anonymous fallback failed: anon=%v err=%v", anon, err)
	}

	// 3. Structured *RequestError parsing Apple's errors[] payload, matching both *RequestError and RequestError.
	err = c.DoJSON(context.Background(), RequestOptions{
		Method:    http.MethodGet,
		PathOrURL: "/v1/catalog/us/err",
	}, nil)
	var ptrErr *RequestError
	var valErr RequestError
	if !errors.As(err, &ptrErr) || !errors.As(err, &valErr) {
		t.Fatalf("errors.As failed for *RequestError / RequestError: %v", err)
	}
	if ptrErr.StatusCode != 400 || ptrErr.Code != "40007" || ptrErr.Title != "Invalid Parameter" ||
		ptrErr.Detail != "sort key artistName not supported" || !strings.Contains(ptrErr.Error(), "artistName") {
		t.Fatalf("parsed RequestError = %+v", ptrErr)
	}

	// 4. POST (202 with JSON), PUT, PATCH, DELETE (204).
	var opDoc Document
	if err := c.DoJSON(context.Background(), RequestOptions{Method: http.MethodPost, PathOrURL: "/v1/me/mut", Body: map[string]string{"a": "b"}}, &opDoc); err != nil {
		t.Fatalf("POST 202 JSON failed: %v", err)
	}
	if got := opDoc.OperationID("songs", "123"); got != "i.created" {
		t.Fatalf("OperationID = %q, want i.created", got)
	}
	for _, m := range []string{http.MethodPut, http.MethodPatch} {
		var out map[string]string
		if err := c.DoJSON(context.Background(), RequestOptions{Method: m, PathOrURL: "/v1/me/mut", Body: map[string]int{"v": 1}}, &out); err != nil || out["method"] != m {
			t.Fatalf("%s failed: out=%v err=%v", m, out, err)
		}
	}
	if err := c.DoJSON(context.Background(), RequestOptions{Method: http.MethodDelete, PathOrURL: "/v1/me/mut"}, nil); err != nil {
		t.Fatalf("DELETE 204 failed: %v", err)
	}

	// 5. Off-host URL is blocked.
	if _, _, err := c.DoRaw(context.Background(), RequestOptions{PathOrURL: "https://evil.example/v1/steal"}); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("off-host DoRaw err = %v, want ErrDisallowedURL", err)
	}
}

func TestValidateAndParseMediaUserToken(t *testing.T) {
	valid := "Atza|IwEBI" // invalid char '|'
	if err := ValidateMediaUserToken(valid + "1234567890"); err == nil {
		t.Fatal("expected error for pipe character")
	} else if strings.Contains(err.Error(), valid) {
		t.Fatalf("ValidateMediaUserToken leaked raw token in error: %v", err)
	}

	secretShort := "shortsecret123"
	if err := ValidateMediaUserToken(secretShort); !errors.Is(err, ErrInvalidMediaUserToken) {
		t.Fatalf("short token err = %v, want ErrInvalidMediaUserToken", err)
	} else if strings.Contains(err.Error(), secretShort) {
		t.Fatalf("ValidateMediaUserToken leaked short token: %v", err)
	}

	good := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789+/=-_"
	if err := ValidateMediaUserToken(good); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	if err := ValidateMediaUserToken(strings.Repeat("a", 4097)); !errors.Is(err, ErrInvalidMediaUserToken) {
		t.Fatalf("oversized token err = %v, want ErrInvalidMediaUserToken", err)
	}

	cases := []struct {
		in   string
		want string
	}{
		{good, good},
		{`"` + good + `"`, good},
		{`'` + good + `'`, good},
		{`Cookie: foo=bar; media-user-token=ABC%2BDEF%2FGHI%3D123456; other=1`, `ABC+DEF/GHI=123456`},
		{`media-user-token="ABC+DEF/GHI=123456"; path=/`, `ABC+DEF/GHI=123456`},
		{`   `, ``},
	}
	for _, tc := range cases {
		if got := ParseMediaUserToken(tc.in); got != tc.want {
			t.Fatalf("ParseMediaUserToken(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPostWebPlaybackAndCheckPlaybackError(t *testing.T) {
	var bodies []string
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if r.Header.Get("X-Apple-Music-User-Token") != "user-mut" {
			t.Errorf("missing X-Apple-Music-User-Token header")
		}
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"songList":[{"hls-playlist-url":"https://aod.example/master.m3u8"}]}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	var out struct {
		SongList []struct {
			URL string `json:"hls-playlist-url"`
		} `json:"songList"`
	}
	err := c.PostWebPlayback(context.Background(), "", "user-mut", map[string]string{"salableAdamId": "123"}, &out)
	if err != nil || len(out.SongList) != 1 || out.SongList[0].URL != "https://aod.example/master.m3u8" {
		t.Fatalf("PostWebPlayback = %+v, %v", out, err)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("POST body not rewound across 429 retry: %q", bodies)
	}

	if err := CheckPlaybackError(nil, ""); err != nil {
		t.Fatalf("nil failureType returned %v", err)
	}
	if err := CheckPlaybackError(json.RawMessage("null"), ""); err != nil {
		t.Fatalf("null failureType returned %v", err)
	}
	if err := CheckPlaybackError(2002, "expired"); !IsUserTokenRejected(err) || IsRegionUnavailable(err) {
		t.Fatalf("int 2002 err = %v", err)
	}
	if err := CheckPlaybackError("3076", "region"); IsUserTokenRejected(err) || !IsRegionUnavailable(err) {
		t.Fatalf("string 3076 err = %v", err)
	}
	if err := CheckPlaybackError(json.RawMessage(`"3077"`), "withdrawn"); !IsRegionUnavailable(err) {
		t.Fatalf("raw 3077 err = %v", err)
	}
}

func TestFlightGroupAndCacheWaiterIsolationAndLRU(t *testing.T) {
	synctest.Test(t, testFlightGroupAndCacheWaiterIsolationAndLRU)
}

func testFlightGroupAndCacheWaiterIsolationAndLRU(t *testing.T) {
	fg := NewFlightGroup[string, string]()
	started := make(chan struct{})
	release := make(chan struct{})
	var upstreamCanceled atomic.Bool
	var runs atomic.Int32

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2 := context.Background()

	var wg sync.WaitGroup
	var err1, err2 error
	var val2 string

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = fg.Do(ctx1, "k1", func(fctx context.Context) (string, error) {
			runs.Add(1)
			close(started)
			select {
			case <-release:
				return "shared-result", nil
			case <-fctx.Done():
				upstreamCanceled.Store(true)
				return "", fctx.Err()
			}
		})
	}()
	<-started
	go func() {
		defer wg.Done()
		val2, err2 = fg.Do(ctx2, "k1", func(context.Context) (string, error) {
			runs.Add(1)
			return "should-not-run", nil
		})
	}()
	synctest.Wait()
	cancel1()
	synctest.Wait()
	if upstreamCanceled.Load() {
		t.Fatal("upstream canceled while waiter 2 is still waiting")
	}
	close(release)
	wg.Wait()

	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("waiter 1 err = %v, want context.Canceled", err1)
	}
	if err2 != nil || val2 != "shared-result" || runs.Load() != 1 {
		t.Fatalf("waiter 2 = (%q, %v), runs=%d", val2, err2, runs.Load())
	}

	// Cache byte-bounded LRU + TTL + errors never cached.
	cache := NewCache[string, string](1000)

	var calls atomic.Int32
	_, err := cache.Do(context.Background(), "err-key", time.Minute, nil, func(context.Context) (string, error) {
		calls.Add(1)
		return "", errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected error from failing fetch")
	}
	v, err := cache.Do(context.Background(), "err-key", time.Minute, func(string) int64 { return 400 }, func(context.Context) (string, error) {
		calls.Add(1)
		return "ok-val", nil
	})
	if err != nil || v != "ok-val" || calls.Load() != 2 {
		t.Fatalf("error was cached or retry failed: v=%q err=%v calls=%d", v, err, calls.Load())
	}
	cache.Put("k2", "v2", 400, time.Minute)
	cache.Put("k3", "v3", 400, time.Minute) // total 1200 > 1000 => evicts oldest ("err-key")
	if _, ok := cache.Get("err-key"); ok {
		t.Fatal("expected LRU eviction of err-key")
	}
	if got, ok := cache.Get("k2"); !ok || got != "v2" {
		t.Fatalf("expected k2 cached, got %q %v", got, ok)
	}
	time.Sleep(2 * time.Minute)
	if _, ok := cache.Get("k2"); ok {
		t.Fatal("expected TTL expiry of k2")
	}
}

func TestSongLyricsWithHintPlainOnlyAndCachedLanguage(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/v1/me/storefront":
			_, _ = w.Write([]byte(`{"data":[{"id":"jp","attributes":{"defaultLanguageTag":"ja"}}]}`))
		case "/v1/catalog/jp/songs/777/lyrics":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"text":"plain lyrics line"}}]}`))
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	info, err := c.AccountStorefrontInfo(context.Background(), "mut-jp")
	if err != nil || info.ID != "jp" || info.DefaultLanguageTag != "ja" {
		t.Fatalf("AccountStorefrontInfo = %+v, %v", info, err)
	}

	seen = nil
	doc, err := c.SongLyricsWithHint(context.Background(), "jp", "777", "mut-jp", LyricsOptions{PlainOnly: true})
	if err != nil || doc != "plain lyrics line" {
		t.Fatalf("SongLyricsWithHint = %q, %v", doc, err)
	}
	if len(seen) != 1 || !strings.Contains(seen[0], "/lyrics?") || !strings.Contains(seen[0], "l%5Blyrics%5D=ja") {
		t.Fatalf("expected single /lyrics request with cached l[lyrics]=ja, got %q", seen)
	}
}

func TestDocumentPrimitivesAndFollowParts(t *testing.T) {
	rawDoc := `{
		"data": [
			{"id": "100", "type": "songs"},
			{"id": "i.upload1", "type": "library-songs"}
		],
		"next": "/v1/me/library/songs?offset=2&limit=2",
		"meta": {"total": 6, "operation": {"songs": {"100": [{"id": "i.op1"}]}}},
		"resources": {
			"songs": {
				"100": {
					"id": "100",
					"type": "songs",
					"attributes": {
						"name": "Catalog Song",
						"title": {"stringForDisplay": "Display Title"},
						"editorialNotes": "Plain String Note",
						"playParams": {"id": "100", "catalogId": 100}
					}
				}
			},
			"library-songs": {
				"i.upload1": {
					"id": "i.upload1",
					"type": "library-songs",
					"attributes": {
						"name": "Uploaded Track",
						"playParams": {"id": "i.upload1", "kind": "song"}
					}
				}
			}
		}
	}`
	var doc Document
	if err := json.Unmarshal([]byte(rawDoc), &doc); err != nil {
		t.Fatalf("unmarshal Document: %v", err)
	}
	if doc.Total() != 6 || doc.OperationID("songs", "100") != "i.op1" {
		t.Fatalf("Total=%d OperationID=%q", doc.Total(), doc.OperationID("songs", "100"))
	}
	s := doc.Get(Ref{Type: "songs", ID: "100"})
	if s == nil || string(s.Attrs().Title) != "Display Title" || s.Attrs().EditorialNotes.Long() != "Plain String Note" || ResolveSongID(s) != "100" || IsUploadedLibrarySong(s) {
		t.Fatalf("resolved song = %+v", s)
	}
	up := doc.Get(Ref{Type: "library-songs", ID: "i.upload1"})
	if up == nil || !IsUploadedLibrarySong(up) || ResolveSongID(up) != "i.upload1" {
		t.Fatalf("uploaded song = %+v", up)
	}

	cont := ContinueNextURL("/v1/me/library/songs?offset=2", url.Values{"limit": {"2"}, "include": {"catalog"}})
	if !strings.Contains(cont, "offset=2") || !strings.Contains(cont, "limit=2") || !strings.Contains(cont, "include=catalog") {
		t.Fatalf("ContinueNextURL = %q", cont)
	}

	// FollowParts: slice offset=2 succeeds, slice offset=4 fails => graceful truncation with Next pointing to offset=4.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "2":
			_, _ = w.Write([]byte(`{"data":[{"id":"200","type":"songs"}],"next":"/v1/me/library/songs?offset=4&limit=2","resources":{"songs":{"200":{"id":"200","type":"songs","attributes":{"name":"Page 2"}}}}}`))
		case "4":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	merged, err := FollowParts(context.Background(), c, &doc, url.Values{"limit": {"2"}}, RequestOptions{MediaUserToken: "mut"}, 3)
	if err != nil {
		t.Fatalf("FollowParts failed: %v", err)
	}
	if len(merged.Data) != 3 || merged.Get(Ref{Type: "songs", ID: "200"}) == nil {
		t.Fatalf("merged doc missing page 2 data/resources: data=%d", len(merged.Data))
	}
	if !strings.Contains(merged.Next, "offset=4") {
		t.Fatalf("expected truncated Next pointing to failed slice offset=4, got %q", merged.Next)
	}
}

func TestStorefrontResolveLanguageAndUserProfile(t *testing.T) {
	var sfHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/storefronts/cn":
			sfHits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"cn","attributes":{"name":"China mainland","defaultLanguageTag":"zh-Hans-CN","supportedLanguageTags":["zh-Hans-CN","en-GB"]}}]}`))
		case "/v1/me/social-profile":
			if r.Header.Get("Media-User-Token") == "no-social" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"social-uid-42","attributes":{"name":"Alice","handle":"@alice","artwork":{"url":"https://img/{size}x{size}.jpg"}}}]}`))
		case "/v1/me/account":
			_, _ = w.Write([]byte(`{"data":[{"id":"constant-placeholder-id","attributes":{"avatarArtwork":{"url":"https://img/avatar-{size}x{size}.jpg"}}}],"meta":{"subscription":{"active":true}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	info, err := c.Storefront(context.Background(), "CN")
	if err != nil || info.ID != "cn" || info.DefaultLanguageTag != "zh-Hans-CN" {
		t.Fatalf("Storefront = %+v, %v", info, err)
	}
	lang, err := c.StorefrontDefaultLanguage(context.Background(), "cn")
	if err != nil || lang != "zh-Hans-CN" || sfHits.Load() != 1 {
		t.Fatalf("StorefrontDefaultLanguage = %q, %v (hits=%d)", lang, err, sfHits.Load())
	}

	if got := ResolveLanguage("zh-CN", info); got != "zh-Hans-CN" {
		t.Fatalf("ResolveLanguage(zh-CN) = %q", got)
	}
	if got := ResolveLanguage("en-US", info); got != "en-GB" {
		t.Fatalf("ResolveLanguage(en-US) = %q, want en-GB", got)
	}
	if got := ResolveLanguage("fr-FR", info); got != "zh-Hans-CN" {
		t.Fatalf("ResolveLanguage(fr-FR) = %q, want default zh-Hans-CN", got)
	}
	if !ValidStorefront("jp") || ValidStorefront("JP") || ValidStorefront("usa") {
		t.Fatal("ValidStorefront checks failed")
	}

	p, err := c.UserProfile(context.Background(), "valid-mut")
	if err != nil || p.ID != "social-uid-42" || p.SocialID != "social-uid-42" || p.Name != "Alice" || p.Handle != "@alice" || !p.SubscriptionActive || p.AvatarURL != "https://img/300x300.jpg" {
		t.Fatalf("UserProfile = %+v, %v", p, err)
	}

	// Account without social profile still succeeds with account avatar & subscription, and ID stays empty (never placeholder!).
	p2, err := c.UserProfile(context.Background(), "no-social")
	if err != nil || p2.ID != "" || p2.AvatarURL != "https://img/avatar-300x300.jpg" || !p2.SubscriptionActive {
		t.Fatalf("UserProfile(no-social) = %+v, %v", p2, err)
	}
}

func TestISRCAndCatalogEnhancements(t *testing.T) {
	if got := ArtistIDFromURL("https://music.apple.com/us/artist/taylor-swift/159260351"); got != "159260351" {
		t.Fatalf("ArtistIDFromURL = %q", got)
	}
	if got := ArtistIDFromURL("https://music.apple.com/us/album/foo/123"); got != "" {
		t.Fatalf("ArtistIDFromURL on album = %q", got)
	}
	if sf, code, ok := ParseISRC("ISRC:jp:jp-p30-23-00157"); !ok || sf != "jp" || code != "JPP302300157" {
		t.Fatalf("ParseISRC(sf) = %q, %q, %v", sf, code, ok)
	}
	if sf, code, ok := ParseISRC("isrc:USUG11901472"); !ok || sf != "" || code != "USUG11901472" {
		t.Fatalf("ParseISRC(bare) = %q, %q, %v", sf, code, ok)
	}
	if _, _, ok := ParseISRC("isrc:bad"); ok {
		t.Fatal("expected invalid ISRC to return ok=false")
	}
	if !IsNotFound(ErrISRCNotFound) || !IsNotFound(ISRCNotFoundError("us", "USUG11901472")) {
		t.Fatal("ErrISRCNotFound must satisfy IsNotFound")
	}

	var trackNextQueries []string
	var albumBatchChunks []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/songs":
			if isrc := r.URL.Query().Get("filter[isrc]"); isrc != "" {
				_, _ = w.Write([]byte(`{"data":[
					{"id":"1","type":"songs","attributes":{"name":"Comp Hit","isrc":"USUM71703861"},"relationships":{"albums":{"data":[{"id":"a1","attributes":{"isCompilation":true}}]}}},
					{"id":"2","type":"songs","attributes":{"name":"Album Hit","isrc":"USUM71703861","hasLyrics":true,"hasTimeSyncedLyrics":false},"relationships":{"albums":{"data":[{"id":"a2","attributes":{"isCompilation":false}}]}}}
				]}`))
				return
			}
			// MotionArtworkBatch for songs
			_, _ = w.Write([]byte(`{"data":[{"id":"10","type":"songs"}],"resources":{"songs":{"10":{"id":"10","type":"songs","relationships":{"albums":{"data":[{"id":"900","type":"albums"}]}}}},"albums":{"900":{"id":"900","type":"albums","attributes":{"editorialVideo":{"motionDetailSquare":{"video":"https://mvod.example/song-album.m3u8"}}}}}}}`))
		case "/v1/me/stations/next-tracks/ra.1":
			_, _ = w.Write([]byte(`{"data":[
				{"id":"100","type":"songs","attributes":{"name":"Cat Song"}},
				{"id":"i.lib1","type":"library-songs","attributes":{"name":"Lib Song","playParams":{"id":"i.lib1","catalogId":200}}}
			]}`))
		case "/v1/catalog/us/albums/50":
			_, _ = w.Write([]byte(`{"data":[{"id":"50","type":"albums","attributes":{"name":"Big Album","trackCount":2,"genreNames":["Music","J-Pop"]},"relationships":{"tracks":{"data":[{"id":"t1","type":"songs","attributes":{"name":"T1","trackNumber":1,"discNumber":1}}],"next":"/v1/catalog/us/albums/50/tracks?offset=1"}}}]}`))
		case "/v1/catalog/us/albums/50/tracks":
			trackNextQueries = append(trackNextQueries, r.URL.RawQuery)
			_, _ = w.Write([]byte(`{"data":[{"id":"t2","type":"songs","attributes":{"name":"T2","trackNumber":2,"discNumber":1}}]}`))
		case "/v1/catalog/us/albums":
			ids := strings.Split(r.URL.Query().Get("ids"), ",")
			albumBatchChunks = append(albumBatchChunks, len(ids))
			data := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				data = append(data, map[string]any{"id": id, "type": "albums", "attributes": map[string]any{"name": "Album " + id}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/v1/catalog/us/artists/7":
			if r.URL.Query().Get("views") != "" {
				_, _ = w.Write([]byte(`{"data":[{"id":"7","attributes":{"name":"Artist 7"},"views":{
					"full-albums":{"data":[{"id":"a1","type":"albums","attributes":{"name":"A1","releaseDate":"2024-01-01"}}],"next":"/v1/catalog/us/artists/7/view/full-albums?offset=1"},
					"singles":{"data":[{"id":"s1","type":"albums","attributes":{"name":"S1","releaseDate":"2025-01-01","isSingle":true}}]},
					"appears-on-albums":{"data":[{"id":"ap1","type":"albums","attributes":{"name":"AP1","releaseDate":"2026-01-01"}}]}
				}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"7","attributes":{"name":"Artist 7","genreNames":["Pop"]},"relationships":{"albums":{"data":[{"id":"a1","type":"albums","attributes":{"name":"A1"}}]}}}]}`))
		case "/v1/catalog/us/artists/7/view/full-albums":
			_, _ = w.Write([]byte(`{"data":[{"id":"a2","type":"albums","attributes":{"name":"A2","releaseDate":"2023-01-01"}}]}`))
		case "/v1/catalog/us/artists/7/albums":
			if r.URL.Query().Get("offset") == "25" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"a1","type":"albums","attributes":{"name":"A1"}}],"next":"/v1/catalog/us/artists/7/albums?offset=25"}`))
		case "/v1/catalog/us/playlists/pl.1":
			if r.URL.Query().Get("extend") == "editorialVideo" {
				_, _ = w.Write([]byte(`{"data":[{"attributes":{"editorialVideo":{"motionDetailSquare":{"video":"https://mvod.example/pl.m3u8"}}}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"pl.1","type":"playlists","attributes":{"name":"Mix","curatorName":"Apple Music"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)

	// SongsByISRC partitions non-compilations first + PlainLyricsOnly flag.
	isrcSongs, err := c.SongsByISRC(context.Background(), "us", "USUM71703861")
	if err != nil || len(isrcSongs) != 2 || isrcSongs[0].ID != "2" || isrcSongs[1].ID != "1" || !isrcSongs[0].PlainLyricsOnly || !isrcSongs[0].ExtendedAssetURLsResolved {
		t.Fatalf("SongsByISRC = %+v, %v", isrcSongs, err)
	}

	// StationNextTracks accepts library-songs.
	stTracks, err := c.StationNextTracks(context.Background(), "ra.1", "mut", 10)
	if err != nil || len(stTracks) != 2 || stTracks[1].ID != "200" {
		t.Fatalf("StationNextTracks = %+v, %v", stTracks, err)
	}

	// Album pagination preserves include=artists & extend=extendedAssetUrls.
	al, err := c.Album(context.Background(), "us", "50")
	if err != nil || len(al.Tracks) != 2 || al.PrimaryGenre != "J-Pop" {
		t.Fatalf("Album = %+v, %v", al, err)
	}
	if len(trackNextQueries) != 1 || !strings.Contains(trackNextQueries[0], "include=artists") || !strings.Contains(trackNextQueries[0], "extend=extendedAssetUrls") {
		t.Fatalf("track pagination did not preserve include/extend: %q", trackNextQueries)
	}

	// AlbumsBatch chunks at 12.
	batchIDs := make([]string, 15)
	for i := range batchIDs {
		batchIDs[i] = fmt.Sprintf("%d", i+1)
	}
	batched, err := c.AlbumsBatch(context.Background(), "us", batchIDs)
	if err != nil || len(batched) != 15 || len(albumBatchChunks) != 2 || albumBatchChunks[0] != 12 || albumBatchChunks[1] != 3 {
		t.Fatalf("AlbumsBatch len=%d chunks=%v err=%v", len(batched), albumBatchChunks, err)
	}

	// Artist, ArtistAlbums, ArtistAlbumsPage (404 at offset>0 => empty), ArtistDiscography.
	ar, err := c.Artist(context.Background(), "us", "7")
	if err != nil || ar.Name != "Artist 7" {
		t.Fatalf("Artist = %+v, %v", ar, err)
	}
	arAlbums, err := c.ArtistAlbums(context.Background(), "us", "7")
	if err != nil || len(arAlbums.Albums) != 1 {
		t.Fatalf("ArtistAlbums = %+v, %v", arAlbums, err)
	}
	p0, err := c.ArtistAlbumsPage(context.Background(), "us", "7", 0, 25)
	if err != nil || len(p0.Albums) != 1 || p0.NextOffset != 25 {
		t.Fatalf("ArtistAlbumsPage(0) = %+v, %v", p0, err)
	}
	pEnd, err := c.ArtistAlbumsPage(context.Background(), "us", "7", 25, 25)
	if err != nil || len(pEnd.Albums) != 0 || pEnd.NextOffset != 0 {
		t.Fatalf("ArtistAlbumsPage(25) = %+v, %v", pEnd, err)
	}
	disco, err := c.ArtistDiscography(context.Background(), "us", "7")
	if err != nil || disco.PrimaryCount() != 3 || len(disco.AlbumsFor("all")) != 3 || disco.AlbumsFor("all")[0].ID != "s1" {
		t.Fatalf("ArtistDiscography = %+v, %v", disco, err)
	}

	// PlaylistSummary, PlaylistMotionArtwork, MotionArtworkBatch (songs -> album).
	ps, err := c.PlaylistSummary(context.Background(), "us", "pl.1", "")
	if err != nil || ps.Name != "Mix" {
		t.Fatalf("PlaylistSummary = %+v, %v", ps, err)
	}
	pm, err := c.PlaylistMotionArtwork(context.Background(), "us", "pl.1")
	if err != nil || pm.Square != "https://mvod.example/pl.m3u8" {
		t.Fatalf("PlaylistMotionArtwork = %+v, %v", pm, err)
	}
	mb, err := c.MotionArtworkBatch(context.Background(), "us", "songs", []string{"10", "i.skip"})
	if err != nil || mb["10"].Square != "https://mvod.example/song-album.m3u8" || len(mb) != 1 {
		t.Fatalf("MotionArtworkBatch = %+v, %v", mb, err)
	}
}

func TestWebPlaybackFairPlayAssetsAndAcquireLicense(t *testing.T) {
	t.Parallel()
	var gotLicensePayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/webPlayback":
			_, _ = w.Write([]byte(`{"songList":[{
				"hls-key-cert-url":"https://s.mzstatic.com/skdtool_2021_certbundle.bin",
				"hls-key-server-url":"https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
				"assets":[
					{"flavor":"30:cbcp256","URL":"https://aod-ssl.itunes.apple.com/track.cphq.aac.wa.m3u8","metadata":{"bitRate":192,"sampleRate":44100}},
					{"flavor":"34:cbcp64","URL":"https://aod-ssl.itunes.apple.com/track.cpsl.aac.wa.m3u8","metadata":{"bitRate":56,"sampleRate":44100}},
					{"flavor":"28:ctrp256","URL":"https://aod-ssl.itunes.apple.com/track.rphq.aac.wa.m3u8","metadata":{"bitRate":192,"sampleRate":44100}},
					{"flavor":"HQ","URL":"https://streamingaudio.itunes.apple.com/track.plus.aac.a.m4p","metadata":{"bitRate":192,"sampleRate":44100}}
				]
			}]}`))
		case "/acquireWebPlaybackLicense":
			_ = json.NewDecoder(r.Body).Decode(&gotLicensePayload)
			if gotLicensePayload["adamId"] == "999" {
				_, _ = w.Write([]byte(`{"status":2002,"customerMessage":"expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"errorCode":0,"license":"AQIDBA=="}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	assets, err := c.WebPlaybackFairPlayAssets(context.Background(), "mut-1", "1436643507")
	if err != nil {
		t.Fatalf("WebPlaybackFairPlayAssets = %v", err)
	}
	if len(assets) != 2 {
		t.Fatalf("assets count = %d, want 2 (only :cbcp .m3u8 flavors): %+v", len(assets), assets)
	}
	if assets[0].Flavor != "30:cbcp256" || assets[0].BitRate != 192 || assets[0].SampleRate != 44100 {
		t.Fatalf("asset[0] = %+v", assets[0])
	}
	if assets[1].Flavor != "34:cbcp64" || assets[1].BitRate != 56 {
		t.Fatalf("asset[1] = %+v", assets[1])
	}

	ckc, err := c.AcquireWebPlaybackFairPlayLicense(context.Background(), "mut-1", "1436643507", "skd://itunes.apple.com/afs_1436643507_31", []byte("spc-bytes"))
	if err != nil {
		t.Fatalf("AcquireWebPlaybackFairPlayLicense = %v", err)
	}
	if string(ckc) != "\x01\x02\x03\x04" {
		t.Fatalf("ckc = %x, want 01020304", ckc)
	}
	if gotLicensePayload["key-system"] != "com.apple.fps" || gotLicensePayload["user-initiated"] != true {
		t.Fatalf("license payload = %+v", gotLicensePayload)
	}

	if _, err := c.AcquireWebPlaybackFairPlayLicense(context.Background(), "mut-1", "999", "skd://itunes.apple.com/afs_999", []byte("spc")); !IsUserTokenRejected(err) {
		t.Fatalf("status=2002 err = %v, want IsUserTokenRejected", err)
	}
}

func TestWebPlaybackFairPlayAssetsRejectsEmptySongList(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if _, err := c.WebPlaybackFairPlayAssets(context.Background(), "mut-1", "1436643507"); err == nil {
		t.Fatalf("expected error on empty {} webPlayback response")
	}
}

func TestEnrichWithAlbumPropagatesIsCompilation(t *testing.T) {
	t.Parallel()
	song := Song{ID: "s1", AlbumID: "a1", TrackNumber: 1, DiscNumber: 1}
	album := Collection{
		ID: "a1",
		Tracks: []Song{
			{ID: "s1", TrackCount: 12, DiscTrackCount: 12, DiscCount: 1, IsCompilation: true},
		},
	}
	got := EnrichWithAlbum(song, album)
	if !got.IsCompilation || got.TrackCount != 12 {
		t.Fatalf("EnrichWithAlbum = %+v, want IsCompilation=true TrackCount=12", got)
	}
}

func TestWebPlaybackMusicVideoAndMultiDRMLicense(t *testing.T) {
	t.Parallel()
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/webPlayback":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req["salableAdamId"] {
			case "1001":
				_, _ = w.Write([]byte(`{"songList":[{
					"hls-playlist-url":"https://mvod.itunes.apple.com/master.m3u8",
					"hls-key-cert-url":"https://s.mzstatic.com/cert.bin",
					"hls-key-server-url":"https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"
				}]}`))
			case "1002":
				_, _ = w.Write([]byte(`{"songList":[{
					"assets":[
						{"URL":"https://mvod.itunes.apple.com/non-hls.mp4"},
						{"URL":"https://mvod.itunes.apple.com/fallback-master.m3u8?token=1"}
					]
				}]}`))
			case "1003":
				_, _ = w.Write([]byte(`{"songList":[{"assets":[{"URL":"https://mvod.itunes.apple.com/only.mp4"}]}]}`))
			case "1004":
				_, _ = w.Write([]byte(`{"failureType":"3076","customerMessage":"region blocked"}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		case "/acquireWebPlaybackLicense":
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			switch gotPayload["adamId"] {
			case "2001":
				_, _ = w.Write([]byte(`{"status":0,"license":"AQIDBA=="}`))
			case "2002":
				_, _ = w.Write([]byte(`{"status":-1001,"errorCode":"-1001","customerMessage":"device rejected"}`))
			case "2003":
				_, _ = w.Write([]byte(`{"status":0,"errorCode":"-1009"}`))
			case "2004":
				_, _ = w.Write([]byte(`{"status":3077,"customerMessage":"withdrawn"}`))
			case "2005":
				_, _ = w.Write([]byte(`{"failureType":"2002","customerMessage":"bad token"}`))
			case "2006":
				_, _ = w.Write([]byte(`{"status":0,"errorCode":"3076","customerMessage":"region blocked via errorCode"}`))
			case "2007":
				_, _ = w.Write([]byte(`{"status":-1,"errorCode":3077,"customerMessage":"withdrawn via errorCode"}`))
			case "2008":
				_, _ = w.Write([]byte(`{"status":0,"errorCode":2002,"customerMessage":"expired via errorCode"}`))
			default:
				_, _ = w.Write([]byte(`{"status":0}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)

	// WebPlaybackMusicVideo: primary hls-playlist-url.
	mv, err := c.WebPlaybackMusicVideo(context.Background(), "mut-1", "1001")
	if err != nil {
		t.Fatalf("WebPlaybackMusicVideo(1001) = %v", err)
	}
	if mv.HLSPlaylistURL != "https://mvod.itunes.apple.com/master.m3u8" || mv.KeyCertURL != "https://s.mzstatic.com/cert.bin" {
		t.Fatalf("WebPlaybackMusicVideo(1001) = %+v", mv)
	}

	// WebPlaybackMusicVideo: fallback to assets[].URL ending in .m3u8.
	mv2, err := c.WebPlaybackMusicVideo(context.Background(), "mut-1", "1002")
	if err != nil || mv2.HLSPlaylistURL != "https://mvod.itunes.apple.com/fallback-master.m3u8?token=1" {
		t.Fatalf("WebPlaybackMusicVideo(1002) = %+v, err=%v", mv2, err)
	}

	// WebPlaybackMusicVideo: error paths.
	if _, err := c.WebPlaybackMusicVideo(context.Background(), "mut-1", " "); err == nil {
		t.Fatal("expected error for empty adamID")
	}
	if _, err := c.WebPlaybackMusicVideo(context.Background(), "mut-1", "1003"); err == nil {
		t.Fatal("expected error when no HLS playlist is present")
	}
	if _, err := c.WebPlaybackMusicVideo(context.Background(), "mut-1", "1004"); !IsRegionUnavailable(err) {
		t.Fatalf("WebPlaybackMusicVideo(3076) err = %v, want IsRegionUnavailable", err)
	}
	if _, err := c.WebPlaybackMusicVideo(context.Background(), "mut-1", "9999"); err == nil {
		t.Fatal("expected error for empty songList")
	}

	// AcquireWebPlaybackLicense: PlayReady success.
	lic, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2001", KeySystemPlayReady, "data:text/plain;charset=UTF-16;base64,QQ==", []byte("pr-challenge"))
	if err != nil || string(lic) != "\x01\x02\x03\x04" {
		t.Fatalf("AcquireWebPlaybackLicense(PlayReady) = %x, err=%v", lic, err)
	}
	if gotPayload["key-system"] != KeySystemPlayReady {
		t.Fatalf("key-system = %v, want %q", gotPayload["key-system"], KeySystemPlayReady)
	}

	// AcquireWebPlaybackLicense: structured LicenseError is non-retryable.
	_, err = c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2002", KeySystemWidevine, "data:text/plain;base64,QQ==", []byte("wv-challenge"))
	var licErr LicenseError
	if !errors.As(err, &licErr) || !licErr.NonRetryable() || licErr.Status != -1001 || licErr.ErrorCode != "-1001" || licErr.KeySystem != KeySystemWidevine {
		t.Fatalf("status=-1001 err = %T %v, want LicenseError", err, err)
	}

	// AcquireWebPlaybackLicense: status=0 with non-zero errorCode and empty license returns LicenseError.
	_, err = c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2003", KeySystemPlayReady, "data:text/plain;base64,QQ==", []byte("pr"))
	if !errors.As(err, &licErr) || licErr.ErrorCode != "-1009" {
		t.Fatalf("status=0 errorCode=-1009 err = %T %v, want LicenseError", err, err)
	}

	// AcquireWebPlaybackLicense: status=3077 -> regional unavailable; failureType=2002 -> user token rejected.
	if _, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2004", KeySystemPlayReady, "uri", []byte("c")); !IsRegionUnavailable(err) {
		t.Fatalf("status=3077 err = %v, want IsRegionUnavailable", err)
	}
	if _, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2005", KeySystemWidevine, "uri", []byte("c")); !IsUserTokenRejected(err) {
		t.Fatalf("failureType=2002 err = %v, want IsUserTokenRejected", err)
	}
	if _, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2006", KeySystemPlayReady, "uri", []byte("c")); !IsRegionUnavailable(err) {
		t.Fatalf("status=0 errorCode=3076 err = %v, want IsRegionUnavailable", err)
	}
	if _, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2007", KeySystemPlayReady, "uri", []byte("c")); !IsRegionUnavailable(err) {
		t.Fatalf("status=-1 errorCode=3077 err = %v, want IsRegionUnavailable", err)
	}
	if _, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "2008", KeySystemWidevine, "uri", []byte("c")); !IsUserTokenRejected(err) {
		t.Fatalf("status=0 errorCode=2002 err = %v, want IsUserTokenRejected", err)
	}
	if _, err := c.AcquireWebPlaybackLicense(context.Background(), "mut-1", "", KeySystemWidevine, "uri", []byte("c")); err == nil {
		t.Fatal("expected error for missing adamID")
	}

	// LicenseError.Error() omits empty errorCode cleanly.
	msg := (LicenseError{KeySystem: KeySystemPlayReady, Status: -42, CustomerMessage: "denied"}).Error()
	if strings.Contains(msg, "errorCode=") || !strings.Contains(msg, "denied") {
		t.Fatalf("LicenseError.Error() = %q", msg)
	}
}
