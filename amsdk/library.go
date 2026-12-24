package amsdk

import (
	"context"
	"errors"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
)

// SyncLibrary computes an account-scoped delta. Persist changes.Next with
// your library update. The SDK supplies the scope and retries refused tokens
// once, without changing the selected identity in the middle of a scan.
func (c *Client) SyncLibrary(ctx context.Context, opts library.SyncOptions, previous library.Snapshot) (library.Changes, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return library.Changes{}, err
	}
	return s.Library().Sync(ctx, opts, previous)
}

// Library binds all pages and mutations to a single identity.
type Library struct {
	d   *services
	api *library.Client
}

func (d *services) Library() Library { return Library{d, library.New(d.api)} }

func (l Library) Sync(ctx context.Context, opts library.SyncOptions, previous library.Snapshot) (library.Changes, error) {
	if strings.TrimSpace(l.d.identity.AccountID) == "" {
		return library.Changes{}, errors.New("amsdk: library sync needs a stable account ID")
	}
	opts.Scope = l.d.identity.Key()
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.Changes, error) {
		return l.api.Sync(ctx, token, opts, previous)
	})
}

func (l Library) Items(ctx context.Context, kind library.Kind, opts library.ItemsOptions) (library.Page, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.Page, error) {
		return l.api.Items(ctx, token, kind, opts)
	})
}

func (l Library) Search(ctx context.Context, term string, kind library.Kind, offset, limit int) (library.Page, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.Page, error) {
		return l.api.Search(ctx, token, term, kind, offset, limit)
	})
}

// Songs converts the requested page to playable references. Use Items
// directly for raw pagination metadata and other library categories.
func (l Library) Songs(ctx context.Context, opts library.ItemsOptions) ([]Song, error) {
	page, err := l.Items(ctx, library.KindSongs, opts)
	if err != nil {
		return nil, err
	}
	songs := make([]Song, 0, len(page.Items))
	for _, item := range page.Items {
		if song, ok := SongFromItem(item); ok {
			songs = append(songs, song)
		}
	}
	return songs, nil
}

func (l Library) Newest(ctx context.Context, offset, limit int) ([]library.Song, bool, error) {
	type page struct {
		items []library.Song
		more  bool
	}
	p, err := call(ctx, l.d, personal, func(ctx context.Context, token string) (page, error) {
		items, more, err := l.api.SongsNewestFirst(ctx, token, offset, limit)
		return page{items, more}, err
	})
	return p.items, p.more, err
}

// AlbumURL returns an empty URL, without an error, for unpaired library albums.
func (l Library) AlbumURL(ctx context.Context, libraryID string) (string, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (string, error) {
		url, _, err := l.api.AlbumCatalogURL(ctx, token, libraryID)
		return url, err
	})
}

func (l Library) AlbumURLs(ctx context.Context, libraryIDs []string) (map[string]string, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (map[string]string, error) {
		return l.api.AlbumsCatalogURLs(ctx, token, libraryIDs)
	})
}

// Song fetches one library song (i.*) together with its parent library album.
func (l Library) Song(ctx context.Context, librarySongID string) (library.Song, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.Song, error) {
		return l.api.Song(ctx, token, librarySongID)
	})
}

// Album fetches one library album (l.*) together with all of its tracks.
func (l Library) Album(ctx context.Context, libraryAlbumID string) (library.AlbumDetail, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.AlbumDetail, error) {
		return l.api.Album(ctx, token, libraryAlbumID)
	})
}

// Playlist fetches one library playlist (p.*) together with all of its tracks.
func (l Library) Playlist(ctx context.Context, libraryPlaylistID string) (library.PlaylistDetail, error) {
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.PlaylistDetail, error) {
		return l.api.Playlist(ctx, token, libraryPlaylistID)
	})
}

// Add returns the new library ID when the server supplies it.
func (l Library) Add(ctx context.Context, song Song) (string, error) {
	if !song.valid() || song.CatalogID == "" {
		return "", ErrSongID
	}
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (string, error) {
		return l.api.AddToLibrary(ctx, token, "songs", song.CatalogID)
	})
}

func (s Song) libraryRef() (string, error) {
	if !s.valid() {
		return "", ErrSongID
	}
	if s.LibraryID != "" {
		return s.LibraryID, nil
	}
	return s.CatalogID, nil
}

func (l Library) SetFavorite(ctx context.Context, song Song, on bool) error {
	id, err := song.libraryRef()
	if err != nil {
		return err
	}
	return change(ctx, l.d, func(ctx context.Context, token string) error {
		if on {
			return l.api.AddFavorite(ctx, token, "songs", id)
		}
		return l.api.RemoveFavorite(ctx, token, "songs", id)
	})
}

func (l Library) RemoveAlbum(ctx context.Context, libraryID string) error {
	return change(ctx, l.d, func(ctx context.Context, token string) error {
		return l.api.RemoveLibraryAlbum(ctx, token, libraryID)
	})
}

// Playlists edits library playlists, preserving order and duplicate entries.
type Playlists struct{ l Library }

func (d *services) Playlists() Playlists { return Playlists{d.Library()} }

// Songs returns audio occurrences in playlist order, including duplicates.
// It accepts a catalog (pl.) or library (p.) playlist. Use AllTracks instead
// when editing a library playlist: its videos also occupy positions.
func (p Playlists) Songs(ctx context.Context, id string) ([]Song, error) {
	id = strings.TrimSpace(id)
	if strings.ContainsAny(id, "/?#%") {
		return nil, errors.New("amsdk: expected a playlist ID, not a URL")
	}
	var songs []Song
	switch {
	case strings.HasPrefix(id, "pl.") && len(id) > 3:
		list, err := p.l.d.Catalog().Playlist(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, track := range list.Tracks {
			songs = append(songs, CatalogSong(track))
		}
	case strings.HasPrefix(id, "p.") && len(id) > 2:
		tracks, err := p.AllTracks(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, track := range tracks {
			if song, ok := SongFromItem(library.ItemFromResource(nil, track)); ok {
				songs = append(songs, song)
			}
		}
	default:
		return nil, errors.New("amsdk: expected a catalog or library playlist ID")
	}
	return songs, nil
}

func (p Playlists) Tracks(ctx context.Context, playlistID string, offset, limit int) (library.Page, error) {
	return call(ctx, p.l.d, personal, func(ctx context.Context, token string) (library.Page, error) {
		return p.l.api.PlaylistTracks(ctx, token, playlistID, offset, limit)
	})
}

// AllTracks returns the complete ordered resource list for host-managed edits.
// Use Tracks for a display page and Move for ordinary song reordering.
func (p Playlists) AllTracks(ctx context.Context, playlistID string) ([]*ampapi.Resource, error) {
	return call(ctx, p.l.d, personal, func(ctx context.Context, token string) ([]*ampapi.Resource, error) {
		return p.l.api.AllPlaylistTracks(ctx, token, playlistID)
	})
}

func (p Playlists) Create(ctx context.Context, name, description string) (library.Item, error) {
	return call(ctx, p.l.d, personal, func(ctx context.Context, token string) (library.Item, error) {
		return p.l.api.CreatePlaylist(ctx, token, name, description)
	})
}

func (p Playlists) Rename(ctx context.Context, playlistID, name string) error {
	return change(ctx, p.l.d, func(ctx context.Context, token string) error {
		return p.l.api.RenamePlaylist(ctx, token, playlistID, name)
	})
}

func (p Playlists) Delete(ctx context.Context, playlistID string) error {
	return change(ctx, p.l.d, func(ctx context.Context, token string) error {
		return p.l.api.DeletePlaylist(ctx, token, playlistID)
	})
}

func (p Playlists) Add(ctx context.Context, playlistID string, songs ...Song) error {
	ids := make([]string, len(songs))
	for i, s := range songs {
		id, err := s.libraryRef()
		if err != nil {
			return err
		}
		ids[i] = id
	}
	return change(ctx, p.l.d, func(ctx context.Context, token string) error {
		return p.l.api.AddPlaylistTracks(ctx, token, playlistID, ids)
	})
}

func (p Playlists) Move(ctx context.Context, playlistID string, from, to int) error {
	return change(ctx, p.l.d, func(ctx context.Context, token string) error {
		return p.l.api.ReorderPlaylistTracks(ctx, token, playlistID, from, to)
	})
}

// Remove removes all matching occurrences. Catalog references are matched
// to library IDs within the selected playlist before issuing DELETE.
func (p Playlists) Remove(ctx context.Context, playlistID string, songs ...Song) error {
	ids := make([]string, len(songs))
	for i, song := range songs {
		id, err := song.libraryRef()
		if err != nil {
			return err
		}
		ids[i] = id
	}
	return change(ctx, p.l.d, func(ctx context.Context, token string) error {
		return p.l.api.RemovePlaylistTracks(ctx, token, playlistID, ids)
	})
}

func (d *services) Replay(ctx context.Context) (library.ReplaySummary, error) {
	return call(ctx, d, personal, d.Library().api.Replay)
}

func songsFromCatalog(items []ampapi.Song) []Song {
	songs := make([]Song, len(items))
	for i, item := range items {
		songs[i] = CatalogSong(item)
	}
	return songs
}

func (d *services) RecentSongs(ctx context.Context, limit int) ([]Song, error) {
	return call(ctx, d, personal, func(ctx context.Context, token string) ([]Song, error) {
		items, err := d.Library().api.RecentPlayedTracks(ctx, token, limit)
		return songsFromCatalog(items), err
	})
}

// Radio returns a continuation ID and the first batch seeded by songs.
// Live radio instead uses playback.KindRadio and has no finite playlist.
func (d *services) Radio(ctx context.Context, seeds ...Song) (string, []Song, error) {
	ids := make([]string, len(seeds))
	for i, s := range seeds {
		if !s.valid() || s.CatalogID == "" {
			return "", nil, ErrSongID
		}
		ids[i] = s.CatalogID
	}
	r, err := call(ctx, d, personal, func(ctx context.Context, token string) (library.ContinuousResult, error) {
		return d.Library().api.ContinuousStation(ctx, token, ids, 0)
	})
	return r.StationID, songsFromCatalog(r.Tracks), err
}

func (d *services) NextSongs(ctx context.Context, stationID string, limit int) ([]Song, error) {
	return call(ctx, d, personal, func(ctx context.Context, token string) ([]Song, error) {
		items, err := d.api.StationNextTracks(ctx, stationID, token, limit)
		return songsFromCatalog(items), err
	})
}
