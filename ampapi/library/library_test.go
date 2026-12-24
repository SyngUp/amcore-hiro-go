package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func newTestLibraryClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	api := ampapi.NewClient(ampapi.Config{
		APIBase:           baseURL,
		AllowInsecureHTTP: true,
		RequestsPerSecond: 200,
		RequestBurst:      200,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	})
	return New(api)
}

func TestHelpersClassifySortOrderAndCatalogLink(t *testing.T) {
	if _, ok := AllowedSort("-dateAdded"); !ok {
		t.Fatal("-dateAdded must be allowed")
	}
	if _, ok := AllowedSort("artistName"); ok {
		t.Fatal("artistName must be rejected")
	}

	fav := Item{ID: "p.fav", CanDelete: false, HasCatalog: false, CatalogID: ""}
	if !IsFavoriteSongsPlaylist(fav) || ClassifyPlaylistKind(fav) != PlaylistFavorites {
		t.Fatalf("expected favorites, got %v", ClassifyPlaylistKind(fav))
	}
	if got := ClassifyPlaylistKind(Item{ID: "p.1", CanEdit: true, CanDelete: true}); got != PlaylistOwn {
		t.Fatalf("expected own, got %v", got)
	}
	if got := ClassifyPlaylistKind(Item{ID: "p.2", CatalogID: "pl.rp-123", CanDelete: true}); got != PlaylistReplay {
		t.Fatalf("expected replay, got %v", got)
	}
	if got := ClassifyPlaylistKind(Item{ID: "p.3", CatalogID: "pl.u-abc", CanDelete: true}); got != PlaylistShared {
		t.Fatalf("expected shared, got %v", got)
	}
	if got := ClassifyPlaylistKind(Item{ID: "p.4", CatalogID: "pl.f4d106fed2bd41149aaacabb233eb5eb", CanDelete: true}); got != PlaylistEditorial {
		t.Fatalf("expected editorial, got %v", got)
	}

	// 1970-01-01 falls back to lastModifiedDate.
	ts := PlaylistOrderTime("1970-01-01T00:00:00Z", "2026-05-01T12:00:00Z")
	if ts != time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC).Unix() {
		t.Fatalf("PlaylistOrderTime = %d", ts)
	}

	// CatalogLink strips query/fragment on music.apple.com URLs and synthesizes song/playlist URLs.
	gotLink := CatalogLink("us", KindAlbums, Item{CatalogID: "123", CatalogURL: "https://music.apple.com/us/album/foo/123?uo=4#frag"})
	if gotLink != "https://music.apple.com/us/album/foo/123" {
		t.Fatalf("CatalogLink(url) = %q", gotLink)
	}
	if got := CatalogLink("jp", KindSongs, Item{CatalogID: "456"}); got != "https://music.apple.com/jp/song/456" {
		t.Fatalf("CatalogLink(song) = %q", got)
	}
	if got := CatalogLink("jp", KindSongs, Item{}); got != "" {
		t.Fatalf("CatalogLink(empty) = %q", got)
	}
}

func TestReadEndpointsAndEdgeCases(t *testing.T) {
	var artistSort string
	var albumBatchChunks []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/me/library/artists":
			artistSort = r.URL.Query().Get("sort")
			_, _ = w.Write([]byte(`{"data":[{"id":"r.1","type":"library-artists","attributes":{"name":"Artist A"},"relationships":{"catalog":{"data":[{"id":"99","attributes":{"url":"https://music.apple.com/us/artist/a/99"}}]}}}]}`))
		case "/v1/me/library/songs":
			_, _ = w.Write([]byte(`{"data":[{"id":"i.1","type":"library-songs","attributes":{"name":"Track 1","playParams":{"id":"i.1","catalogId":555}},"relationships":{"albums":{"data":[{"id":"l.1","attributes":{"name":"Alb 1","artistName":"Art 1"}}]}}}]}`))
		case "/v1/me/library/playlists/p.1/tracks":
			if r.URL.Query().Get("offset") == "100" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"i.1","type":"library-songs","attributes":{"name":"Track 1"}}],"meta":{"total":1}}`))
		case "/v1/me/library/albums/l.missing/catalog":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/me/library/albums/l.ok/catalog":
			_, _ = w.Write([]byte(`{"data":[{"id":"100","attributes":{"url":"https://music.apple.com/us/album/ok/100"}}]}`))
		case "/v1/me/library/albums":
			ids := strings.Split(r.URL.Query().Get("ids"), ",")
			albumBatchChunks = append(albumBatchChunks, len(ids))
			data := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				data = append(data, map[string]any{
					"id":   id,
					"type": "library-albums",
					"relationships": map[string]any{
						"catalog": map[string]any{
							"data": []map[string]any{{"id": "1", "attributes": map[string]any{"url": "https://music.apple.com/us/album/" + id}}},
						},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/v1/me/library/recently-added":
			_, _ = w.Write([]byte(`{"data":[{"id":"l.9","type":"library-albums"}],"resources":{"library-albums":{"l.9":{"id":"l.9","type":"library-albums","attributes":{"name":"Recent Alb"}}}}}`))
		case "/v1/me/library/playlist-folders/p.playlistsroot/children":
			_, _ = w.Write([]byte(`{"data":[{"id":"p.sub","type":"library-playlist-folders"}],"resources":{"library-playlist-folders":{"p.sub":{"id":"p.sub","type":"library-playlist-folders","attributes":{"name":"Jazz Folder"}}}}}`))
		case "/v1/me/library/artists/r.1":
			_, _ = w.Write([]byte(`{"data":[{"id":"r.1","type":"library-artists"}],"resources":{"library-artists":{"r.1":{"id":"r.1","type":"library-artists","attributes":{"name":"Artist A"},"relationships":{"albums":{"data":[{"id":"l.1","type":"library-albums"}]},"catalog":{"data":[{"id":"99","type":"artists"}]}}}},"library-albums":{"l.1":{"id":"l.1","type":"library-albums","attributes":{"name":"Alb 1"}}},"artists":{"99":{"id":"99","type":"artists","attributes":{"artwork":{"url":"https://img/a.jpg"}}}}}}`))
		case "/v1/me/recent/played/tracks":
			_, _ = w.Write([]byte(`{"data":[{"id":"101","type":"songs","attributes":{"name":"Played 1"}}]}`))
		case "/v1/catalog/us/stations":
			_, _ = w.Write([]byte(`{"data":[{"id":"ra.me","type":"stations","attributes":{"name":"Your Station"}}]}`))
		case "/v1/me/recent/radio-stations":
			_, _ = w.Write([]byte(`{"data":[{"id":"ra.recent","type":"stations","attributes":{"name":"Indie Radio","isLive":false}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestLibraryClient(t, srv.URL)

	// Artists must ignore NewestFirst and send sort=name.
	artistsPage, err := c.Items(context.Background(), "mut", KindArtists, ItemsOptions{NewestFirst: true})
	if err != nil || artistSort != "name" || len(artistsPage.Items) != 1 || artistsPage.Items[0].CatalogID != "99" {
		t.Fatalf("Items(artists) = %+v, sort=%q err=%v", artistsPage, artistSort, err)
	}

	// SongsNewestFirst includes parent library album.
	songs, hasMore, err := c.SongsNewestFirst(context.Background(), "mut", 0, 50)
	if err != nil || hasMore || len(songs) != 1 || songs[0].LibraryAlbumID != "l.1" || songs[0].CatalogID != "555" {
		t.Fatalf("SongsNewestFirst = %+v, %v, %v", songs, hasMore, err)
	}

	// PlaylistTracks: offset > 0 404 => empty page.
	pt, err := c.PlaylistTracks(context.Background(), "mut", "p.1", 100, 100)
	if err != nil || len(pt.Items) != 0 {
		t.Fatalf("PlaylistTracks(offset>0 404) = %+v, %v", pt, err)
	}

	// AlbumCatalogURL 404 => ("", false, nil); hit => (url, true, nil).
	if u, ok, err := c.AlbumCatalogURL(context.Background(), "mut", "l.missing"); err != nil || ok || u != "" {
		t.Fatalf("AlbumCatalogURL(missing) = %q, %v, %v", u, ok, err)
	}
	if u, ok, err := c.AlbumCatalogURL(context.Background(), "mut", "l.ok"); err != nil || !ok || u == "" {
		t.Fatalf("AlbumCatalogURL(ok) = %q, %v, %v", u, ok, err)
	}

	// AlbumsCatalogURLs chunks at 25.
	ids := make([]string, 30)
	for i := range ids {
		ids[i] = fmt.Sprintf("l.%d", i+1)
	}
	urls, err := c.AlbumsCatalogURLs(context.Background(), "mut", ids)
	if err != nil || len(urls) != 30 || len(albumBatchChunks) != 2 || albumBatchChunks[0] != 25 || albumBatchChunks[1] != 5 {
		t.Fatalf("AlbumsCatalogURLs len=%d chunks=%v err=%v", len(urls), albumBatchChunks, err)
	}

	// RecentlyAdded, PlaylistFolders, LibraryArtist, RecentPlayedTracks, Stations.
	ra, err := c.RecentlyAdded(context.Background(), "mut", 0, 25)
	if err != nil || len(ra.Items) != 1 || ra.Items[0].Name != "Recent Alb" {
		t.Fatalf("RecentlyAdded = %+v, %v", ra, err)
	}
	fld, err := c.PlaylistFolders(context.Background(), "mut", "", 0, 100)
	if err != nil || fld.ID != "p.playlistsroot" || len(fld.Items) != 1 {
		t.Fatalf("PlaylistFolders = %+v, %v", fld, err)
	}
	la, err := c.LibraryArtist(context.Background(), "mut", "r.1")
	if err != nil || la.CatalogID != "99" || len(la.Albums) != 1 || la.ArtworkURL != "https://img/a.jpg" {
		t.Fatalf("LibraryArtist = %+v, %v", la, err)
	}
	recentTracks, err := c.RecentPlayedTracks(context.Background(), "mut", 10)
	if err != nil || len(recentTracks) != 1 || recentTracks[0].ID != "101" {
		t.Fatalf("RecentPlayedTracks = %+v, %v", recentTracks, err)
	}
	pStations, err := c.PersonalStations(context.Background(), "us", "mut")
	if err != nil || len(pStations) != 1 || pStations[0].ID != "ra.me" {
		t.Fatalf("PersonalStations = %+v, %v", pStations, err)
	}
	rStations, err := c.RecentRadioStations(context.Background(), "mut", 10)
	if err != nil || len(rStations) != 1 || rStations[0].ID != "ra.recent" {
		t.Fatalf("RecentRadioStations = %+v, %v", rStations, err)
	}
}

func TestRatingsFavoritesInLibraryAndSafeDeleteAndPlaylistCRUD(t *testing.T) {
	var ops []string
	var reorderPayload struct {
		Data []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"data"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ops = append(ops, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		switch {
		case r.URL.Path == "/v1/me/ratings/songs" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":[{"id":"100","attributes":{"value":1}}]}`))
		case r.URL.Path == "/v1/me/ratings/library-songs" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":[{"id":"i.up1","attributes":{"value":-1}}]}`))
		case r.URL.Path == "/v1/catalog/us" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":[{"id":"100","attributes":{"inLibrary":true}},{"id":"101","attributes":{"inLibrary":false}}]}`))
		case r.URL.Path == "/v1/catalog/us/albums/500":
			_, _ = w.Write([]byte(`{"data":[{"id":"500","attributes":{"inLibrary":true,"inFavorites":true},"relationships":{"library":{"data":[{"id":"l.500","type":"library-albums"}]}}}]}`))
		case r.URL.Path == "/v1/me/ratings/songs/100" && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v1/me/library" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"meta":{"operation":{"songs":{"100":[{"id":"i.new100"}]}}}}`))
		case r.URL.Path == "/v1/me/favorites":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/albums/l.uploaded/tracks":
			_, _ = w.Write([]byte(`{"data":[
				{"id":"i.matched","type":"library-songs","attributes":{"playParams":{"id":"i.matched","kind":"song","catalogId":123}}},
				{"id":"i.upload","type":"library-songs","attributes":{"playParams":{"id":"i.upload","kind":"song"}}}
			]}`))
		case r.URL.Path == "/v1/me/library/albums/l.clean/tracks":
			_, _ = w.Write([]byte(`{"data":[{"id":"i.s1","type":"library-songs","attributes":{"playParams":{"id":"i.s1","kind":"song","catalogId":123}}}]}`))
		case r.URL.Path == "/v1/me/library/songs/i.s1" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/albums/l.clean" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/playlists/p.mine" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":[{"id":"p.mine","attributes":{"name":"Mine","canEdit":true}}]}`))
		case r.URL.Path == "/v1/me/library/playlists/p.saved" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":[{"id":"p.saved","attributes":{"name":"Saved","canEdit":false}}]}`))
		case r.URL.Path == "/v1/me/library/playlists/p.saved" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/playlists" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"data":[{"id":"p.created","type":"library-playlists","attributes":{"name":"Roadtrip","canEdit":true}}]}`))
		case r.URL.Path == "/v1/me/library/playlists/p.created" && (r.Method == http.MethodPatch || r.Method == http.MethodDelete):
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/playlists/p.created/tracks" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/playlists/p.created/tracks" && r.Method == http.MethodGet:
			// Song0, MusicVideo (index 1!), Song1 -> moving audio index 0 to 1 must keep MusicVideo at index 1!
			_, _ = w.Write([]byte(`{"data":[
				{"id":"i.t0","type":"library-songs","attributes":{"playParams":{"id":"i.t0","catalogId":1000}}},
				{"id":"mv.1","type":"library-music-videos"},
				{"id":"i.t1","type":"library-songs","attributes":{"playParams":{"id":"i.t1","catalogId":2000}}}
			]}`))
		case r.URL.Path == "/v1/me/library/playlists/p.created/tracks" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/playlists/p.created/tracks" && r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &reorderPayload)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/library/pins" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":[{"id":"l.500","type":"library-albums","meta":{"libraryPin":{"positionUUID":"uuid-1"}}}],"resources":{"library-albums":{"l.500":{"id":"l.500","type":"library-albums","attributes":{"name":"Pinned Album"}}}}}`))
		case r.URL.Path == "/v1/me/library/pins/l.full" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/v1/me/library/pins/"):
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/me/stations/continuous" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"results":{"station":{"id":"ra.cont1","type":"stations"},"tracks":[{"id":"901","type":"songs","attributes":{"name":"Next Autoplay"}}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestLibraryClient(t, srv.URL)

	// Ratings batch auto-splits catalog vs library-songs.
	ratings, err := c.SongRatingsBatch(context.Background(), "mut", []string{"100", "i.up1", "999"})
	if err != nil || ratings["100"] != 1 || ratings["i.up1"] != -1 || ratings["999"] != 0 {
		t.Fatalf("SongRatingsBatch = %v, %v", ratings, err)
	}

	// InLibraryBatch.
	inLib, err := c.InLibraryBatch(context.Background(), "us", "mut", "songs", []string{"100", "101", "i.up1"})
	if err != nil || !inLib["100"] || inLib["101"] || !inLib["i.up1"] {
		t.Fatalf("InLibraryBatch = %v, %v", inLib, err)
	}

	// ResourcePersonalState.
	ps, err := c.ResourcePersonalState(context.Background(), "us", "mut", "albums", "500")
	if err != nil || !ps.InLibrary || !ps.InFavorites || ps.LibraryID != "l.500" {
		t.Fatalf("ResourcePersonalState = %+v, %v", ps, err)
	}

	// SetSongRating with addToLibrary returns OperationID.
	libID, err := c.SetSongRating(context.Background(), "mut", "100", 1, true)
	if err != nil || libID != "i.new100" {
		t.Fatalf("SetSongRating = %q, %v", libID, err)
	}
	if err := c.RemoveSongRating(context.Background(), "mut", "100"); err != nil {
		t.Fatalf("RemoveSongRating: %v", err)
	}

	// AddFavorite / RemoveFavorite prefix mapping.
	ops = nil
	if err := c.AddFavorite(context.Background(), "mut", "album", "l.500"); err != nil {
		t.Fatalf("AddFavorite(l.): %v", err)
	}
	if err := c.RemoveFavorite(context.Background(), "mut", "artist", "r.9"); err != nil {
		t.Fatalf("RemoveFavorite(r.): %v", err)
	}
	if len(ops) != 2 || !strings.Contains(ops[0], "ids%5Blibrary-albums%5D=l.500") || !strings.Contains(ops[1], "ids%5Blibrary-artists%5D=r.9") {
		t.Fatalf("favorite prefix mapping ops = %q", ops)
	}

	// Safe album deletion: refuses uploaded album with ZERO delete calls!
	ops = nil
	if err := c.RemoveLibraryAlbum(context.Background(), "mut", "l.uploaded"); !errors.Is(err, ErrContainsUploadedTracks) {
		t.Fatalf("RemoveLibraryAlbum(uploaded) err = %v, want ErrContainsUploadedTracks", err)
	}
	for _, op := range ops {
		if strings.HasPrefix(op, "DELETE ") {
			t.Fatalf("unexpected DELETE issued for album containing uploaded track: %q", op)
		}
	}
	// Clean album: deletes songs BEFORE album.
	ops = nil
	if err := c.RemoveLibraryAlbum(context.Background(), "mut", "l.clean"); err != nil {
		t.Fatalf("RemoveLibraryAlbum(clean): %v", err)
	}
	if len(ops) != 3 || !strings.HasPrefix(ops[1], "DELETE /v1/me/library/songs/i.s1") || !strings.HasPrefix(ops[2], "DELETE /v1/me/library/albums/l.clean") {
		t.Fatalf("expected song-then-album delete order, got %q", ops)
	}

	// Safe playlist removal: refuses canEdit=true, deletes canEdit=false.
	if err := c.RemoveLibraryPlaylist(context.Background(), "mut", "p.mine"); !errors.Is(err, ErrCannotUnfavoriteEditablePlaylist) {
		t.Fatalf("RemoveLibraryPlaylist(mine) = %v, want ErrCannotUnfavoriteEditablePlaylist", err)
	}
	if err := c.RemoveLibraryPlaylist(context.Background(), "mut", "p.saved"); err != nil {
		t.Fatalf("RemoveLibraryPlaylist(saved): %v", err)
	}

	// Playlist CRUD + Reorder preserving music-videos in place!
	created, err := c.CreatePlaylist(context.Background(), "mut", "Roadtrip", "Desc")
	if err != nil || created.ID != "p.created" || !created.CanEdit {
		t.Fatalf("CreatePlaylist = %+v, %v", created, err)
	}
	if err := c.RenamePlaylist(context.Background(), "mut", "p.created", "Roadtrip 2"); err != nil {
		t.Fatalf("RenamePlaylist: %v", err)
	}
	if err := c.AddPlaylistTracks(context.Background(), "mut", "p.created", []string{"1000", "i.upload"}); err != nil {
		t.Fatalf("AddPlaylistTracks: %v", err)
	}
	ops = nil
	if err := c.RemovePlaylistTracks(context.Background(), "mut", "p.created", []string{"1000"}); err != nil {
		t.Fatalf("RemovePlaylistTracks: %v", err)
	}
	if len(ops) != 2 || !strings.Contains(ops[1], "ids%5Blibrary-songs%5D=i.t0") || !strings.Contains(ops[1], "mode=all") {
		t.Fatalf("RemovePlaylistTracks ops = %q", ops)
	}
	if err := c.ReorderPlaylistTracks(context.Background(), "mut", "p.created", 0, 1); err != nil {
		t.Fatalf("ReorderPlaylistTracks: %v", err)
	}
	if len(reorderPayload.Data) != 3 || reorderPayload.Data[0].ID != "i.t1" || reorderPayload.Data[1].ID != "mv.1" || reorderPayload.Data[2].ID != "i.t0" {
		t.Fatalf("music-video was not preserved in place: %+v", reorderPayload.Data)
	}
	if err := c.DeletePlaylist(context.Background(), "mut", "p.created"); err != nil {
		t.Fatalf("DeletePlaylist: %v", err)
	}

	// Pins & ContinuousStation.
	pins, err := c.ListPins(context.Background(), "mut")
	if err != nil || len(pins) != 1 || pins[0].PinID != "l.500" || pins[0].PositionUUID != "uuid-1" {
		t.Fatalf("ListPins = %+v, %v", pins, err)
	}
	if err := c.AddPin(context.Background(), "mut", "l.full"); !errors.Is(err, ErrPinLimitReached) {
		t.Fatalf("AddPin(400) = %v, want ErrPinLimitReached", err)
	}
	ops = nil
	if err := c.ReorderPin(context.Background(), "mut", "l.500", ""); err != nil {
		t.Fatalf("ReorderPin: %v", err)
	}
	if len(ops) != 1 || !strings.Contains(ops[0], "after=top") {
		t.Fatalf("ReorderPin ops = %q", ops)
	}
	if err := c.RemovePin(context.Background(), "mut", "l.500"); err != nil {
		t.Fatalf("RemovePin: %v", err)
	}

	cont, err := c.ContinuousStation(context.Background(), "mut", []string{"1000"}, 10)
	if err != nil || cont.StationID != "ra.cont1" || len(cont.Tracks) != 1 || cont.Tracks[0].ID != "901" {
		t.Fatalf("ContinuousStation = %+v, %v", cont, err)
	}
}

func TestAlbumBatchStopsAtRateLimit(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := New(ampapi.NewClient(ampapi.Config{
		APIBase: srv.URL, AllowInsecureHTTP: true,
		RetryDelay: func(http.Header) time.Duration { return 0 },
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	}))
	ids := make([]string, maxLibraryAlbumBatchSize+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("l.%d", i)
	}
	_, err := c.AlbumsCatalogURLs(t.Context(), "mut", ids)
	var re *ampapi.RequestError
	if !errors.As(err, &re) || re.StatusCode != http.StatusTooManyRequests || re.RetryAfter != 20*time.Second || attempts.Load() != 2 {
		t.Fatalf("requests=%d, want only the first chunk and its retry, with Retry-After preserved, got %v", attempts.Load(), err)
	}
}

func TestItemsMusicVideosIncludesCatalog(t *testing.T) {
	t.Parallel()
	var gotPath, gotInclude string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotInclude = r.URL.Query().Get("include")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"meta":{"total":1},
			"data":[{
				"id":"v.1",
				"type":"library-music-videos",
				"attributes":{
					"name":"Delicate",
					"artistName":"Taylor Swift",
					"durationInMillis":235000,
					"playParams":{"id":"v.1","catalogId":"1358176127","kind":"musicVideo"}
				},
				"relationships":{
					"catalog":{
						"data":[{"id":"1358176127","type":"music-videos","attributes":{"url":"https://music.apple.com/jp/music-video/delicate/1358176127"}}]
					}
				}
			}]
		}`))
	}))
	defer srv.Close()

	c := New(ampapi.NewClient(ampapi.Config{
		APIBase: srv.URL, AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	}))
	page, err := c.Items(t.Context(), "mut", KindMusicVideos, ItemsOptions{NewestFirst: true, Limit: 25})
	if err != nil {
		t.Fatalf("Items(KindMusicVideos): %v", err)
	}
	if gotPath != "/v1/me/library/music-videos" || gotInclude != "catalog" {
		t.Fatalf("request path=%q include=%q", gotPath, gotInclude)
	}
	if page.Total != 1 || len(page.Items) != 1 || !page.Items[0].IsVideo || page.Items[0].CatalogID != "1358176127" || page.Items[0].CatalogURL == "" {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestSongAndAlbumLibraryReads(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/me/library/songs/i.up1":
			_, _ = w.Write([]byte(`{
				"data":[{
					"id":"i.up1","type":"library-songs",
					"attributes":{
						"name":"Uploaded One","artistName":"Indie Artist","albumName":"Custom Album",
						"genreNames":["Electronic"],"durationInMillis":16000,"trackNumber":1,"discNumber":1,
						"playParams":{"id":"i.up1","isLibrary":true,"kind":"song","reporting":false}
					},
					"relationships":{"albums":{"data":[{"id":"l.alb1","type":"library-albums","attributes":{"name":"Custom Album","artistName":"Album Artist","artwork":{"url":"https://store-035.blobstore.apple.com/art/image"}}}]}}
				}]
			}`))
		case "/v1/me/library/albums/l.alb1":
			_, _ = w.Write([]byte(`{
				"data":[{
					"id":"l.alb1","type":"library-albums",
					"attributes":{"name":"Custom Album","artistName":"Album Artist","trackCount":2,"genreNames":["Electronic"]},
					"relationships":{"tracks":{
						"next":"/v1/me/library/albums/l.alb1/tracks?offset=1",
						"data":[{
							"id":"i.up1","type":"library-songs",
							"attributes":{"name":"Uploaded One","artistName":"Indie Artist","durationInMillis":16000,"trackNumber":1,"playParams":{"id":"i.up1","isLibrary":true,"kind":"song"}}
						}]
					}}
				}]
			}`))
		case "/v1/me/library/albums/l.alb1/tracks":
			_, _ = w.Write([]byte(`{
				"meta":{"total":2},
				"data":[{
					"id":"i.gone","type":"library-songs",
					"attributes":{"name":"Withdrawn Track","artistName":"Indie Artist","durationInMillis":12000,"trackNumber":2}
				}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(ampapi.NewClient(ampapi.Config{
		APIBase: srv.URL, AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	}))

	song, err := c.Song(t.Context(), "mut", "i.up1")
	if err != nil {
		t.Fatalf("Song: %v", err)
	}
	if song.ID != "i.up1" || !song.Uploaded || song.CatalogID != "" || song.LibraryAlbumID != "l.alb1" || song.AlbumArtist != "Album Artist" || song.Genre != "Electronic" || song.ArtworkURL == "" {
		t.Fatalf("Song = %+v", song)
	}

	album, err := c.Album(t.Context(), "mut", "l.alb1")
	if err != nil {
		t.Fatalf("Album: %v", err)
	}
	if album.ID != "l.alb1" || album.Name != "Custom Album" || len(album.Tracks) != 2 {
		t.Fatalf("Album = %+v", album)
	}
	if !album.Tracks[0].Uploaded || album.Tracks[0].ID != "i.up1" {
		t.Fatalf("track[0] = %+v", album.Tracks[0])
	}
	if album.Tracks[1].Uploaded || album.Tracks[1].CatalogID != "" || album.Tracks[1].ID != "i.gone" {
		t.Fatalf("track[1] = %+v", album.Tracks[1])
	}
}

func TestPlaylistLibraryRead(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/me/library/playlists/p.pl1":
			if got := r.URL.Query().Get("include"); got != "tracks,catalog" {
				t.Errorf("include = %q, want tracks,catalog", got)
			}
			_, _ = w.Write([]byte(`{
				"data":[{
					"id":"p.pl1","type":"library-playlists",
					"attributes":{
						"name":"Private Mix","canEdit":true,"canDelete":true,"hasCatalog":false,
						"lastModifiedDate":"2024-07-02T14:47:49Z",
						"artwork":{"url":"https://store-032.blobstore.apple.com/art/image?X-Amz-Signature=abc"},
						"playParams":{"id":"p.pl1","isLibrary":true,"kind":"playlist"}
					},
					"relationships":{
						"catalog":{"data":[]},
						"tracks":{
							"next":"/v1/me/library/playlists/p.pl1/tracks?offset=2",
							"data":[
								{"id":"i.cat1","type":"library-songs","attributes":{"name":"Catalog Song","artistName":"Artist A","albumName":"Album A","durationInMillis":180000,"playParams":{"id":"i.cat1","catalogId":"1407165116","isLibrary":true,"kind":"song"}}},
								{"id":"i.up1","type":"library-songs","attributes":{"name":"Uploaded Song","artistName":"Indie B","albumName":"Album B","durationInMillis":120000,"playParams":{"id":"i.up1","isLibrary":true,"kind":"song","reporting":false}}}
							]
						}
					}
				}]
			}`))
		case "/v1/me/library/playlists/p.pl1/tracks":
			_, _ = w.Write([]byte(`{
				"meta":{"total":3},
				"data":[
					{"id":"i.gone1","type":"library-songs","attributes":{"name":"Withdrawn Song","artistName":"Artist C","durationInMillis":200000}}
				]
			}`))
		case "/v1/me/library/playlists/p.empty":
			_, _ = w.Write([]byte(`{
				"data":[{
					"id":"p.empty","type":"library-playlists",
					"attributes":{"name":"Empty Mix","canEdit":true,"canDelete":true,"hasCatalog":false},
					"relationships":{"tracks":{"data":[]}}
				}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(ampapi.NewClient(ampapi.Config{
		APIBase: srv.URL, AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	}))

	pl, err := c.Playlist(t.Context(), "mut", "p.pl1")
	if err != nil {
		t.Fatalf("Playlist(p.pl1): %v", err)
	}
	if pl.ID != "p.pl1" || pl.Name != "Private Mix" || pl.CatalogID != "" || pl.TrackCount != 3 || len(pl.Tracks) != 3 {
		t.Fatalf("Playlist(p.pl1) = %+v", pl)
	}
	if pl.ArtworkURL != "https://store-032.blobstore.apple.com/art/image?X-Amz-Signature=abc" {
		t.Fatalf("ArtworkURL = %q", pl.ArtworkURL)
	}
	if pl.Tracks[0].CatalogID != "1407165116" || pl.Tracks[0].Uploaded {
		t.Fatalf("track[0] = %+v", pl.Tracks[0])
	}
	if !pl.Tracks[1].Uploaded || pl.Tracks[1].CatalogID != "" || pl.Tracks[1].ID != "i.up1" {
		t.Fatalf("track[1] = %+v", pl.Tracks[1])
	}
	if pl.Tracks[2].Uploaded || pl.Tracks[2].CatalogID != "" || pl.Tracks[2].ID != "i.gone1" {
		t.Fatalf("track[2] = %+v", pl.Tracks[2])
	}

	empty, err := c.Playlist(t.Context(), "mut", "p.empty")
	if err != nil {
		t.Fatalf("Playlist(p.empty): %v", err)
	}
	if empty.ID != "p.empty" || empty.TrackCount != 0 || len(empty.Tracks) != 0 {
		t.Fatalf("Playlist(p.empty) = %+v", empty)
	}
}
