package library

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestReplayAnnualSummary(t *testing.T) {
	const body = `{"data":[
		{"id":"month","type":"music-summaries","attributes":{"period":"month","year":2026}},
		{"id":"annual","type":"music-summaries","href":"/v1/me/music-summaries/annual",
		 "attributes":{"period":"year","year":2025,"extra":{"x":1}},
		 "views":{
			"top-songs":{"next":"?offset=5","data":[
				{"type":"song-period-summaries","id":"s1","relationships":{"song":{"data":[
					{"type":"songs","id":"123","attributes":{"name":"Song"}}
				]}},"extra":true}
			]},
			"top-artists":{"data":[{"type":"artist-period-summaries","id":"a1"}]},
			"top-albums":{"data":[]},
			"future-view":{"data":[1]}
		 }},
		{"id":"older","type":"music-summaries","attributes":{"period":"year","year":2024}}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/me/music-summaries" ||
			q.Get("filter[year]") != "latest" || q.Get("views") != "top-artists,top-albums,top-songs" ||
			q.Get("l") != "en-US" || r.Header.Get("Media-User-Token") != "token" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		io.WriteString(w, body)
	}))
	defer srv.Close()
	got, err := newTestLibraryClient(t, srv.URL).Replay(t.Context(), "token")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "annual" || got.Year != 2025 || got.Period != "year" || string(got.Raw) != body {
		t.Fatalf("summary = %+v", got)
	}
	if got.TopSongs == nil || got.TopSongs.Next != "?offset=5" || len(got.TopSongs.Data) != 1 ||
		got.TopArtists == nil || len(got.TopArtists.Data) != 1 || got.TopArtists.Data[0].ID != "a1" ||
		got.TopAlbums == nil || len(got.TopAlbums.Data) != 0 {
		t.Fatalf("views = %+v", got)
	}
	entry := got.TopSongs.Data[0]
	songs := entry.Related("song").Data
	if entry.ID != "s1" || len(songs) != 1 || songs[0].ID != "123" || songs[0].Attrs().Name != "Song" {
		t.Fatalf("song summary = %+v", entry)
	}
}

func TestReplayErrors(t *testing.T) {
	const denied = `{"errors":[{"status":"403","code":"123","detail":"Access denied"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/me/music-summaries" {
			t.Errorf("unexpected fallback: %s", r.URL)
		}
		switch r.Header.Get("Media-User-Token") {
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, denied)
		case "empty":
			io.WriteString(w, `{"data":[]}`)
		case "playlist":
			io.WriteString(w, `{"data":[{"type":"playlists","id":"pl.rp-1","attributes":{"name":"Replay"}}]}`)
		default:
			t.Error("unexpected token or anonymous request")
		}
	}))
	defer srv.Close()
	c := newTestLibraryClient(t, srv.URL)
	ctx := t.Context()
	_, err := c.Replay(ctx, "forbidden")
	var reqErr *ampapi.RequestError
	if !errors.As(err, &reqErr) || reqErr.StatusCode != 403 || reqErr.Code != "123" || reqErr.Body != denied {
		t.Fatalf("forbidden: %#v", err)
	}
	if _, err := c.Replay(ctx, "empty"); !errors.Is(err, ErrReplayUnavailable) {
		t.Fatalf("empty summary: %v", err)
	}
	if _, err := c.Replay(ctx, "playlist"); err == nil {
		t.Fatal("accepted playlist as Replay")
	}
	if _, err := c.Replay(ctx, " "); !errors.Is(err, ErrMediaUserTokenRequired) {
		t.Fatalf("missing token: %v", err)
	}
}
