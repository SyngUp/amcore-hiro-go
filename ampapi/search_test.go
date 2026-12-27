package ampapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEmbeddedAttributesAcceptOuterFields(t *testing.T) {
	t.Parallel()
	// Pre-SDK AMDL shadows the bool with a pointer for presence detection.
	var hit struct {
		Attributes
		InLibrary *bool `json:"inLibrary"`
		Extra     int   `json:"extra"`
	}
	if err := json.Unmarshal([]byte(`{"name":"Song","inLibrary":false,"extra":7}`), &hit); err != nil {
		t.Fatal(err)
	}
	if hit.Name != "Song" || hit.InLibrary == nil || *hit.InLibrary || hit.Extra != 7 {
		t.Fatal("embedded attributes consumed the enclosing object's fields")
	}
	raw, err := json.Marshal(hit)
	if err != nil || !strings.Contains(string(raw), `"extra":7`) || !strings.Contains(string(raw), `"inLibrary":false`) {
		t.Fatalf("lost enclosing object fields on round trip: %v", err)
	}
}

func TestResourceInLibraryPresence(t *testing.T) {
	t.Parallel()
	var r Resource
	for _, tc := range []struct {
		body      string
		in, known bool
	}{
		{`{"inLibrary":true}`, true, true},
		{`{}`, false, false},
		{`{"inLibrary":false}`, false, true},
		{`{"inLibrary":null}`, false, false},
	} {
		if err := json.Unmarshal([]byte(`{"attributes":`+tc.body+`}`), &r); err != nil {
			t.Fatal(err)
		}
		a := r.Attrs()
		if r.Attributes == nil || a.InLibrary != tc.in || a.InLibraryKnown != tc.known {
			t.Fatalf("%s: in=%v known=%v", tc.body, a.InLibrary, a.InLibraryKnown)
		}
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var back Resource
		if err := json.Unmarshal(b, &back); err != nil || back.Attrs().InLibrary != tc.in || back.Attrs().InLibraryKnown != tc.known {
			t.Fatalf("%s after round trip: in=%v known=%v err=%v", tc.body, back.Attrs().InLibrary, back.Attrs().InLibraryKnown, err)
		}
	}
	if err := json.Unmarshal([]byte(`{"attributes":{"inLibrary":"false"}}`), &r); err == nil {
		t.Fatal("accepted a non-boolean inLibrary")
	}
	if err := json.Unmarshal([]byte(`{"type":"songs","id":"1"}`), &r); err != nil || r.Attributes != nil {
		t.Fatalf("a mapped pointer gained attributes: %v", err)
	}
}

func TestSearchInlineResourcesAndPagination(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/catalog/jp/search" || q.Get("term") != "A & B" || q.Get("limit") != "5" ||
			q.Get("offset") != "10" || q.Get("include[songs]") != "albums,artists" || q.Get("include[albums]") != "artists" ||
			q.Has("l") || q.Has("format[resources]") || q.Has("extend") || r.Header.Get("Media-User-Token") != "" {
			t.Errorf("unexpected anonymous search: %s", r.URL)
		}
		io.WriteString(w, `{
			"results":{
				"songs":{"href":"/hits","next":"/more?offset=32","data":[{
					"type":"songs","id":"1","href":"/one","attributes":{"isrc":"ABC","hasTimeSyncedLyrics":false},
					"relationships":{"albums":{"next":"/other-albums","data":[
						{"type":"albums","id":"2","attributes":{"upc":"0002"}}
					]}}
				}]},
				"albums":{"next":"/more?cursor=opaque","data":[]},
				"stations":{"data":[]}
			}
		}`)
	}))
	defer srv.Close()
	c := NewClient(Config{
		APIBase: srv.URL, AllowInsecureHTTP: true, OmitDefaultLanguage: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev", time.Now().Add(time.Hour), nil
		},
	})
	ctx := WithUserTokenRefresh(t.Context(), "bound", func(context.Context) (string, error) {
		t.Error("anonymous search attempted user renewal")
		return "", nil
	})
	result, err := c.Search(ctx, " JP ", "A & B", SearchOptions{Limit: 5, Offset: 10, Language: " ", MediaUserToken: " "})
	if err != nil {
		t.Fatal(err)
	}
	songs := result.Results["songs"]
	if songs == nil || songs.Href != "/hits" || songs.Next != "/more?offset=32" || songs.NextOffset != 32 ||
		result.Results["albums"].NextOffset != 15 || result.Results["stations"].NextOffset != 0 {
		t.Fatalf("group pagination = %+v", result.Results)
	}
	s := result.Resolve(songs.Data[0])
	if s.Href != "/one" || s.Attrs().ISRC != "ABC" || s.Attrs().HasTimeSyncedLyrics == nil || *s.Attrs().HasTimeSyncedLyrics {
		t.Fatalf("lost song metadata: %+v", s.Attrs())
	}
	albums := s.Related("albums")
	if albums.Next != "/other-albums" || len(albums.Data) != 1 || albums.Data[0].Attrs().UPC != "0002" {
		t.Fatalf("lost album relationship: %+v", albums)
	}
}

func TestSearchMappedBubblesRenewBeforeAnonymousFallback(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("groups") != "song" || q.Get("with") != "serverBubbles" || q.Get("limit") != "21" ||
			q.Get("l") != "ja-JP" || q.Get("format[resources]") != "map" || q.Get("extend") != "artistUrl" ||
			q.Get("relate[songs]") != "albums" || strings.Contains(r.URL.RawQuery, "-mut") {
			t.Errorf("unexpected bubble search: %s", r.URL)
		}
		token := r.Header.Get("Media-User-Token")
		switch n := attempts.Add(1); n {
		case 1, 2:
			if n == 1 && token != "old-mut" || n == 2 && token != "new-mut" || q.Get("extend[songs]") != "extendedAssetUrls,inLibrary" {
				t.Errorf("wrong identity or extensions on request %d", n)
			}
			w.WriteHeader(http.StatusForbidden)
		case 3:
			if token != "" || q.Has("extend[songs]") {
				t.Error("anonymous retry carried a token or user-only extension")
			}
			io.WriteString(w, `{
				"meta":{"results":{"order":["song"]}},
				"results":{"song":{"name":"Songs","data":[{"type":"songs","id":"1"}]}},
				"resources":{
					"songs":{"1":{"id":"1","type":"songs","attributes":{"name":"Hit"},
						"relationships":{"albums":{"data":[{"type":"albums","id":"2"}]}}}},
					"albums":{"2":{"id":"2","type":"albums","attributes":{"name":"Album"}}}
				}
			}`)
		default:
			t.Error("repeated anonymous fallback")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	ctx := WithUserTokenRefresh(t.Context(), "old-mut", func(context.Context) (string, error) {
		return "new-mut", nil
	})
	result, err := newTestClient(t, srv.URL).Search(ctx, "jp", "x", SearchOptions{
		Groups: []string{"song"}, Language: " ja-JP ", MediaUserToken: "old-mut",
	})
	if err != nil || attempts.Load() != 3 {
		t.Fatalf("search: attempts=%d err=%v", attempts.Load(), err)
	}
	g := result.Results["song"]
	if g == nil || g.Name != "Songs" || result.Meta.Results.Order[0] != "song" {
		t.Fatalf("lost bubble metadata: %+v", result)
	}
	s := result.Resolve(g.Data[0])
	if s.Attrs().Name != "Hit" || s.Attrs().InLibraryKnown || result.Resolve(s.Related("albums").Data[0]).Attrs().Name != "Album" {
		t.Fatalf("incomplete mapped resource: %+v", s)
	}
}

func TestSearchDoesNotRetryUnrelatedErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		token  string
	}{
		{http.StatusBadRequest, "mut"},
		{http.StatusForbidden, ""},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if r.Header.Get("Media-User-Token") != tc.token || r.URL.Query().Get("l") != "en-US" {
					t.Error("unexpected token or client language")
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			client := newTestClient(t, srv.URL)
			opts := SearchOptions{MediaUserToken: tc.token}
			if _, err := client.Search(t.Context(), "us/bad", "x", opts); err == nil || attempts.Load() != 0 {
				t.Fatal("invalid storefront reached the transport")
			}
			_, err := client.Search(t.Context(), "us", "x", opts)
			var reqErr *RequestError
			if !errors.As(err, &reqErr) || reqErr.StatusCode != tc.status || attempts.Load() != 1 {
				t.Fatalf("search: attempts=%d err=%v", attempts.Load(), err)
			}
		})
	}
}

func TestSearchPreservesUserRenewalError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Media-User-Token") == "" {
			t.Error("anonymous retry hid a credential provider error")
			io.WriteString(w, `{"results":{}}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	denied := &RequestError{StatusCode: http.StatusForbidden, Path: "/renew"}
	ctx := WithUserTokenRefresh(t.Context(), "mut", func(context.Context) (string, error) {
		return "", denied
	})
	_, err := newTestClient(t, srv.URL).Search(ctx, "us", "x", SearchOptions{MediaUserToken: "mut"})
	if !errors.Is(err, denied) {
		t.Fatalf("lost user renewal failure: %v", err)
	}
}

func TestSearchRechecksDeveloperWithoutReplayingSamePair(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Header.Get("Media-User-Token") {
		case "old":
			w.WriteHeader(http.StatusUnauthorized)
		case "fresh":
			io.WriteString(w, `{"results":{}}`)
		default:
			t.Error("unexpected anonymous request")
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{APIBase: srv.URL, AllowInsecureHTTP: true, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "unchanged", time.Time{}, nil }})
	ctx := WithUserTokenRefresh(t.Context(), "old", func(context.Context) (string, error) { return "fresh", nil })
	_, err := c.Search(ctx, "jp", "term", SearchOptions{MediaUserToken: "old"})
	if err != nil || calls.Load() != 2 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestSearchMappedWithLyricHighlights(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("platform") != "web" || q.Get("format[resources]") != "map" ||
			q.Get("omit[resource]") != "autos" || q.Get("fields[artists]") != mappedArtistFields ||
			q.Get("fields[albums]") != mappedAlbumFields || q.Get("with") != "lyricHighlights,lyrics" {
			t.Errorf("unexpected mapped+lyrics query: %s", r.URL.RawQuery)
		}
		io.WriteString(w, `{
			"results":{
				"songs":{
					"next":"/v1/catalog/jp/search?offset=6&types=songs",
					"data":[
						{"id":"10","type":"songs","meta":{"snippets":[{"kind":"lyric","text":"<mark>騒がしい日々</mark>に笑えない君に"}]}},
						{"id":"11","type":"songs","meta":{"snippets":[{"kind":"other","text":"ignore"}]}}
					]
				}
			},
			"resources":{
				"songs":{
					"10":{"id":"10","type":"songs","attributes":{"name":"夜に駆ける","audioTraits":["lossless"]}},
					"11":{"id":"11","type":"songs","attributes":{"name":"群青"}}
				}
			}
		}`)
	}))
	defer srv.Close()
	c := NewClient(Config{
		APIBase: srv.URL, AllowInsecureHTTP: true, OmitDefaultLanguage: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev", time.Now().Add(time.Hour), nil
		},
	})
	res, err := c.Search(t.Context(), "jp", "騒がしい日々", SearchOptions{
		Types:           []string{"songs", "albums"},
		Limit:           6,
		Mapped:          true,
		LyricHighlights: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	songs := res.Results["songs"]
	if songs == nil || len(songs.Data) != 2 || songs.NextOffset != 6 {
		t.Fatalf("songs group = %+v", songs)
	}
	if got := songs.Data[0].Meta.LyricSnippet(); got != "騒がしい日々に笑えない君に" {
		t.Fatalf("LyricSnippet[0] = %q, want stripped text", got)
	}
	if got := songs.Data[1].Meta.LyricSnippet(); got != "" {
		t.Fatalf("LyricSnippet[1] = %q, want empty", got)
	}
	if resolved := res.Resolve(songs.Data[0]); resolved == nil || resolved.Attrs().Name != "夜に駆ける" {
		t.Fatalf("resolved[0] = %+v", resolved)
	}
}

func TestSearchSuggestions(t *testing.T) {
	t.Parallel()
	// An override applies to one request and leaves the client default intact.
	requests := []struct{ language, want string }{
		{"", "ja-JP"},
		{"en-US", "en-US"},
		{"", "ja-JP"},
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		q := r.URL.Query()
		if r.URL.Path != "/v1/catalog/jp/search/suggestions" || q.Get("term") != "yoas" ||
			q.Get("kinds") != "terms" || q.Get("limit") != "5" {
			t.Errorf("unexpected suggestions request: %s", r.URL)
		}
		if i >= len(requests) {
			t.Errorf("unexpected extra request: %s", r.URL)
		} else if got, want := q.Get("l"), requests[i].want; got != want {
			t.Errorf("request %d with Language %q sent l=%q, want %q", i+1, requests[i].language, got, want)
		}
		io.WriteString(w, `{"results":{"suggestions":[
			{"displayTerm":"yoasobi","searchTerm":"yoasobi"},
			{"displayTerm":"YOASOBI","searchTerm":"yoasobi"},
			{"displayTerm":"","searchTerm":"yoasobi 怪物"},
			{"displayTerm":"   ","searchTerm":""}
		]}}`)
	}))
	defer srv.Close()
	c := NewClient(Config{
		APIBase: srv.URL, EdgeAPIBase: srv.URL, AllowInsecureHTTP: true, Language: "ja-JP",
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev", time.Now().Add(time.Hour), nil
		},
	})
	// Blank term does not hit the network.
	empty, err := c.SearchSuggestions(t.Context(), "jp", "   ", SearchSuggestionsOptions{})
	if err != nil || len(empty) != 0 || calls.Load() != 0 {
		t.Fatalf("blank term = %v, %v, calls=%d", empty, err, calls.Load())
	}
	for _, req := range requests {
		got, err := c.SearchSuggestions(t.Context(), "JP", "  yoas  ", SearchSuggestionsOptions{Limit: 5, Language: req.language})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] != "yoasobi" || got[1] != "yoasobi 怪物" {
			t.Fatalf("suggestions = %v", got)
		}
	}
	if got := int(calls.Load()); got != len(requests) {
		t.Fatalf("got %d requests, want %d", got, len(requests))
	}
}
