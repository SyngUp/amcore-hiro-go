package amsdk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/activity"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/internal/teststate"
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

func TestLookupAndLyricsShareRenewal(t *testing.T) {
	for _, sf := range []string{"", "jp"} {
		t.Run("storefront="+sf, func(t *testing.T) {
			var refreshed atomic.Int32
			api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Media-User-Token") != "new" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch r.URL.Path {
				case "/v1/me/storefront":
					io.WriteString(w, `{"data":[{"id":"jp"}]}`)
				case "/v1/catalog/jp/songs/42/lyrics":
					io.WriteString(w, `{"data":[{"attributes":{"ttml":"ok"}}]}`)
				default:
					http.NotFound(w, r)
				}
			})
			d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: sf}, MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
				if refresh {
					refreshed.Add(1)
					return "new", nil
				}
				return "old", nil
			}})
			doc, err := d.Lyrics(t.Context(), Song{CatalogID: "42"}, ampapi.LyricsOptions{PlainOnly: true})
			if err != nil || doc != "ok" || refreshed.Load() != 1 {
				t.Fatalf("doc=%q refreshes=%d err=%v", doc, refreshed.Load(), err)
			}
		})
	}
}

func TestRateLimitedPlaylistWriteIsNotReplayed(t *testing.T) {
	var writes atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	d := NewData(DataConfig{API: api, MediaUserToken: FixedToken("user")})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := d.Playlists().Add(ctx, "p.x", Song{CatalogID: "42"})
	var re *ampapi.RequestError
	if writes.Load() != 1 || !errors.As(err, &re) || re.StatusCode != 429 || re.RetryAfter != time.Minute {
		t.Fatalf("writes=%d err=%v", writes.Load(), err)
	}
}

func TestPlaylistRemovalResolvesCatalogIDsAndRenewsOnlyRejectedDelete(t *testing.T) {
	var attempts atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 && r.Method == http.MethodGet {
			io.WriteString(w, `{"data":[{"type":"library-songs","id":"i.a","attributes":{"playParams":{"catalogId":42}}},{"type":"library-songs","id":"i.b"}]}`)
			return
		}
		id := r.URL.Query().Get("ids[library-songs]")
		if r.Method != http.MethodDelete || n == 2 && id != "i.a" || n >= 3 && id != "i.b" {
			t.Errorf("attempt %d: %s %q", n, r.Method, id)
		}
		if n == 3 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if n == 4 && r.Header.Get("Media-User-Token") != "new" {
			t.Error("retry did not renew")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	d := NewData(DataConfig{API: api, MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
		if refresh {
			return "new", nil
		}
		return "old", nil
	}})
	err := d.Playlists().Remove(t.Context(), "p.x", SongFromID(" 42 "), SongFromID("i.b"))
	if err != nil || attempts.Load() != 4 {
		t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestRefreshFailureIsNotAnonymousSuccess(t *testing.T) {
	offline := errors.New("offline")
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Media-User-Token") == "" {
			t.Error("anonymous retry hid renewal failure")
		}
		w.WriteHeader(http.StatusForbidden)
	})
	d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: "jp"}, MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
		if refresh {
			return "", offline
		}
		return "old", nil
	}})
	if _, err := d.Catalog().Charts(t.Context(), browse.ChartsOptions{}); !errors.Is(err, offline) {
		t.Fatalf("lost refresh error: %v", err)
	}
}

func TestReporterSurfacesCredentialError(t *testing.T) {
	offline := errors.New("offline")
	s, err := NewSession(SessionConfig{
		Playback: playback.Config{MediaUserToken: func(context.Context, bool) (string, error) { return "", offline }},
		Start:    func(amhelper.Config) (Host, error) { return testHost{http.DefaultTransport}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var failed atomic.Bool
	r := s.Reporter(func(err error) { failed.Store(errors.Is(err, offline)) })
	r.Start(activity.Song{ID: "42"}, 0, false)
	r.Flush(time.Second)
	if !failed.Load() {
		t.Fatal("lost activity credential error")
	}
}

func TestDataRejectsRetiredHostIdentity(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var retired atomic.Bool
			api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if retired.Swap(true) {
					t.Error("sent another request after account switch")
				}
				w.WriteHeader(status)
				io.WriteString(w, `{"data":[]}`)
			})
			d := NewData(DataConfig{API: api, Current: func() bool { return !retired.Load() },
				MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
					if refresh || retired.Load() {
						t.Error("requested credentials for a stale identity")
					}
					return "user", nil
				}})
			for range 2 {
				if _, err := d.Library().Songs(t.Context(), library.ItemsOptions{}); !errors.Is(err, ErrStaleAccount) {
					t.Fatalf("stale result: %v", err)
				}
			}
		})
	}
}

func TestPublicPlaylistSkipsMediaToken(t *testing.T) {
	t.Parallel()
	var get, auth, token atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		get.Add(1)
		if r.Header.Get("Media-User-Token") != "" {
			auth.Add(1)
		}
		io.WriteString(w, `{"data":[{"id":"pl.1","type":"playlists","attributes":{"name":"x"}}]}`)
	})
	d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: "jp"}, MediaUserToken: func(ctx context.Context, refresh bool) (string, error) { token.Add(1); return "offline", nil }})
	if _, err := d.Catalog().Playlist(t.Context(), "pl.1"); err != nil {
		t.Fatal(err)
	}
	if token.Load() != 0 || get.Load() != 1 || auth.Load() != 0 {
		t.Fatalf("token %d, GET %d, authenticated %d", token.Load(), get.Load(), auth.Load())
	}
}

func TestCatalogPlaylistFallsBackWhenStorefrontCallbackReturnsEmpty(t *testing.T) {
	t.Parallel()
	var token, storefront, catalog atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/me/storefront":
			storefront.Add(1)
			if r.Header.Get("Media-User-Token") != "account" {
				t.Error("missing storefront credentials")
			}
			io.WriteString(w, `{"data":[{"id":"jp"}]}`)
		case "/v1/catalog/jp/playlists/pl.1":
			catalog.Add(1)
			if r.Header.Get("Media-User-Token") != "" {
				t.Error("sent a private token to a public playlist")
			}
			io.WriteString(w, `{"data":[{"id":"pl.1","type":"playlists","attributes":{"name":"x"}}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	d := NewData(DataConfig{API: api, Storefront: func(context.Context) (string, error) { return "", nil }, MediaUserToken: func(context.Context, bool) (string, error) { token.Add(1); return "account", nil }})
	_, err := d.Catalog().Playlist(t.Context(), "pl.1")
	if err != nil || token.Load() != 1 || storefront.Load() != 1 || catalog.Load() != 1 {
		t.Fatalf("token %d, storefront %d, catalog %d, err %v", token.Load(), storefront.Load(), catalog.Load(), err)
	}
}

func TestNativeLyricsRejectionClearsSessionEvenIfRenewalFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	teststate.Seed(t, dir, "acct", "user@example.test", "143462", "123")
	file := filepath.Join(dir, "accounts", "acct", "session.json")
	if err := account.UpdateSessionAMPTokens(file, account.AMPTokens{MediaUserToken: "refused"}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	})
	offline := amhelper.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	m, err := amcore.Open(dir, amcore.ManagerOptions{AMPClient: api, HTTPClient: &http.Client{Transport: offline}, DisableDiskKeyCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: "jp"}, MediaUserToken: func(ctx context.Context, force bool) (string, error) {
		tok, err := m.MediaUserToken(ctx, "acct", force)
		return tok.MusicToken, err
	}})
	for range 2 {
		if _, err := d.Lyrics(t.Context(), Song{CatalogID: "123"}, ampapi.LyricsOptions{}); err == nil {
			t.Fatal("expected auth failure")
		}
	}
	saved, err := account.LoadStoreSession(file)
	if err != nil || saved.MediaUserToken != "" || calls.Load() != 1 {
		t.Fatalf("reused refused session on disk or over HTTP: calls %d, err %v", calls.Load(), err)
	}
}
