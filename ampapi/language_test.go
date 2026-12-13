package ampapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
)

func languageClient(t *testing.T, cfg ampapi.Config, handle http.HandlerFunc) *ampapi.Client {
	t.Helper()
	srv := httptest.NewServer(handle)
	t.Cleanup(srv.Close)
	cfg.APIBase = srv.URL
	cfg.WebPlaybackURL = srv.URL + "/upload"
	cfg.AllowInsecureHTTP = true
	cfg.RequestBurst = 20
	cfg.DeveloperTokenProvider = func(context.Context, bool) (string, time.Time, error) {
		return "dev", time.Time{}, nil
	}
	return ampapi.NewClient(cfg)
}

func TestDefaultLanguagePolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		config  ampapi.Config
		catalog string
		lyrics  string
	}{
		{"defaults", ampapi.Config{}, "en-US", "en"},
		{"storefront", ampapi.Config{Language: " ", OmitDefaultLanguage: true}, "", ""},
		{"explicit catalog", ampapi.Config{Language: " fr-CA ", OmitDefaultLanguage: true}, "fr-CA", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := languageClient(t, tc.config, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch r.URL.Path {
				case "/upload":
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if lang, ok := body["language"]; ok != (tc.catalog != "") || ok && lang != tc.catalog {
						t.Errorf("upload language = %v, present = %v", lang, ok)
					}
					fmt.Fprint(w, `{"songList":[{"assets":[{"URL":"https://a.blobstore.apple.com/a.m4a","metadata":{"fileExtension":"m4a"}}]}]}`)
				case "/v1/catalog/ca/songs/1/lyrics":
					if q.Has("l[lyrics]") != (tc.lyrics != "") || q.Get("l[lyrics]") != tc.lyrics || q.Has("l") {
						t.Errorf("unexpected lyrics query: %v", q)
					}
					fmt.Fprint(w, `{"data":[{"attributes":{"text":"lyrics"}}]}`)
				default:
					if q.Has("l") != (tc.catalog != "") || q.Get("l") != tc.catalog {
						t.Errorf("unexpected language on %s", r.URL)
					}
					switch r.URL.Path {
					case "/v1/me/library/search":
						fmt.Fprint(w, `{"results":{}}`)
					case "/v1/me/music-summaries":
						fmt.Fprint(w, `{"data":[{"id":"1","type":"music-summaries","attributes":{"period":"year","year":2025}}]}`)
					case "/v1/catalog/ca/songs", "/v1/catalog/ca/songs/1":
						fmt.Fprint(w, `{"data":[{"id":"1","type":"songs"}]}`)
					default:
						http.NotFound(w, r)
					}
				}
			})
			ctx := t.Context()
			if _, err := c.SongMetadata(ctx, "ca", "1"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.SongsByISRC(ctx, "ca", "USUG11901472"); err != nil {
				t.Fatal(err)
			}
			lib := library.New(c)
			if _, err := lib.Search(ctx, "user", "term", library.KindSongs, 0, 5); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Replay(ctx, "user"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.UploadAsset(ctx, "user", "i.1"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.SongLyrics(ctx, "user", "ca", "1", ampapi.LyricsOptions{PlainOnly: true}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOmitDefaultLanguageKeepsLyricsOverrides(t *testing.T) {
	t.Parallel()
	c := languageClient(t, ampapi.Config{OmitDefaultLanguage: true}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/me/storefront":
			fmt.Fprint(w, `{"data":[{"id":"ca","attributes":{"defaultLanguageTag":"fr-CA"}}]}`)
		case "/v1/storefronts/ca":
			fmt.Fprint(w, `{"data":[{"id":"ca","attributes":{"defaultLanguageTag":"en-CA"}}]}`)
		default:
			fmt.Fprintf(w, `{"data":[{"attributes":{"text":%q}}]}`, r.URL.Query().Get("l[lyrics]"))
		}
	})
	ctx := t.Context()
	if _, err := c.AccountStorefront(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Storefront(ctx, "ca"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ user, language, want string }{
		{"first", " ja ", "ja"},
		{"first", "", "fr-CA"},
		{"other", "", "en-CA"},
	} {
		got, err := c.SongLyrics(ctx, tc.user, "ca", "1", ampapi.LyricsOptions{Language: tc.language})
		if err != nil || got != tc.want {
			t.Errorf("lyrics language = %q, %v; want %q", got, err, tc.want)
		}
	}
}
