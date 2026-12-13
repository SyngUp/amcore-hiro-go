package library

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// RemoveLibraryAlbum safely removes a library album (l.*) and all of its
// library tracks.
//
// Safety guarantees:
//  1. Fetches every page of /v1/me/library/albums/{id}/tracks first. If ANY
//     track is an iCloud uploaded track (ampapi.IsUploadedLibrarySong), it
//     refuses to delete anything and returns ErrContainsUploadedTracks.
//  2. Deletes every library-songs track before deleting the album container,
//     because Apple returns 204 for deleting an album alone while continuing to
//     list the album for its remaining tracks.
//  3. Treats 404 on /tracks (newly added album not yet indexed) and on
//     individual DELETEs as idempotent.
func (c *Client) RemoveLibraryAlbum(ctx context.Context, mediaUserToken, libraryAlbumID string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	albumID := strings.TrimSpace(libraryAlbumID)
	if albumID == "" {
		return ampapi.NonRetryableError("library: libraryAlbumID is required")
	}

	tracks, err := c.allResourcePages(ctx, mediaUserToken, fmt.Sprintf("/v1/me/library/albums/%s/tracks", url.PathEscape(albumID)), 1000)
	if err != nil && !ampapi.IsNotFound(err) {
		return err
	}
	for _, track := range tracks {
		if ampapi.IsUploadedLibrarySong(track) {
			return ErrContainsUploadedTracks
		}
	}
	for _, track := range tracks {
		if track == nil || track.Type != "library-songs" || track.ID == "" {
			continue
		}
		err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodDelete,
			PathOrURL:      "/v1/me/library/songs/" + url.PathEscape(track.ID),
			MediaUserToken: mediaUserToken,
		}, nil)
		if err != nil && !ampapi.IsNotFound(err) {
			return err
		}
	}
	err = c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodDelete,
		PathOrURL:      "/v1/me/library/albums/" + url.PathEscape(albumID),
		MediaUserToken: mediaUserToken,
	}, nil)
	if err != nil && !ampapi.IsNotFound(err) {
		return err
	}
	return nil
}

// RemoveLibraryPlaylist safely removes a saved (non-editable) playlist from the
// user's library. It first inspects GET /v1/me/library/playlists/{id} and
// refuses with ErrCannotUnfavoriteEditablePlaylist if attributes.canEdit is
// true, preventing accidental permanent deletion of a user-authored playlist.
func (c *Client) RemoveLibraryPlaylist(ctx context.Context, mediaUserToken, libraryPlaylistID string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	pid := strings.TrimSpace(libraryPlaylistID)
	if pid == "" {
		return ampapi.NonRetryableError("library: libraryPlaylistID is required")
	}
	var doc ampapi.Document
	path := "/v1/me/library/playlists/" + url.PathEscape(pid)
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		MediaUserToken: mediaUserToken,
	}, &doc)
	if err != nil {
		if ampapi.IsNotFound(err) {
			return nil
		}
		return err
	}
	if len(doc.Data) > 0 && doc.Data[0] != nil {
		if r := doc.Resolve(doc.Data[0]); r != nil && r.Attrs().CanEdit {
			return ErrCannotUnfavoriteEditablePlaylist
		}
	}
	err = c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodDelete,
		PathOrURL:      path,
		MediaUserToken: mediaUserToken,
	}, nil)
	if err != nil && !ampapi.IsNotFound(err) {
		return err
	}
	return nil
}

// CreatePlaylist creates a new user-owned library playlist via
// POST /v1/me/library/playlists.
func (c *Client) CreatePlaylist(ctx context.Context, mediaUserToken, name, description string) (Item, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Item{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return Item{}, ampapi.NonRetryableError("library: playlist name is required")
	}
	attrs := map[string]any{"name": name}
	if desc := strings.TrimSpace(description); desc != "" {
		attrs["description"] = desc
	}
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPost,
		PathOrURL:      "/v1/me/library/playlists",
		Body:           map[string]any{"attributes": attrs},
		MediaUserToken: mediaUserToken,
	}, &doc)
	if err != nil {
		return Item{}, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return Item{}, ampapi.NonRetryableError("library: Apple Music returned no created playlist")
	}
	item := mapResourceToItem(&doc, doc.Data[0])
	item.CanEdit = true
	return item, nil
}

// RenamePlaylist renames a library playlist via PATCH /v1/me/library/playlists/{id}.
func (c *Client) RenamePlaylist(ctx context.Context, mediaUserToken, playlistID, name string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	pid := strings.TrimSpace(playlistID)
	name = strings.TrimSpace(name)
	if pid == "" || name == "" {
		return ampapi.NonRetryableError("library: playlistID and name are required")
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPatch,
		PathOrURL:      "/v1/me/library/playlists/" + url.PathEscape(pid),
		Body:           map[string]any{"attributes": map[string]any{"name": name}},
		MediaUserToken: mediaUserToken,
	}, nil)
}

// DeletePlaylist deletes a library playlist via DELETE /v1/me/library/playlists/{id}.
func (c *Client) DeletePlaylist(ctx context.Context, mediaUserToken, playlistID string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	pid := strings.TrimSpace(playlistID)
	if pid == "" {
		return ampapi.NonRetryableError("library: playlistID is required")
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodDelete,
		PathOrURL:      "/v1/me/library/playlists/" + url.PathEscape(pid),
		MediaUserToken: mediaUserToken,
	}, nil)
}

// AddPlaylistTracks appends catalog songs (numeric IDs) and/or uploaded library
// songs (i.*) to playlistID via POST /v1/me/library/playlists/{id}/tracks.
func (c *Client) AddPlaylistTracks(ctx context.Context, mediaUserToken, playlistID string, trackIDs []string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	pid := strings.TrimSpace(playlistID)
	if pid == "" {
		return ampapi.NonRetryableError("library: playlistID is required")
	}
	data := make([]map[string]string, 0, len(trackIDs))
	for _, raw := range trackIDs {
		id := strings.TrimSpace(raw)
		switch {
		case ampapi.IsCatalogID(id):
			data = append(data, map[string]string{"id": id, "type": "songs"})
		case ampapi.IsLibrarySongID(id):
			data = append(data, map[string]string{"id": id, "type": "library-songs"})
		}
	}
	if len(data) == 0 {
		return nil
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPost,
		PathOrURL:      fmt.Sprintf("/v1/me/library/playlists/%s/tracks", url.PathEscape(pid)),
		Body:           map[string]any{"data": data},
		MediaUserToken: mediaUserToken,
	}, nil)
}

// RemovePlaylistTracks removes matching tracks (by catalog song ID or library
// song ID) from playlistID using DELETE /v1/me/library/playlists/{id}/tracks
// with ids[library-songs]={lid}&mode=all.
func (c *Client) RemovePlaylistTracks(ctx context.Context, mediaUserToken, playlistID string, trackIDs []string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	pid := strings.TrimSpace(playlistID)
	if pid == "" {
		return ampapi.NonRetryableError("library: playlistID is required")
	}
	if len(trackIDs) == 0 {
		return nil
	}
	want := make(map[string]bool, len(trackIDs))
	for _, raw := range trackIDs {
		if id := strings.TrimSpace(raw); id != "" {
			want[id] = true
		}
	}
	tracks, err := c.AllPlaylistTracks(ctx, mediaUserToken, pid)
	if err != nil {
		if ampapi.IsNotFound(err) {
			return ErrTrackNotFound
		}
		return err
	}
	var removeIDs []string
	for _, t := range tracks {
		if t == nil || t.Type != "library-songs" {
			continue
		}
		if (want[ampapi.ResolveSongID(t)] || want[t.ID]) && !slices.Contains(removeIDs, t.ID) {
			removeIDs = append(removeIDs, t.ID)
		}
	}
	if len(removeIDs) == 0 {
		return ErrTrackNotFound
	}
	path := fmt.Sprintf("/v1/me/library/playlists/%s/tracks", url.PathEscape(pid))
	for _, lid := range removeIDs {
		err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:    http.MethodDelete,
			PathOrURL: path,
			Query: url.Values{
				"ids[library-songs]": {lid},
				"mode":               {"all"},
			},
			MediaUserToken: mediaUserToken,
		}, nil)
		if err != nil {
			return err
		}
	}
	return nil
}

// AllPlaylistTracks reads the complete ordered list including duplicate songs
// and videos. It never returns a partial list suitable only for display.
func (c *Client) AllPlaylistTracks(ctx context.Context, mediaUserToken, playlistID string) ([]*ampapi.Resource, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(playlistID)
	if pid == "" {
		return nil, ampapi.NonRetryableError("library: playlistID is required")
	}
	return c.allResourcePages(ctx, mediaUserToken, fmt.Sprintf("/v1/me/library/playlists/%s/tracks", url.PathEscape(pid)), 5000)
}

// ReorderedTracks returns a shallow copy with a song moved among the audio
// occurrences. Videos keep their exact positions. Hosts maintaining pending
// edits can apply this to their current order instead of a stale server copy.
func ReorderedTracks(tracks []*ampapi.Resource, from, to int) ([]*ampapi.Resource, error) {
	var songPositions []int
	for i, t := range tracks {
		if t == nil || t.ID == "" || t.Type == "" {
			return nil, ErrUnstablePage
		}
		if t.Type == "songs" || t.Type == "library-songs" {
			songPositions = append(songPositions, i)
		}
	}
	if from < 0 || to < 0 || from >= len(songPositions) || to >= len(songPositions) {
		return nil, ErrInvalidPosition
	}
	songs := make([]*ampapi.Resource, len(songPositions))
	for i, idx := range songPositions {
		songs[i] = tracks[idx]
	}
	moving := songs[from]
	songs = slices.Insert(slices.Delete(songs, from, from+1), to, moving)

	reordered := slices.Clone(tracks)
	for i, idx := range songPositions {
		reordered[idx] = songs[i]
	}
	return reordered, nil
}

// ReorderPlaylistTracks moves an audio occurrence and persists the full list.
func (c *Client) ReorderPlaylistTracks(ctx context.Context, mediaUserToken, playlistID string, from, to int) error {
	pid := strings.TrimSpace(playlistID)
	tracks, err := c.AllPlaylistTracks(ctx, mediaUserToken, pid)
	if err != nil {
		return err
	}
	reordered, err := ReorderedTracks(tracks, from, to)
	if err != nil || from == to {
		return err
	}
	data := make([]map[string]string, 0, len(reordered))
	for _, t := range reordered {
		data = append(data, map[string]string{"id": t.ID, "type": t.Type})
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPut,
		PathOrURL:      fmt.Sprintf("/v1/me/library/playlists/%s/tracks", url.PathEscape(pid)),
		Body:           map[string]any{"data": data},
		MediaUserToken: mediaUserToken,
	}, nil)
}

// ListPins lists the user's pinned library items via GET /v1/me/library/pins.
func (c *Client) ListPins(ctx context.Context, mediaUserToken string) ([]Pin, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	params := url.Values{
		"meta":                          {"libraryPin"},
		"limit":                         {"100"},
		"include[library-songs]":        {"albums"},
		"include[library-music-videos]": {"albums"},
		"include[library-artists]":      {"catalog"},
		"fields[artists]":               {"artwork"},
		"format[resources]":             {"map"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/library/pins",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}
	pins := make([]Pin, 0, len(doc.Data))
	for _, ref := range doc.Data {
		r := doc.Resolve(ref)
		if r == nil {
			continue
		}
		item := mapResourceToItem(&doc, ref)
		pos := item.PositionUUID
		if pos == "" && r.Meta != nil && r.Meta.LibraryPin != nil {
			pos = r.Meta.LibraryPin.PositionUUID
		}
		pins = append(pins, Pin{
			Item:         item,
			PinID:        r.ID,
			PositionUUID: pos,
		})
	}
	return pins, nil
}

// AddPin pins libraryID (i.*, l.*, p.*, r.*) via POST /v1/me/library/pins/{id}.
// HTTP 400 responses from Apple are mapped to ErrPinLimitReached.
func (c *Client) AddPin(ctx context.Context, mediaUserToken, libraryID string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	id := strings.TrimSpace(libraryID)
	if id == "" {
		return ampapi.NonRetryableError("library: pin libraryID is required")
	}
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPost,
		PathOrURL:      "/v1/me/library/pins/" + url.PathEscape(id),
		MediaUserToken: mediaUserToken,
	}, nil)
	if err != nil {
		var re *ampapi.RequestError
		if isStatusCode(err, http.StatusBadRequest, &re) {
			return fmt.Errorf("%w: %v", ErrPinLimitReached, err)
		}
		return err
	}
	return nil
}

// RemovePin unpins libraryID via DELETE /v1/me/library/pins/{id}.
func (c *Client) RemovePin(ctx context.Context, mediaUserToken, libraryID string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	id := strings.TrimSpace(libraryID)
	if id == "" {
		return ampapi.NonRetryableError("library: pin libraryID is required")
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodDelete,
		PathOrURL:      "/v1/me/library/pins/" + url.PathEscape(id),
		MediaUserToken: mediaUserToken,
	}, nil)
}

// ReorderPin moves pinned libraryID after the pin identified by after (or to
// "top" when after is empty) via POST /v1/me/library/pins/{id}?after={after}.
func (c *Client) ReorderPin(ctx context.Context, mediaUserToken, libraryID, after string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	id := strings.TrimSpace(libraryID)
	if id == "" {
		return ampapi.NonRetryableError("library: pin libraryID is required")
	}
	after = strings.TrimSpace(after)
	if after == "" {
		after = "top"
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPost,
		PathOrURL:      "/v1/me/library/pins/" + url.PathEscape(id),
		Query:          url.Values{"after": {after}},
		MediaUserToken: mediaUserToken,
	}, nil)
}

// ContinuousStation starts an Apple Music autoplay continuous station seeded by
// catalog song IDs via POST /v1/me/stations/continuous?with=tracks.
func (c *Client) ContinuousStation(ctx context.Context, mediaUserToken string, seedSongIDs []string, limit int) (ContinuousResult, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ContinuousResult{}, err
	}
	data := make([]map[string]string, 0, len(seedSongIDs))
	for _, raw := range seedSongIDs {
		id := strings.TrimSpace(raw)
		if ampapi.IsCatalogID(id) {
			data = append(data, map[string]string{"id": id, "type": "songs"})
		}
	}
	if len(data) == 0 {
		return ContinuousResult{Tracks: []ampapi.Song{}}, nil
	}
	if limit <= 0 {
		limit = defaultAutoplayLimit
	}
	var resp struct {
		Results struct {
			Station *ampapi.Resource   `json:"station"`
			Tracks  []*ampapi.Resource `json:"tracks"`
		} `json:"results"`
	}
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:    http.MethodPost,
		PathOrURL: "/v1/me/stations/continuous",
		Query: url.Values{
			"with":                  {"tracks"},
			"limit[results:tracks]": {strconv.Itoa(limit)},
		},
		Body:           map[string]any{"data": data},
		MediaUserToken: mediaUserToken,
	}, &resp)
	if err != nil {
		return ContinuousResult{}, err
	}
	res := ContinuousResult{
		Tracks: make([]ampapi.Song, 0, len(resp.Results.Tracks)),
	}
	if resp.Results.Station != nil {
		res.StationID = resp.Results.Station.ID
	}
	for _, r := range resp.Results.Tracks {
		if r == nil || (r.Type != "songs" && r.Type != "library-songs") {
			continue
		}
		res.Tracks = append(res.Tracks, mapResourceToSong(nil, r))
	}
	return res, nil
}

// Every caller mutates the collection after this scan. The cap is a safety
// limit, not permission to replace a playlist or inspect an album prefix.
func (c *Client) allResourcePages(ctx context.Context, mediaUserToken, path string, maxItems int) ([]*ampapi.Resource, error) {
	var out []*ampapi.Resource
	next := path
	base := url.Values{"limit": {"100"}}
	seen := make(map[string]struct{})
	total := 0
	for next != "" {
		target := ampapi.ContinueNextURL(next, base)
		u, err := url.Parse(target)
		if err != nil || u.EscapedPath() != path || len(out) >= maxItems {
			return nil, ErrUnstablePage
		}
		if offset := u.Query().Get("offset"); offset != "" && offset != strconv.Itoa(len(out)) {
			return nil, ErrUnstablePage
		}
		if _, dup := seen[u.RawQuery]; dup {
			return nil, ErrUnstablePage
		}
		seen[u.RawQuery] = struct{}{}
		var doc ampapi.Document
		err = c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      target,
			MediaUserToken: mediaUserToken,
		}, &doc)
		if err != nil {
			// Only a missing first page can mean an unindexed album.
			if len(out) > 0 && ampapi.IsNotFound(err) {
				return nil, ErrUnstablePage
			}
			return nil, err
		}
		if doc.Meta != nil && doc.Meta.Total > 0 {
			if total != 0 && doc.Meta.Total != total || doc.Meta.Total > maxItems {
				return nil, ErrUnstablePage
			}
			total = doc.Meta.Total
		}
		next = strings.TrimSpace(doc.Next)
		if doc.Data == nil || len(doc.Data) == 0 && next != "" || len(out)+len(doc.Data) > maxItems {
			return nil, ErrUnstablePage
		}
		for _, ref := range doc.Data {
			if r := doc.Resolve(ref); r != nil {
				ref = r
			}
			if ref == nil || ref.ID == "" || ref.Type == "" {
				return nil, ErrUnstablePage
			}
			out = append(out, ref)
		}
	}
	if total != 0 && len(out) != total {
		return nil, ErrUnstablePage
	}
	return out, nil
}

func isStatusCode(err error, code int, out **ampapi.RequestError) bool {
	var re *ampapi.RequestError
	if errors.As(err, &re) && re.StatusCode == code {
		if out != nil {
			*out = re
		}
		return true
	}
	return false
}
