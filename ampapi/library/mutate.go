package library

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func ratingsEndpoint(id string) string {
	if ampapi.IsLibrarySongID(id) {
		return "/v1/me/ratings/library-songs"
	}
	return "/v1/me/ratings/songs"
}

func normalizeCatalogResourceType(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "song", "songs":
		return "songs"
	case "album", "albums":
		return "albums"
	case "playlist", "playlists":
		return "playlists"
	case "artist", "artists":
		return "artists"
	case "video", "music-video", "music-videos":
		return "music-videos"
	default:
		return strings.ToLower(strings.TrimSpace(kind))
	}
}

func favoriteResourceType(kind, id string) string {
	switch {
	case strings.HasPrefix(id, "i."):
		return "library-songs"
	case strings.HasPrefix(id, "l."):
		return "library-albums"
	case strings.HasPrefix(id, "p."):
		return "library-playlists"
	case strings.HasPrefix(id, "r."):
		return "library-artists"
	default:
		return normalizeCatalogResourceType(kind)
	}
}

// SongRatingsBatch fetches user ratings (1 = loved/favorited, -1 = disliked,
// 0 = unrated) for up to hundreds of song IDs in chunks of 100, automatically
// routing catalog song IDs to /v1/me/ratings/songs and library song IDs (i.*)
// to /v1/me/ratings/library-songs.
func (c *Client) SongRatingsBatch(ctx context.Context, mediaUserToken string, ids []string) (map[string]int, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	unique := dedupeStrings(ids)
	out := make(map[string]int, len(unique))
	var catalogIDs, libraryIDs []string
	for _, id := range unique {
		out[id] = 0
		switch {
		case ampapi.IsLibrarySongID(id):
			libraryIDs = append(libraryIDs, id)
		case ampapi.IsCatalogID(id):
			catalogIDs = append(catalogIDs, id)
		}
	}

	queryChunks := func(endpoint string, list []string) error {
		for start := 0; start < len(list); start += maxRatingsBatchSize {
			chunk := list[start:min(start+maxRatingsBatchSize, len(list))]
			var doc ampapi.Document
			err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:         http.MethodGet,
				PathOrURL:      endpoint,
				Query:          url.Values{"ids": {strings.Join(chunk, ",")}},
				MediaUserToken: mediaUserToken,
			}, &doc)
			if err != nil {
				if ampapi.IsNotFound(err) {
					continue
				}
				return err
			}
			for _, ref := range doc.Data {
				if r := doc.Resolve(ref); r != nil && r.ID != "" {
					out[r.ID] = r.Attrs().Value
				}
			}
		}
		return nil
	}

	if err := queryChunks("/v1/me/ratings/songs", catalogIDs); err != nil {
		return nil, err
	}
	if err := queryChunks("/v1/me/ratings/library-songs", libraryIDs); err != nil {
		return nil, err
	}
	return out, nil
}

// InLibraryBatch checks whether catalog songs, albums, or music-videos are
// currently in the signed-in user's library in chunks of 100 via
// GET /v1/catalog/{storefront}?ids[{typ}]=...&fields[{typ}]=inLibrary&omit[resource]=autos.
// Personal library IDs (i.*, l.*) are immediately reported as true.
func (c *Client) InLibraryBatch(ctx context.Context, storefront, mediaUserToken, kind string, ids []string) (map[string]bool, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("library: invalid storefront %q", storefront)
	}
	typ := normalizeCatalogResourceType(kind)
	if typ != "songs" && typ != "albums" && typ != "music-videos" && typ != "playlists" {
		return nil, ampapi.NonRetryableError(fmt.Sprintf("library: unsupported InLibraryBatch kind %q", kind))
	}

	unique := dedupeStrings(ids)
	out := make(map[string]bool, len(unique))
	var ask []string
	for _, id := range unique {
		switch {
		case ampapi.IsLibrarySongID(id) && typ == "songs":
			out[id] = true
		case strings.HasPrefix(id, "l.") && typ == "albums":
			out[id] = true
		case strings.HasPrefix(id, "p.") && typ == "playlists":
			out[id] = true
		case ampapi.IsCatalogID(id) || (typ == "playlists" && strings.HasPrefix(id, "pl.")):
			out[id] = false
			ask = append(ask, id)
		}
	}

	for start := 0; start < len(ask); start += maxInLibraryBatchSize {
		chunk := ask[start:min(start+maxInLibraryBatchSize, len(ask))]
		var doc ampapi.Document
		err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:    http.MethodGet,
			PathOrURL: "/v1/catalog/" + sf,
			Query: url.Values{
				"ids[" + typ + "]":    {strings.Join(chunk, ",")},
				"fields[" + typ + "]": {"inLibrary"},
				"omit[resource]":      {"autos"},
			},
			MediaUserToken: mediaUserToken,
		}, &doc)
		if err != nil {
			if ampapi.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		for _, ref := range doc.Data {
			if r := doc.Resolve(ref); r != nil && r.Attrs().InLibrary {
				out[r.ID] = true
			}
		}
	}
	return out, nil
}

// ResourcePersonalState queries Apple Music for a catalog resource's personal
// inFavorites / inLibrary flags and its linked library resource ID via
// GET /v1/catalog/{storefront}/{typ}/{id}?relate=library&fields[{typ}]=inFavorites,inLibrary.
func (c *Client) ResourcePersonalState(ctx context.Context, storefront, mediaUserToken, resourceType, id string) (PersonalState, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return PersonalState{}, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return PersonalState{}, fmt.Errorf("library: invalid storefront %q", storefront)
	}
	typ := normalizeCatalogResourceType(resourceType)
	if typ == "" || strings.TrimSpace(id) == "" {
		return PersonalState{}, ampapi.NonRetryableError("library: resourceType and id are required")
	}
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:    http.MethodGet,
		PathOrURL: fmt.Sprintf("/v1/catalog/%s/%s/%s", sf, typ, url.PathEscape(id)),
		Query: url.Values{
			"relate":              {"library"},
			"fields[" + typ + "]": {"inFavorites,inLibrary"},
		},
		MediaUserToken: mediaUserToken,
	}, &doc)
	if err != nil {
		return PersonalState{}, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return PersonalState{}, nil
	}
	r := doc.Resolve(doc.Data[0])
	if r == nil {
		r = doc.Data[0]
	}
	st := PersonalState{
		InLibrary:   r.Attrs().InLibrary,
		InFavorites: r.Attrs().InFavorites,
	}
	if libs := r.Related("library").Data; len(libs) > 0 && libs[0] != nil {
		st.InLibrary = true
		st.LibraryID = libs[0].ID
		st.LibraryType = libs[0].Type
	}
	return st, nil
}

// SetSongRating sets a song's rating (1 = favorite/love, -1 = dislike) via
// PUT /v1/me/ratings/{songs|library-songs}/{id}. When value == 1, addToLibrary
// is true, and id is a catalog song ID, SetSongRating also adds the song to the
// user's library via POST /v1/me/library?ids[songs]={id}&representation=ids and
// returns the resulting library song ID (if returned by Apple).
func (c *Client) SetSongRating(ctx context.Context, mediaUserToken, id string, value int, addToLibrary bool) (string, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return "", err
	}
	if !ampapi.IsCatalogID(id) && !ampapi.IsLibrarySongID(id) {
		return "", ampapi.NonRetryableError(fmt.Sprintf("library: invalid song ID %q", id))
	}
	if value != 1 && value != -1 {
		return "", ampapi.NonRetryableError(fmt.Sprintf("library: invalid rating value %d (want 1 or -1)", value))
	}
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodPut,
		PathOrURL:      ratingsEndpoint(id) + "/" + url.PathEscape(id),
		Body:           map[string]any{"type": "rating", "attributes": map[string]any{"value": value}},
		MediaUserToken: mediaUserToken,
	}, nil)
	if err != nil {
		return "", err
	}
	if value == 1 && addToLibrary && ampapi.IsCatalogID(id) {
		libID, addErr := c.AddToLibrary(ctx, mediaUserToken, "songs", id)
		if addErr == nil {
			return libID, nil
		}
	}
	return "", nil
}

// RemoveSongRating clears a song's rating via DELETE /v1/me/ratings/{songs|library-songs}/{id}.
func (c *Client) RemoveSongRating(ctx context.Context, mediaUserToken, id string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	if !ampapi.IsCatalogID(id) && !ampapi.IsLibrarySongID(id) {
		return ampapi.NonRetryableError(fmt.Sprintf("library: invalid song ID %q", id))
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodDelete,
		PathOrURL:      ratingsEndpoint(id) + "/" + url.PathEscape(id),
		MediaUserToken: mediaUserToken,
	}, nil)
}

// AddFavorite favorites a catalog or library resource via
// POST /v1/me/favorites?ids[{type}]={id}, automatically mapping library ID
// prefixes (i. -> library-songs, l. -> library-albums, p. -> library-playlists,
// r. -> library-artists).
func (c *Client) AddFavorite(ctx context.Context, mediaUserToken, kind, id string) error {
	return c.setFavorite(ctx, mediaUserToken, kind, id, http.MethodPost)
}

// RemoveFavorite unfavorites a catalog or library resource via
// DELETE /v1/me/favorites?ids[{type}]={id}, automatically mapping library ID
// prefixes (i., l., p., r.).
func (c *Client) RemoveFavorite(ctx context.Context, mediaUserToken, kind, id string) error {
	return c.setFavorite(ctx, mediaUserToken, kind, id, http.MethodDelete)
}

func (c *Client) setFavorite(ctx context.Context, mediaUserToken, kind, id, method string) error {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ampapi.NonRetryableError("library: favorite ID is required")
	}
	typ := favoriteResourceType(kind, id)
	if typ == "" || typ == "music-videos" || typ == "stations" {
		return ampapi.NonRetryableError(fmt.Sprintf("library: unsupported favorite type %q", kind))
	}
	return c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         method,
		PathOrURL:      "/v1/me/favorites",
		Query:          url.Values{"ids[" + typ + "]": {id}},
		MediaUserToken: mediaUserToken,
	}, nil)
}

// AddToLibrary adds a catalog resource (songs, albums, playlists, music-videos)
// to the signed-in user's library via
// POST /v1/me/library?ids[{type}]={id}&representation=ids and returns the
// created library resource ID (from meta.operation or data[0].id) when available.
func (c *Client) AddToLibrary(ctx context.Context, mediaUserToken, resourceType, id string) (string, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return "", err
	}
	typ := normalizeCatalogResourceType(resourceType)
	id = strings.TrimSpace(id)
	if typ == "" || id == "" {
		return "", ampapi.NonRetryableError("library: resourceType and id are required")
	}
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:    http.MethodPost,
		PathOrURL: "/v1/me/library",
		Query: url.Values{
			"ids[" + typ + "]": {id},
			"representation":   {"ids"},
		},
		MediaUserToken: mediaUserToken,
	}, &doc)
	if err != nil {
		return "", err
	}
	return doc.OperationID(typ, id), nil
}
