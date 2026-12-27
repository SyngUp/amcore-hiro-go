package ampapi

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// FlexString decodes an identifier that Apple returns as a JSON string in some
// endpoints and as a JSON number (or null) in others.
type FlexString string

func (f *FlexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = FlexString(s)
		return nil
	}
	*f = FlexString(b)
	return nil
}

// DisplayText decodes a title that Apple returns either as a plain JSON string
// or as {"stringForDisplay":"..."}.
type DisplayText string

func (t *DisplayText) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*t = ""
		return nil
	}
	if b[0] == '{' {
		var o struct {
			StringForDisplay string `json:"stringForDisplay"`
		}
		if err := json.Unmarshal(b, &o); err != nil {
			return err
		}
		*t = DisplayText(o.StringForDisplay)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	*t = DisplayText(s)
	return nil
}

// EditorialNotes decodes editorial notes or descriptions that Apple returns
// either as a JSON object ({short, standard, name, tagline}) or as a plain string.
type EditorialNotes struct {
	Short    string `json:"short"`
	Standard string `json:"standard"`
	Name     string `json:"name"`
	Tagline  string `json:"tagline"`
}

func (n *EditorialNotes) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	if b[0] == '"' {
		return json.Unmarshal(b, &n.Standard)
	}
	type plain EditorialNotes
	return json.Unmarshal(b, (*plain)(n))
}

// Long returns Standard when non-empty, else Short.
func (n *EditorialNotes) Long() string {
	if n == nil {
		return ""
	}
	return firstNonEmpty(n.Standard, n.Short)
}

// Brief returns Short when non-empty, else Standard.
func (n *EditorialNotes) Brief() string {
	if n == nil {
		return ""
	}
	return firstNonEmpty(n.Short, n.Standard)
}

// Tag returns Tagline (or "" when nil).
func (n *EditorialNotes) Tag() string {
	if n == nil {
		return ""
	}
	return n.Tagline
}

// NameOf returns Name (or "" when nil).
func (n *EditorialNotes) NameOf() string {
	if n == nil {
		return ""
	}
	return n.Name
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// StripHTML converts Apple's editorial HTML snippets to plain text by turning
// <br> tags into newlines, stripping remaining tags, and unescaping entities.
func StripHTML(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

// Artwork describes an Apple Music image template and optional color palette.
type Artwork struct {
	URL        string `json:"url,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	BgColor    string `json:"bgColor,omitempty"`
	TextColor1 string `json:"textColor1,omitempty"`
	TextColor2 string `json:"textColor2,omitempty"`
	TextColor3 string `json:"textColor3,omitempty"`
	TextColor4 string `json:"textColor4,omitempty"`
}

// Colors lifts the artwork's palette into an ArtworkColors value.
func (a *Artwork) Colors() ArtworkColors {
	if a == nil {
		return ArtworkColors{}
	}
	return ArtworkColors{
		BgColor:    a.BgColor,
		TextColor1: a.TextColor1,
		TextColor2: a.TextColor2,
		TextColor3: a.TextColor3,
		TextColor4: a.TextColor4,
	}
}

// PlayParams holds playback identity fields on catalog and library resources.
type PlayParams struct {
	ID          string     `json:"id,omitempty"`
	Kind        string     `json:"kind,omitempty"`
	CatalogID   FlexString `json:"catalogId,omitempty"`
	ReportingID string     `json:"reportingId,omitempty"`
	GlobalID    FlexString `json:"globalId,omitempty"`
	VersionHash string     `json:"versionHash,omitempty"`
	Format      string     `json:"format,omitempty"`
	Reporting   *bool      `json:"reporting,omitempty"`
}

// EditorialVideoClip holds one animated artwork HLS video and its preview frame.
type EditorialVideoClip struct {
	Video        string   `json:"video"`
	PreviewFrame *Artwork `json:"previewFrame"`
}

// Preview holds a 30-second audio or video preview URL on a catalog resource.
type Preview struct {
	URL string `json:"url,omitempty"`
}

// Link represents a labeled link on editorial elements.
type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Uber holds the header art and color palette for multiroom features.
type Uber struct {
	MasterArt        *Artwork `json:"masterArt"`
	BackgroundColor  string   `json:"backgroundColor"`
	PrimaryTextColor string   `json:"primaryTextColor"`
	TitleTextColor   string   `json:"titleTextColor"`
}

// DisplayHint describes how a recommendation or artist canvas shelf displays.
type DisplayHint struct {
	Kind  string `json:"kind"`
	Style string `json:"style"`
}

// LibraryPinMeta identifies a pinned item's ordering UUID.
type LibraryPinMeta struct {
	PositionUUID string `json:"positionUUID"`
}

// SearchSnippet is a single search match highlight returned on a search hit's
// meta (for example, a matched lyric line when with=lyricHighlights,lyrics is
// requested).
type SearchSnippet struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// ResourceMeta holds per-pointer metadata such as track popularity,
// recommendation reason, library pin position, or search match snippets.
type ResourceMeta struct {
	Popularity float64         `json:"popularity"`
	Reason     DisplayText     `json:"reason"`
	LibraryPin *LibraryPinMeta `json:"libraryPin"`
	Snippets   []SearchSnippet `json:"snippets,omitempty"`
}

// LyricSnippet returns the first non-empty lyric match highlight in plain text
// (with any HTML <mark> tags stripped), or "" when absent.
func (m *ResourceMeta) LyricSnippet() string {
	if m == nil {
		return ""
	}
	for _, s := range m.Snippets {
		if !strings.EqualFold(strings.TrimSpace(s.Kind), "lyric") {
			continue
		}
		if clean := strings.Join(strings.Fields(StripHTML(s.Text)), " "); clean != "" {
			return clean
		}
	}
	return ""
}

// Ref is a lightweight JSON:API resource identifier pointing into Document.Resources.
type Ref struct {
	ID   string        `json:"id"`
	Type string        `json:"type"`
	Href string        `json:"href,omitempty"`
	Meta *ResourceMeta `json:"meta,omitempty"`
}

// Attributes is the unified attribute model across Apple Music catalog,
// library, editorial, recommendation, and storefront JSON:API resources.
type Attributes struct {
	Name                string          `json:"name"`
	Handle              string          `json:"handle"`
	ArtistName          string          `json:"artistName"`
	ArtistURL           string          `json:"artistUrl"`
	AlbumName           string          `json:"albumName"`
	AlbumArtistName     string          `json:"albumArtistName"`
	Artwork             *Artwork        `json:"artwork"`
	AvatarArtwork       *Artwork        `json:"avatarArtwork"`
	DurationInMillis    int64           `json:"durationInMillis"`
	URL                 string          `json:"url"`
	PlayParams          *PlayParams     `json:"playParams"`
	ReleaseDate         string          `json:"releaseDate"`
	DateAdded           string          `json:"dateAdded"`
	Description         *EditorialNotes `json:"description"`
	EditorialNotes      *EditorialNotes `json:"editorialNotes"`
	PlainEditorialNotes *EditorialNotes `json:"plainEditorialNotes"`
	CuratorName         string          `json:"curatorName"`
	PlaylistType        string          `json:"playlistType,omitempty"`
	Previews            []Preview       `json:"previews,omitempty"`
	TrackCount          int             `json:"trackCount"`
	CanEdit             bool            `json:"canEdit"`
	CanDelete           *bool           `json:"canDelete"`
	HasCatalog          bool            `json:"hasCatalog"`
	LastModifiedDate    string          `json:"lastModifiedDate"`
	IsLive              bool            `json:"isLive"`
	Title               DisplayText     `json:"title"`
	TitleWithoutName    DisplayText     `json:"titleWithoutName"`
	ArtistNames         string          `json:"artistNames"`
	Value               int             `json:"value"`
	TTML                string          `json:"ttml"`
	TTMLLocalizations   string          `json:"ttmlLocalizations"`
	AudioTraits         []string        `json:"audioTraits"`
	ExtendedAssetURLs   *struct {
		EnhancedHLS string `json:"enhancedHls"`
	} `json:"extendedAssetUrls"`

	ContentRating        string                         `json:"contentRating"`
	IsAppleDigitalMaster bool                           `json:"isAppleDigitalMaster"`
	IsMasteredForItunes  bool                           `json:"isMasteredForItunes"`
	TrackNumber          int                            `json:"trackNumber"`
	DiscNumber           int                            `json:"discNumber"`
	ComposerName         string                         `json:"composerName"`
	GenreNames           []string                       `json:"genreNames"`
	Copyright            string                         `json:"copyright"`
	RecordLabel          string                         `json:"recordLabel"`
	UPC                  string                         `json:"upc"`
	ISRC                 string                         `json:"isrc"`
	IsSingle             bool                           `json:"isSingle"`
	IsCompilation        bool                           `json:"isCompilation"`
	HasLyrics            bool                           `json:"hasLyrics"`
	HasTimeSyncedLyrics  *bool                          `json:"hasTimeSyncedLyrics"`
	EditorialArtwork     map[string]*Artwork            `json:"editorialArtwork"`
	EditorialVideo       map[string]*EditorialVideoClip `json:"editorialVideo"`

	ArtistBio    string `json:"artistBio"`
	BornOrFormed string `json:"bornOrFormed"`
	IsGroup      bool   `json:"isGroup"`
	Origin       string `json:"origin"`

	EditorialElementKind string       `json:"editorialElementKind"`
	DesignBadge          string       `json:"designBadge"`
	DesignTag            string       `json:"designTag"`
	ResourceTypes        []string     `json:"resourceTypes"`
	Links                []Link       `json:"links"`
	Link                 *Link        `json:"link"`
	Uber                 *Uber        `json:"uber"`
	Display              *DisplayHint `json:"display"`
	HasSeeAll            bool         `json:"hasSeeAll"`
	Kind                 string       `json:"kind"`
	ShowHostName         string       `json:"showHostName"`

	InFavorites bool `json:"inFavorites"`
	InLibrary   bool `json:"inLibrary"`
	// InLibraryKnown distinguishes an explicit false from an absent or null
	// inLibrary when decoding a Resource. Standalone Attributes keep the
	// standard JSON codec for clients embedding them in their own wire types.
	InLibraryKnown bool `json:"-"`

	DefaultLanguageTag    string   `json:"defaultLanguageTag"`
	SupportedLanguageTags []string `json:"supportedLanguageTags"`
}

// Relationship represents a JSON:API relationship or view on a Resource.
type Relationship struct {
	Data       []*Resource `json:"data"`
	Next       string      `json:"next"`
	Href       string      `json:"href"`
	Attributes *struct {
		Title string `json:"title"`
	} `json:"attributes"`
}

// Title returns the localized title attached to a view relationship, or "".
func (r *Relationship) Title() string {
	if r == nil || r.Attributes == nil {
		return ""
	}
	return r.Attributes.Title
}

// Resource is a single JSON:API node, either a lightweight pointer (when
// format[resources]=map is active) or a fully populated resource.
type Resource struct {
	ID            string                   `json:"id"`
	Type          string                   `json:"type"`
	Href          string                   `json:"href,omitempty"`
	Attributes    *Attributes              `json:"attributes,omitempty"`
	Relationships map[string]*Relationship `json:"relationships,omitempty"`
	Views         map[string]*Relationship `json:"views,omitempty"`
	Meta          *ResourceMeta            `json:"meta,omitempty"`
}

// Shadow the bool at the resource boundary. Methods on Attributes would be
// promoted to host types embedding it and silently consume their other fields.
type attributesJSON struct {
	Attributes
	InLibrary *bool `json:"inLibrary,omitempty"`
}

type resourceFields Resource
type resourceJSON struct {
	*resourceFields
	Attributes *attributesJSON `json:"attributes,omitempty"`
}

func (r *Resource) UnmarshalJSON(data []byte) error {
	wire := resourceJSON{resourceFields: (*resourceFields)(r)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Attributes = nil
	if a := wire.Attributes; a != nil {
		r.Attributes = &a.Attributes
		r.Attributes.InLibraryKnown = a.InLibrary != nil
		r.Attributes.InLibrary = a.InLibrary != nil && *a.InLibrary
	}
	return nil
}

func (r Resource) MarshalJSON() ([]byte, error) {
	wire := resourceJSON{resourceFields: (*resourceFields)(&r)}
	if a := r.Attributes; a != nil {
		wire.Attributes = &attributesJSON{Attributes: *a}
		if a.InLibraryKnown || a.InLibrary {
			wire.Attributes.InLibrary = &a.InLibrary
		}
	}
	return json.Marshal(wire)
}

// Ref returns a lightweight Ref pointing to r.
func (r *Resource) Ref() Ref {
	if r == nil {
		return Ref{}
	}
	return Ref{ID: r.ID, Type: r.Type, Href: r.Href, Meta: r.Meta}
}

// Attrs returns r.Attributes, or an empty non-nil *Attributes if absent.
func (r *Resource) Attrs() *Attributes {
	if r == nil || r.Attributes == nil {
		return &Attributes{}
	}
	return r.Attributes
}

// Related returns the named relationship, or an empty non-nil *Relationship.
func (r *Resource) Related(name string) *Relationship {
	if r != nil {
		if rel := r.Relationships[name]; rel != nil {
			return rel
		}
	}
	return &Relationship{}
}

// View returns the named view relationship, or nil if absent.
func (r *Resource) View(name string) *Relationship {
	if r == nil {
		return nil
	}
	return r.Views[name]
}

// DocumentMeta carries top-level JSON:API response metadata.
type DocumentMeta struct {
	Results struct {
		Order []string `json:"order"`
	} `json:"results"`
	Total        int                               `json:"total"`
	Operation    map[string]map[string][]*Resource `json:"operation"`
	Subscription *struct {
		Active bool `json:"active"`
	} `json:"subscription"`
}

// Document represents an Apple Music JSON:API response, supporting both
// inline resources and format[resources]=map normalized graphs.
type Document struct {
	Data      []*Resource                     `json:"data"`
	Next      string                          `json:"next"`
	Href      string                          `json:"href"`
	Resources map[string]map[string]*Resource `json:"resources"`
	Meta      *DocumentMeta                   `json:"meta"`
}

// Get resolves ref from d.Resources (falling back to inline entries in d.Data
// when d.Resources is empty). Returns nil if no matching resource exists.
func (d *Document) Get(ref Ref) *Resource {
	if d == nil || ref.ID == "" {
		return nil
	}
	if ref.Type != "" {
		if byID := d.Resources[ref.Type]; byID != nil {
			if r := byID[ref.ID]; r != nil {
				return r
			}
		}
	}
	for _, r := range d.Data {
		if r != nil && r.ID == ref.ID && (ref.Type == "" || r.Type == ref.Type) && r.Attributes != nil {
			return r
		}
	}
	return nil
}

// Resolve resolves a Resource pointer against d.Resources, falling back to res
// itself when res carries inline Attributes. Returns nil if unresolved.
func (d *Document) Resolve(res *Resource) *Resource {
	if res == nil {
		return nil
	}
	if d != nil && res.Type != "" && res.ID != "" {
		if byID := d.Resources[res.Type]; byID != nil {
			if r := byID[res.ID]; r != nil {
				return r
			}
		}
	}
	if res.Attributes != nil {
		return res
	}
	return nil
}

// All resolves every element of refs through Resolve, dropping nil or missing entries.
func (d *Document) All(refs []*Resource) []*Resource {
	out := make([]*Resource, 0, len(refs))
	for _, ref := range refs {
		if r := d.Resolve(ref); r != nil {
			out = append(out, r)
		}
	}
	return out
}

// OperationID extracts the newly created library resource ID returned by
// POST /v1/me/library?representation=ids for catalog type typ and catalog id.
func (d *Document) OperationID(typ, id string) string {
	if d == nil {
		return ""
	}
	if d.Meta != nil && d.Meta.Operation != nil {
		if list := d.Meta.Operation[typ][id]; len(list) > 0 && list[0] != nil && list[0].ID != "" {
			return list[0].ID
		}
	}
	if len(d.Data) == 1 && d.Data[0] != nil && d.Data[0].ID != "" {
		return d.Data[0].ID
	}
	return ""
}

// Total returns d.Meta.Total, or 0 when Apple omitted it.
func (d *Document) Total() int {
	if d == nil || d.Meta == nil {
		return 0
	}
	return d.Meta.Total
}

// ResolveSongID returns the playable catalog song or music video ID of res when
// available (from playParams.catalogId, library playParams.globalId, numeric
// playParams.reportingId, or relationships.catalog), falling back to res.ID
// (e.g. for uploaded library songs).
func ResolveSongID(res *Resource) string {
	if res == nil {
		return ""
	}
	if play := res.Attrs().PlayParams; play != nil {
		if play.CatalogID != "" {
			return string(play.CatalogID)
		}
		if (res.Type == "library-songs" || res.Type == "library-music-videos") && IsCatalogID(string(play.GlobalID)) {
			return string(play.GlobalID)
		}
		if play.ReportingID != "" && IsCatalogID(play.ReportingID) {
			return play.ReportingID
		}
	}
	switch res.Type {
	case "library-songs":
		for _, ref := range res.Related("catalog").Data {
			if ref != nil && ref.Type == "songs" && IsCatalogID(ref.ID) {
				return ref.ID
			}
		}
	case "library-music-videos":
		for _, ref := range res.Related("catalog").Data {
			if ref != nil && ref.Type == "music-videos" && IsCatalogID(ref.ID) {
				return ref.ID
			}
		}
	}
	return res.ID
}

// IsUploadedLibrarySong reports whether res is an iCloud uploaded library song
// with no catalog counterpart (type == "library-songs", playParams.kind == "song",
// library playParams.id, and no resolvable catalog counterpart).
func IsUploadedLibrarySong(res *Resource) bool {
	if res == nil || res.Type != "library-songs" {
		return false
	}
	play := res.Attrs().PlayParams
	return play != nil &&
		play.Kind == "song" &&
		IsLibrarySongID(play.ID) &&
		!IsCatalogID(ResolveSongID(res))
}

// ContinueNextURL merges any query parameters from baseQuery that are absent
// from nextURL, preserving nextURL's own offset and path. Relative URLs return
// a RequestURI; absolute URLs keep their scheme and host.
func ContinueNextURL(nextURL string, baseQuery url.Values) string {
	u, err := url.Parse(strings.TrimSpace(nextURL))
	if err != nil {
		return nextURL
	}
	if len(baseQuery) > 0 {
		q := u.Query()
		for k, vals := range baseQuery {
			if len(vals) == 0 || q.Has(k) {
				continue
			}
			for _, v := range vals {
				if v != "" {
					q.Add(k, v)
				}
			}
		}
		u.RawQuery = q.Encode()
	}
	if u.Scheme != "" || u.Host != "" {
		return u.String()
	}
	return u.RequestURI()
}

// JoinDocuments merges two paginated Documents into one, concatenating Data,
// merging Resources maps, and adopting more.Next as the combined Next cursor.
func JoinDocuments(first, more *Document) *Document {
	if first == nil {
		return more
	}
	if more == nil {
		return first
	}
	joined := *first
	joined.Data = slices.Concat(first.Data, more.Data)
	joined.Next = more.Next
	if more.Meta != nil && more.Meta.Total > 0 {
		metaCopy := *more.Meta
		if joined.Meta != nil && joined.Meta.Total > metaCopy.Total {
			metaCopy.Total = joined.Meta.Total
		}
		joined.Meta = &metaCopy
	}
	joined.Resources = make(map[string]map[string]*Resource)
	for _, src := range []*Document{first, more} {
		for typ, byID := range src.Resources {
			if joined.Resources[typ] == nil {
				joined.Resources[typ] = make(map[string]*Resource, len(byID))
			}
			for id, r := range byID {
				joined.Resources[typ][id] = r
			}
		}
	}
	return &joined
}

// FollowParts fetches up to maxPages continuation pages starting from first.Next
// (or reqOpts.PathOrURL when first is nil) and merges their Data and Resources.
// When the continuation URL carries a numeric offset and a page limit is known
// from baseQuery/URL, FollowParts fetches the planned slices concurrently (capped
// at first.Total() when known). If a later slice fails, FollowParts gracefully
// truncates before the failed slice and writes its URL back into the returned
// Document.Next so the caller can resume.
func FollowParts(
	ctx context.Context,
	client *Client,
	first *Document,
	baseQuery url.Values,
	reqOpts RequestOptions,
	maxPages int,
) (*Document, error) {
	if maxPages <= 0 {
		maxPages = 1
	}
	startNext := ""
	total := 0
	if first != nil {
		startNext = strings.TrimSpace(first.Next)
		total = first.Total()
		if startNext == "" {
			return first, nil
		}
	} else {
		startNext = strings.TrimSpace(reqOpts.PathOrURL)
		if startNext == "" {
			return &Document{}, nil
		}
	}

	// Build planned slice URLs when offset and limit are statically known.
	addrs := []string{startNext}
	if u, err := url.Parse(startNext); err == nil && u.Query().Has("offset") {
		at, aerr := strconv.Atoi(u.Query().Get("offset"))
		limit, _ := strconv.Atoi(u.Query().Get("limit"))
		if limit <= 0 && baseQuery != nil {
			limit, _ = strconv.Atoi(baseQuery.Get("limit"))
		}
		if aerr == nil && limit > 0 {
			for i := 1; i < maxPages; i++ {
				from := at + i*limit
				if total > 0 && from >= total {
					break
				}
				q := u.Query()
				q.Set("offset", strconv.Itoa(from))
				part := *u
				part.RawQuery = q.Encode()
				if part.Scheme != "" || part.Host != "" {
					addrs = append(addrs, part.String())
				} else {
					addrs = append(addrs, part.RequestURI())
				}
			}
		}
	}

	fetchOne := func(nextAddr string) (*Document, error) {
		opts := reqOpts
		opts.Method = ""
		opts.Query = nil
		opts.Body = nil
		opts.PathOrURL = ContinueNextURL(nextAddr, baseQuery)
		var doc Document
		if err := client.DoJSON(ctx, opts, &doc); err != nil {
			return nil, err
		}
		return &doc, nil
	}

	// If we planned multiple concurrent slices, execute them in parallel.
	if len(addrs) > 1 {
		got := make([]*Document, len(addrs))
		errs := make([]error, len(addrs))
		var wg sync.WaitGroup
		for i, addr := range addrs {
			wg.Add(1)
			go func(idx int, target string) {
				defer wg.Done()
				got[idx], errs[idx] = fetchOne(target)
			}(i, addr)
		}
		wg.Wait()

		if errs[0] != nil {
			return nil, errs[0]
		}
		out := got[0]
		if first != nil {
			out = JoinDocuments(first, got[0])
		}
		for i := 1; i < len(addrs) && strings.TrimSpace(out.Next) != ""; i++ {
			if errs[i] != nil {
				truncated := *out
				truncated.Next = addrs[i]
				return &truncated, nil
			}
			out = JoinDocuments(out, got[i])
		}
		return out, nil
	}

	// Fallback: sequential pagination when offset/limit are opaque.
	out := first
	next := startNext
	for page := 0; page < maxPages && next != ""; page++ {
		part, err := fetchOne(next)
		if err != nil {
			if page == 0 {
				return nil, err
			}
			truncated := *out
			truncated.Next = next
			return &truncated, nil
		}
		if out == nil {
			out = part
		} else {
			out = JoinDocuments(out, part)
		}
		next = strings.TrimSpace(part.Next)
	}
	return out, nil
}
