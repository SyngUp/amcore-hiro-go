package ampapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	maxSongBatchSize = 300
	// MaxAlbumBatchSize bounds one album request, after cache hits are removed.
	MaxAlbumBatchSize       = 12
	defaultStationNextLimit = 10
)

// ArtworkColors holds the optional hex color palette (without "#") attached to artwork.
type ArtworkColors struct {
	BgColor    string
	TextColor1 string
	TextColor2 string
	TextColor3 string
	TextColor4 string
}

// ArtistCredit keeps a catalog artists relationship's identity and localized
// name together, in relationship order. Unlike Artists, it is not a tag value.
type ArtistCredit struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Song holds normalized catalog song or music-video metadata.
type Song struct {
	ID string
	// Kind is empty (or TypeSong) for audio songs and TypeVideo ("music-video")
	// for music videos. Use [Song.IsMusicVideo] / [Song.MediaKind] to inspect it.
	Kind                      URLType
	Name                      string
	ArtistName                string
	Artists                   []string
	ArtistCredits             []ArtistCredit
	AlbumName                 string
	ComposerName              string
	GenreNames                []string
	PrimaryGenre              string
	ReleaseDate               string
	TrackNumber               int
	DiscNumber                int
	TrackCount                int
	DiscTrackCount            int
	DiscCount                 int
	DurationInMillis          int
	ISRC                      string
	ContentRating             string
	HasLyrics                 bool
	PlainLyricsOnly           bool
	AppleDigitalMaster        bool
	ArtworkURL                string
	Uploaded                  bool
	Unavailable               bool
	AlbumArtworkURL           string
	ArtistArtworkURL          string
	ArtistArtworkWidth        int
	ArtistArtworkHeight       int
	ArtworkColors             ArtworkColors
	AlbumArtworkColors        ArtworkColors
	EnhancedHLS               string
	ExtendedAssetURLsResolved bool
	ExtendedAssetURLsKnown    bool // response included an extendedAssetUrls object, even if empty
	AlbumID                   string
	AlbumArtist               string
	AlbumArtists              []string
	AlbumArtistID             string
	AlbumArtistArtworkURL     string
	AlbumArtistArtworkWidth   int
	AlbumArtistArtworkHeight  int
	AlbumRelease              string
	IsCompilation             bool
	Copyright                 string
	RecordLabel               string
	UPC                       string
	ArtistID                  string
	ArtistURL                 string
	HiResLossless             bool
	AudioTraits               []string
	URL                       string
	PreviewURL                string
}

// IsMusicVideo reports whether s represents a catalog or library music video.
func (s Song) IsMusicVideo() bool {
	return s.Kind == TypeVideo
}

// MediaKind returns TypeVideo for music videos and TypeSong otherwise.
func (s Song) MediaKind() URLType {
	if s.Kind == TypeVideo {
		return TypeVideo
	}
	return TypeSong
}

// DisplayArtwork returns the song's own artwork and palette, or its album's
// artwork and palette when the song carries none.
func (s Song) DisplayArtwork() (string, ArtworkColors) {
	if s.ArtworkURL != "" {
		return s.ArtworkURL, s.ArtworkColors
	}
	return s.AlbumArtworkURL, s.AlbumArtworkColors
}

// Collection represents a catalog album, playlist, or station track listing.
type Collection struct {
	ID                  string
	Type                URLType
	Name                string
	Artist              string
	Artists             []string
	ArtistCredits       []ArtistCredit
	ArtworkURL          string
	ArtworkColors       ArtworkColors
	ArtistID            string
	ArtistArtworkURL    string
	ArtistArtworkWidth  int
	ArtistArtworkHeight int
	ArtistURL           string
	ReleaseDate         string
	GenreNames          []string
	PrimaryGenre        string
	ContentRating       string
	AppleDigitalMaster  bool
	URL                 string
	TrackCount          int
	AudioTraits         []string
	IsSingle            bool
	ReleaseKind         string
	Tracks              []Song
}

// Artist holds catalog artist metadata.
type Artist struct {
	ID            string
	Name          string
	URL           string
	GenreNames    []string
	ArtworkURL    string
	ArtworkWidth  int
	ArtworkHeight int
	ArtworkColors ArtworkColors
}

// AlbumPage is one page of an artist's catalog albums.
// NextOffset is 0 when this page is the last.
type AlbumPage struct {
	Albums     []Collection
	NextOffset int
}

// ArtistAlbums holds a catalog artist and all pages of their albums.
type ArtistAlbums struct {
	Artist
	Albums []Collection
}

// ArtistView names one of Apple Music's native artist catalog views.
type ArtistView string

const (
	ArtistViewFullAlbums        ArtistView = "full-albums"
	ArtistViewSingles           ArtistView = "singles"
	ArtistViewLiveAlbums        ArtistView = "live-albums"
	ArtistViewCompilationAlbums ArtistView = "compilation-albums"
	ArtistViewAppearsOnAlbums   ArtistView = "appears-on-albums"
)

// DefaultArtistDiscographyViews lists Apple Music's five native discography shelves.
var DefaultArtistDiscographyViews = []ArtistView{
	ArtistViewFullAlbums,
	ArtistViewSingles,
	ArtistViewLiveAlbums,
	ArtistViewCompilationAlbums,
	ArtistViewAppearsOnAlbums,
}

// ArtistSection holds one non-empty native shelf on an artist's discography.
type ArtistSection struct {
	// ID is the normalized shelf key: albums, singles, live, compilations, or appears_on.
	ID     string
	View   ArtistView
	Albums []Collection
}

// ArtistDiscography holds an artist and its releases grouped by native views,
// plus the artist's catalog music videos when IncludeMusicVideos is enabled.
type ArtistDiscography struct {
	Artist
	Sections    []ArtistSection
	MusicVideos []Song
}

// AlbumsFor returns the releases for include ("albums", "singles", "live",
// "compilations", "appears_on"), or for ""/"all" the deduplicated union of the
// four primary shelves (excluding appears_on) ordered newest-first.
func (d ArtistDiscography) AlbumsFor(include string) []Collection {
	if include != "" && include != "all" {
		for _, sec := range d.Sections {
			if sec.ID == include || string(sec.View) == include {
				return append([]Collection(nil), sec.Albums...)
			}
		}
		return nil
	}
	var out []Collection
	seen := make(map[string]struct{})
	for _, sec := range d.Sections {
		if sec.ID == "appears_on" || sec.View == ArtistViewAppearsOnAlbums {
			continue
		}
		for _, al := range sec.Albums {
			if _, ok := seen[al.ID]; ok {
				continue
			}
			seen[al.ID] = struct{}{}
			out = append(out, al)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].ReleaseDate > out[j].ReleaseDate
	})
	return out
}

// PrimaryCount returns the deduplicated release count across the four primary shelves.
func (d ArtistDiscography) PrimaryCount() int {
	return len(d.AlbumsFor("all"))
}

// StationInfo holds catalog metadata for an Apple Music radio station.
type StationInfo struct {
	ID            string
	Name          string
	ArtworkURL    string
	ArtworkColors ArtworkColors
	Format        string
	IsLive        bool
}

// Downloadable reports whether the station resolves to a finite track list.
func (s StationInfo) Downloadable() bool { return s.Format == "tracks" }

// MotionArtwork holds an album's or playlist's animated cover HLS master playlist URLs and palettes.
type MotionArtwork struct {
	Square       string
	Tall         string
	SquareColors ArtworkColors
	TallColors   ArtworkColors
}

// IsZero reports whether neither a square nor a tall motion loop URL is present.
func (m MotionArtwork) IsZero() bool { return m.Square == "" && m.Tall == "" }

// PrimaryGenre picks the display genre from Apple's genreNames list: the first
// entry that is not the generic "Music" umbrella genre.
func PrimaryGenre(names []string) string {
	for _, name := range names {
		if name != "" && name != "Music" {
			return name
		}
	}
	return ""
}

// --- Raw JSON decoding structs ---

type rawArtwork struct {
	URL        string `json:"url"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	BgColor    string `json:"bgColor"`
	TextColor1 string `json:"textColor1"`
	TextColor2 string `json:"textColor2"`
	TextColor3 string `json:"textColor3"`
	TextColor4 string `json:"textColor4"`
}

func (a rawArtwork) colors() ArtworkColors {
	return ArtworkColors{
		BgColor:    a.BgColor,
		TextColor1: a.TextColor1,
		TextColor2: a.TextColor2,
		TextColor3: a.TextColor3,
		TextColor4: a.TextColor4,
	}
}

type rawArtist struct {
	ID         string `json:"id"`
	Attributes struct {
		Name       string     `json:"name"`
		URL        string     `json:"url"`
		GenreNames []string   `json:"genreNames"`
		Artwork    rawArtwork `json:"artwork"`
	} `json:"attributes"`
	Relationships struct {
		Albums rawAlbumPage `json:"albums"`
	} `json:"relationships"`
	Views map[string]rawAlbumPage `json:"views"`
}

type rawAlbumPage struct {
	Data []rawAlbum `json:"data"`
	Next string     `json:"next"`
}

type rawAlbum struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Name                string     `json:"name"`
		ArtistName          string     `json:"artistName"`
		ArtistURL           string     `json:"artistUrl"`
		GenreNames          []string   `json:"genreNames"`
		ReleaseDate         string     `json:"releaseDate"`
		TrackCount          int        `json:"trackCount"`
		Copyright           string     `json:"copyright"`
		RecordLabel         string     `json:"recordLabel"`
		UPC                 string     `json:"upc"`
		Artwork             rawArtwork `json:"artwork"`
		ContentRating       string     `json:"contentRating"`
		IsMasteredForItunes bool       `json:"isMasteredForItunes"`
		IsSingle            bool       `json:"isSingle"`
		IsCompilation       bool       `json:"isCompilation"`
		URL                 string     `json:"url"`
		AudioTraits         []string   `json:"audioTraits"`
	} `json:"attributes"`
	Relationships struct {
		Tracks  rawSongPage `json:"tracks"`
		Artists struct {
			Data []rawArtist `json:"data"`
		} `json:"artists"`
	} `json:"relationships"`
}

type rawSong struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Name                 string     `json:"name"`
		ArtistName           string     `json:"artistName"`
		AlbumName            string     `json:"albumName"`
		ComposerName         string     `json:"composerName"`
		GenreNames           []string   `json:"genreNames"`
		ReleaseDate          string     `json:"releaseDate"`
		TrackNumber          int        `json:"trackNumber"`
		DiscNumber           int        `json:"discNumber"`
		DurationInMillis     int        `json:"durationInMillis"`
		ISRC                 string     `json:"isrc"`
		ContentRating        string     `json:"contentRating"`
		IsAppleDigitalMaster bool       `json:"isAppleDigitalMaster"`
		HasLyrics            bool       `json:"hasLyrics"`
		HasTimeSyncedLyrics  *bool      `json:"hasTimeSyncedLyrics"`
		Artwork              rawArtwork `json:"artwork"`
		PlayParams           *struct {
			ID          string     `json:"id"`
			CatalogID   FlexString `json:"catalogId"`
			ReportingID string     `json:"reportingId"`
		} `json:"playParams"`
		ExtendedAssetUrls *struct {
			EnhancedHLS string `json:"enhancedHls"`
		} `json:"extendedAssetUrls"`
		AudioTraits []string `json:"audioTraits"`
		URL         string   `json:"url"`
		Previews    []struct {
			URL string `json:"url"`
		} `json:"previews"`
	} `json:"attributes"`
	Relationships struct {
		Albums struct {
			Data []rawAlbum `json:"data"`
		} `json:"albums"`
		Artists struct {
			Data []rawArtist `json:"data"`
		} `json:"artists"`
	} `json:"relationships"`
}

type rawSongPage struct {
	Data []rawSong `json:"data"`
	Next string    `json:"next"`
}

type rawPlaylist struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Name        string     `json:"name"`
		CuratorName string     `json:"curatorName"`
		ArtistName  string     `json:"artistName"`
		Artwork     rawArtwork `json:"artwork"`
		URL         string     `json:"url"`
		AudioTraits []string   `json:"audioTraits"`
	} `json:"attributes"`
	Relationships struct {
		Tracks  rawSongPage `json:"tracks"`
		Library struct {
			Data []struct {
				Attributes struct {
					Artwork rawArtwork `json:"artwork"`
				} `json:"attributes"`
			} `json:"data"`
		} `json:"library"`
	} `json:"relationships"`
}

type rawMotionClip struct {
	Video        string     `json:"video"`
	PreviewFrame rawArtwork `json:"previewFrame"`
}

type rawEditorialVideo struct {
	MotionDetailSquare    rawMotionClip `json:"motionDetailSquare"`
	MotionSquareVideo1x1  rawMotionClip `json:"motionSquareVideo1x1"`
	MotionArtistSquare1x1 rawMotionClip `json:"motionArtistSquare1x1"`
	MotionDetailTall      rawMotionClip `json:"motionDetailTall"`
	MotionTallVideo3x4    rawMotionClip `json:"motionTallVideo3x4"`
}

func (ev rawEditorialVideo) toMotionArtwork() MotionArtwork {
	sq := pickMotionClip(ev.MotionDetailSquare, ev.MotionSquareVideo1x1, ev.MotionArtistSquare1x1)
	tall := pickMotionClip(ev.MotionDetailTall, ev.MotionTallVideo3x4)
	return MotionArtwork{
		Square:       sq.Video,
		Tall:         tall.Video,
		SquareColors: sq.PreviewFrame.colors(),
		TallColors:   tall.PreviewFrame.colors(),
	}
}

func rawArtistCredits(data []rawArtist) []ArtistCredit {
	var credits []ArtistCredit
	for _, a := range data {
		if name := strings.TrimSpace(a.Attributes.Name); name != "" {
			credits = append(credits, ArtistCredit{ID: a.ID, Name: name})
		}
	}
	return credits
}

func rawArtistNames(data []rawArtist) []string {
	if len(data) == 0 {
		return nil
	}
	names := make([]string, 0, len(data))
	for _, a := range data {
		if name := strings.TrimSpace(a.Attributes.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func mapArtist(raw rawArtist) Artist {
	return Artist{
		ID:            raw.ID,
		Name:          raw.Attributes.Name,
		URL:           raw.Attributes.URL,
		GenreNames:    raw.Attributes.GenreNames,
		ArtworkURL:    raw.Attributes.Artwork.URL,
		ArtworkWidth:  raw.Attributes.Artwork.Width,
		ArtworkHeight: raw.Attributes.Artwork.Height,
		ArtworkColors: raw.Attributes.Artwork.colors(),
	}
}

func mapAlbumSummary(raw rawAlbum) Collection {
	var artistID, artistArt, artistURL string
	var artistArtW, artistArtH int
	if len(raw.Relationships.Artists.Data) > 0 {
		ar := raw.Relationships.Artists.Data[0]
		artistID = ar.ID
		artistArt = ar.Attributes.Artwork.URL
		artistArtW = ar.Attributes.Artwork.Width
		artistArtH = ar.Attributes.Artwork.Height
		artistURL = ar.Attributes.URL
	}
	artistURL = firstNonEmpty(artistURL, raw.Attributes.ArtistURL)
	artistID = firstNonEmpty(artistID, ArtistIDFromURL(artistURL))
	var artists []string
	if !raw.Attributes.IsCompilation {
		artists = rawArtistNames(raw.Relationships.Artists.Data)
	}
	return Collection{
		ID:                  raw.ID,
		Type:                TypeAlbum,
		Name:                raw.Attributes.Name,
		Artist:              raw.Attributes.ArtistName,
		Artists:             artists,
		ArtistCredits:       rawArtistCredits(raw.Relationships.Artists.Data),
		ArtworkURL:          raw.Attributes.Artwork.URL,
		ArtworkColors:       raw.Attributes.Artwork.colors(),
		ArtistID:            artistID,
		ArtistArtworkURL:    artistArt,
		ArtistArtworkWidth:  artistArtW,
		ArtistArtworkHeight: artistArtH,
		ArtistURL:           artistURL,
		ReleaseDate:         raw.Attributes.ReleaseDate,
		GenreNames:          raw.Attributes.GenreNames,
		PrimaryGenre:        PrimaryGenre(raw.Attributes.GenreNames),
		ContentRating:       raw.Attributes.ContentRating,
		AppleDigitalMaster:  raw.Attributes.IsMasteredForItunes,
		URL:                 raw.Attributes.URL,
		TrackCount:          raw.Attributes.TrackCount,
		AudioTraits:         raw.Attributes.AudioTraits,
		IsSingle:            raw.Attributes.IsSingle,
	}
}

func mapPlaylistSummary(pl rawPlaylist) Collection {
	return Collection{
		ID:            pl.ID,
		Type:          TypePlaylist,
		Name:          pl.Attributes.Name,
		Artist:        firstNonEmpty(pl.Attributes.CuratorName, pl.Attributes.ArtistName),
		ArtworkURL:    pl.Attributes.Artwork.URL,
		ArtworkColors: pl.Attributes.Artwork.colors(),
		URL:           pl.Attributes.URL,
		AudioTraits:   pl.Attributes.AudioTraits,
	}
}

func mapSong(raw rawSong) Song {
	a := raw.Attributes
	id := raw.ID
	var kind URLType
	if raw.Type == "music-videos" || raw.Type == "library-music-videos" {
		kind = TypeVideo
	}
	if (raw.Type == "library-songs" || raw.Type == "library-music-videos") && a.PlayParams != nil {
		if a.PlayParams.CatalogID != "" {
			id = string(a.PlayParams.CatalogID)
		} else if IsCatalogID(a.PlayParams.ReportingID) {
			id = a.PlayParams.ReportingID
		}
	}
	hasTimeSynced := a.HasTimeSyncedLyrics != nil && *a.HasTimeSyncedLyrics
	plainLyricsOnly := a.HasLyrics && a.HasTimeSyncedLyrics != nil && !*a.HasTimeSyncedLyrics
	s := Song{
		ID:                 id,
		Kind:               kind,
		Name:               a.Name,
		ArtistName:         a.ArtistName,
		Artists:            rawArtistNames(raw.Relationships.Artists.Data),
		ArtistCredits:      rawArtistCredits(raw.Relationships.Artists.Data),
		AlbumName:          a.AlbumName,
		ComposerName:       a.ComposerName,
		GenreNames:         a.GenreNames,
		PrimaryGenre:       PrimaryGenre(a.GenreNames),
		ReleaseDate:        a.ReleaseDate,
		TrackNumber:        a.TrackNumber,
		DiscNumber:         a.DiscNumber,
		DurationInMillis:   a.DurationInMillis,
		ISRC:               a.ISRC,
		ContentRating:      a.ContentRating,
		HasLyrics:          a.HasLyrics || hasTimeSynced,
		PlainLyricsOnly:    plainLyricsOnly,
		AppleDigitalMaster: a.IsAppleDigitalMaster,
		ArtworkURL:         a.Artwork.URL,
		ArtworkColors:      a.Artwork.colors(),
		HiResLossless:      slices.Contains(a.AudioTraits, "hi-res-lossless"),
		AudioTraits:        a.AudioTraits,
		URL:                a.URL,
	}
	if a.ExtendedAssetUrls != nil {
		s.ExtendedAssetURLsKnown = true
		s.EnhancedHLS = a.ExtendedAssetUrls.EnhancedHLS
	}
	for _, p := range a.Previews {
		if u := strings.TrimSpace(p.URL); u != "" {
			s.PreviewURL = u
			break
		}
	}
	if len(raw.Relationships.Albums.Data) > 0 {
		al := raw.Relationships.Albums.Data[0]
		s.AlbumID = al.ID
		if s.AlbumName == "" {
			s.AlbumName = al.Attributes.Name
		}
		s.AlbumArtist = al.Attributes.ArtistName
		s.IsCompilation = al.Attributes.IsCompilation
		if !al.Attributes.IsCompilation {
			s.AlbumArtists = rawArtistNames(al.Relationships.Artists.Data)
		}
		s.AlbumRelease = al.Attributes.ReleaseDate
		s.AlbumArtworkURL = al.Attributes.Artwork.URL
		s.AlbumArtworkColors = al.Attributes.Artwork.colors()
		s.Copyright = al.Attributes.Copyright
		s.RecordLabel = al.Attributes.RecordLabel
		s.UPC = al.Attributes.UPC
		s.TrackCount = al.Attributes.TrackCount
	}
	if len(raw.Relationships.Artists.Data) > 0 {
		ar := raw.Relationships.Artists.Data[0]
		s.ArtistID = ar.ID
		s.ArtistArtworkURL = ar.Attributes.Artwork.URL
		s.ArtistArtworkWidth = ar.Attributes.Artwork.Width
		s.ArtistArtworkHeight = ar.Attributes.Artwork.Height
		s.ArtistURL = ar.Attributes.URL
	}
	return s
}

func discTrackTotals(tracks []Song) map[int]int {
	totals := make(map[int]int)
	counts := make(map[int]int)
	for _, t := range tracks {
		disc := max(1, t.DiscNumber)
		counts[disc]++
		if t.TrackNumber > totals[disc] {
			totals[disc] = t.TrackNumber
		}
	}
	for disc, count := range counts {
		if count > totals[disc] {
			totals[disc] = count
		}
	}
	return totals
}

func maxDiscNumber(tracks []Song) int {
	highest := 1
	for _, t := range tracks {
		if t.DiscNumber > highest {
			highest = t.DiscNumber
		}
	}
	return highest
}

// DiscTrackCount reports the track total of the disc holding discNumber.
// Single-disc albums return the full track count.
func DiscTrackCount(tracks []Song, discNumber int) int {
	totals := discTrackTotals(tracks)
	if maxDiscNumber(tracks) <= 1 {
		return max(totals[1], len(tracks))
	}
	if total := totals[max(1, discNumber)]; total > 0 {
		return total
	}
	return len(tracks)
}

// EnrichWithAlbum fills album-level artwork, artist, and disc/track totals onto song.
func EnrichWithAlbum(song Song, album Collection) Song {
	out := song
	out.AlbumArtworkURL = album.ArtworkURL
	out.AlbumArtworkColors = album.ArtworkColors
	out.AlbumArtistID = album.ArtistID
	out.AlbumArtistArtworkURL = album.ArtistArtworkURL
	out.AlbumArtistArtworkWidth = album.ArtistArtworkWidth
	out.AlbumArtistArtworkHeight = album.ArtistArtworkHeight
	out.AlbumArtist = album.Artist
	out.AlbumArtists = slices.Clone(album.Artists)
	if out.ArtistURL == "" {
		out.ArtistURL = album.ArtistURL
	}
	matched := false
	for _, t := range album.Tracks {
		if t.ID == song.ID {
			out.TrackCount = t.TrackCount
			out.DiscTrackCount = t.DiscTrackCount
			out.DiscCount = t.DiscCount
			out.IsCompilation = out.IsCompilation || t.IsCompilation
			matched = true
			break
		}
	}
	if !matched && len(album.Tracks) > 0 {
		out.IsCompilation = out.IsCompilation || album.Tracks[0].IsCompilation
	}
	if out.DiscCount == 0 {
		out.DiscCount = maxDiscNumber(album.Tracks)
	}
	if out.TrackCount == 0 {
		out.TrackCount = DiscTrackCount(album.Tracks, out.DiscNumber)
	}
	if out.DiscTrackCount == 0 {
		out.DiscTrackCount = DiscTrackCount(album.Tracks, out.DiscNumber)
	}
	return out
}

// SongMetadata reads one catalog song (with albums/artists relationships and
// extendedAssetUrls.enhancedHls) without fetching the full album.
func (c *Client) SongMetadata(ctx context.Context, storefront, id string) (Song, error) {
	var resp struct {
		Data []rawSong `json:"data"`
	}
	params := c.catalogQuery(url.Values{
		"include": {"albums,artists"},
		"extend":  {"extendedAssetUrls"},
	})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Song{}, err
	}
	if len(resp.Data) == 0 {
		return Song{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/songs/%s", storefront, id)}
	}
	s := mapSong(resp.Data[0])
	s.ExtendedAssetURLsResolved = true
	return s, nil
}

// Song reads a catalog song and enriches it with album-level track/disc counts
// when an album relationship is present.
func (c *Client) Song(ctx context.Context, storefront, id string) (Song, error) {
	song, err := c.SongMetadata(ctx, storefront, id)
	if err != nil {
		return Song{}, err
	}
	if song.AlbumID != "" {
		if album, err := c.Album(ctx, storefront, song.AlbumID); err == nil && len(album.Tracks) > 0 {
			song = EnrichWithAlbum(song, album)
		}
	}
	return song, nil
}

// SongsBatch fetches up to hundreds of catalog songs in chunked requests of up
// to 300 IDs each (including albums, artists, and extendedAssetUrls). Results
// are returned in the order of unique requested IDs (missing IDs omitted).
func (c *Client) SongsBatch(ctx context.Context, storefront string, ids []string) ([]Song, error) {
	unique := dedupeNonEmptyStrings(ids)
	if len(unique) == 0 {
		return nil, nil
	}

	byID := make(map[string]Song, len(unique))
	for start := 0; start < len(unique); start += maxSongBatchSize {
		end := min(start+maxSongBatchSize, len(unique))
		chunk := unique[start:end]
		var resp struct {
			Data []rawSong `json:"data"`
		}
		params := c.catalogQuery(url.Values{
			"ids":     {strings.Join(chunk, ",")},
			"include": {"albums,artists"},
			"extend":  {"extendedAssetUrls"},
		})
		endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs", c.apiBase, url.PathEscape(storefront))
		if err := c.get(ctx, endpoint, params, &resp); err != nil {
			return nil, err
		}
		for _, raw := range resp.Data {
			if raw.Type != "" && raw.Type != "songs" {
				continue
			}
			s := mapSong(raw)
			s.ExtendedAssetURLsResolved = true
			byID[raw.ID] = s
		}
	}

	out := make([]Song, 0, len(byID))
	for _, id := range unique {
		if s, ok := byID[id]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// MusicVideo reads one catalog music video (with albums/artists relationships).
func (c *Client) MusicVideo(ctx context.Context, storefront, id string) (Song, error) {
	var resp struct {
		Data []rawSong `json:"data"`
	}
	params := c.catalogQuery(url.Values{
		"include": {"albums,artists"},
	})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/music-videos/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Song{}, err
	}
	if len(resp.Data) == 0 {
		return Song{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/music-videos/%s", storefront, id)}
	}
	raw := resp.Data[0]
	if raw.Type == "" {
		raw.Type = "music-videos"
	}
	s := mapSong(raw)
	s.Kind = TypeVideo
	return s, nil
}

// MusicVideosBatch fetches catalog music videos in chunked requests of up to
// 300 IDs each (including albums and artists). Results are returned in the
// order of unique requested IDs (missing IDs omitted).
func (c *Client) MusicVideosBatch(ctx context.Context, storefront string, ids []string) ([]Song, error) {
	unique := dedupeNonEmptyStrings(ids)
	if len(unique) == 0 {
		return nil, nil
	}

	byID := make(map[string]Song, len(unique))
	for start := 0; start < len(unique); start += maxSongBatchSize {
		end := min(start+maxSongBatchSize, len(unique))
		chunk := unique[start:end]
		var resp struct {
			Data []rawSong `json:"data"`
		}
		params := c.catalogQuery(url.Values{
			"ids":     {strings.Join(chunk, ",")},
			"include": {"albums,artists"},
		})
		endpoint := fmt.Sprintf("%s/v1/catalog/%s/music-videos", c.apiBase, url.PathEscape(storefront))
		if err := c.get(ctx, endpoint, params, &resp); err != nil {
			return nil, err
		}
		for _, raw := range resp.Data {
			if raw.Type != "" && raw.Type != "music-videos" {
				continue
			}
			raw.Type = "music-videos"
			s := mapSong(raw)
			s.Kind = TypeVideo
			byID[raw.ID] = s
		}
	}

	out := make([]Song, 0, len(byID))
	for _, id := range unique {
		if s, ok := byID[id]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// Album fetches a catalog album and all pages of its tracks.
func (c *Client) Album(ctx context.Context, storefront, id string) (Collection, error) {
	var resp struct {
		Data []rawAlbum `json:"data"`
	}
	params := c.catalogQuery(url.Values{
		"include":        {"tracks,artists,record-labels"},
		"include[songs]": {"artists"},
		"extend":         {"artistUrl"},
		"extend[songs]":  {"extendedAssetUrls"},
	})
	if c.includeMusicVideos {
		params.Set("include[music-videos]", "artists")
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/albums/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Collection{}, err
	}
	if len(resp.Data) == 0 {
		return Collection{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/albums/%s", storefront, id)}
	}
	return c.buildAlbumCollection(ctx, resp.Data[0])
}

// AlbumsBatch fetches multiple catalog albums in chunks of 12 IDs, paging all
// tracks for each returned album. Missing IDs / 404 chunks are omitted from the
// returned map.
func (c *Client) AlbumsBatch(ctx context.Context, storefront string, ids []string) (map[string]Collection, error) {
	unique := dedupeNonEmptyStrings(ids)
	out := make(map[string]Collection, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/albums", c.apiBase, url.PathEscape(storefront))
	for start := 0; start < len(unique); start += MaxAlbumBatchSize {
		chunk := unique[start:min(start+MaxAlbumBatchSize, len(unique))]
		var resp struct {
			Data []rawAlbum `json:"data"`
		}
		params := c.catalogQuery(url.Values{
			"ids":            {strings.Join(chunk, ",")},
			"include":        {"tracks,artists"},
			"include[songs]": {"artists"},
			"extend":         {"artistUrl"},
			"extend[songs]":  {"extendedAssetUrls"},
		})
		if c.includeMusicVideos {
			params.Set("include[music-videos]", "artists")
		}
		if err := c.get(ctx, endpoint, params, &resp); err != nil {
			if IsNotFound(err) {
				continue
			}
			return out, err
		}
		for _, raw := range resp.Data {
			if raw.ID == "" {
				continue
			}
			col, err := c.buildAlbumCollection(ctx, raw)
			if err != nil {
				return out, err
			}
			out[col.ID] = col
		}
	}
	return out, nil
}

func (c *Client) buildAlbumCollection(ctx context.Context, album rawAlbum) (Collection, error) {
	rawTracks, err := c.allTrackPages(ctx, album.Relationships.Tracks, true)
	if err != nil {
		return Collection{}, err
	}
	var albumArtists []string
	if !album.Attributes.IsCompilation {
		albumArtists = rawArtistNames(album.Relationships.Artists.Data)
	}
	var artistID, artistArt, artistURL string
	var artistArtW, artistArtH int
	if len(album.Relationships.Artists.Data) > 0 {
		ar := album.Relationships.Artists.Data[0]
		artistID = ar.ID
		artistArt = ar.Attributes.Artwork.URL
		artistArtW = ar.Attributes.Artwork.Width
		artistArtH = ar.Attributes.Artwork.Height
		artistURL = ar.Attributes.URL
	}
	artistURL = firstNonEmpty(artistURL, album.Attributes.ArtistURL)
	artistID = firstNonEmpty(artistID, ArtistIDFromURL(artistURL))

	tracks := make([]Song, 0, len(rawTracks))
	discCount := 0
	for _, raw := range rawTracks {
		if raw.Type != "songs" && (!c.includeMusicVideos || raw.Type != "music-videos") {
			continue
		}
		s := mapSong(raw)
		if !s.IsMusicVideo() {
			s.ExtendedAssetURLsResolved = true
		}
		s.AlbumID = album.ID
		s.AlbumName = firstNonEmpty(s.AlbumName, album.Attributes.Name)
		s.AlbumArtist = album.Attributes.ArtistName
		s.IsCompilation = album.Attributes.IsCompilation
		s.AlbumArtists = albumArtists
		s.AlbumArtistID = artistID
		s.AlbumArtistArtworkURL = artistArt
		s.AlbumArtistArtworkWidth = artistArtW
		s.AlbumArtistArtworkHeight = artistArtH
		s.AlbumArtworkURL = album.Attributes.Artwork.URL
		s.AlbumArtworkColors = album.Attributes.Artwork.colors()
		if s.ArtistURL == "" {
			s.ArtistURL = artistURL
		}
		s.AlbumRelease = album.Attributes.ReleaseDate
		s.Copyright = album.Attributes.Copyright
		s.RecordLabel = album.Attributes.RecordLabel
		s.UPC = album.Attributes.UPC
		s.TrackCount = album.Attributes.TrackCount
		if s.DiscNumber > discCount {
			discCount = s.DiscNumber
		}
		tracks = append(tracks, s)
	}
	perDisc := discTrackTotals(tracks)
	for i := range tracks {
		if discCount > 0 {
			tracks[i].DiscCount = discCount
		}
		if discCount > 1 {
			if total := perDisc[max(1, tracks[i].DiscNumber)]; total > 0 {
				tracks[i].TrackCount = total
				tracks[i].DiscTrackCount = total
			}
		} else {
			tracks[i].DiscTrackCount = max(tracks[i].TrackCount, perDisc[1])
		}
	}
	col := mapAlbumSummary(album)
	col.Artists = albumArtists
	col.ArtistID = artistID
	col.ArtistArtworkURL = artistArt
	col.ArtistArtworkWidth = artistArtW
	col.ArtistArtworkHeight = artistArtH
	col.ArtistURL = artistURL
	col.Tracks = tracks
	return col, nil
}

// Playlist fetches a catalog playlist and all pages of its tracks. When
// mediaUserToken is provided for a user playlist (pl.u-*), performs best-effort
// custom cover lookup via include=library.
func (c *Client) Playlist(ctx context.Context, storefront, id, mediaUserToken string) (Collection, error) {
	var resp struct {
		Data []rawPlaylist `json:"data"`
	}
	params := c.catalogQuery(url.Values{"include[songs]": {"artists"}})
	if c.includeMusicVideos {
		params.Set("include[music-videos]", "artists")
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/playlists/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Collection{}, err
	}
	if len(resp.Data) == 0 {
		return Collection{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/playlists/%s", storefront, id)}
	}
	pl := resp.Data[0]
	rawTracks, err := c.allTrackPages(ctx, pl.Relationships.Tracks, false)
	if err != nil {
		return Collection{}, err
	}
	tracks := make([]Song, 0, len(rawTracks))
	for _, raw := range rawTracks {
		if raw.Type != "songs" && (!c.includeMusicVideos || raw.Type != "music-videos") {
			continue
		}
		tracks = append(tracks, mapSong(raw))
	}
	out := mapPlaylistSummary(pl)
	if mediaUserToken != "" && strings.HasPrefix(id, "pl.u-") {
		out.ArtworkURL = firstNonEmpty(c.libraryPlaylistArtworkURL(ctx, storefront, id, mediaUserToken), out.ArtworkURL)
	}
	out.Tracks = tracks
	return out, nil
}

// PlaylistSummary fetches a catalog playlist's display metadata (name, curator,
// artwork, palette) in a single request without paging its tracks. For private
// (pl.u-) playlists with mediaUserToken, performs best-effort library cover lookup.
func (c *Client) PlaylistSummary(ctx context.Context, storefront, id, mediaUserToken string) (Collection, error) {
	var resp struct {
		Data []rawPlaylist `json:"data"`
	}
	params := c.catalogQuery(url.Values{})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/playlists/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Collection{}, err
	}
	if len(resp.Data) == 0 {
		return Collection{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/playlists/%s", storefront, id)}
	}
	out := mapPlaylistSummary(resp.Data[0])
	if mediaUserToken != "" && strings.HasPrefix(id, "pl.u-") {
		out.ArtworkURL = firstNonEmpty(c.libraryPlaylistArtworkURL(ctx, storefront, id, mediaUserToken), out.ArtworkURL)
	}
	return out, nil
}

func (c *Client) libraryPlaylistArtworkURL(ctx context.Context, storefront, id, mediaUserToken string) string {
	var resp struct {
		Data []rawPlaylist `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/playlists/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	params := c.catalogQuery(url.Values{"include": {"library"}})
	if err := c.getWithUserToken(ctx, endpoint, params, mediaUserToken, &resp); err != nil {
		return ""
	}
	if len(resp.Data) == 0 {
		return ""
	}
	for _, lib := range resp.Data[0].Relationships.Library.Data {
		if lib.Attributes.Artwork.URL != "" {
			return lib.Attributes.Artwork.URL
		}
	}
	return ""
}

// Artist fetches a catalog artist's name, URL, genres, and artwork.
func (c *Client) Artist(ctx context.Context, storefront, id string) (Artist, error) {
	var resp struct {
		Data []rawArtist `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/artists/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, c.catalogQuery(url.Values{}), &resp); err != nil {
		return Artist{}, err
	}
	if len(resp.Data) == 0 {
		return Artist{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/artists/%s", storefront, id)}
	}
	return mapArtist(resp.Data[0]), nil
}

// ArtistAlbums fetches a catalog artist and every page of their albums,
// deduplicated by album ID.
func (c *Client) ArtistAlbums(ctx context.Context, storefront, id string) (ArtistAlbums, error) {
	var resp struct {
		Data []rawArtist `json:"data"`
	}
	params := c.catalogQuery(url.Values{"include": {"albums"}})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/artists/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return ArtistAlbums{}, err
	}
	if len(resp.Data) == 0 {
		return ArtistAlbums{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/artists/%s", storefront, id)}
	}
	raw := resp.Data[0]
	rawAlbums, err := c.allAlbumPages(ctx, raw.Relationships.Albums, nil)
	if err != nil {
		return ArtistAlbums{}, err
	}
	albums := dedupeMappedAlbums(rawAlbums, "", raw)
	return ArtistAlbums{
		Artist: mapArtist(raw),
		Albums: albums,
	}, nil
}

// ArtistAlbumsPage fetches one page of an artist's catalog albums starting at
// offset (limit defaults to 25 if non-positive). An HTTP 404 when offset > 0 is
// normalized to an empty page with nil error.
func (c *Client) ArtistAlbumsPage(ctx context.Context, storefront, id string, offset, limit int) (AlbumPage, error) {
	if limit <= 0 {
		limit = 25
	}
	params := c.catalogQuery(url.Values{"limit": {strconv.Itoa(limit)}})
	if offset > 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/artists/%s/albums", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	var resp rawAlbumPage
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		if offset > 0 && IsNotFound(err) {
			return AlbumPage{Albums: []Collection{}}, nil
		}
		return AlbumPage{}, err
	}
	albums := make([]Collection, 0, len(resp.Data))
	seen := make(map[string]struct{}, len(resp.Data))
	for _, raw := range resp.Data {
		if raw.Type != "albums" && raw.Type != "" {
			continue
		}
		if _, dup := seen[raw.ID]; dup || raw.ID == "" {
			continue
		}
		seen[raw.ID] = struct{}{}
		albums = append(albums, mapAlbumSummary(raw))
	}
	return AlbumPage{
		Albums:     albums,
		NextOffset: parseNextOffset(resp.Next, offset+limit),
	}, nil
}

func artistViewSectionID(v ArtistView) string {
	switch v {
	case ArtistViewFullAlbums:
		return "albums"
	case ArtistViewSingles:
		return "singles"
	case ArtistViewLiveAlbums:
		return "live"
	case ArtistViewCompilationAlbums:
		return "compilations"
	case ArtistViewAppearsOnAlbums:
		return "appears_on"
	default:
		return string(v)
	}
}

// ArtistDiscography fetches an artist and the requested native discography
// views (defaulting to all five views in DefaultArtistDiscographyViews when
// views is empty) in one initial request, then concurrently pages any view that
// carries a next link using limit=100.
func (c *Client) ArtistDiscography(ctx context.Context, storefront, id string, views ...ArtistView) (ArtistDiscography, error) {
	if len(views) == 0 {
		views = DefaultArtistDiscographyViews
	}
	viewNames := make([]string, 0, len(views))
	for _, v := range views {
		if s := strings.TrimSpace(string(v)); s != "" {
			viewNames = append(viewNames, s)
		}
	}
	var resp struct {
		Data []rawArtist `json:"data"`
	}
	params := c.catalogQuery(url.Values{"views": {strings.Join(viewNames, ",")}})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/artists/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return ArtistDiscography{}, err
	}
	if len(resp.Data) == 0 {
		return ArtistDiscography{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/artists/%s", storefront, id)}
	}
	raw := resp.Data[0]

	type shelfResult struct {
		albums []Collection
		err    error
	}
	results := make([]shelfResult, len(views))
	var (
		musicVideos    []Song
		musicVideosErr error
	)
	pageDefaults := c.catalogQuery(url.Values{"limit": {"100"}})
	var wg sync.WaitGroup
	for i, v := range views {
		first, ok := raw.Views[string(v)]
		if !ok || (len(first.Data) == 0 && strings.TrimSpace(first.Next) == "") {
			continue
		}
		wg.Add(1)
		go func(idx int, view ArtistView, initial rawAlbumPage) {
			defer wg.Done()
			rawAlbums, err := c.allAlbumPages(ctx, initial, pageDefaults)
			if err != nil {
				results[idx].err = err
				return
			}
			results[idx].albums = dedupeMappedAlbums(rawAlbums, artistViewSectionID(view), raw)
		}(i, v, first)
	}
	if c.includeMusicVideos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			musicVideos, musicVideosErr = c.ArtistMusicVideos(ctx, storefront, id)
		}()
	}
	wg.Wait()

	sections := make([]ArtistSection, 0, len(views))
	for i, v := range views {
		if results[i].err != nil {
			return ArtistDiscography{}, results[i].err
		}
		if len(results[i].albums) > 0 {
			sections = append(sections, ArtistSection{
				ID:     artistViewSectionID(v),
				View:   v,
				Albums: results[i].albums,
			})
		}
	}
	if musicVideosErr != nil {
		// Treat missing/unavailable music-video relationships as empty so
		// discography reads never fail for artists without music videos.
		musicVideos = nil
	}
	return ArtistDiscography{
		Artist:      mapArtist(raw),
		Sections:    sections,
		MusicVideos: musicVideos,
	}, nil
}

// ArtistMusicVideos fetches all catalog music videos for an artist via
// /v1/catalog/{storefront}/artists/{id}/music-videos, paginated with limit=100,
// deduplicated by ID and ordered newest-first. HTTP 404 is treated as empty.
func (c *Client) ArtistMusicVideos(ctx context.Context, storefront, id string) ([]Song, error) {
	params := c.catalogQuery(url.Values{
		"limit":   {"100"},
		"include": {"artists"},
	})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/artists/%s/music-videos", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	var first rawSongPage
	if err := c.get(ctx, endpoint, params, &first); err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	rawSongs, err := c.allTrackPages(ctx, first, false)
	if err != nil {
		return nil, err
	}
	videos := make([]Song, 0, len(rawSongs))
	seen := make(map[string]struct{}, len(rawSongs))
	for _, raw := range rawSongs {
		if raw.ID == "" {
			continue
		}
		if _, dup := seen[raw.ID]; dup {
			continue
		}
		seen[raw.ID] = struct{}{}
		if raw.Type == "" {
			raw.Type = "music-videos"
		}
		s := mapSong(raw)
		if s.ArtistID == "" {
			s.ArtistID = id
		}
		videos = append(videos, s)
	}
	sort.SliceStable(videos, func(i, j int) bool {
		return videos[i].ReleaseDate > videos[j].ReleaseDate
	})
	return videos, nil
}

func dedupeMappedAlbums(rawAlbums []rawAlbum, releaseKind string, artist rawArtist) []Collection {
	albums := make([]Collection, 0, len(rawAlbums))
	seen := make(map[string]struct{}, len(rawAlbums))
	for _, rawAlbum := range rawAlbums {
		if rawAlbum.Type != "albums" && rawAlbum.Type != "" {
			continue
		}
		if _, exists := seen[rawAlbum.ID]; exists || rawAlbum.ID == "" {
			continue
		}
		seen[rawAlbum.ID] = struct{}{}
		col := mapAlbumSummary(rawAlbum)
		col.ReleaseKind = releaseKind
		if col.ArtistID == "" && releaseKind != "appears_on" && !rawAlbum.Attributes.IsCompilation &&
			strings.EqualFold(strings.TrimSpace(col.Artist), strings.TrimSpace(artist.Attributes.Name)) {
			col.ArtistID = artist.ID
			col.ArtistURL = firstNonEmpty(col.ArtistURL, artist.Attributes.URL)
		}
		albums = append(albums, col)
	}
	return albums
}

// Station fetches catalog metadata for a radio station.
func (c *Client) Station(ctx context.Context, storefront, id string) (StationInfo, error) {
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name       string     `json:"name"`
				Artwork    rawArtwork `json:"artwork"`
				IsLive     bool       `json:"isLive"`
				PlayParams struct {
					Format string `json:"format"`
				} `json:"playParams"`
			} `json:"attributes"`
		} `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/stations/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(id))
	if err := c.get(ctx, endpoint, c.catalogQuery(url.Values{}), &resp); err != nil {
		return StationInfo{}, err
	}
	if len(resp.Data) == 0 {
		return StationInfo{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/stations/%s", storefront, id)}
	}
	st := resp.Data[0]
	return StationInfo{
		ID:            st.ID,
		Name:          st.Attributes.Name,
		ArtworkURL:    st.Attributes.Artwork.URL,
		ArtworkColors: st.Attributes.Artwork.colors(),
		Format:        st.Attributes.PlayParams.Format,
		IsLive:        st.Attributes.IsLive,
	}, nil
}

// StationNextTracks fetches the next songs for a personalized or curated
// station via POST /v1/me/stations/next-tracks/{id}. Both catalog "songs" and
// personal "library-songs" items returned by Apple are mapped.
func (c *Client) StationNextTracks(ctx context.Context, id, mediaUserToken string, limit int) ([]Song, error) {
	if strings.TrimSpace(mediaUserToken) == "" {
		return nil, NonRetryableError("station next-tracks requires a media-user-token")
	}
	if limit <= 0 {
		limit = defaultStationNextLimit
	}
	params := c.catalogQuery(url.Values{
		"include[songs]": {"artists,albums"},
		"limit":          {strconv.Itoa(limit)},
	})
	if c.includeMusicVideos {
		params.Set("include[music-videos]", "artists,albums")
	}
	var out struct {
		Data []rawSong `json:"data"`
	}
	err := c.DoJSON(ctx, RequestOptions{
		Method:         http.MethodPost,
		PathOrURL:      "/v1/me/stations/next-tracks/" + url.PathEscape(id),
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &out)
	if err != nil {
		return nil, fmt.Errorf("station next-tracks: %w", err)
	}
	tracks := make([]Song, 0, len(out.Data))
	for _, raw := range out.Data {
		switch raw.Type {
		case "songs", "library-songs":
		case "music-videos", "library-music-videos":
			if !c.includeMusicVideos {
				continue
			}
		default:
			continue
		}
		tracks = append(tracks, mapSong(raw))
	}
	return tracks, nil
}

// MotionArtwork fetches an album's animated cover HLS master playlists and
// preview-frame color palettes via extend=editorialVideo.
func (c *Client) MotionArtwork(ctx context.Context, storefront, id string) (MotionArtwork, error) {
	return c.fetchResourceMotionArtwork(ctx, storefront, "albums", id)
}

// PlaylistMotionArtwork fetches a catalog playlist's animated cover HLS master
// playlists and preview-frame color palettes via extend=editorialVideo.
func (c *Client) PlaylistMotionArtwork(ctx context.Context, storefront, id string) (MotionArtwork, error) {
	return c.fetchResourceMotionArtwork(ctx, storefront, "playlists", id)
}

func (c *Client) fetchResourceMotionArtwork(ctx context.Context, storefront, resourceType, id string) (MotionArtwork, error) {
	var out struct {
		Data []struct {
			Attributes struct {
				EditorialVideo rawEditorialVideo `json:"editorialVideo"`
			} `json:"attributes"`
		} `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/%s/%s", c.apiBase, url.PathEscape(storefront), url.PathEscape(resourceType), url.PathEscape(id))
	params := c.catalogQuery(url.Values{"extend": {"editorialVideo"}})
	if err := c.get(ctx, endpoint, params, &out); err != nil {
		return MotionArtwork{}, fmt.Errorf("fetch motion artwork: %w", err)
	}
	if len(out.Data) == 0 {
		return MotionArtwork{}, &RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/%s/%s", storefront, resourceType, id)}
	}
	return out.Data[0].Attributes.EditorialVideo.toMotionArtwork(), nil
}

// MotionArtworkBatch resolves animated artwork in chunks for catalog items of
// kind ("song"/"songs", "album"/"albums", or "playlist"/"playlists").
//
// For songs (300 IDs/batch), Apple's song resource does not carry motion art
// directly, so MotionArtworkBatch includes each song's album and extracts the
// album's editorialVideo. Albums and playlists are batched at 100 IDs/batch.
// Non-catalog IDs (e.g. library IDs) and items without motion artwork are
// omitted from the returned map.
func (c *Client) MotionArtworkBatch(ctx context.Context, storefront, kind string, ids []string) (map[string]MotionArtwork, error) {
	var (
		resPath   string
		resType   string
		batchSize int
		baseQuery url.Values
		isSongs   bool
		isPl      bool
	)
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "song", "songs":
		resPath, resType, batchSize, isSongs = "songs", "songs", 300, true
		baseQuery = url.Values{
			"include":        {"albums"},
			"fields[songs]":  {"name"},
			"extend[albums]": {"editorialVideo"},
			"fields[albums]": {"editorialVideo"},
		}
	case "album", "albums":
		resPath, resType, batchSize = "albums", "albums", 100
		baseQuery = url.Values{
			"extend":         {"editorialVideo"},
			"fields[albums]": {"editorialVideo"},
		}
	case "playlist", "playlists":
		resPath, resType, batchSize, isPl = "playlists", "playlists", 100, true
		baseQuery = url.Values{
			"extend":            {"editorialVideo"},
			"fields[playlists]": {"editorialVideo"},
		}
	default:
		return map[string]MotionArtwork{}, nil
	}

	ask := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if isPl {
			if !strings.HasPrefix(id, "pl.") {
				continue
			}
		} else if !IsCatalogID(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ask = append(ask, id)
	}
	out := make(map[string]MotionArtwork)
	if len(ask) == 0 {
		return out, nil
	}

	for start := 0; start < len(ask); start += batchSize {
		chunk := ask[start:min(start+batchSize, len(ask))]
		q := c.catalogQuery(url.Values{
			"ids":               {strings.Join(chunk, ",")},
			"format[resources]": {"map"},
		})
		for k, vals := range baseQuery {
			q[k] = vals
		}
		var doc Document
		err := c.DoJSON(ctx, RequestOptions{
			Method:    http.MethodGet,
			PathOrURL: fmt.Sprintf("/v1/catalog/%s/%s", url.PathEscape(storefront), url.PathEscape(resPath)),
			Query:     q,
		}, &doc)
		if err != nil {
			if IsNotFound(err) {
				continue
			}
			return out, err
		}
		for _, ref := range doc.Data {
			r := doc.Resolve(ref)
			if r == nil || (r.Type != "" && r.Type != resType) {
				continue
			}
			target := r
			if isSongs {
				albums := r.Related("albums").Data
				if len(albums) == 0 {
					continue
				}
				target = doc.Resolve(albums[0])
				if target == nil {
					continue
				}
			}
			m := motionFromAttributes(target.Attrs())
			if !m.IsZero() {
				out[r.ID] = m
			}
		}
	}
	return out, nil
}

func motionFromAttributes(a *Attributes) MotionArtwork {
	if a == nil || len(a.EditorialVideo) == 0 {
		return MotionArtwork{}
	}
	pick := func(names ...string) *EditorialVideoClip {
		for _, n := range names {
			if clip := a.EditorialVideo[n]; clip != nil && clip.Video != "" {
				return clip
			}
		}
		return nil
	}
	var m MotionArtwork
	if sq := pick("motionDetailSquare", "motionSquareVideo1x1", "motionArtistSquare1x1"); sq != nil {
		m.Square = sq.Video
		m.SquareColors = sq.PreviewFrame.Colors()
	}
	if tall := pick("motionDetailTall", "motionTallVideo3x4"); tall != nil {
		m.Tall = tall.Video
		m.TallColors = tall.PreviewFrame.Colors()
	}
	return m
}

func pickMotionClip(clips ...rawMotionClip) rawMotionClip {
	for _, clip := range clips {
		if clip.Video != "" {
			return clip
		}
	}
	return rawMotionClip{}
}

// ErrRepeatedPage means a catalog listing looped before it could be completed.
// Discard the partial result, not legitimate duplicate entries in a playlist.
var ErrRepeatedPage = errors.New("ampapi: repeated catalog page")

func (c *Client) allTrackPages(ctx context.Context, first rawSongPage, extendAssetURLs bool) ([]rawSong, error) {
	tracks := append([]rawSong(nil), first.Data...)
	seen := make(map[string]struct{})
	for next := strings.TrimSpace(first.Next); next != ""; {
		nextURL, err := c.resolveTrackNextURL(next, extendAssetURLs)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[nextURL]; dup {
			return nil, ErrRepeatedPage
		}
		seen[nextURL] = struct{}{}
		var page rawSongPage
		if err := c.get(ctx, nextURL, nil, &page); err != nil {
			return nil, err
		}
		tracks = append(tracks, page.Data...)
		next = strings.TrimSpace(page.Next)
	}
	return tracks, nil
}

func (c *Client) resolveTrackNextURL(next string, extendAssetURLs bool) (string, error) {
	resolved, err := c.resolveNextURL(next)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(resolved)
	if err != nil {
		return resolved, nil
	}
	q := u.Query()
	ensureCSVQueryToken(q, "include", "artists")
	if extendAssetURLs {
		ensureCSVQueryToken(q, "extend", "extendedAssetUrls")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *Client) allAlbumPages(ctx context.Context, first rawAlbumPage, defaults url.Values) ([]rawAlbum, error) {
	albums := append([]rawAlbum(nil), first.Data...)
	seen := make(map[string]struct{})
	for next := strings.TrimSpace(first.Next); next != ""; {
		nextURL, err := c.resolveNextURL(next)
		if err != nil {
			return nil, err
		}
		if len(defaults) > 0 {
			nextURL = ContinueNextURL(nextURL, defaults)
		}
		if _, dup := seen[nextURL]; dup {
			return nil, ErrRepeatedPage
		}
		seen[nextURL] = struct{}{}
		var page rawAlbumPage
		if err := c.get(ctx, nextURL, nil, &page); err != nil {
			if len(defaults) > 0 && IsNotFound(err) {
				break
			}
			return nil, err
		}
		albums = append(albums, page.Data...)
		next = strings.TrimSpace(page.Next)
	}
	return albums, nil
}

func ensureCSVQueryToken(q url.Values, key, token string) {
	existing := strings.TrimSpace(q.Get(key))
	if existing == "" {
		q.Set(key, token)
		return
	}
	for _, part := range strings.Split(existing, ",") {
		if strings.TrimSpace(part) == token {
			return
		}
	}
	q.Set(key, existing+","+token)
}

func parseNextOffset(next string, fallback int) int {
	next = strings.TrimSpace(next)
	if next == "" {
		return 0
	}
	if u, err := url.Parse(next); err == nil {
		if n, err := strconv.Atoi(u.Query().Get("offset")); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func dedupeNonEmptyStrings(ids []string) []string {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

func (c *Client) resolveNextURL(next string) (string, error) {
	var raw string
	switch {
	case strings.HasPrefix(next, "http://") || strings.HasPrefix(next, "https://"):
		raw = next
	case strings.HasPrefix(next, "//"):
		return "", fmt.Errorf("%w: scheme-relative pagination URL %q", ErrDisallowedURL, next)
	case strings.HasPrefix(next, "/"):
		raw = c.apiBase + next
	default:
		raw = c.apiBase + "/" + next
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if err := validateAuthURL(u, c.allowedHosts, c.allowInsecureHTTP); err != nil {
		return "", err
	}
	return u.String(), nil
}

// ArtworkSizeOriginal requests Apple's source-size rendition (0x0ss) without
// resizing or cropping.
const ArtworkSizeOriginal = "original"

// maxArtistCompositeDim is the maximum output dimension Apple's server-side
// "ac" (artist composite) renderer draws cleanly without clipping the inner
// jacket layer at pixel 2000 or failing to upscale standard 1400px+ sources
// (1250px inner jacket at 62.5% width).
const maxArtistCompositeDim = 2000

// ClampArtworkSize constrains size when artworkURL is an Apple Music
// artist-composite template ({w}x{h}ac.*). Apple's server-side "ac" compositor
// clips its inner jacket layer at pixel 2000 and never upscales the 62.5%-wide
// inner jacket beyond its native source dimensions (srcW, srcH), pinning an
// undersized jacket to the top-left of the rounded frame. For all other
// artwork templates, size is returned unchanged.
func ClampArtworkSize(artworkURL, size string, srcW, srcH int) string {
	crop, _, _ := artworkTemplateCrop(artworkURL)
	if crop != "ac" {
		return size
	}
	maxDim := maxArtistCompositeDim
	if srcW > 0 && srcH > 0 {
		if srcMax := min(srcW, srcH) * 8 / 5; srcMax > 0 && srcMax < maxDim {
			maxDim = srcMax
		}
	}
	return clampArtworkDimensions(size, maxDim)
}

// FormatArtworkURL expands Apple Music artwork URL templates ({w}x{h}, {w}, {h},
// {f}, {c}, {q}) and rewrites two-letter crop suffixes (such as bb.jpg, cc.jpg,
// ac.jpg) for the requested format, optional JPEG quality suffix (e.g.
// "jpg-100"), and size (including "original"/"0x0"/"0x0ss" for Apple's
// source-size 0x0ss rendition). Artist-composite ("ac") templates preserve the
// "ac" crop and are clamped to maxArtistCompositeDim so Apple's CDN never
// clips the inner jacket.
func FormatArtworkURL(artworkURL, format, size string) string {
	if artworkURL == "" {
		return ""
	}
	ext, quality := parseArtworkFormat(format)
	path, tail := splitURLQueryFragment(artworkURL)
	tplCrop, cropOffset, hasLiteralExt := artworkTemplateCrop(path)
	isArtistComposite := tplCrop == "ac"

	crop := "bb"
	if tplCrop != "" {
		crop = tplCrop
	}
	var dims, w, h string
	if isArtistComposite {
		s := strings.TrimSpace(size)
		if s == "" {
			s = "600x600"
		}
		clamped := clampArtworkDimensions(s, maxArtistCompositeDim)
		w, h = splitArtworkDims(clamped)
		dims = w + "x" + h
	} else if isOriginalArtworkSize(size) {
		crop = "ss"
		dims, w, h = "0x0", "0", "0"
	} else {
		s := strings.TrimSpace(size)
		if s == "" {
			s = "600x600"
		}
		w, h = splitArtworkDims(s)
		dims = w + "x" + h
	}

	u := path
	if hasLiteralExt {
		suffix := crop
		if quality != "" {
			suffix += "-" + quality
		}
		suffix += "." + ext
		u = u[:cropOffset] + suffix
	} else if tplCrop != "" && crop != tplCrop {
		u = u[:cropOffset] + crop + u[cropOffset+len(tplCrop):]
	}
	u = strings.ReplaceAll(u, "{w}x{h}", dims)
	u = strings.ReplaceAll(u, "{w}", w)
	u = strings.ReplaceAll(u, "{h}", h)
	u = strings.ReplaceAll(u, "{c}", crop)
	if quality != "" {
		if strings.Contains(u, "{q}") {
			u = strings.ReplaceAll(u, "{q}", quality)
		} else if strings.Contains(u, ".{f}") {
			u = strings.ReplaceAll(u, ".{f}", "-"+quality+".{f}")
		}
	} else {
		u = strings.ReplaceAll(u, "-{q}", "")
		u = strings.ReplaceAll(u, "{q}", "80")
	}
	u = strings.ReplaceAll(u, "{f}", ext)
	return u + tail
}

func splitURLQueryFragment(u string) (path, tail string) {
	if idx := strings.IndexAny(u, "?#"); idx >= 0 {
		return u[:idx], u[idx:]
	}
	return u, ""
}

// artworkTemplateCrop recognizes a standard Apple Music two-letter lowercase
// crop code immediately following "{w}x{h}" in the last path segment (e.g.
// "{w}x{h}bb.jpg", "{w}x{h}ac.jpg", "{w}x{h}cc.jpg", "{w}x{h}ac.{f}").
func artworkTemplateCrop(rawURL string) (crop string, cropOffset int, hasLiteralExt bool) {
	path, _ := splitURLQueryFragment(rawURL)
	slash := strings.LastIndexByte(path, '/')
	baseStart := slash + 1
	base := path[baseStart:]
	const dimToken = "{w}x{h}"
	if !strings.HasPrefix(base, dimToken) {
		return "", 0, false
	}
	afterDims := base[len(dimToken):]
	if len(afterDims) < 3 {
		return "", 0, false
	}
	c0, c1 := afterDims[0], afterDims[1]
	if c0 < 'a' || c0 > 'z' || c1 < 'a' || c1 > 'z' {
		return "", 0, false
	}
	crop = afterDims[:2]
	rest := afterDims[2:]
	cropOffset = baseStart + len(dimToken)
	switch strings.ToLower(rest) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return crop, cropOffset, true
	case ".{f}", "-{q}.{f}":
		return crop, cropOffset, false
	default:
		return "", 0, false
	}
}

func splitArtworkDims(size string) (w, h string) {
	s := strings.TrimSpace(size)
	for _, sep := range []string{"x", "X", "×", "*"} {
		if wStr, hStr, ok := strings.Cut(s, sep); ok {
			return strings.TrimSpace(wStr), strings.TrimSpace(hStr)
		}
	}
	return s, s
}

func parseArtworkDims(size string) (int, int, bool) {
	s := strings.TrimSpace(size)
	if s == "" || isOriginalArtworkSize(s) {
		return 0, 0, false
	}
	wStr, hStr := splitArtworkDims(s)
	w, errW := strconv.Atoi(wStr)
	h, errH := strconv.Atoi(hStr)
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func clampArtworkDimensions(size string, maxDim int) string {
	if maxDim <= 0 {
		return size
	}
	s := strings.TrimSpace(size)
	if s == "" || isOriginalArtworkSize(s) {
		return fmt.Sprintf("%dx%d", maxDim, maxDim)
	}
	w, h, ok := parseArtworkDims(s)
	if !ok {
		return size
	}
	if w <= maxDim && h <= maxDim {
		return fmt.Sprintf("%dx%d", w, h)
	}
	if w >= h {
		return fmt.Sprintf("%dx%d", maxDim, max(1, h*maxDim/w))
	}
	return fmt.Sprintf("%dx%d", max(1, w*maxDim/h), maxDim)
}

func parseArtworkFormat(format string) (ext, quality string) {
	f := strings.ToLower(strings.TrimSpace(format))
	if f == "" {
		return "jpg", ""
	}
	if base, q, ok := strings.Cut(f, "-"); ok && base != "" && isValidArtworkQuality(q) {
		if base == "png" {
			return base, ""
		}
		return base, q
	}
	return f, ""
}

func isValidArtworkQuality(q string) bool {
	if len(q) == 0 || len(q) > 3 {
		return false
	}
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] < '0' || q[i] > '9' {
			return false
		}
		n = n*10 + int(q[i]-'0')
	}
	return n >= 1 && n <= 100
}

func isOriginalArtworkSize(size string) bool {
	switch strings.ToLower(strings.TrimSpace(size)) {
	case ArtworkSizeOriginal, "0x0", "0x0ss":
		return true
	default:
		return false
	}
}

// FetchCover downloads the first responsive cover image from artworkURLs,
// trying size first and then standard fallback resolutions.
func (c *Client) FetchCover(ctx context.Context, artworkURLs []string, format, size string) ([]byte, error) {
	if format == "" {
		format = "jpg"
	}
	var lastErr error
	for _, artworkURL := range artworkURLs {
		if artworkURL == "" {
			continue
		}
		seen := make(map[string]struct{}, 6)
		for _, coverSize := range coverSizeFallbacks(size) {
			u := FormatArtworkURL(artworkURL, format, coverSize)
			if _, dup := seen[u]; dup {
				continue
			}
			seen[u] = struct{}{}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				lastErr = err
				continue
			}
			req.Header.Set("User-Agent", defaultUserAgent)
			req.Header.Set("Referer", "https://music.apple.com/")
			resp, err := c.doAppleRequest(ctx, req, false)
			if err != nil {
				lastErr = err
				continue
			}
			data, readErr := func() ([]byte, error) {
				defer resp.Body.Close()
				if resp.StatusCode >= 300 {
					return nil, fmt.Errorf("cover request failed: %s", resp.Status)
				}
				return ReadLimited(resp.Body, maxArtworkBytes)
			}()
			if readErr == nil && len(data) > 0 {
				return data, nil
			}
			lastErr = readErr
		}
	}
	if lastErr == nil {
		return nil, fmt.Errorf("ampapi: no artwork url available")
	}
	return nil, lastErr
}

func coverSizeFallbacks(preferred string) []string {
	defaults := []string{"5000x5000", "3000x3000", "1400x1400", "600x600", "300x300"}
	p := strings.TrimSpace(preferred)
	if p == "" {
		return defaults
	}
	out := []string{p}
	pw, ph, hasPreferred := parseArtworkDims(p)
	for _, s := range defaults {
		if s == p {
			continue
		}
		if hasPreferred {
			if dw, dh, ok := parseArtworkDims(s); ok && (dw > pw || dh > ph) {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}
