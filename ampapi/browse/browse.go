// Package browse implements Apple Music's discovery, search, charts, Listen Now
// recommendations, editorial pages, store link routing, and rich detail views
// (albums, artists, record labels, playlists) on top of ampapi.Client.
package browse

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// Client accesses Apple Music browse, discovery, editorial, and rich detail
// endpoints via an ampapi.Client.
type Client struct {
	api *ampapi.Client
}

// New constructs a browse Client backed by api.
func New(api *ampapi.Client) *Client {
	return &Client{api: api}
}

func (c *Client) requireClient() error {
	if c == nil || c.api == nil {
		return errors.New("browse: nil ampapi client")
	}
	return nil
}

func (c *Client) resolveLang(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	return c.api.Language()
}

// ShelfStyle describes the visual presentation style of a browse section.
type ShelfStyle string

const (
	ShelfHero     ShelfStyle = "hero"
	ShelfPortrait ShelfStyle = "portrait"
	ShelfSquare   ShelfStyle = "square"
	ShelfGrid     ShelfStyle = "grid"
	ShelfCircle   ShelfStyle = "circle"
	ShelfBrick    ShelfStyle = "brick"
	ShelfTracks   ShelfStyle = "tracks"
	ShelfList     ShelfStyle = "list"
	ShelfLive     ShelfStyle = "live"
	ShelfLinks    ShelfStyle = "links"
	ShelfText     ShelfStyle = "text"
	ShelfFeatured ShelfStyle = "featured"
)

// ItemKind identifies the logical kind of a browse Item.
type ItemKind string

const (
	ItemSong     ItemKind = "song"
	ItemAlbum    ItemKind = "album"
	ItemPlaylist ItemKind = "playlist"
	ItemArtist   ItemKind = "artist"
	ItemVideo    ItemKind = "video"
	ItemStation  ItemKind = "station"
	ItemLink     ItemKind = "link"
	ItemCurator  ItemKind = "curator"
	ItemFolder   ItemKind = "folder"
)

// StoreTargetKind classifies an internal Apple Music store navigation target.
type StoreTargetKind string

const (
	TargetGrouping       StoreTargetKind = "grouping"
	TargetRoom           StoreTargetKind = "room"
	TargetMultiRoom      StoreTargetKind = "multiroom"
	TargetCharts         StoreTargetKind = "charts"
	TargetChart          StoreTargetKind = "chart"
	TargetCurator        StoreTargetKind = "curator"
	TargetArtistView     StoreTargetKind = "artist-view"
	TargetLabel          StoreTargetKind = "label"
	TargetResourceView   StoreTargetKind = "view"
	TargetRecommendation StoreTargetKind = "recommendation"
	TargetLibraryArtist  StoreTargetKind = "library-artist"
	TargetLibraryFolder  StoreTargetKind = "library-folder"
)

// StoreTarget represents a parsed internal Apple Music store link or See All target.
type StoreTarget struct {
	Kind         StoreTargetKind
	ID           string
	GenreID      string
	ResourceType string
	View         string
	Path         string
}

var storeRESTPathRe = regexp.MustCompile(`/(?:room|multi-room|curator|apple-curator|grouping)/(?:[^/?#]+/)?(\d+)`)

// ParseStoreLink parses Apple Music internal store links (viewGrouping,
// viewRoom, viewMultiRoom, viewTop, viewCurator, fallback fcId, and REST paths
// under /room/, /multi-room/, /grouping/, /curator/, /apple-curator/) into a
// structured StoreTarget.
func ParseStoreLink(rawURL string) (StoreTarget, bool) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return StoreTarget{}, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return StoreTarget{}, false
	}
	q := u.Query()
	switch path := u.Path; {
	case strings.HasSuffix(path, "/viewGrouping") && q.Get("id") != "":
		return StoreTarget{Kind: TargetGrouping, ID: q.Get("id")}, true
	case strings.HasSuffix(path, "/viewRoom") && q.Get("fcId") != "":
		return StoreTarget{Kind: TargetRoom, ID: q.Get("fcId")}, true
	case strings.HasSuffix(path, "/viewMultiRoom") && q.Get("fcId") != "":
		return StoreTarget{Kind: TargetMultiRoom, ID: q.Get("fcId")}, true
	case strings.HasSuffix(path, "/viewTop"):
		// genreId=34 is Apple's "All Music" umbrella genre.
		genre := strings.TrimSpace(q.Get("genreId"))
		if genre == "34" {
			genre = ""
		}
		return StoreTarget{Kind: TargetCharts, GenreID: genre}, true
	case strings.HasSuffix(path, "/viewCurator") && q.Get("id") != "":
		return StoreTarget{Kind: TargetCurator, ID: q.Get("id")}, true
	case q.Get("fcId") != "":
		return StoreTarget{Kind: TargetMultiRoom, ID: q.Get("fcId")}, true
	}
	if m := storeRESTPathRe.FindStringSubmatch(u.Path); m != nil {
		switch {
		case strings.Contains(u.Path, "/multi-room/"):
			return StoreTarget{Kind: TargetMultiRoom, ID: m[1]}, true
		case strings.Contains(u.Path, "/room/"):
			return StoreTarget{Kind: TargetRoom, ID: m[1]}, true
		case strings.Contains(u.Path, "/grouping/"):
			return StoreTarget{Kind: TargetGrouping, ID: m[1]}, true
		default:
			return StoreTarget{Kind: TargetCurator, ID: m[1]}, true
		}
	}
	return StoreTarget{}, false
}

// Item is a normalized browse card, track row, station, link, or editorial tile.
type Item struct {
	Kind         ItemKind
	ID           string
	CatalogID    string
	LibraryID    string // original library song ID even when ID is the catalog pairing
	RawType      string
	Title        string
	Subtitle     string
	Note         string
	Badge        string
	Artists      string
	ArtistID     string
	AlbumID      string
	AlbumName    string
	ImageURL     string
	WideURL      string
	TallURL      string
	VideoURL     string
	TallVideoURL string
	Colors       ampapi.ArtworkColors
	Explicit     bool
	URL          string
	Target       *StoreTarget
	Added        time.Time
	DurationMS   int64
	TrackNumber  int
	DiscNumber   int
	TrackCount   int
	ReleaseDate  string
	Genre        string
	AudioTraits  []string
	EnhancedHLS  string
	Popular      bool
	InLibrary    bool
	InFavorites  bool
	IsLive       bool
	Uploaded     bool

	ExtendedAssetURLsKnown bool // an extendedAssetUrls object was present
}

// Section represents one shelf or block on a browse or detail page.
type Section struct {
	ID         string
	Title      string
	Subtitle   string
	Kicker     string
	Style      ShelfStyle
	Items      []Item
	Seed       *Item
	MoreTarget *StoreTarget
	MoreURL    string
	Next       string
}

// Page represents a full browse, charts, Listen Now, editorial, or label page.
type Page struct {
	Title       string
	Subtitle    string
	Description string
	ImageURL    string
	WideURL     string
	Colors      ampapi.ArtworkColors
	Sections    []Section
	Next        string
	Total       int
}

// Artwork and motion preference orders matching Apple Music's web player.
var (
	heroArtKeys    = []string{"subscriptionHero", "superHeroWide", "storeFlowcase", "bannerUber", "epicStageWide", "centeredFullscreenBackground"}
	tallArtKeys    = []string{"superHeroTall", "staticDetailTall"}
	brickArtKeys   = []string{"subscriptionCover", "superHeroWide", "subscriptionHero", "storeFlowcase", "bannerUber"}
	squareMoveKeys = []string{"motionDetailSquare", "motionSquareVideo1x1", "motionArtistSquare1x1"}
	tallMoveKeys   = []string{"motionTallVideo3x4"}
	artistMoveKeys = []string{"motionArtistWide16x9", "motionArtistFullscreen16x9"}
	wideMoveKeys   = []string{"motionWideVideo21x9", "motionMediumVideo16x9", "motionArtistWide16x9", "motionArtistFullscreen16x9", "motionDetailTall"}
)

var albumURLIDRe = regexp.MustCompile(`/album/[^/]+/(\d+)`)

func pickEditorialArt(a *ampapi.Attributes, keys ...string) (string, *ampapi.Artwork) {
	if a == nil || len(a.EditorialArtwork) == 0 {
		return "", nil
	}
	for _, k := range keys {
		if w := a.EditorialArtwork[k]; w != nil && w.URL != "" {
			return w.URL, w
		}
	}
	return "", nil
}

func pickEditorialMotion(a *ampapi.Attributes, keys ...string) (videoURL, stillURL string) {
	if a == nil || len(a.EditorialVideo) == 0 {
		return "", ""
	}
	for _, k := range keys {
		if v := a.EditorialVideo[k]; v != nil && v.Video != "" {
			if v.PreviewFrame != nil {
				stillURL = v.PreviewFrame.URL
			}
			return v.Video, stillURL
		}
	}
	return "", ""
}

func tallMotion(a *ampapi.Attributes, still string) (string, string) {
	v, first := pickEditorialMotion(a, tallMoveKeys...)
	if still == "" {
		still = first
	}
	return v, still
}

func artworkURL(a *ampapi.Artwork) string {
	if a == nil {
		return ""
	}
	return a.URL
}

func firstArtistID(r *ampapi.Resource) string {
	if r == nil {
		return ""
	}
	if data := r.Related("artists").Data; len(data) > 0 && data[0] != nil {
		return data[0].ID
	}
	return ampapi.ArtistIDFromURL(r.Attrs().ArtistURL)
}

func firstAlbumID(r *ampapi.Resource) string {
	if r == nil {
		return ""
	}
	if data := r.Related("albums").Data; len(data) > 0 && data[0] != nil {
		return data[0].ID
	}
	if m := albumURLIDRe.FindStringSubmatch(r.Attrs().URL); m != nil {
		return m[1]
	}
	return ""
}

func mapItem(doc *ampapi.Document, raw *ampapi.Resource) (Item, bool) {
	if raw == nil {
		return Item{}, false
	}
	r := doc.Resolve(raw)
	if r == nil {
		if raw.Attributes == nil {
			return Item{}, false
		}
		r = raw
	}
	a := r.Attrs()
	it := Item{
		ID:          r.ID,
		RawType:     r.Type,
		Title:       a.Name,
		ImageURL:    artworkURL(a.Artwork),
		Colors:      a.Artwork.Colors(),
		Explicit:    a.ContentRating == "explicit",
		URL:         a.URL,
		DurationMS:  a.DurationInMillis,
		TrackNumber: a.TrackNumber,
		DiscNumber:  a.DiscNumber,
		TrackCount:  a.TrackCount,
		ReleaseDate: a.ReleaseDate,
		Genre:       ampapi.PrimaryGenre(a.GenreNames),
		AudioTraits: a.AudioTraits,
		InLibrary:   strings.HasPrefix(r.Type, "library-") || a.InLibrary,
		InFavorites: a.InFavorites,
	}
	if t, err := time.Parse(time.RFC3339, a.DateAdded); err == nil {
		it.Added = t
	}

	switch r.Type {
	case "albums", "library-albums":
		it.Kind = ItemAlbum
		it.Subtitle = a.ArtistName
		it.ArtistID = firstArtistID(r)
		if a.PlayParams != nil && a.PlayParams.CatalogID != "" {
			it.CatalogID = string(a.PlayParams.CatalogID)
			if r.Type == "albums" {
				it.ID = it.CatalogID
			}
		}
		if r.Type == "library-albums" {
			if cats := r.Related("catalog").Data; len(cats) > 0 && cats[0] != nil && ampapi.IsCatalogID(cats[0].ID) {
				it.CatalogID = cats[0].ID
			}
		}
		it.VideoURL, _ = pickEditorialMotion(a, squareMoveKeys...)
		it.TallVideoURL, it.TallURL = tallMotion(a, "")
	case "playlists", "library-playlists":
		it.Kind = ItemPlaylist
		it.Subtitle = a.CuratorName
		it.Artists = a.ArtistNames
		if a.PlayParams != nil {
			if a.PlayParams.CatalogID != "" {
				it.CatalogID = string(a.PlayParams.CatalogID)
			} else if a.PlayParams.GlobalID != "" {
				it.CatalogID = string(a.PlayParams.GlobalID)
			}
		}
		if r.Type == "library-playlists" && it.CatalogID == "" {
			if cats := r.Related("catalog").Data; len(cats) > 0 && cats[0] != nil && strings.HasPrefix(cats[0].ID, "pl.") {
				it.CatalogID = cats[0].ID
			}
		}
		it.VideoURL, _ = pickEditorialMotion(a, squareMoveKeys...)
		it.TallURL, _ = pickEditorialArt(a, tallArtKeys...)
		it.TallVideoURL, it.TallURL = tallMotion(a, it.TallURL)
	case "artists":
		it.Kind = ItemArtist
		if u, w := pickEditorialArt(a, "centeredFullscreenBackground"); u != "" {
			it.WideURL = u
			it.Colors = w.Colors()
		}
		var still string
		it.VideoURL, still = pickEditorialMotion(a, artistMoveKeys...)
		if it.VideoURL != "" && it.WideURL == "" {
			it.WideURL = still
		}
	case "library-artists":
		it.Kind = ItemArtist
		it.Target = &StoreTarget{Kind: TargetLibraryArtist, ID: r.ID}
		if cats := doc.All(r.Related("catalog").Data); len(cats) > 0 {
			it.CatalogID = cats[0].ID
			if it.ImageURL == "" {
				it.ImageURL = artworkURL(cats[0].Attrs().Artwork)
			}
		}
	case "songs", "library-songs":
		it.Kind = ItemSong
		if r.Type == "library-songs" {
			it.LibraryID = r.ID
		}
		it.ID = ampapi.ResolveSongID(r)
		if ampapi.IsCatalogID(it.ID) {
			it.CatalogID = it.ID
		}
		if a.ExtendedAssetURLs != nil {
			it.ExtendedAssetURLsKnown = true
			it.EnhancedHLS = a.ExtendedAssetURLs.EnhancedHLS
		}
		if r.Type == "library-songs" {
			if cats := doc.All(r.Related("catalog").Data); len(cats) > 0 {
				ca := cats[0].Attrs()
				if len(it.AudioTraits) == 0 && ca.AudioTraits != nil {
					it.AudioTraits = ca.AudioTraits
				}
				if it.EnhancedHLS == "" && ca.ExtendedAssetURLs != nil {
					it.ExtendedAssetURLsKnown = true
					it.EnhancedHLS = ca.ExtendedAssetURLs.EnhancedHLS
				}
			}
		}
		it.Subtitle = a.ArtistName
		it.AlbumName = a.AlbumName
		it.AlbumID = firstAlbumID(r)
		it.ArtistID = firstArtistID(r)
		it.Uploaded = ampapi.IsUploadedLibrarySong(r)
	case "music-videos", "library-music-videos":
		it.Kind = ItemVideo
		it.ID = ampapi.ResolveSongID(r)
		it.Subtitle = a.ArtistName
		it.AlbumName = a.AlbumName
		it.AlbumID = firstAlbumID(r)
		it.ArtistID = firstArtistID(r)
		it.WideURL = artworkURL(a.Artwork)
	case "stations":
		it.Kind = ItemStation
		it.IsLive = a.IsLive || a.Kind == "streaming"
		desc := ampapi.StripHTML(a.EditorialNotes.Brief())
		it.Subtitle = firstNonEmpty(a.EditorialNotes.Tag(), a.ShowHostName)
		if it.Subtitle == "" {
			if shows := doc.All(r.Related("radio-show").Data); len(shows) > 0 {
				it.Subtitle = shows[0].Attrs().Name
			}
		}
		if it.Subtitle == "" && it.IsLive {
			it.Subtitle = desc
		}
		if u, w := pickEditorialArt(a, "bannerUber", "subscriptionHero", "superHeroWide", "storeFlowcase", "backgroundStatic1x1"); u != "" {
			it.WideURL = u
			if it.Colors.BgColor == "" {
				it.Colors = w.Colors()
			}
		}
		it.TallURL, _ = pickEditorialArt(a, tallArtKeys...)
		it.TallVideoURL, it.TallURL = tallMotion(a, it.TallURL)
	case "apple-curators", "curators":
		it.Kind = ItemCurator
		it.Target = &StoreTarget{Kind: TargetCurator, ID: r.ID}
		it.Subtitle = a.ShowHostName
		it.WideURL, _ = pickEditorialArt(a, brickArtKeys...)
	case "editorial-items":
		it.Kind = ItemLink
		it.Title = firstNonEmpty(a.Name, a.EditorialNotes.NameOf())
		if a.Link != nil {
			it.URL = a.Link.URL
			if tgt, ok := ParseStoreLink(a.Link.URL); ok {
				it.Target = &tgt
			}
		}
		if it.Target == nil {
			if tgt, ok := ParseStoreLink(a.URL); ok {
				it.Target = &tgt
			}
		}
		var w *ampapi.Artwork
		it.WideURL, w = pickEditorialArt(a, brickArtKeys...)
		it.TallURL, _ = pickEditorialArt(a, tallArtKeys...)
		it.TallVideoURL, it.TallURL = tallMotion(a, it.TallURL)
		if w != nil {
			it.Colors = w.Colors()
			if it.ImageURL == "" {
				it.ImageURL = w.URL
			}
		}
	case "library-playlist-folders":
		it.Kind = ItemFolder
		it.Target = &StoreTarget{Kind: TargetLibraryFolder, ID: r.ID}
	default:
		return Item{}, false
	}

	if it.Note == "" && a.PlainEditorialNotes != nil {
		it.Note = ampapi.StripHTML(a.PlainEditorialNotes.Brief())
	}
	if raw.Meta != nil && raw.Meta.Reason != "" {
		it.Badge = string(raw.Meta.Reason)
	}
	return it, true
}

func mapItems(doc *ampapi.Document, refs []*ampapi.Resource) []Item {
	out := make([]Item, 0, len(refs))
	for _, ref := range refs {
		if it, ok := mapItem(doc, ref); ok {
			out = append(out, it)
		}
	}
	return out
}

func shelfStyle(items []Item) ShelfStyle {
	if len(items) == 0 {
		return ShelfSquare
	}
	counts := make(map[ItemKind]int)
	for _, it := range items {
		counts[it.Kind]++
	}
	switch len(items) {
	case counts[ItemSong]:
		return ShelfTracks
	case counts[ItemVideo], counts[ItemLink], counts[ItemCurator]:
		return ShelfBrick
	case counts[ItemArtist]:
		return ShelfCircle
	default:
		return ShelfSquare
	}
}

func gridStyle(items []Item) ShelfStyle {
	if shelfStyle(items) == ShelfTracks {
		return ShelfList
	}
	return ShelfGrid
}

func mappedBaseQuery(lang string) url.Values {
	q := url.Values{
		"platform":          {"web"},
		"format[resources]": {"map"},
	}
	if lang != "" {
		q.Set("l", lang)
	}
	return q
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
