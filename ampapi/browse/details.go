package browse

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// Popularity thresholds matching Apple Music's album popular-track star badge.
const (
	popularMinThreshold = 0.7
	popularNearMost     = 0.85
)

type viewSpec struct {
	name  string
	style ShelfStyle
}

// The 7 catalog album shelves in Apple Music web player order.
var albumViewSpecs = []viewSpec{
	{"more-by-artist", ShelfSquare},
	{"other-versions", ShelfSquare},
	{"appears-on", ShelfSquare},
	{"related-videos", ShelfBrick},
	{"you-might-also-like", ShelfSquare},
	{"audio-extras", ShelfSquare},
	{"video-extras", ShelfBrick},
}

var labelViewSpecs = []viewSpec{
	{"top-releases", ShelfSquare},
	{"latest-releases", ShelfSquare},
}

// The 12 artist canvas shelf display.style mappings (empty string suppresses
// non-playable chrome like concerts and detail headers).
var artistCanvasStyles = map[string]ShelfStyle{
	"artist-featured-content":                  ShelfFeatured,
	"artist-featured-track-lockup":             ShelfTracks,
	"square-lockup":                            ShelfSquare,
	"square-lockup-medium":                     ShelfSquare,
	"square-lockup-large":                      ShelfSquare,
	"adaptive-horizontal-square-lockup-medium": ShelfSquare,
	"brick-lockup":                             ShelfBrick,
	"brick-lockup-large":                       ShelfBrick,
	"circle-lockup":                            ShelfCircle,
	"horizontal-lockup":                        ShelfSquare,
	"calendar-event-lockup":                    "",
	"artist-detail-header":                     "",
}

// The 12 artist canvas ".marker.<Name>" to catalog view mappings.
var artistMarkerViews = map[string]string{
	"TopSongs":          "top-songs",
	"Albums":            "full-albums",
	"ArtistSingles":     "singles",
	"LiveAlbums":        "live-albums",
	"CompilationAlbums": "compilation-albums",
	"AppearsOn":         "appears-on-albums",
	"Essentials":        "featured-albums",
	"ArtistPlaylists":   "playlists",
	"MusicVideos":       "top-music-videos",
	"SimilarArtists":    "similar-artists",
	"MoreToHear":        "more-to-hear",
	"MoreToSee":         "more-to-see",
}

// DetailOptions configures RichAlbum, RichArtist, RecordLabel, RichPlaylist,
// ArtistView, and ResourceView.
type DetailOptions struct {
	Language       string
	MediaUserToken string
}

// RichAlbumPage holds a catalog or library album's rich metadata, tracks (with
// Popular badges computed from meta[albums:tracks]=popularity), record label,
// and up to 7 related shelves.
type RichAlbumPage struct {
	Album           Item
	RecordLabel     string
	RecordLabelID   string
	Copyright       string
	ReleaseDate     string
	Genre           string
	Notes           string
	Tagline         string
	TrackCount      int
	IsSingle        bool
	AudioTraits     []string
	CompleteAlbumID string
	Tracks          []Item
	Sections        []Section
}

// RichArtistPage holds an artist's full biography, artwork/video header, top
// songs, albums, and canvas shelves with See All targets.
type RichArtistPage struct {
	Artist       Item
	Bio          string
	BornOrFormed string
	Origin       string
	IsGroup      bool
	TopSongs     []Item
	Albums       []Item
	Sections     []Section
}

// RichPlaylistPage holds a catalog or library playlist's metadata, curator,
// tracks, and related shelves (featured-artists, more-by-curator).
type RichPlaylistPage struct {
	Playlist    Item
	CuratorName string
	CuratorID   string
	Description string
	TrackCount  int
	VersionHash string
	CanEdit     bool
	Tracks      []Item
	Sections    []Section
}

func albumDetailParams(lang string, withUserLibrary bool) url.Values {
	views := make([]string, 0, len(albumViewSpecs))
	for _, v := range albumViewSpecs {
		views = append(views, v.name)
	}
	q := mappedBaseQuery(lang)
	q.Set("extend", "editorialArtwork,editorialVideo,extendedAssetUrls")
	q.Set("art[url]", "f")
	q.Set("include", "tracks,artists,record-labels")
	q.Set("meta[albums:tracks]", "popularity")
	q.Set("include[songs]", "artists,composers")
	q.Set("include[music-videos]", "artists")
	q.Set("fields[artists]", "name,url")
	q.Set("fields[record-labels]", "name,url")
	q.Set("views", strings.Join(views, ","))
	if withUserLibrary {
		q.Set("extend[songs]", "extendedAssetUrls,inLibrary")
	} else {
		q.Set("extend[songs]", "extendedAssetUrls")
	}
	return q
}

// RichAlbum fetches a rich album detail page for either a catalog album ID or
// a library album ID ("l.*").
//
// For catalog albums: fetches all 7 albumViews, track popularity metadata
// (marking hits with Popular=true when popularity >= 0.7 && >= most*0.85), and
// localized record-labels.
//
// For library albums ("l.*"): fetches /v1/me/library/albums/{id} and all pages
// of its tracks. When relationships.catalog is absent, falls back to looking up
// the first catalog song's album relationship to enrich metadata, record label,
// related shelves, and CompleteAlbumID.
func (c *Client) RichAlbum(ctx context.Context, storefront, id string, opts DetailOptions) (*RichAlbumPage, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: album ID is required")
	}
	if strings.HasPrefix(id, "l.") {
		return c.richLibraryAlbum(ctx, sf, id, opts)
	}
	return c.richCatalogAlbum(ctx, sf, id, opts)
}

func (c *Client) richCatalogAlbum(ctx context.Context, sf, id string, opts DetailOptions) (*RichAlbumPage, error) {
	lang := c.resolveLang(opts.Language)
	mut := strings.TrimSpace(opts.MediaUserToken)
	path := fmt.Sprintf("/v1/catalog/%s/albums/%s", sf, url.PathEscape(id))

	var (
		wg     sync.WaitGroup
		doc    ampapi.Document
		docErr error
		inLib  bool
		inFav  bool
	)
	if mut != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var pdoc ampapi.Document
			if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:    http.MethodGet,
				PathOrURL: path,
				Query: url.Values{
					"relate":         {"library"},
					"fields[albums]": {"inFavorites,inLibrary"},
				},
				MediaUserToken: mut,
			}, &pdoc); err == nil && len(pdoc.Data) > 0 && pdoc.Data[0] != nil {
				r := pdoc.Resolve(pdoc.Data[0])
				if r == nil {
					r = pdoc.Data[0]
				}
				inFav = r.Attrs().InFavorites
				inLib = r.Attrs().InLibrary || len(r.Related("library").Data) > 0
			}
		}()
	}

	docErr = c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  albumDetailParams(lang, mut != ""),
		MediaUserToken:         mut,
		AllowAnonymousFallback: mut != "",
	}, &doc)
	wg.Wait()
	if docErr != nil {
		return nil, docErr
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	albumRes := doc.Resolve(doc.Data[0])
	if albumRes == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}

	return c.buildRichCatalogAlbum(&doc, albumRes, inLib, inFav), nil
}

func (c *Client) buildRichCatalogAlbum(doc *ampapi.Document, albumRes *ampapi.Resource, inLib, inFav bool) *RichAlbumPage {
	a := albumRes.Attrs()
	albumItem, _ := mapItem(doc, albumRes)
	if inLib {
		albumItem.InLibrary = true
	}
	if inFav {
		albumItem.InFavorites = true
	}

	trackRefs := albumRes.Related("tracks").Data
	tracks := make([]Item, 0, len(trackRefs))
	for _, ref := range trackRefs {
		if it, ok := mapItem(doc, ref); ok && it.Kind == ItemSong {
			tracks = append(tracks, it)
		}
	}
	markPopularTracks(trackRefs, tracks)

	written := a.EditorialNotes
	if written == nil {
		written = a.PlainEditorialNotes
	}
	labelName := a.RecordLabel
	labelID := ""
	if labels := doc.All(albumRes.Related("record-labels").Data); len(labels) > 0 {
		labelName = firstNonEmpty(labels[0].Attrs().Name, labelName)
		labelID = labels[0].ID
	}
	return &RichAlbumPage{
		Album:         albumItem,
		RecordLabel:   labelName,
		RecordLabelID: labelID,
		Copyright:     a.Copyright,
		ReleaseDate:   a.ReleaseDate,
		Genre:         ampapi.PrimaryGenre(a.GenreNames),
		Notes:         ampapi.StripHTML(written.Long()),
		Tagline:       a.EditorialNotes.Tag(),
		TrackCount:    a.TrackCount,
		IsSingle:      a.IsSingle,
		AudioTraits:   a.AudioTraits,
		Tracks:        tracks,
		Sections:      buildViewSections(doc, "albums", albumRes, albumViewSpecs),
	}
}

func (c *Client) richLibraryAlbum(ctx context.Context, sf, id string, opts DetailOptions) (*RichAlbumPage, error) {
	mut := strings.TrimSpace(opts.MediaUserToken)
	if mut == "" {
		return nil, ampapi.NonRetryableError("browse: library album requires a media-user-token")
	}
	path := fmt.Sprintf("/v1/me/library/albums/%s", url.PathEscape(id))
	var libDoc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		Query:          url.Values{"include": {"catalog,tracks"}},
		MediaUserToken: mut,
	}, &libDoc); err != nil {
		return nil, err
	}
	if len(libDoc.Data) == 0 || libDoc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	libRes := libDoc.Resolve(libDoc.Data[0])
	if libRes == nil {
		libRes = libDoc.Data[0]
	}

	var (
		wg        sync.WaitGroup
		catDoc    *ampapi.Document
		catRes    *ampapi.Resource
		allTracks []*ampapi.Resource
		tracksErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		catDoc, catRes = c.resolveLibraryAlbumCatalog(ctx, sf, &libDoc, libRes, opts)
	}()
	allTracks, tracksErr = c.allPaginatedResources(ctx, path+"/tracks", url.Values{"limit": {"100"}}, mut, 1000)
	wg.Wait()
	if tracksErr != nil {
		return nil, tracksErr
	}

	tracks := make([]Item, 0, len(allTracks))
	hasUpload := false
	for _, tr := range allTracks {
		if it, ok := mapItem(&libDoc, tr); ok && it.Kind == ItemSong {
			hasUpload = hasUpload || it.Uploaded
			tracks = append(tracks, it)
		}
	}

	albumItem, _ := mapItem(&libDoc, libRes)
	albumItem.ID = id
	albumItem.InLibrary = true
	albumItem.Uploaded = hasUpload

	a := libRes.Attrs()
	page := &RichAlbumPage{
		Album:       albumItem,
		ReleaseDate: a.ReleaseDate,
		Genre:       ampapi.PrimaryGenre(a.GenreNames),
		TrackCount:  a.TrackCount,
		Tracks:      tracks,
	}

	if catRes != nil && catDoc != nil {
		whole := c.buildRichCatalogAlbum(catDoc, catRes, true, false)
		page.Album.CatalogID = catRes.ID
		page.Album.ImageURL = firstNonEmpty(page.Album.ImageURL, whole.Album.ImageURL)
		if page.Album.Colors.BgColor == "" {
			page.Album.Colors = whole.Album.Colors
		}
		page.Album.Explicit = page.Album.Explicit || whole.Album.Explicit
		page.Album.VideoURL = firstNonEmpty(page.Album.VideoURL, whole.Album.VideoURL)
		page.Album.URL = firstNonEmpty(page.Album.URL, whole.Album.URL)
		page.Album.ArtistID = firstNonEmpty(page.Album.ArtistID, whole.Album.ArtistID)
		page.RecordLabel = firstNonEmpty(page.RecordLabel, whole.RecordLabel)
		page.RecordLabelID = firstNonEmpty(page.RecordLabelID, whole.RecordLabelID)
		page.Copyright = firstNonEmpty(page.Copyright, whole.Copyright)
		page.ReleaseDate = firstNonEmpty(page.ReleaseDate, whole.ReleaseDate)
		page.Genre = firstNonEmpty(page.Genre, whole.Genre)
		page.Notes = firstNonEmpty(page.Notes, whole.Notes)
		page.Tagline = firstNonEmpty(page.Tagline, whole.Tagline)
		page.IsSingle = page.IsSingle || whole.IsSingle
		if len(page.AudioTraits) == 0 {
			page.AudioTraits = whole.AudioTraits
		}
		page.Sections = whole.Sections
		if whole.TrackCount > len(allTracks) {
			page.CompleteAlbumID = catRes.ID
		}
	}
	return page, nil
}

// resolveLibraryAlbumCatalog finds the catalog album corresponding to a library
// album. When relationships.catalog is omitted by Apple, it looks up the first
// catalog song's album relationship to recover the catalog album ID.
func (c *Client) resolveLibraryAlbumCatalog(ctx context.Context, sf string, libDoc *ampapi.Document, libRes *ampapi.Resource, opts DetailOptions) (*ampapi.Document, *ampapi.Resource) {
	catID := ""
	if cats := libRes.Related("catalog").Data; len(cats) > 0 && cats[0] != nil {
		catID = cats[0].ID
	}
	if !ampapi.IsCatalogID(catID) {
		for _, song := range libDoc.All(libRes.Related("tracks").Data) {
			sid := ampapi.ResolveSongID(song)
			if !ampapi.IsCatalogID(sid) {
				continue
			}
			var sdoc ampapi.Document
			err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:                 http.MethodGet,
				PathOrURL:              fmt.Sprintf("/v1/catalog/%s/songs/%s", sf, sid),
				Query:                  url.Values{"include": {"albums"}},
				MediaUserToken:         opts.MediaUserToken,
				AllowAnonymousFallback: opts.MediaUserToken != "",
			}, &sdoc)
			if err == nil && len(sdoc.Data) > 0 && sdoc.Data[0] != nil {
				catID = firstAlbumID(sdoc.Data[0])
			}
			break
		}
	}
	if !ampapi.IsCatalogID(catID) {
		return nil, nil
	}
	var cdoc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              fmt.Sprintf("/v1/catalog/%s/albums/%s", sf, catID),
		Query:                  albumDetailParams(c.resolveLang(opts.Language), false),
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &cdoc)
	if err != nil || len(cdoc.Data) == 0 || cdoc.Data[0] == nil {
		return nil, nil
	}
	r := cdoc.Resolve(cdoc.Data[0])
	if r == nil {
		return nil, nil
	}
	return &cdoc, r
}

func markPopularTracks(refs []*ampapi.Resource, tracks []Item) {
	most := 0.0
	pop := make(map[string]float64, len(refs))
	for _, r := range refs {
		if r != nil && r.Meta != nil {
			pop[r.ID] = r.Meta.Popularity
			if r.Meta.Popularity > most {
				most = r.Meta.Popularity
			}
		}
	}
	for i := range tracks {
		p := pop[tracks[i].ID]
		tracks[i].Popular = p >= popularMinThreshold && p >= most*popularNearMost
	}
}

func buildViewSections(doc *ampapi.Document, resourceType string, item *ampapi.Resource, specs []viewSpec) []Section {
	var out []Section
	for _, spec := range specs {
		v := item.View(spec.name)
		if v == nil {
			continue
		}
		items := mapItems(doc, v.Data)
		if len(items) == 0 {
			continue
		}
		style := spec.style
		if shelfStyle(items) == ShelfTracks {
			style = ShelfTracks
		}
		sec := Section{
			ID:    spec.name,
			Title: v.Title(),
			Style: style,
			Items: items,
			Next:  strings.TrimSpace(v.Next),
		}
		if sec.Next != "" {
			sec.MoreTarget = &StoreTarget{
				Kind:         TargetResourceView,
				ResourceType: resourceType,
				ID:           item.ID,
				View:         spec.name,
			}
		}
		out = append(out, sec)
	}
	return out
}

// MatchArtistByName selects the best artist from candidates matching name:
// exact case-sensitive match first (distinguishing e.g. "LiSA" from "LISA"),
// then case-insensitive match, then the first non-nil candidate.
func MatchArtistByName(resources []*ampapi.Resource, name string) *ampapi.Resource {
	var folded, first *ampapi.Resource
	for _, r := range resources {
		if r == nil {
			continue
		}
		if first == nil {
			first = r
		}
		got := r.Attrs().Name
		switch {
		case got == name:
			return r
		case folded == nil && strings.EqualFold(got, name):
			folded = r
		}
	}
	if folded != nil {
		return folded
	}
	return first
}

func artistDetailParams(lang string) url.Values {
	q := mappedBaseQuery(lang)
	q.Set("views", "canvas,top-songs")
	q.Set("extend", "artistBio,bornOrFormed,editorialArtwork,editorialVideo,extendedAssetUrls,hasBiographyContent,isGroup,keyColor,origin,plainEditorialNotes")
	q.Set("art[url]", "c,f")
	q.Set("include", "default-playable-content")
	q.Set("include[canvas-shelves]", "contents,children")
	q.Set("include[songs]", "albums")
	q.Set("extend[canvas-shelves-header]", "badge")
	q.Set("filter[canvas-shelves-collection:contents{type}]", "albums,apple-curators,artists,music-movies,music-videos,playlists,songs,stations,uploaded-videos")
	q.Set("limit[canvas-shelves-collection:contents]", "12")
	q.Set("limit[canvas-shelves-collection:contents{displayStyle}]", "artist-featured-track-lockup:24")
	q.Set("relate[canvas-shelves-collection]", "see-all")
	q.Set("omit[resource]", "autos")
	return q
}

// RichArtist fetches an artist's full canvas + top-songs page, mapping all 12
// canvasStyle layouts and all 12 .marker.* See All views.
func (c *Client) RichArtist(ctx context.Context, storefront, id string, opts DetailOptions) (*RichArtistPage, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: artist ID is required")
	}

	path := fmt.Sprintf("/v1/catalog/%s/artists/%s", sf, url.PathEscape(id))
	mut := strings.TrimSpace(opts.MediaUserToken)
	var (
		wg     sync.WaitGroup
		doc    ampapi.Document
		docErr error
		inFav  bool
	)
	if mut != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var pdoc ampapi.Document
			if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:    http.MethodGet,
				PathOrURL: path,
				Query: url.Values{
					"relate":          {"library"},
					"fields[artists]": {"inFavorites,inLibrary"},
				},
				MediaUserToken: mut,
			}, &pdoc); err == nil && len(pdoc.Data) > 0 && pdoc.Data[0] != nil {
				r := pdoc.Resolve(pdoc.Data[0])
				if r == nil {
					r = pdoc.Data[0]
				}
				inFav = r.Attrs().InFavorites
			}
		}()
	}

	docErr = c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  artistDetailParams(c.resolveLang(opts.Language)),
		MediaUserToken:         mut,
		AllowAnonymousFallback: mut != "",
	}, &doc)
	wg.Wait()
	if docErr != nil {
		return nil, docErr
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	artistRes := doc.Resolve(doc.Data[0])
	if artistRes == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}

	a := artistRes.Attrs()
	artistItem, _ := mapItem(&doc, artistRes)
	artistItem.InFavorites = inFav
	bio := ampapi.StripHTML(a.ArtistBio)
	if bio == "" {
		bio = ampapi.StripHTML(a.PlainEditorialNotes.Long())
	}

	page := &RichArtistPage{
		Artist:       artistItem,
		Bio:          bio,
		BornOrFormed: a.BornOrFormed,
		Origin:       a.Origin,
		IsGroup:      a.IsGroup,
	}

	var canvasTop []*ampapi.Resource
	if canvas := artistRes.View("canvas"); canvas != nil {
		page.Sections, canvasTop = parseArtistCanvas(&doc, id, canvas.Data)
	}
	var topRefs []*ampapi.Resource
	if tv := artistRes.View("top-songs"); tv != nil && len(tv.Data) > 0 {
		topRefs = doc.All(tv.Data)
	} else {
		topRefs = canvasTop
	}
	for _, r := range topRefs {
		if it, ok := mapItem(&doc, r); ok && it.Kind == ItemSong {
			page.TopSongs = append(page.TopSongs, it)
		}
	}
	for _, sec := range page.Sections {
		if sec.Style == ShelfFeatured {
			continue
		}
		for _, it := range sec.Items {
			if it.Kind == ItemAlbum {
				page.Albums = append(page.Albums, it)
			}
		}
	}
	return page, nil
}

func parseArtistCanvas(doc *ampapi.Document, artistID string, refs []*ampapi.Resource) ([]Section, []*ampapi.Resource) {
	var out []Section
	var top []*ampapi.Resource
	for _, shelf := range doc.All(refs) {
		a := shelf.Attrs()
		if shelf.Type == "canvas-shelves-group" || len(shelf.Related("children").Data) > 0 {
			secs, t := parseArtistCanvas(doc, artistID, shelf.Related("children").Data)
			out = append(out, secs...)
			if top == nil {
				top = t
			}
			continue
		}
		styleKey := ""
		if a.Display != nil {
			styleKey = a.Display.Style
		}
		layout, known := artistCanvasStyles[styleKey]
		if !known || layout == "" {
			continue
		}
		contents := shelf.Related("contents")
		if a.Kind == "TOP_SONGS" {
			top = doc.All(contents.Data)
		}
		items := mapItems(doc, contents.Data)
		if len(items) == 0 {
			continue
		}
		if layout == ShelfSquare && shelfStyle(items) == ShelfTracks {
			layout = ShelfTracks
		}
		sec := Section{
			ID:    shelf.ID,
			Title: string(a.Title),
			Style: layout,
			Items: items,
		}
		if view := artistMarkerView(shelf.ID); view != "" {
			sec.MoreTarget = &StoreTarget{Kind: TargetArtistView, ID: artistID, View: view}
		}
		out = append(out, sec)
	}
	return out, top
}

func artistMarkerView(shelfID string) string {
	_, marker, ok := strings.Cut(shelfID, ".marker.")
	if !ok {
		return ""
	}
	return artistMarkerViews[marker]
}

// ArtistView fetches one full shelf view of an artist (or its continuation page
// when next is non-empty), e.g. view="top-songs", "full-albums", "singles".
func (c *Client) ArtistView(ctx context.Context, storefront, artistID, view, next string, opts DetailOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	base := mappedBaseQuery(c.resolveLang(opts.Language))
	base.Set("include[songs]", "artists,composers")
	base.Set("include[albums]", "artists,composers")
	base.Set("include[music-videos]", "artists,composers")
	base.Set("extend[songs]", "extendedAssetUrls")
	base.Set("limit", "20")
	base.Set("with", "attributes")
	base.Set("art[url]", "f")

	targetURL := fmt.Sprintf("/v1/catalog/%s/artists/%s/view/%s", sf, url.PathEscape(artistID), url.PathEscape(view))
	var query url.Values
	if strings.TrimSpace(next) != "" {
		targetURL = ampapi.ContinueNextURL(next, base)
	} else {
		query = base
	}

	var resp struct {
		ampapi.Document
		Attributes *struct {
			Title string `json:"title"`
		} `json:"attributes"`
	}
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              targetURL,
		Query:                  query,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &resp)
	if err != nil {
		return nil, err
	}
	items := mapItems(&resp.Document, resp.Data)
	title := ""
	if resp.Attributes != nil {
		title = resp.Attributes.Title
	}
	nextCursor := strings.TrimSpace(resp.Next)
	return &Page{
		Title: title,
		Sections: []Section{{
			ID:    view,
			Title: title,
			Style: gridStyle(items),
			Items: items,
			Next:  nextCursor,
		}},
		Next: nextCursor,
	}, nil
}

// RecordLabel fetches a record label's page (/v1/catalog/{sf}/record-labels/{id})
// including bannerUber artwork and top-releases / latest-releases shelves.
func (c *Client) RecordLabel(ctx context.Context, storefront, id string, opts DetailOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: record label ID is required")
	}
	views := make([]string, 0, len(labelViewSpecs))
	for _, v := range labelViewSpecs {
		views = append(views, v.name)
	}
	params := mappedBaseQuery(c.resolveLang(opts.Language))
	params.Set("views", strings.Join(views, ","))
	params.Set("extend", "editorialArtwork")
	params.Set("art[url]", "f")

	path := fmt.Sprintf("/v1/catalog/%s/record-labels/%s", sf, url.PathEscape(id))
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  params,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &doc)
	if err != nil {
		return nil, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	res := doc.Resolve(doc.Data[0])
	if res == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	a := res.Attrs()
	page := &Page{
		Title:       a.Name,
		Description: ampapi.StripHTML(a.Description.Long()),
		Sections:    buildViewSections(&doc, "record-labels", res, labelViewSpecs),
	}
	if u, w := pickEditorialArt(a, "bannerUber"); u != "" {
		page.WideURL = u
		page.Colors = w.Colors()
	} else {
		page.ImageURL = artworkURL(a.Artwork)
		page.Colors = a.Artwork.Colors()
	}
	return page, nil
}

// ResourceView fetches a full view shelf for a catalog resource (such as
// albums or record-labels) or follows its next cursor URL.
func (c *Client) ResourceView(ctx context.Context, storefront, resourceType, id, view, next string, opts DetailOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	base := mappedBaseQuery(c.resolveLang(opts.Language))
	base.Set("art[url]", "f")
	base.Set("include[albums]", "artists")
	base.Set("include[songs]", "artists")
	base.Set("extend[songs]", "extendedAssetUrls")
	base.Set("fields[artists]", "name,url")

	if strings.TrimSpace(next) != "" {
		var doc ampapi.Document
		err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:                 http.MethodGet,
			PathOrURL:              ampapi.ContinueNextURL(next, base),
			MediaUserToken:         opts.MediaUserToken,
			AllowAnonymousFallback: opts.MediaUserToken != "",
		}, &doc)
		if err != nil {
			return nil, err
		}
		items := mapItems(&doc, doc.Data)
		nextCursor := strings.TrimSpace(doc.Next)
		return &Page{
			Sections: []Section{{
				ID:    view,
				Style: gridStyle(items),
				Items: items,
				Next:  nextCursor,
			}},
			Next: nextCursor,
		}, nil
	}

	base.Set("views", view)
	base.Set("limit[view."+view+"]", "30")
	path := fmt.Sprintf("/v1/catalog/%s/%s/%s", sf, url.PathEscape(resourceType), url.PathEscape(id))
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  base,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &doc)
	if err != nil {
		return nil, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	res := doc.Resolve(doc.Data[0])
	if res == nil || res.View(view) == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	v := res.View(view)
	items := mapItems(&doc, v.Data)
	nextCursor := strings.TrimSpace(v.Next)
	return &Page{
		Title: v.Title(),
		Sections: []Section{{
			ID:    view,
			Title: v.Title(),
			Style: gridStyle(items),
			Items: items,
			Next:  nextCursor,
		}},
		Next: nextCursor,
	}, nil
}

// RichPlaylist fetches a full playlist detail page for either a catalog
// playlist ("pl.*") or a personal library playlist ("p.*"), including tracks,
// curator info, and related shelves (featured-artists, more-by-curator).
func (c *Client) RichPlaylist(ctx context.Context, storefront, id string, opts DetailOptions) (*RichPlaylistPage, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: playlist ID is required")
	}
	if strings.HasPrefix(id, "p.") {
		return c.richLibraryPlaylist(ctx, id, opts)
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	return c.richCatalogPlaylist(ctx, sf, id, opts)
}

func (c *Client) richLibraryPlaylist(ctx context.Context, id string, opts DetailOptions) (*RichPlaylistPage, error) {
	mut := strings.TrimSpace(opts.MediaUserToken)
	if mut == "" {
		return nil, ampapi.NonRetryableError("browse: library playlist requires a media-user-token")
	}
	path := fmt.Sprintf("/v1/me/library/playlists/%s", url.PathEscape(id))
	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      path,
		MediaUserToken: mut,
	}, &doc); err != nil {
		return nil, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	res := doc.Resolve(doc.Data[0])
	if res == nil {
		res = doc.Data[0]
	}

	rawTracks, err := c.allPaginatedResources(ctx, path+"/tracks", url.Values{"limit": {"100"}}, mut, 5000)
	if err != nil && !ampapi.IsNotFound(err) {
		return nil, err
	}
	tracks := make([]Item, 0, len(rawTracks))
	for _, tr := range rawTracks {
		if it, ok := mapItem(&doc, tr); ok && it.Kind == ItemSong {
			tracks = append(tracks, it)
		}
	}
	a := res.Attrs()
	plItem, _ := mapItem(&doc, res)
	desc := ampapi.StripHTML(a.Description.Long())
	if desc == "" {
		desc = ampapi.StripHTML(a.EditorialNotes.Brief())
	}
	ver := ""
	if a.PlayParams != nil {
		ver = a.PlayParams.VersionHash
	}
	return &RichPlaylistPage{
		Playlist:    plItem,
		CuratorName: a.CuratorName,
		Description: desc,
		TrackCount:  len(tracks),
		VersionHash: ver,
		CanEdit:     a.CanEdit,
		Tracks:      tracks,
	}, nil
}

func (c *Client) richCatalogPlaylist(ctx context.Context, sf, id string, opts DetailOptions) (*RichPlaylistPage, error) {
	lang := c.resolveLang(opts.Language)
	mut := strings.TrimSpace(opts.MediaUserToken)
	params := mappedBaseQuery(lang)
	params.Set("extend", "editorialArtwork,editorialVideo,trackCount")
	params.Set("art[url]", "f")
	params.Set("include", "tracks,curator")
	params.Set("include[songs]", "artists")
	params.Set("include[music-videos]", "artists")
	params.Set("fields[artists]", "name,artwork,url")
	params.Set("fields[curators]", "name,url")
	params.Set("fields[apple-curators]", "name,url")
	params.Set("limit[tracks]", "300")
	params.Set("views", "featured-artists,more-by-curator")
	params.Set("limit[view.more-by-curator]", "15")
	params.Set("limit[view.featured-artists]", "15")
	params.Set("omit[resource]", "autos")
	if mut != "" {
		params.Set("extend[songs]", "extendedAssetUrls,inLibrary")
	} else {
		params.Set("extend[songs]", "extendedAssetUrls")
	}

	path := fmt.Sprintf("/v1/catalog/%s/playlists/%s", sf, url.PathEscape(id))
	var (
		wg     sync.WaitGroup
		doc    ampapi.Document
		docErr error
		inLib  bool
		inFav  bool
	)
	if mut != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var pdoc ampapi.Document
			if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:    http.MethodGet,
				PathOrURL: path,
				Query: url.Values{
					"relate":            {"library"},
					"fields[playlists]": {"inFavorites,inLibrary"},
				},
				MediaUserToken: mut,
			}, &pdoc); err == nil && len(pdoc.Data) > 0 && pdoc.Data[0] != nil {
				r := pdoc.Resolve(pdoc.Data[0])
				if r == nil {
					r = pdoc.Data[0]
				}
				inFav = r.Attrs().InFavorites
				inLib = r.Attrs().InLibrary || len(r.Related("library").Data) > 0
			}
		}()
	}

	docErr = c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  params,
		MediaUserToken:         mut,
		AllowAnonymousFallback: mut != "",
	}, &doc)
	wg.Wait()
	if docErr != nil {
		return nil, docErr
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	plRes := doc.Resolve(doc.Data[0])
	if plRes == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}

	tracksRel := plRes.Related("tracks")
	var rawTracks []*ampapi.Resource
	if strings.TrimSpace(tracksRel.Next) != "" {
		var err error
		rawTracks, err = c.allPaginatedResources(ctx, path+"/tracks", url.Values{"limit": {"300"}}, mut, 5000)
		if err != nil {
			return nil, err
		}
	} else {
		rawTracks = doc.All(tracksRel.Data)
	}

	tracks := make([]Item, 0, len(rawTracks))
	for _, tr := range rawTracks {
		if it, ok := mapItem(&doc, tr); ok && it.Kind == ItemSong {
			tracks = append(tracks, it)
		}
	}

	a := plRes.Attrs()
	plItem, _ := mapItem(&doc, plRes)
	plItem.InLibrary = inLib
	plItem.InFavorites = inFav

	curatorName := a.CuratorName
	curatorID := ""
	if curs := plRes.Related("curator").Data; len(curs) > 0 && curs[0] != nil {
		curatorID = curs[0].ID
		if cur := doc.Resolve(curs[0]); cur != nil && curatorName == "" {
			curatorName = cur.Attrs().Name
		}
	}
	desc := ampapi.StripHTML(a.Description.Long())
	if desc == "" {
		desc = ampapi.StripHTML(a.EditorialNotes.Brief())
	}
	ver := ""
	if a.PlayParams != nil {
		ver = a.PlayParams.VersionHash
	}

	playlistViews := []viewSpec{
		{"featured-artists", ShelfCircle},
		{"more-by-curator", ShelfSquare},
	}
	return &RichPlaylistPage{
		Playlist:    plItem,
		CuratorName: curatorName,
		CuratorID:   curatorID,
		Description: desc,
		TrackCount:  len(tracks),
		VersionHash: ver,
		Tracks:      tracks,
		Sections:    buildViewSections(&doc, "playlists", plRes, playlistViews),
	}, nil
}

func (c *Client) allPaginatedResources(ctx context.Context, path string, baseQuery url.Values, mut string, maxItems int) ([]*ampapi.Resource, error) {
	var out []*ampapi.Resource
	next := path
	seen := make(map[string]struct{})
	for next != "" && len(out) < maxItems {
		pageURL := ampapi.ContinueNextURL(next, baseQuery)
		if _, dup := seen[pageURL]; dup {
			return nil, ampapi.ErrRepeatedPage
		}
		seen[pageURL] = struct{}{}
		var doc ampapi.Document
		err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:                 http.MethodGet,
			PathOrURL:              pageURL,
			MediaUserToken:         mut,
			AllowAnonymousFallback: mut != "" && !strings.HasPrefix(next, "/v1/me"),
		}, &doc)
		if err != nil {
			return nil, err
		}
		for _, ref := range doc.Data {
			if r := doc.Resolve(ref); r != nil {
				out = append(out, r)
			} else if ref != nil {
				out = append(out, ref)
			}
		}
		next = strings.TrimSpace(doc.Next)
	}
	return out, nil
}
