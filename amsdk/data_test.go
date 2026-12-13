package amsdk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func testAPI(t *testing.T, handler http.HandlerFunc) *ampapi.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return ampapi.NewClient(ampapi.Config{
		APIBase: srv.URL, AllowInsecureHTTP: true, RequestBurst: 100,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "developer", time.Now().Add(time.Hour), nil
		},
	})
}

func TestDataSearchAndWriteUseOneIdentity(t *testing.T) {
	var writes, refreshed atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Media-User-Token")
		switch r.URL.Path {
		case "/v1/catalog/jp/search":
			if token != "bound" || r.URL.Query().Get("types") != "songs" {
				t.Error("wrong identity or search types")
			}
			io.WriteString(w, `{"results":{"songs":{"data":[{"id":"42","type":"songs","attributes":{"name":"Sample","artistName":"Artist","durationInMillis":123}}]}}}`)
		case "/v1/me/library/playlists/p.x/tracks":
			writes.Add(1)
			if token == "bound" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var body ampapi.Document
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			var ids []string
			for _, it := range body.Data {
				ids = append(ids, it.Type+":"+it.ID)
			}
			if r.Method != "POST" || token != "renewed" || !slices.Equal(ids, []string{"songs:42", "library-songs:i.x", "songs:42"}) {
				t.Errorf("wrong write: %v", ids)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	d := NewData(DataConfig{Scope: playback.Scope{Storefront: "JP"}, API: api, MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
		if refresh {
			refreshed.Add(1)
			return "renewed", nil
		}
		return "bound", nil
	}})
	songs, err := d.SearchSongs(t.Context(), "sample")
	if err != nil || len(songs) != 1 || songs[0].CatalogID != "42" || songs[0].Duration != 123*time.Millisecond {
		t.Fatalf("songs = %+v, err = %v", songs, err)
	}
	if err := d.Playlists().Add(t.Context(), "p.x", songs[0], Song{}); !errors.Is(err, ErrSongID) || writes.Load() != 0 {
		t.Fatalf("invalid batch was partially written: %v", err)
	}
	if err := d.Playlists().Add(t.Context(), "p.x", songs[0], Song{LibraryID: "i.x", CatalogID: "42"}, songs[0]); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 2 || refreshed.Load() != 1 {
		t.Fatalf("writes=%d refreshes=%d", writes.Load(), refreshed.Load())
	}
}

func TestDataGuestDoesNotBorrowUserOrRetryPrivateCalls(t *testing.T) {
	var hits atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Media-User-Token") != "" {
			t.Error("borrowed search credential")
		}
		io.WriteString(w, `{"results":{}}`)
	})
	d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: "us"}})
	if _, err := d.Catalog().Search(t.Context(), "x", browse.SearchOptions{MediaUserToken: "other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Library().Songs(t.Context(), library.ItemsOptions{}); !errors.Is(err, library.ErrMediaUserTokenRequired) || hits.Load() != 1 {
		t.Fatalf("unexpected anonymous library access: %v", err)
	}
}

func TestSessionServicesCancelOnClose(t *testing.T) {
	started := make(chan struct{})
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})
	s, err := NewSession(SessionConfig{
		Playback: playback.Config{API: api, MediaUserToken: FixedToken("signed-in")},
		Start:    func(amhelper.Config) (Host, error) { return testHost{http.DefaultTransport}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	lib := s.Library()
	finished := make(chan error, 1)
	go func() {
		_, err := lib.Items(t.Context(), library.KindSongs, library.ItemsOptions{})
		finished <- err
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatalf("request not started: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; !errors.Is(err, ErrClosed) {
		t.Fatalf("in-flight request: %v", err)
	}
	if err := lib.SetFavorite(t.Context(), Song{CatalogID: "42"}, true); !errors.Is(err, ErrClosed) {
		t.Fatalf("retained library: %v", err)
	}
}

func TestRenewalDoesNotRestartPagedOperation(t *testing.T) {
	var first, second, third atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Media-User-Token")
		switch r.URL.Query().Get("offset") {
		case "0":
			first.Add(1)
		case "10":
			second.Add(1)
			if token == "initial" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		default:
			third.Add(1)
			if token != "new" {
				t.Error("new page reused the rejected token")
			}
			io.WriteString(w, `{"data":[]}`)
			return
		}
		io.WriteString(w, `{"next":"more","data":[{"id":"42","type":"songs"}]}`)
	})
	d := NewData(DataConfig{API: api, MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
		if refresh {
			return "new", nil
		}
		return "initial", nil
	}})
	items, err := d.RecentSongs(t.Context(), 30)
	if err != nil || len(items) != 2 || first.Load() != 1 || second.Load() != 2 || third.Load() != 1 {
		t.Fatalf("items=%v err=%v calls=%d/%d/%d", items, err, first.Load(), second.Load(), third.Load())
	}
}
