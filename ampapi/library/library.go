// Package library implements Apple Music's personal library, ratings,
// favorites, pins, playlist CRUD, safe deletion, and continuous autoplay
// protocol on top of ampapi.Client.
package library

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

const (
	maxLibraryPageLimit      = 100
	maxLibraryAlbumBatchSize = 25
	maxRatingsBatchSize      = 100
	maxInLibraryBatchSize    = 100
	defaultRecentlyAddedCap  = 25
	defaultRecentTracksLimit = 50
	defaultAutoplayLimit     = 10
	playlistRootFolderID     = "p.playlistsroot"
)

var (
	// ErrMediaUserTokenRequired is returned when a personal library endpoint is
	// called with an empty media-user-token.
	ErrMediaUserTokenRequired error = ampapi.NonRetryableError("library: media-user-token is required")

	// ErrContainsUploadedTracks is returned by RemoveLibraryAlbum when the
	// library album contains one or more iCloud uploaded tracks that cannot be
	// re-added from the catalog once deleted.
	ErrContainsUploadedTracks error = ampapi.NonRetryableError("library: album contains uploaded tracks that cannot be restored once deleted")

	// ErrCannotUnfavoriteEditablePlaylist is returned by RemoveLibraryPlaylist
	// when the target playlist is owned/editable by the user (canEdit=true).
	// Use DeletePlaylist explicitly to delete an editable playlist.
	ErrCannotUnfavoriteEditablePlaylist error = ampapi.NonRetryableError("library: cannot remove an editable user-owned playlist via RemoveLibraryPlaylist")

	// ErrPinLimitReached is returned by AddPin when Apple rejects a new pin with
	// HTTP 400 because the account has reached its maximum number of pinned items.
	ErrPinLimitReached error = ampapi.NonRetryableError("library: pin limit reached")

	// ErrTrackNotFound is returned by RemovePlaylistTracks when none of the
	// requested track IDs were present in the playlist.
	ErrTrackNotFound error = ampapi.NonRetryableError("library: requested track not found in playlist")

	// ErrInvalidPosition is returned by ReorderPlaylistTracks when from or to is
	// out of range for the playlist's audio tracks.
	ErrInvalidPosition error = ampapi.NonRetryableError("library: track reorder index out of range")
)

// Kind identifies one top-level category under /v1/me/library/{kind}.
type Kind string

const (
	KindAlbums    Kind = "albums"
	KindSongs     Kind = "songs"
	KindPlaylists Kind = "playlists"
	KindArtists   Kind = "artists"
)

// AllKinds lists every library Kind in standard display order.
var AllKinds = []Kind{KindAlbums, KindSongs, KindPlaylists, KindArtists}

// PlaylistKind classifies a library playlist.
type PlaylistKind string

const (
	PlaylistFavorites PlaylistKind = "favorites"
	PlaylistOwn       PlaylistKind = "own"
	PlaylistReplay    PlaylistKind = "replay"
	PlaylistShared    PlaylistKind = "shared"
	PlaylistEditorial PlaylistKind = "editorial"
)

// Client accesses Apple Music's personal library endpoints using an ampapi.Client.
type Client struct {
	api *ampapi.Client
}

// New constructs a library Client backed by api.
func New(api *ampapi.Client) *Client {
	return &Client{api: api}
}

func (c *Client) requireClientAndToken(mediaUserToken string) error {
	if c == nil || c.api == nil {
		return errors.New("library: nil ampapi client")
	}
	if strings.TrimSpace(mediaUserToken) == "" {
		return ErrMediaUserTokenRequired
	}
	return nil
}

// ItemsOptions configures Client.Items pagination, sorting, and filtering.
type ItemsOptions struct {
	// Sort sets Apple's sort key (name, -name, dateAdded, -dateAdded).
	// Ignored for KindArtists, which Apple only lists by name.
	Sort string
	// NewestFirst is a shorthand for Sort="-dateAdded" when Sort is empty.
	// Automatically ignored for KindArtists.
	NewestFirst bool
	// FavoritesOnly adds filter[inFavorites]=true (supported on albums and songs).
	FavoritesOnly bool
	// Offset is the 0-based pagination offset.
	Offset int
	// Limit is capped at Apple's maximum of 100.
	Limit int
	// Language overrides the client's default language tag when non-empty.
	Language string
}

// Item represents one entry returned by a library listing, album/playlist
// track list, recently-added shelf, folder listing, or pin list.
type Item struct {
	ID            string
	Type          string
	CatalogID     string
	CatalogURL    string
	Name          string
	ArtistName    string
	AlbumName     string
	ArtworkURL    string
	ArtworkColors ampapi.ArtworkColors
	Description   string
	Genre         string
	ReleaseDate   string
	TrackCount    int
	DurationMS    int64
	TrackNumber   int
	DiscNumber    int
	DateAdded     string
	LastModified  string
	VersionHash   string
	CanEdit       bool
	CanDelete     bool
	HasCatalog    bool
	Uploaded      bool
	IsVideo       bool
	PositionUUID  string
}

// Page holds one page of library items along with total count and continuation state.
type Page struct {
	Items   []Item
	Total   int
	HasMore bool
	Next    string
}

// Song holds a library song entry together with its parent library album reference.
type Song struct {
	ID             string
	CatalogID      string
	Name           string
	ArtistName     string
	LibraryAlbumID string
	AlbumName      string
	AlbumArtist    string
	Genre          string
	ReleaseDate    string
	DurationMS     int64
	TrackNumber    int
	DiscNumber     int
	ArtworkURL     string
	Uploaded       bool
}

// AlbumDetail holds a library album's metadata and its tracks in track order.
type AlbumDetail struct {
	Item
	Tracks []Item
}

// PlaylistDetail holds a library playlist's metadata and its tracks in playlist
// order.
type PlaylistDetail struct {
	Item
	Tracks []Item
}

// PersonalState holds the user's membership and favorite flags for a catalog resource.
type PersonalState struct {
	InLibrary   bool
	InFavorites bool
	LibraryID   string
	LibraryType string
}

// Pin represents a pinned item in /v1/me/library/pins.
type Pin struct {
	Item
	PinID        string
	PositionUUID string
}

// Folder holds the children of a library playlist folder.
type Folder struct {
	ID    string
	Items []Item
	Total int
	Next  string
}

// ArtistDetail holds a library artist's metadata and library albums.
type ArtistDetail struct {
	ID         string
	Name       string
	CatalogID  string
	ArtworkURL string
	Albums     []Item
	Next       string
}

// Station holds metadata for a personal or recently played radio station.
type Station struct {
	ID            string
	Name          string
	Subtitle      string
	Description   string
	ArtworkURL    string
	WideURL       string
	ArtworkColors ampapi.ArtworkColors
	IsLive        bool
	Format        string
}

// ContinuousResult holds the station ID and initial tracks returned by
// POST /v1/me/stations/continuous.
type ContinuousResult struct {
	StationID string
	Tracks    []ampapi.Song
}

// AllowedSort validates and normalizes an Apple Music library sort key.
// Apple's library endpoints only accept "name", "-name", "dateAdded", and
// "-dateAdded"; any other key (such as "artistName" or "releaseDate") causes
// Apple to reject the request with HTTP 400.
func AllowedSort(key string) (string, bool) {
	k := strings.TrimSpace(key)
	switch k {
	case "name", "-name", "dateAdded", "-dateAdded":
		return k, true
	default:
		return "", false
	}
}

// IsFavoriteSongsPlaylist reports whether item is Apple Music's built-in
// "Favorite Songs" smart playlist, which cannot be deleted and carries no
// catalog counterpart.
func IsFavoriteSongsPlaylist(item Item) bool {
	return !item.CanDelete && !item.HasCatalog && item.CatalogID == ""
}

// ClassifyPlaylistKind classifies a library playlist into favorites, own,
// replay (pl.rp-*), shared (pl.u-*), or editorial (pl.*).
func ClassifyPlaylistKind(item Item) PlaylistKind {
	switch {
	case IsFavoriteSongsPlaylist(item):
		return PlaylistFavorites
	case item.CanEdit:
		return PlaylistOwn
	case strings.HasPrefix(item.CatalogID, "pl.rp-"):
		return PlaylistReplay
	case strings.HasPrefix(item.CatalogID, "pl.u-"):
		return PlaylistShared
	case strings.HasPrefix(item.CatalogID, "pl."):
		return PlaylistEditorial
	default:
		return PlaylistOwn
	}
}

// PlaylistOrderTime returns a Unix timestamp (seconds) for ordering playlists
// by add/modification time. Apple reports 1970-01-01 as dateAdded for many
// user-created playlists, so timestamps in year <= 1970 fall back to
// lastModifiedDate.
func PlaylistOrderTime(dateAdded, lastModified string) int64 {
	for _, raw := range []string{dateAdded, lastModified} {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil && t.Year() > 1970 {
			return t.Unix()
		}
	}
	return 0
}

// CatalogLink builds the canonical music.apple.com URL for a library item, or
// returns "" when the item has no catalog counterpart. When item.CatalogURL is
// already a music.apple.com URL, its query and fragment are stripped and the
// cleaned link is returned.
func CatalogLink(storefront string, kind Kind, item Item) string {
	if item.CatalogID == "" {
		return ""
	}
	if item.CatalogURL != "" {
		if u, err := url.Parse(item.CatalogURL); err == nil && strings.EqualFold(u.Hostname(), "music.apple.com") {
			u.RawQuery = ""
			u.Fragment = ""
			return u.String()
		}
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return ""
	}
	segment := ""
	switch kind {
	case KindSongs:
		segment = "song"
	case KindAlbums:
		segment = "album"
	case KindPlaylists:
		segment = "playlist"
	case KindArtists:
		segment = "artist"
	default:
		return ""
	}
	return fmt.Sprintf("https://music.apple.com/%s/%s/%s", sf, segment, url.PathEscape(item.CatalogID))
}

func clampLibraryLimit(limit int) int {
	if limit <= 0 || limit > maxLibraryPageLimit {
		return maxLibraryPageLimit
	}
	return limit
}

// ItemFromResource projects an inline resource or a reference in doc onto a
// library item. Pass a nil doc for an already resolved inline resource.
func ItemFromResource(doc *ampapi.Document, raw *ampapi.Resource) Item {
	r := doc.Resolve(raw)
	if r == nil {
		r = raw
	}
	if r == nil {
		return Item{}
	}
	a := r.Attrs()
	canDelete := false
	if a.CanDelete != nil {
		canDelete = *a.CanDelete
	}
	var catID, versionHash string
	if a.PlayParams != nil {
		if a.PlayParams.CatalogID != "" {
			catID = string(a.PlayParams.CatalogID)
		} else if a.PlayParams.GlobalID != "" {
			catID = string(a.PlayParams.GlobalID)
		} else if ampapi.IsCatalogID(a.PlayParams.ReportingID) {
			catID = a.PlayParams.ReportingID
		}
		versionHash = a.PlayParams.VersionHash
	}
	if r.Type == "library-songs" {
		catID = ampapi.ResolveSongID(r)
		if !ampapi.IsCatalogID(catID) {
			catID = ""
		}
	}
	artURL := ""
	var artColors ampapi.ArtworkColors
	if a.Artwork != nil {
		artURL = a.Artwork.URL
		artColors = a.Artwork.Colors()
	}
	desc := ""
	if a.Description != nil {
		desc = ampapi.StripHTML(a.Description.Long())
	} else if a.EditorialNotes != nil {
		desc = ampapi.StripHTML(a.EditorialNotes.Brief())
	}
	item := Item{
		ID:            r.ID,
		Type:          r.Type,
		CatalogID:     catID,
		Name:          a.Name,
		ArtistName:    firstNonEmpty(a.ArtistName, a.CuratorName),
		AlbumName:     a.AlbumName,
		ArtworkURL:    artURL,
		ArtworkColors: artColors,
		Description:   desc,
		Genre:         ampapi.PrimaryGenre(a.GenreNames),
		ReleaseDate:   a.ReleaseDate,
		TrackCount:    a.TrackCount,
		DurationMS:    a.DurationInMillis,
		TrackNumber:   a.TrackNumber,
		DiscNumber:    a.DiscNumber,
		DateAdded:     a.DateAdded,
		LastModified:  a.LastModifiedDate,
		VersionHash:   versionHash,
		CanEdit:       a.CanEdit,
		CanDelete:     canDelete,
		HasCatalog:    a.HasCatalog,
		Uploaded:      ampapi.IsUploadedLibrarySong(r),
		IsVideo:       strings.HasSuffix(r.Type, "music-videos"),
	}
	if raw != nil && raw.Meta != nil && raw.Meta.LibraryPin != nil {
		item.PositionUUID = raw.Meta.LibraryPin.PositionUUID
	} else if r.Meta != nil && r.Meta.LibraryPin != nil {
		item.PositionUUID = r.Meta.LibraryPin.PositionUUID
	}
	if catRefs := r.Related("catalog").Data; len(catRefs) > 0 {
		cat := doc.Resolve(catRefs[0])
		if cat == nil {
			cat = catRefs[0]
		}
		if cat != nil {
			item.CatalogID = firstNonEmpty(item.CatalogID, cat.ID)
			ca := cat.Attrs()
			item.CatalogURL = firstNonEmpty(item.CatalogURL, ca.URL)
			if item.ArtworkURL == "" && ca.Artwork != nil {
				item.ArtworkURL = ca.Artwork.URL
				item.ArtworkColors = ca.Artwork.Colors()
			}
			item.Genre = firstNonEmpty(item.Genre, ampapi.PrimaryGenre(ca.GenreNames))
			if item.ArtistName == "" {
				item.ArtistName = firstNonEmpty(ca.ArtistName, ca.CuratorName)
			}
		}
	}
	return item
}

func mapResourceToSong(doc *ampapi.Document, raw *ampapi.Resource) ampapi.Song {
	r := doc.Resolve(raw)
	if r == nil {
		r = raw
	}
	if r == nil {
		return ampapi.Song{}
	}
	a := r.Attrs()
	s := ampapi.Song{
		ID:                 ampapi.ResolveSongID(r),
		Name:               a.Name,
		ArtistName:         a.ArtistName,
		AlbumName:          a.AlbumName,
		ComposerName:       a.ComposerName,
		GenreNames:         a.GenreNames,
		PrimaryGenre:       ampapi.PrimaryGenre(a.GenreNames),
		ReleaseDate:        a.ReleaseDate,
		TrackNumber:        a.TrackNumber,
		DiscNumber:         a.DiscNumber,
		DurationInMillis:   int(a.DurationInMillis),
		ISRC:               a.ISRC,
		ContentRating:      a.ContentRating,
		HasLyrics:          a.HasLyrics || (a.HasTimeSyncedLyrics != nil && *a.HasTimeSyncedLyrics),
		PlainLyricsOnly:    a.HasLyrics && a.HasTimeSyncedLyrics != nil && !*a.HasTimeSyncedLyrics,
		AppleDigitalMaster: a.IsAppleDigitalMaster,
		AudioTraits:        a.AudioTraits,
		URL:                a.URL,
	}
	if a.Artwork != nil {
		s.ArtworkURL = a.Artwork.URL
		s.ArtworkColors = a.Artwork.Colors()
	}
	if a.ExtendedAssetURLs != nil {
		s.EnhancedHLS = a.ExtendedAssetURLs.EnhancedHLS
	}
	if albums := r.Related("albums").Data; len(albums) > 0 {
		al := doc.Resolve(albums[0])
		if al == nil {
			al = albums[0]
		}
		if al != nil {
			s.AlbumID = al.ID
			aa := al.Attrs()
			if s.AlbumName == "" {
				s.AlbumName = aa.Name
			}
			s.AlbumArtist = aa.ArtistName
			if aa.Artwork != nil {
				s.AlbumArtworkURL = aa.Artwork.URL
				s.AlbumArtworkColors = aa.Artwork.Colors()
			}
		}
	}
	if artists := r.Related("artists").Data; len(artists) > 0 {
		ar := doc.Resolve(artists[0])
		if ar == nil {
			ar = artists[0]
		}
		if ar != nil {
			s.ArtistID = ar.ID
			s.ArtistURL = ar.Attrs().URL
			if ar.Attrs().Artwork != nil {
				s.ArtistArtworkURL = ar.Attrs().Artwork.URL
				s.ArtistArtworkWidth = ar.Attrs().Artwork.Width
				s.ArtistArtworkHeight = ar.Attrs().Artwork.Height
			}
		}
	}
	return s
}

func mapResourceToStation(r *ampapi.Resource) Station {
	if r == nil {
		return Station{}
	}
	a := r.Attrs()
	artURL := ""
	var artColors ampapi.ArtworkColors
	if a.Artwork != nil {
		artURL = a.Artwork.URL
		artColors = a.Artwork.Colors()
	}
	wideURL := ""
	for _, key := range []string{"bannerUber", "subscriptionHero", "superHeroWide", "storeFlowcase", "backgroundStatic1x1"} {
		if w := a.EditorialArtwork[key]; w != nil && w.URL != "" {
			wideURL = w.URL
			if artColors.BgColor == "" {
				artColors = w.Colors()
			}
			break
		}
	}
	desc := ""
	tag := ""
	if a.EditorialNotes != nil {
		desc = ampapi.StripHTML(a.EditorialNotes.Brief())
		tag = a.EditorialNotes.Tag()
	}
	isLive := a.IsLive || a.Kind == "streaming"
	subtitle := firstNonEmpty(tag, a.ShowHostName)
	if subtitle == "" && isLive {
		subtitle = desc
	}
	format := ""
	if a.PlayParams != nil {
		format = a.PlayParams.Format
	}
	return Station{
		ID:            r.ID,
		Name:          a.Name,
		Subtitle:      subtitle,
		Description:   desc,
		ArtworkURL:    artURL,
		WideURL:       wideURL,
		ArtworkColors: artColors,
		IsLive:        isLive,
		Format:        format,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
