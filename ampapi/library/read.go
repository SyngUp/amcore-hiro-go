package library

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// Items reads one page of the signed-in user's library category kind
// (albums, songs, playlists, or artists). Albums and artists include their
// catalog counterpart in the same request.
//
// Apple rejects sort=-dateAdded on /v1/me/library/artists with HTTP 400, so
// KindArtists always falls back to sort=name regardless of opts.Sort/NewestFirst.
func (c *Client) Items(ctx context.Context, mediaUserToken string, kind Kind, opts ItemsOptions) (Page, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Page{}, err
	}
	params := url.Values{}
	params.Set("limit", strconv.Itoa(clampLibraryLimit(opts.Limit)))
	if opts.Offset > 0 {
		params.Set("offset", strconv.Itoa(opts.Offset))
	}
	if lang := firstNonEmpty(opts.Language, c.api.Language()); lang != "" {
		params.Set("l", lang)
	}
	switch kind {
	case KindAlbums, KindArtists, KindMusicVideos:
		params.Set("include", "catalog")
	case KindSongs, KindPlaylists:
	default:
		return Page{}, fmt.Errorf("library: unknown kind %q", kind)
	}

	if kind == KindArtists {
		params.Set("sort", "name")
	} else if opts.Sort != "" {
		sortKey, ok := AllowedSort(opts.Sort)
		if !ok {
			return Page{}, ampapi.NonRetryableError(fmt.Sprintf("library: unsupported sort key %q", opts.Sort))
		}
		params.Set("sort", sortKey)
	} else if opts.NewestFirst {
		params.Set("sort", "-dateAdded")
	} else {
		params.Set("sort", "name")
	}

	if opts.FavoritesOnly && (kind == KindAlbums || kind == KindSongs) {
		params.Set("filter[inFavorites]", "true")
	}

	return c.fetchPage(ctx, "/v1/me/library/"+string(kind), params, mediaUserToken)
}

// SongsNewestFirst reads one page of the user's library songs sorted by
// -dateAdded with each song's parent library album included.
func (c *Client) SongsNewestFirst(ctx context.Context, mediaUserToken string, offset, limit int) ([]Song, bool, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, false, err
	}
	params := url.Values{
		"limit":   {strconv.Itoa(clampLibraryLimit(limit))},
		"offset":  {strconv.Itoa(max(0, offset))},
		"sort":    {"-dateAdded"},
		"include": {"albums"},
	}
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/library/songs",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, false, err
	}
	if doc.Data == nil {
		return nil, false, ErrUnstablePage
	}
	songs := make([]Song, 0, len(doc.Data))
	for _, ref := range doc.Data {
		r := doc.Resolve(ref)
		if r == nil || strings.TrimSpace(r.ID) == "" {
			return nil, false, ErrUnstablePage
		}
		a := r.Attrs()
		s := Song{
			ID:          r.ID,
			CatalogID:   ampapi.ResolveSongID(r),
			Name:        a.Name,
			ArtistName:  a.ArtistName,
			AlbumName:   a.AlbumName,
			DurationMS:  a.DurationInMillis,
			TrackNumber: a.TrackNumber,
			DiscNumber:  a.DiscNumber,
			Uploaded:    ampapi.IsUploadedLibrarySong(r),
		}
		if s.CatalogID == r.ID {
			s.CatalogID = ""
		}
		if a.Artwork != nil {
			s.ArtworkURL = a.Artwork.URL
		}
		if albums := r.Related("albums").Data; len(albums) > 0 {
			al := doc.Resolve(albums[0])
			if al == nil {
				al = albums[0]
			}
			if al != nil {
				s.LibraryAlbumID = al.ID
				s.AlbumName = firstNonEmpty(al.Attrs().Name, s.AlbumName)
				s.AlbumArtist = al.Attrs().ArtistName
			}
		}
		songs = append(songs, s)
	}
	return songs, strings.TrimSpace(doc.Next) != "", nil
}

// Song fetches a single library song (i.*) together with its parent library
// album via GET /v1/me/library/songs/{id}?include=albums,artists.
func (c *Client) Song(ctx context.Context, mediaUserToken, librarySongID string) (Song, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Song{}, err
	}
	id := strings.TrimSpace(librarySongID)
	if id == "" {
		return Song{}, ampapi.NonRetryableError("library: song id is required")
	}
	params := url.Values{
		"include": {"albums,artists"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	path := fmt.Sprintf("/v1/me/library/songs/%s", url.PathEscape(id))
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return Song{}, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return Song{}, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	r := doc.Resolve(doc.Data[0])
	if r == nil {
		r = doc.Data[0]
	}
	a := r.Attrs()
	s := Song{
		ID:          r.ID,
		CatalogID:   ampapi.ResolveSongID(r),
		Name:        a.Name,
		ArtistName:  a.ArtistName,
		AlbumName:   a.AlbumName,
		Genre:       ampapi.PrimaryGenre(a.GenreNames),
		ReleaseDate: a.ReleaseDate,
		DurationMS:  a.DurationInMillis,
		TrackNumber: a.TrackNumber,
		DiscNumber:  a.DiscNumber,
		Uploaded:    ampapi.IsUploadedLibrarySong(r),
	}
	if !ampapi.IsCatalogID(s.CatalogID) {
		s.CatalogID = ""
	}
	if a.Artwork != nil {
		s.ArtworkURL = a.Artwork.URL
	}
	if albums := r.Related("albums").Data; len(albums) > 0 {
		al := doc.Resolve(albums[0])
		if al == nil {
			al = albums[0]
		}
		if al != nil {
			s.LibraryAlbumID = al.ID
			s.AlbumName = firstNonEmpty(al.Attrs().Name, s.AlbumName)
			s.AlbumArtist = al.Attrs().ArtistName
			if s.ArtworkURL == "" && al.Attrs().Artwork != nil {
				s.ArtworkURL = al.Attrs().Artwork.URL
			}
			if s.Genre == "" {
				s.Genre = ampapi.PrimaryGenre(al.Attrs().GenreNames)
			}
		}
	}
	return s, nil
}

// Album fetches a library album (l.*) and all pages of its tracks via
// GET /v1/me/library/albums/{id}?include=tracks,artists,catalog.
func (c *Client) Album(ctx context.Context, mediaUserToken, libraryAlbumID string) (AlbumDetail, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return AlbumDetail{}, err
	}
	id := strings.TrimSpace(libraryAlbumID)
	if id == "" {
		return AlbumDetail{}, ampapi.NonRetryableError("library: album id is required")
	}
	params := url.Values{
		"include": {"tracks,artists,catalog"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	path := fmt.Sprintf("/v1/me/library/albums/%s", url.PathEscape(id))
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return AlbumDetail{}, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return AlbumDetail{}, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	albumRes := doc.Resolve(doc.Data[0])
	if albumRes == nil {
		albumRes = doc.Data[0]
	}
	detail := AlbumDetail{
		Item: ItemFromResource(&doc, albumRes),
	}
	tracksRel := albumRes.Related("tracks")
	tracks := make([]Item, 0, max(len(tracksRel.Data), detail.TrackCount))
	for _, ref := range tracksRel.Data {
		r := doc.Resolve(ref)
		if r == nil || strings.TrimSpace(r.ID) == "" {
			return AlbumDetail{}, ErrUnstablePage
		}
		tracks = append(tracks, ItemFromResource(&doc, r))
	}
	next := strings.TrimSpace(tracksRel.Next)
	if next != "" {
		tracksPath := fmt.Sprintf("/v1/me/library/albums/%s/tracks", url.PathEscape(id))
		base := url.Values{
			"limit":   {strconv.Itoa(maxLibraryPageLimit)},
			"include": {"catalog,artists"},
		}
		if lang := c.api.Language(); lang != "" {
			base.Set("l", lang)
		}
		seen := make(map[string]struct{})
		const maxPages = 50
		for pageNum := 0; next != ""; pageNum++ {
			if pageNum >= maxPages {
				return AlbumDetail{}, ErrUnstablePage
			}
			target := ampapi.ContinueNextURL(next, base)
			u, uerr := url.Parse(target)
			if uerr != nil || u.EscapedPath() != tracksPath {
				return AlbumDetail{}, ErrUnstablePage
			}
			if _, dup := seen[u.RawQuery]; dup {
				return AlbumDetail{}, ErrUnstablePage
			}
			seen[u.RawQuery] = struct{}{}
			var pageDoc ampapi.Document
			if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:         http.MethodGet,
				PathOrURL:      target,
				MediaUserToken: mediaUserToken,
			}, &pageDoc); err != nil {
				if ampapi.IsNotFound(err) {
					return AlbumDetail{}, ErrUnstablePage
				}
				return AlbumDetail{}, err
			}
			next = strings.TrimSpace(pageDoc.Next)
			if pageDoc.Data == nil || (len(pageDoc.Data) == 0 && next != "") {
				return AlbumDetail{}, ErrUnstablePage
			}
			for _, ref := range pageDoc.Data {
				r := pageDoc.Resolve(ref)
				if r == nil || strings.TrimSpace(r.ID) == "" {
					return AlbumDetail{}, ErrUnstablePage
				}
				tracks = append(tracks, ItemFromResource(&pageDoc, r))
			}
		}
	}
	detail.Tracks = tracks
	if detail.TrackCount == 0 {
		detail.TrackCount = len(tracks)
	}
	return detail, nil
}

// AlbumTracks reads one page of tracks for libraryAlbumID. An HTTP 404 when
// offset > 0 is normalized to an empty page with nil error.
func (c *Client) AlbumTracks(ctx context.Context, mediaUserToken, libraryAlbumID string, offset, limit int) (Page, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Page{}, err
	}
	params := url.Values{
		"limit": {strconv.Itoa(clampLibraryLimit(limit))},
	}
	if offset > 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	path := fmt.Sprintf("/v1/me/library/albums/%s/tracks", url.PathEscape(libraryAlbumID))
	page, err := c.fetchPage(ctx, path, params, mediaUserToken)
	if err != nil && ampapi.IsNotFound(err) && offset > 0 {
		return Page{Items: []Item{}}, nil
	}
	return page, err
}

// Playlist fetches a library playlist (p.*) and all pages of its tracks via
// GET /v1/me/library/playlists/{id}?include=tracks,catalog.
func (c *Client) Playlist(ctx context.Context, mediaUserToken, libraryPlaylistID string) (PlaylistDetail, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return PlaylistDetail{}, err
	}
	id := strings.TrimSpace(libraryPlaylistID)
	if id == "" {
		return PlaylistDetail{}, ampapi.NonRetryableError("library: playlist id is required")
	}
	params := url.Values{
		"include": {"tracks,catalog"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	path := fmt.Sprintf("/v1/me/library/playlists/%s", url.PathEscape(id))
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return PlaylistDetail{}, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return PlaylistDetail{}, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	playlistRes := doc.Resolve(doc.Data[0])
	if playlistRes == nil {
		playlistRes = doc.Data[0]
	}
	detail := PlaylistDetail{
		Item: ItemFromResource(&doc, playlistRes),
	}
	tracksRel := playlistRes.Related("tracks")
	tracks := make([]Item, 0, max(len(tracksRel.Data), detail.TrackCount))
	for _, ref := range tracksRel.Data {
		r := doc.Resolve(ref)
		if r == nil || strings.TrimSpace(r.ID) == "" {
			return PlaylistDetail{}, ErrUnstablePage
		}
		tracks = append(tracks, ItemFromResource(&doc, r))
	}
	next := strings.TrimSpace(tracksRel.Next)
	if next != "" {
		tracksPath := fmt.Sprintf("/v1/me/library/playlists/%s/tracks", url.PathEscape(id))
		base := url.Values{
			"limit": {strconv.Itoa(maxLibraryPageLimit)},
		}
		if lang := c.api.Language(); lang != "" {
			base.Set("l", lang)
		}
		seen := make(map[string]struct{})
		const maxPages = 50
		for pageNum := 0; next != ""; pageNum++ {
			if pageNum >= maxPages {
				return PlaylistDetail{}, ErrUnstablePage
			}
			target := ampapi.ContinueNextURL(next, base)
			u, uerr := url.Parse(target)
			if uerr != nil || u.EscapedPath() != tracksPath {
				return PlaylistDetail{}, ErrUnstablePage
			}
			if _, dup := seen[u.RawQuery]; dup {
				return PlaylistDetail{}, ErrUnstablePage
			}
			seen[u.RawQuery] = struct{}{}
			var pageDoc ampapi.Document
			if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:         http.MethodGet,
				PathOrURL:      target,
				MediaUserToken: mediaUserToken,
			}, &pageDoc); err != nil {
				if ampapi.IsNotFound(err) {
					return PlaylistDetail{}, ErrUnstablePage
				}
				return PlaylistDetail{}, err
			}
			next = strings.TrimSpace(pageDoc.Next)
			if pageDoc.Data == nil || (len(pageDoc.Data) == 0 && next != "") {
				return PlaylistDetail{}, ErrUnstablePage
			}
			for _, ref := range pageDoc.Data {
				r := pageDoc.Resolve(ref)
				if r == nil || strings.TrimSpace(r.ID) == "" {
					return PlaylistDetail{}, ErrUnstablePage
				}
				tracks = append(tracks, ItemFromResource(&pageDoc, r))
			}
		}
	}
	detail.Tracks = tracks
	if detail.TrackCount == 0 {
		detail.TrackCount = len(tracks)
	}
	return detail, nil
}

// PlaylistTracks reads one page of tracks for library playlistID in playlist
// order. An HTTP 404 when offset > 0 (offset past end) is normalized to an
// empty page with nil error.
func (c *Client) PlaylistTracks(ctx context.Context, mediaUserToken, playlistID string, offset, limit int) (Page, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Page{}, err
	}
	params := url.Values{
		"limit": {strconv.Itoa(clampLibraryLimit(limit))},
	}
	if offset > 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	path := fmt.Sprintf("/v1/me/library/playlists/%s/tracks", url.PathEscape(playlistID))
	page, err := c.fetchPage(ctx, path, params, mediaUserToken)
	if err != nil && ampapi.IsNotFound(err) && offset > 0 {
		return Page{Items: []Item{}}, nil
	}
	return page, err
}

// AlbumCatalogURL maps a single library album ID (l.*) to its catalog album
// page URL. Albums with no catalog counterpart (uploaded or withdrawn) return
// ("", false, nil) on HTTP 404.
func (c *Client) AlbumCatalogURL(ctx context.Context, mediaUserToken, libraryAlbumID string) (string, bool, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return "", false, err
	}
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      fmt.Sprintf("/v1/me/library/albums/%s/catalog", url.PathEscape(libraryAlbumID)),
		MediaUserToken: mediaUserToken,
	}, &doc)
	if err != nil {
		if ampapi.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return "", false, nil
	}
	u := strings.TrimSpace(doc.Data[0].Attrs().URL)
	if u == "" {
		return "", false, nil
	}
	return u, true, nil
}

// AlbumsCatalogURLs resolves multiple library album IDs in chunks of 25 via
// GET /v1/me/library/albums?ids=...&include=catalog. Each returned album maps
// to its catalog URL (or "" when it has no catalog counterpart). Cancellation,
// token rejection and a persistent rate limit stop the batch. Other chunk errors
// leave those IDs absent so callers can fall back per album.
func (c *Client) AlbumsCatalogURLs(ctx context.Context, mediaUserToken string, libraryAlbumIDs []string) (map[string]string, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	unique := dedupeStrings(libraryAlbumIDs)
	out := make(map[string]string, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	for start := 0; start < len(unique); start += maxLibraryAlbumBatchSize {
		chunk := unique[start:min(start+maxLibraryAlbumBatchSize, len(unique))]
		var doc ampapi.Document
		err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:    http.MethodGet,
			PathOrURL: "/v1/me/library/albums",
			Query: url.Values{
				"ids":     {strings.Join(chunk, ",")},
				"include": {"catalog"},
			},
			MediaUserToken: mediaUserToken,
		}, &doc)
		if err != nil {
			if ctx.Err() != nil || ampapi.IsUserTokenRejected(err) || isStatusCode(err, http.StatusTooManyRequests, nil) {
				return nil, err
			}
			continue
		}
		for _, ref := range doc.Data {
			r := doc.Resolve(ref)
			if r == nil {
				r = ref
			}
			if r == nil || r.ID == "" {
				continue
			}
			catURL := ""
			if cats := r.Related("catalog").Data; len(cats) > 0 {
				if cat := doc.Resolve(cats[0]); cat != nil {
					catURL = cat.Attrs().URL
				} else if cats[0] != nil {
					catURL = cats[0].Attrs().URL
				}
			}
			out[r.ID] = catURL
		}
	}
	return out, nil
}

// RecentlyAdded reads one page of /v1/me/library/recently-added (default limit 25).
func (c *Client) RecentlyAdded(ctx context.Context, mediaUserToken string, offset, limit int) (Page, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Page{}, err
	}
	if limit <= 0 {
		limit = defaultRecentlyAddedCap
	} else if limit > maxLibraryPageLimit {
		limit = maxLibraryPageLimit
	}
	params := url.Values{
		"limit":                    {strconv.Itoa(limit)},
		"includeOnly":              {"catalog,artists"},
		"include[library-albums]":  {"artists"},
		"include[library-artists]": {"catalog"},
		"fields[artists]":          {"name,url"},
		"omit[resource]":           {"autos"},
		"format[resources]":        {"map"},
	}
	if offset > 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	return c.fetchPage(ctx, "/v1/me/library/recently-added", params, mediaUserToken)
}

// PlaylistFolders lists the children (playlists and nested folders) of folderID.
// When folderID is empty, it lists the root folder ("p.playlistsroot").
func (c *Client) PlaylistFolders(ctx context.Context, mediaUserToken, folderID string, offset, limit int) (Folder, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Folder{}, err
	}
	fid := strings.TrimSpace(folderID)
	if fid == "" {
		fid = playlistRootFolderID
	}
	params := url.Values{
		"limit":             {strconv.Itoa(clampLibraryLimit(limit))},
		"include":           {"catalog"},
		"extend":            {"hasCollaboration"},
		"fields[playlists]": {"curatorName"},
		"omit[resource]":    {"autos"},
		"format[resources]": {"map"},
	}
	if offset > 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	path := fmt.Sprintf("/v1/me/library/playlist-folders/%s/children", url.PathEscape(fid))
	page, err := c.fetchPage(ctx, path, params, mediaUserToken)
	if err != nil {
		return Folder{}, err
	}
	return Folder{
		ID:    fid,
		Items: page.Items,
		Total: page.Total,
		Next:  page.Next,
	}, nil
}

// LibraryArtist fetches a library artist's metadata, catalog artwork/ID, and
// library albums via /v1/me/library/artists/{id}.
func (c *Client) LibraryArtist(ctx context.Context, mediaUserToken, libraryArtistID string) (ArtistDetail, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ArtistDetail{}, err
	}
	params := url.Values{
		"include[library-artists]": {"albums,catalog"},
		"include[library-albums]":  {"catalog"},
		"fields[library-artists]":  {"name,url"},
		"omit[resource]":           {"autos"},
		"format[resources]":        {"map"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	var doc ampapi.Document
	path := fmt.Sprintf("/v1/me/library/artists/%s", url.PathEscape(libraryArtistID))
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return ArtistDetail{}, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return ArtistDetail{}, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	artist := doc.Resolve(doc.Data[0])
	if artist == nil {
		return ArtistDetail{}, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	albumsRel := artist.Related("albums")
	albums := make([]Item, 0, len(albumsRel.Data))
	for _, ref := range albumsRel.Data {
		if r := doc.Resolve(ref); r != nil {
			albums = append(albums, ItemFromResource(&doc, r))
		}
	}
	detail := ArtistDetail{
		ID:     artist.ID,
		Name:   artist.Attrs().Name,
		Albums: albums,
		Next:   albumsRel.Next,
	}
	if cats := doc.All(artist.Related("catalog").Data); len(cats) > 0 {
		detail.CatalogID = cats[0].ID
		if cats[0].Attrs().Artwork != nil {
			detail.ArtworkURL = cats[0].Attrs().Artwork.URL
		}
	}
	return detail, nil
}

// RecentPlayedTracks fetches up to limit (default 50) recently played tracks
// from /v1/me/recent/played/tracks in pages of 10.
func (c *Client) RecentPlayedTracks(ctx context.Context, mediaUserToken string, limit int) ([]ampapi.Song, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultRecentTracksLimit
	}
	out := make([]ampapi.Song, 0, limit)
	for offset := 0; len(out) < limit; offset += 10 {
		pageSize := min(10, limit-len(out))
		params := url.Values{
			"limit":  {strconv.Itoa(pageSize)},
			"offset": {strconv.Itoa(offset)},
			"types":  {"songs,library-songs"},
		}
		if lang := c.api.Language(); lang != "" {
			params.Set("l", lang)
		}
		var doc ampapi.Document
		if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      "/v1/me/recent/played/tracks",
			Query:          params,
			MediaUserToken: mediaUserToken,
		}, &doc); err != nil {
			return nil, err
		}
		for _, ref := range doc.Data {
			r := doc.Resolve(ref)
			if r == nil {
				r = ref
			}
			if r == nil || (r.Type != "songs" && r.Type != "library-songs") {
				continue
			}
			out = append(out, mapResourceToSong(&doc, r))
		}
		if strings.TrimSpace(doc.Next) == "" || len(doc.Data) == 0 {
			break
		}
	}
	return out, nil
}

// PersonalStations fetches the user's personalized stations from
// GET /v1/catalog/{storefront}/stations?filter[identity]=personal.
func (c *Client) PersonalStations(ctx context.Context, storefront, mediaUserToken string) ([]Station, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("library: invalid storefront %q", storefront)
	}
	params := url.Values{
		"filter[identity]": {"personal"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      fmt.Sprintf("/v1/catalog/%s/stations", sf),
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}
	out := make([]Station, 0, len(doc.Data))
	for _, ref := range doc.Data {
		if r := doc.Resolve(ref); r != nil {
			out = append(out, mapResourceToStation(r))
		}
	}
	return out, nil
}

// RecentRadioStations fetches recently played radio stations from
// GET /v1/me/recent/radio-stations.
func (c *Client) RecentRadioStations(ctx context.Context, mediaUserToken string, limit int) ([]Station, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 10
	}
	params := url.Values{
		"limit": {strconv.Itoa(limit)},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/recent/radio-stations",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}
	out := make([]Station, 0, len(doc.Data))
	for _, ref := range doc.Data {
		r := doc.Resolve(ref)
		if r == nil || (r.Type != "" && r.Type != "stations") {
			continue
		}
		out = append(out, mapResourceToStation(r))
	}
	return out, nil
}

func (c *Client) fetchPage(ctx context.Context, path string, params url.Values, mediaUserToken string) (Page, error) {
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return Page{}, err
	}
	// A missing, null or incomplete collection is not evidence of deletion.
	// JSON data: [] produces a non-nil slice even with zero items.
	if doc.Data == nil {
		return Page{}, ErrUnstablePage
	}
	items := make([]Item, 0, len(doc.Data))
	for _, ref := range doc.Data {
		r := doc.Resolve(ref)
		if r == nil || strings.TrimSpace(r.ID) == "" {
			return Page{}, ErrUnstablePage
		}
		items = append(items, ItemFromResource(&doc, r))
	}
	return Page{
		Items:   items,
		Total:   doc.Total(),
		HasMore: strings.TrimSpace(doc.Next) != "",
		Next:    strings.TrimSpace(doc.Next),
	}, nil
}
