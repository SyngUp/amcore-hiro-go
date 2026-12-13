package library

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestSearchLibrarySongs(t *testing.T) {
	const term = "夏 + A&B"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/me/library/search" ||
			q.Get("term") != term || q.Get("types") != "library-songs" ||
			q.Get("offset") != "10" || q.Get("limit") != "25" || q.Get("l") != "en-US" ||
			r.Header.Get("Media-User-Token") != "user-token" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		io.WriteString(w, `{
			"results":{
				"library-albums":{"data":[]},
				"library-songs":{
					"next":"/v1/me/library/search?offset=35","meta":{"total":42},
					"data":[
						{"id":"i.1","type":"library-songs","attributes":{"name":"Song","artistName":"Artist","playParams":{"catalogId":123}}},
						{"id":"i.2","type":"library-songs"}
					]
				}
			},
			"resources":{"library-songs":{"i.2":{"id":"i.2","type":"library-songs","attributes":{"name":"Import","playParams":{"id":"i.2","kind":"song"}}}}}
		}`)
	}))
	defer srv.Close()
	page, err := newTestLibraryClient(t, srv.URL).Search(t.Context(), "user-token", " "+term+" ", KindSongs, 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 42 || !page.HasMore || page.Next != "/v1/me/library/search?offset=35" || len(page.Items) != 2 {
		t.Fatalf("page = %+v", page)
	}
	first, second := page.Items[0], page.Items[1]
	if first.ID != "i.1" || first.CatalogID != "123" || first.ArtistName != "Artist" ||
		second.Name != "Import" || !second.Uploaded || second.CatalogID != "" {
		t.Fatalf("items = %+v", page.Items)
	}
}

func TestSearchLibraryKindsAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") != "5" || q.Has("offset") || q.Get("types") != "library-"+q.Get("term") {
			t.Errorf("unexpected query: %v", q)
		}
		switch q.Get("types") {
		case "library-albums":
			io.WriteString(w, `{"results":{}}`)
		case "library-playlists":
			io.WriteString(w, `{"results":{"library-playlists":{"data":[]}}}`)
		case "library-music-videos":
			io.WriteString(w, `{"results":{"library-music-videos":{"data":[{"id":"i.1","type":"library-music-videos","attributes":{"name":"Video"}}]}}}`)
		case "library-artists":
			io.WriteString(w, `{"results":{"library-artists":{"data":null}}}`)
		case "library-songs":
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
	}))
	defer srv.Close()
	c := newTestLibraryClient(t, srv.URL)
	ctx := t.Context()
	for _, kind := range []Kind{KindAlbums, KindPlaylists} {
		page, err := c.Search(ctx, "token", string(kind), kind, -1, 0)
		if err != nil || page.Items == nil || len(page.Items) != 0 || page.HasMore {
			t.Fatalf("%s: page = %+v, err = %v", kind, page, err)
		}
	}
	page, err := c.Search(ctx, "token", "music-videos", KindMusicVideos, 0, 5)
	if err != nil || len(page.Items) != 1 || !page.Items[0].IsVideo {
		t.Fatalf("videos: page = %+v, err = %v", page, err)
	}
	if _, err := c.Search(ctx, "token", "artists", KindArtists, 0, 5); !errors.Is(err, ErrUnstablePage) {
		t.Fatalf("missing collection: %v", err)
	}
	if _, err := c.Search(ctx, "token", "songs", KindSongs, 0, 5); !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("forbidden: %v", err)
	}
	if _, err := c.Search(ctx, "", "query", KindSongs, 0, 5); !errors.Is(err, ErrMediaUserTokenRequired) {
		t.Fatalf("missing token: %v", err)
	}
	if _, err := c.Search(ctx, "token", "  ", KindSongs, 0, 5); err == nil {
		t.Fatal("accepted blank term")
	}
	if _, err := c.Search(ctx, "token", "query", "albums,songs", 0, 5); err == nil {
		t.Fatal("accepted multiple kinds")
	}
}
