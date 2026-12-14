package amsdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

const catalogMaster = "https://aod.itunes.apple.com/catalog/master.m3u8"

func TestSongHintsDistinguishOmittedAndExplicitEmpty(t *testing.T) {
	const rows = `{"id":"1","type":"songs","attributes":{}},
		{"id":"2","type":"songs","attributes":{"audioTraits":[],"extendedAssetUrls":{}}},
		{"id":"3","type":"songs","attributes":{"audioTraits":null,"extendedAssetUrls":null}},
		{"id":"4","type":"songs","attributes":{"extendedAssetUrls":{"enhancedHls":"` + catalogMaster + `"}}}`
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/jp/albums/90":
			io.WriteString(w, `{"data":[{"id":"90","type":"albums","relationships":{"tracks":{"data":[`+rows+`]}}}]}`)
		case "/v1/catalog/jp/search":
			io.WriteString(w, `{"results":{"songs":{"data":[`+rows+`]}}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	store := playback.NewHintStore()
	d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: "jp"}, Hints: store})
	album, err := d.Catalog().Album(t.Context(), "90")
	if err != nil || len(album.Tracks) != 4 || !album.Tracks[0].ExtendedAssetURLsResolved {
		t.Fatalf("catalog: %+v, %v", album.Tracks, err)
	}
	songs, err := d.SearchSongs(t.Context(), "test")
	if err != nil || len(songs) != 4 {
		t.Fatalf("search: %+v, %v", songs, err)
	}
	for _, list := range [][]Song{songsFromCatalog(album.Tracks), songs} {
		for _, s := range list {
			req, err := s.Request("hires", playback.QualityPolicy{})
			if err != nil {
				t.Fatal(err)
			}
			h := req.Hints
			if h.TraitsKnown != (req.ID == "2") || h.MasterKnown != (req.ID == "2" || req.ID == "4") || (h.MasterURL == catalogMaster) != (req.ID == "4") {
				t.Fatalf("request %s: %+v", req.ID, h)
			}
		}
	}
	if _, ok := store.Lookup("jp", "1"); ok {
		t.Fatal("stub treated as negative")
	}
	if got, ok := store.Lookup("jp", "2"); !ok || !got.TraitsKnown || !got.MasterKnown || got.MasterURL != "" {
		t.Fatalf("empty: %+v", got)
	}
}

type hintEngine struct {
	amhelper.FairPlayEngine
	dispatch atomic.Int32
}

func (*hintEngine) Ready() bool { return true }
func (e *hintEngine) M3U8(context.Context, string) (string, error) {
	e.dispatch.Add(1)
	return "", amcore.ErrNoHLSPlaylist
}
func (*hintEngine) Key(context.Context, string, string) (*fairplay.Key, error) {
	return fairplay.NewKey(make([]byte, 16), make([]byte, 16))
}

func TestBrowseBeforeSessionUsesCatalogMasterByID(t *testing.T) {
	const attrs = `"attributes":{"audioTraits":["lossless"],"extendedAssetUrls":{"enhancedHls":"` + catalogMaster + `"}}`
	var requests, masters atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/v1/catalog/jp/albums/90":
			io.WriteString(w, `{"data":[{"id":"90","type":"albums","relationships":{"tracks":{"data":[{"id":"1","type":"songs",`+attrs+`}]}}}]}`)
		case "/v1/catalog/jp/search":
			io.WriteString(w, `{"results":{"songs":{"data":[{"id":"2","type":"songs"},{"id":"1","type":"songs","attributes":{}}]}},"resources":{"songs":{"2":{"id":"2","type":"songs",`+attrs+`}}}}`)
		case "/v1/catalog/jp/charts":
			io.WriteString(w, `{"results":{"songs":[{"chart":"songs","data":[{"id":"3","type":"songs",`+attrs+`}]}]}}`)
		case "/v1/catalog/jp/playlists/pl.1":
			io.WriteString(w, `{"data":[{"id":"pl.1","type":"playlists","relationships":{"tracks":{"data":[{"id":"4","type":"songs",`+attrs+`}]}}}]}`)
		case "/v1/me/recommendations":
			io.WriteString(w, `{"data":[{"type":"personal-recommendation","attributes":{},"relationships":{"contents":{"data":[{"type":"library-songs","id":"i.5","attributes":{},"relationships":{"catalog":{"data":[{"type":"songs","id":"5",`+attrs+`}]}}}]}}}]}`)
		case "/v1/catalog/jp/songs/6":
			io.WriteString(w, `{"data":[{"id":"6","type":"songs",`+attrs+`}]}`)
		default:
			t.Errorf("unexpected metadata request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	store := playback.NewHintStore()
	d := NewData(DataConfig{API: api, Scope: playback.Scope{Storefront: " JP "}, MediaUserToken: FixedToken("bound"), Hints: store})
	if _, err := d.Catalog().Album(ctx, "90"); err != nil {
		t.Fatal(err)
	}
	songs, err := d.SearchSongs(ctx, "track")
	if err != nil || len(songs) != 2 {
		t.Fatalf("search: %+v, %v", songs, err)
	}
	req, err := songs[0].Request("hires", playback.QualityPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	songs[0].Hints.Traits[0] = "atmos"
	if !slices.Equal(req.Hints.Traits, []string{"lossless"}) {
		t.Fatal("request aliases song traits")
	}
	if _, err := d.Catalog().Charts(ctx, browse.ChartsOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Catalog().Playlist(ctx, "pl.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Home(ctx, browse.ListenNowOptions{}); err != nil {
		t.Fatal(err)
	}

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog/master.m3u8":
			masters.Add(1)
			io.WriteString(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-STREAM-INF:BANDWIDTH=1600000,AUDIO="audio-alac-stereo-48000-24"
media.m3u8
`)
		case "/catalog/media.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"song.mp4\"\n#EXTINF:1,\nsong.mp4\n#EXT-X-ENDLIST\n")
		case "/catalog/song.mp4":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected CDN path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer cdn.Close()
	eng := &hintEngine{}
	session := func(sf string) *Session {
		s, err := NewSession(SessionConfig{
			Playback: playback.Config{Scope: playback.Scope{Storefront: sf}, Hints: store, API: api, MediaUserToken: FixedToken("bound")},
			Helper:   amhelper.Config{Engine: eng, Apple: cdn.URL},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s := session("jp")
	if _, err := s.Catalog().Song(ctx, "6"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
		st, err := s.Resolve(ctx, playback.Request{ID: id, Quality: "hires"})
		if err != nil || st.Quality != "lossless" || !strings.Contains(st.URL, "master=") {
			t.Fatalf("resolve %s: %+v, %v", id, st, err)
		}
	}
	if eng.dispatch.Load() != 0 || masters.Load() != 6 || requests.Load() != 6 {
		t.Fatalf("dispatch=%d masters=%d metadata=%d", eng.dispatch.Load(), masters.Load(), requests.Load())
	}
	if _, err := session("us").Resolve(ctx, playback.Request{ID: "1", Quality: "hires"}); err == nil || eng.dispatch.Load() == 0 || masters.Load() != 6 {
		t.Fatalf("cross-storefront reuse: %v dispatch=%d masters=%d", err, eng.dispatch.Load(), masters.Load())
	}
}

func TestClientBindsDataBeforeSession(t *testing.T) {
	c := testClient(t)
	ctx := amcore.WithAccount(t.Context(), "one")
	d, err := c.Data(ctx)
	if err != nil || len(c.sessions) != 0 || d.hints == nil || d.identity.Storefront != "jp" {
		t.Fatalf("data failed to bind: %v", err)
	}
	d.api = testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"1","type":"songs","attributes":{"audioTraits":["lossless"]}}]}`)
	})
	if _, err := d.Catalog().Song(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	s, err := c.Session(ctx)
	if err != nil || s.hints != d.hints {
		t.Fatalf("store not shared: %v", err)
	}
	if _, ok := s.hints.Lookup("jp", "1"); !ok {
		t.Fatal("missing discovery hints")
	}
	if err := c.Manager().RemoveAccount("one"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Catalog().Song(ctx, "1"); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("stale data: %v", err)
	}
}

func TestHintsFollowRequestStorefrontAndRejectStaleResults(t *testing.T) {
	store := playback.NewHintStore()
	var current atomic.Bool
	current.Store(true)
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/3") {
			current.Store(false)
		}
		fmt.Fprintf(w, `{"data":[{"id":%q,"type":"songs","attributes":{"audioTraits":[]}}]}`, r.URL.Path[len(r.URL.Path)-1:])
	})
	type regionKey struct{}
	d := NewData(DataConfig{
		API: api, Hints: store, Current: current.Load,
		Storefront: func(ctx context.Context) (string, error) { return ctx.Value(regionKey{}).(string), nil },
	})
	for _, tc := range []struct{ sf, id, other string }{{"jp", "1", "us"}, {"us", "2", "jp"}, {"us", "3", "jp"}} {
		ctx := context.WithValue(t.Context(), regionKey{}, tc.sf)
		_, err := d.Catalog().Song(ctx, tc.id)
		if tc.id == "3" {
			if !errors.Is(err, ErrStaleAccount) {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if _, ok := store.Lookup(tc.sf, tc.id); ok != (err == nil) {
			t.Errorf("wrong hint presence for %s/%s", tc.sf, tc.id)
		}
		if _, ok := store.Lookup(tc.other, tc.id); ok {
			t.Fatal("cross-storefront write")
		}
	}
}

func TestLibraryPlaylistHintsUseOnlyCatalogIDs(t *testing.T) {
	store := playback.NewHintStore()
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[
			{"type":"library-songs","id":"i.1","attributes":{"playParams":{"catalogId":1},"audioTraits":["lossless"]},
			 "relationships":{"catalog":{"data":[{"type":"songs","id":"1","attributes":{"extendedAssetUrls":{"enhancedHls":"`+catalogMaster+`"}}}]}}},
			{"type":"library-songs","id":"i.2","attributes":{"audioTraits":["lossless"]}},
			{"type":"music-videos","id":"3","attributes":{"audioTraits":["lossless"]}}
		]}`)
	})
	d := NewData(DataConfig{API: api, Hints: store, Scope: playback.Scope{Storefront: "us"}, MediaUserToken: FixedToken("bound")})
	if _, err := d.Playlists().AllTracks(t.Context(), "p.1"); err != nil {
		t.Fatal(err)
	}
	h, ok := store.Lookup("us", "1")
	if !ok || !slices.Equal(h.Traits, []string{"lossless"}) || h.MasterURL != catalogMaster {
		t.Fatalf("catalog pairing: %+v", h)
	}
	for _, id := range []string{"i.1", "i.2", "3"} {
		if _, ok := store.Lookup("us", id); ok {
			t.Fatalf("unexpected hint for %s", id)
		}
	}
}
