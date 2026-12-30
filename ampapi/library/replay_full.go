package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

const (
	replayMinYear                        = 2015
	replayMaxYear                        = 2999
	replayMaxSongsViewLimit              = 100
	replayMaxOtherViewLimit              = 30
	replayShareWidth                     = 1080
	replayShareHeight                    = 1920
	replayShareFormat                    = "png"
	replayNextURLPathPrefix              = "/v1/me/music-summaries/"
	replayPrivatePlaylistBatchSize       = 25
	replayPrivatePlaylistFallbackWorkers = 4
)

// ReplayOptions configures Replay summary and index requests.
type ReplayOptions struct {
	// Language overrides the client's default language tag when non-empty.
	Language string
	// Storefront optionally identifies the user's storefront ("cn", "us", "jp")
	// so Language is resolved via Client.Storefront + ampapi.ResolveLanguage
	// (for example, mapping "en-US" to "en-GB" on storefront "cn").
	Storefront string
	// Timezone is a UTC offset (e.g. "+08:00") sent ONLY on ReplayIndex.
	// ReplayMonths never sends timezone because Apple rejects it with HTTP 500.
	Timezone string
}

// ReplayViewOptions configures paginated Replay view requests via ReplayViewPage.
type ReplayViewOptions struct {
	Language   string
	Storefront string
	// Offset is the 0-based pagination offset. Mutually exclusive with NextURL.
	Offset int
	// Limit is clamped to 100 for top-songs* views and 30 for all other views.
	Limit int
	// NextURL is an optional server continuation path returned by a previous
	// ReplayView. Mutually exclusive with Offset and must be a relative path
	// starting with "/v1/me/music-summaries/".
	NextURL string
}

// ReplayShareAssetOptions configures ReplayShareAsset image URL generation.
type ReplayShareAssetOptions struct {
	Language                       string
	Storefront                     string
	AssetKind                      string
	ColorTheme                     string // "dark" | "light" (default "dark")
	BackgroundColorScheme          string // defaults via ReplayColorScheme(periodID)
	PriorYearBackgroundColorScheme string
	Value                          string
}

// ReplayIndex describes the user's available Replay years and All-Time summary.
type ReplayIndex struct {
	Items           []ReplayIndexItem
	Years           []int // descending
	HasAllTime      bool
	FirstYear       int
	DefaultPeriodID string
	LatestYear      int
	IsEndOfYear     bool
}

// ReplayIndexItem represents one entry returned by ReplayIndex.
type ReplayIndexItem struct {
	ID      string
	Period  string
	Year    int
	Name    string
	Default bool
}

// ReplayMonthIndex holds the monthly availability index for one Replay year.
type ReplayMonthIndex struct {
	Year         int
	LatestYear   int
	IsEndOfYear  bool
	DefaultMonth int
	Months       []ReplayMonthSummary
}

// ReplayMonthSummary describes one month slot in a Replay year.
type ReplayMonthSummary struct {
	ID                  string
	Year                int
	Month               int
	Name                string
	Description         string
	ListenTimeInMinutes int
	UniqueSongCount     int
	UniqueArtistCount   int
	UniqueAlbumCount    int
	UniqueGenreCount    int
	UniquePlaylistCount int
	UniqueStationCount  int
	TopSongCount        int
}

// ReplayMonthAbridged holds the abridged monthly breakdown used by Highlight Reel.
type ReplayMonthAbridged struct {
	ID                  string
	Year                int
	Month               int
	Name                string
	Description         string
	ListenTimeInMinutes int
	UniqueArtistCount   int
	TopSongs            []ReplayMediaRef
	TopArtists          []ReplayMediaRef
	TopAlbums           []ReplayMediaRef
}

// ReplayPeriod is the unified full Replay summary for a year, month, or all-time period.
type ReplayPeriod struct {
	ID          string
	Period      string
	Name        string
	Description string
	Year        int
	Month       int

	ListenTimeInMinutes             int
	PreviousYearListenTimeInMinutes int
	DailyAverageListenTimeInMinutes int
	UniqueSongCount                 int
	UniqueArtistCount               int
	UniqueAlbumCount                int
	UniqueGenreCount                int
	UniquePlaylistCount             int
	UniqueStationCount              int
	TopSongCount                    int
	AchievedMilestoneCount          int

	ListeningStreaks []ReplayStreak
	EditorialTags    []ReplayEditorialTag

	ViewOrder     []string
	HighlightReel *ReplayHighlightReelMeta
	Playlist      *ReplayPlaylistRef

	TopSongs         *ReplayView
	TopArtists       *ReplayView
	TopAlbums        *ReplayView
	TopGenres        *ReplayView
	TopPlaylists     *ReplayView
	TopStations      *ReplayView
	TopArtistByMonth *ReplayView
	TopSongByMonth   *ReplayView
	TopAlbumByMonth  *ReplayView
	Milestones       *ReplayView

	YearComparison    *ReplayYearComparison
	HighestMilestones []ReplayMilestone
	AllTimeTopArtists []ReplayEntry

	// HighlightsPartial is true when ReplayYear's Page request succeeded but
	// the parallel Highlights request failed with a downgradable HTTP 404 or
	// non-501 5xx error.
	HighlightsPartial bool
}

// ReplayStreak holds one listening streak interval.
type ReplayStreak struct {
	LengthInDays int
	StartDate    string
	EndDate      string
}

// ReplayEditorialTag holds one mood, activity, or decade tag and its frequency.
type ReplayEditorialTag struct {
	Tag       string
	Frequency float64
}

// ReplayHighlightReelMeta describes the Highlight Reel CTA metadata on a yearly summary.
type ReplayHighlightReelMeta struct {
	Title          string
	CTATitle       string
	URL            string
	DesktopArtwork ampapi.Artwork
	MobileArtwork  ampapi.Artwork
}

// ReplayPlaylistRef describes the personalized Replay playlist linked to a summary.
type ReplayPlaylistRef struct {
	ID               string
	Name             string
	Title            string
	ArtistNames      string
	PlaylistType     string
	URL              string
	ArtworkURL       string
	ArtworkColors    ampapi.ArtworkColors
	SuperHeroWideURL string
	SuperHeroTallURL string
	SquareVideoURL   string
	WideVideoURL     string
	TallVideoURL     string
	VideoPreviewURL  string
}

// ReplayViewHighlight holds a view-level insight tag (discovery, loyalty, throwback).
type ReplayViewHighlight struct {
	Kind        string
	CurrentYear int
	PastYear    int
}

// ReplayView is the unified representation of any Replay view or paginated view page.
type ReplayView struct {
	Name       string
	Title      string
	ShortTitle string
	Subtitle   string
	Count      int
	Highlights []ReplayViewHighlight
	Items      []ReplayEntry
	Milestones []ReplayMilestone
	Next       string
	Href       string
}

// ReplayInsightHistory records multi-year listener tier achievements on an artist summary.
type ReplayInsightHistory struct {
	Kind            string
	AchievedYears   []int
	OccurrenceCount int
}

// ReplayMediaRef describes a catalog song, artist, album, playlist, station, or genre
// referenced by a Replay summary entry, monthly winner, or milestone snapshot.
type ReplayMediaRef struct {
	ID              string
	Type            string
	Name            string
	ArtistName      string
	AlbumName       string
	URL             string
	ArtworkURL      string
	PreviewURL      string
	ContentRating   string
	SquareVideoURL  string
	WideVideoURL    string
	TallVideoURL    string
	VideoPreviewURL string
	ArtworkColors   ampapi.ArtworkColors
	GenreNames      []string
	InFavorites     bool
	Unavailable     bool
}

// ReplayEntry is the unified entry model across song, artist, album, genre,
// playlist, station, monthly winner, and year-over-year comparison views.
type ReplayEntry struct {
	SummaryID           string
	Rank                int
	Year                int
	ListenTimeInMinutes int
	PlayCount           int
	PeakMonth           int
	FirstListenYear     int
	FirstPlayed         string
	LastPlayed          string
	Months              []int
	GenreID             string
	GenreName           string
	ParentID            string
	ParentName          string
	ArtistNames         string
	PlaylistType        string
	InsightKinds        []string
	InsightHistory      []ReplayInsightHistory
	Item                ReplayMediaRef
	TopSong             *ReplayMediaRef
	TrackPreviews       []ReplayMediaRef
}

// ReplayYearComparison holds the year-over-year top comparison cards on a yearly summary.
type ReplayYearComparison struct {
	Title     string
	Year      int
	PriorYear int
	Cards     []ReplayComparisonCard
}

// ReplayComparisonCard compares the current and prior year top item for one category.
type ReplayComparisonCard struct {
	Type    string
	Title   string
	Current *ReplayEntry
	Prior   *ReplayEntry
}

// ReplayMilestone describes an achieved or in-progress Replay milestone.
type ReplayMilestone struct {
	ID                  string
	Href                string
	Kind                string
	Status              string
	Name                string
	Value               string
	DateReached         string
	ArtworkDarkURL      string
	ArtworkLightURL     string
	ListenTimeInMinutes int
}

// ReplayMilestoneSnapshot pairs a milestone with its historical top artists, songs,
// and albums at attainment time.
type ReplayMilestoneSnapshot struct {
	ReplayMilestone
	TopArtists []ReplayMediaRef
	TopSongs   []ReplayMediaRef
	TopAlbums  []ReplayMediaRef
}

// ReplayShareAsset holds the template and 1080x1920 PNG URL returned by share-asset.
type ReplayShareAsset struct {
	TemplateURL string
	URL         string
	Format      string
	Width       int
	Height      int
}

// ReplayColorScheme returns Apple's deterministic Replay color scheme string:
// ((year - 2015) % 10) as "0".."9" for year-YYYY / month-YYYY-M, or "-1" for all-time.
func ReplayColorScheme(periodID string) string {
	id := strings.TrimSpace(periodID)
	if id == "" || id == "all-time" {
		return "-1"
	}
	var yearStr string
	switch {
	case strings.HasPrefix(id, "year-"):
		yearStr = strings.TrimPrefix(id, "year-")
	case strings.HasPrefix(id, "month-"):
		rest := strings.TrimPrefix(id, "month-")
		y, _, ok := strings.Cut(rest, "-")
		if !ok {
			return "-1"
		}
		yearStr = y
	default:
		return "-1"
	}
	if len(yearStr) != 4 || !isASCIIAllDigits(yearStr) {
		return "-1"
	}
	year, err := strconv.Atoi(yearStr)
	if err != nil {
		return "-1"
	}
	scheme := ((year-replayMinYear)%10 + 10) % 10
	return strconv.Itoa(scheme)
}

// ReplayIndex lists the user's available Replay years and All-Time summary.
func (c *Client) ReplayIndex(ctx context.Context, mediaUserToken string, opts ReplayOptions) (ReplayIndex, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayIndex{}, err
	}
	params := url.Values{
		"period":                  {"year,all-time"},
		"fields[music-summaries]": {"period,year,month,name"},
		"with":                    {"emptyCurrentYear"},
		"omit[resource]":          {"autos"},
		"format[resources]":       {"map"},
	}
	if tz := strings.TrimSpace(opts.Timezone); tz != "" {
		params.Set("timezone", tz)
	}
	if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
		params.Set("l", lang)
	}

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries/search",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return ReplayIndex{}, err
	}

	var idx ReplayIndex
	if doc.Meta != nil {
		idx.LatestYear = doc.Meta.LatestYear
		idx.IsEndOfYear = doc.Meta.IsEndOfYear
	}

	seen := make(map[string]struct{}, len(doc.Data))
	for _, ref := range doc.Data {
		if ref == nil {
			continue
		}
		res := doc.resolve(ref)
		if res == nil {
			continue
		}
		id := firstNonEmpty(res.ID, ref.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		a := res.attrs()
		period := strings.TrimSpace(a.Period)
		year := int(a.Year)
		if period == "" {
			if id == "all-time" {
				period = "all-time"
			} else if strings.HasPrefix(id, "year-") {
				period = "year"
			}
		}
		if year == 0 && strings.HasPrefix(id, "year-") {
			if y, err := strconv.Atoi(strings.TrimPrefix(id, "year-")); err == nil {
				year = y
			}
		}
		isDefault := (ref.Meta != nil && ref.Meta.Default) || (res.Meta != nil && res.Meta.Default)
		item := ReplayIndexItem{
			ID:      id,
			Period:  period,
			Year:    year,
			Name:    a.Name,
			Default: isDefault,
		}
		idx.Items = append(idx.Items, item)
		if period == "all-time" || id == "all-time" {
			idx.HasAllTime = true
		} else if year > 0 {
			idx.Years = append(idx.Years, year)
		}
		if isDefault && idx.DefaultPeriodID == "" {
			idx.DefaultPeriodID = id
		}
	}

	slices.SortFunc(idx.Items, func(a, b ReplayIndexItem) int {
		aAll := a.Period == "all-time" || a.ID == "all-time"
		bAll := b.Period == "all-time" || b.ID == "all-time"
		if aAll != bAll {
			if aAll {
				return -1
			}
			return 1
		}
		if a.Year != b.Year {
			return b.Year - a.Year
		}
		return strings.Compare(a.ID, b.ID)
	})

	slices.SortFunc(idx.Years, func(a, b int) int { return b - a })
	idx.Years = slices.Compact(idx.Years)
	if len(idx.Years) > 0 {
		idx.FirstYear = idx.Years[len(idx.Years)-1]
	}
	if idx.DefaultPeriodID == "" {
		for _, item := range idx.Items {
			if item.Period != "all-time" && item.ID != "all-time" {
				idx.DefaultPeriodID = item.ID
				break
			}
		}
		if idx.DefaultPeriodID == "" && len(idx.Items) > 0 {
			idx.DefaultPeriodID = idx.Items[0].ID
		}
	}
	return idx, nil
}

// ReplayMonths fetches the 12-month availability index for year.
// It intentionally omits timezone because Apple returns HTTP 500 when timezone
// is sent on period=month searches.
func (c *Client) ReplayMonths(ctx context.Context, mediaUserToken string, year int, opts ReplayOptions) (ReplayMonthIndex, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayMonthIndex{}, err
	}
	if err := validateReplayYear(year); err != nil {
		return ReplayMonthIndex{}, err
	}
	params := url.Values{
		"period":            {"month"},
		"year":              {strconv.Itoa(year)},
		"with":              {"emptyMonths"},
		"omit[resource]":    {"autos"},
		"format[resources]": {"map"},
	}
	if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
		params.Set("l", lang)
	}

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries/search",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return ReplayMonthIndex{}, err
	}

	out := ReplayMonthIndex{Year: year}
	if doc.Meta != nil {
		out.LatestYear = doc.Meta.LatestYear
		out.IsEndOfYear = doc.Meta.IsEndOfYear
	}

	for _, ref := range doc.Data {
		res := doc.resolve(ref)
		if res == nil {
			continue
		}
		a := res.attrs()
		mYear := int(a.Year)
		if mYear == 0 {
			mYear = year
		}
		summary := ReplayMonthSummary{
			ID:                  firstNonEmpty(res.ID, ref.ID),
			Year:                mYear,
			Month:               a.Month,
			Name:                a.Name,
			Description:         replayDescription(a.Description),
			ListenTimeInMinutes: a.ListenTimeInMinutes,
			UniqueSongCount:     a.UniqueSongCount,
			UniqueArtistCount:   a.UniqueArtistCount,
			UniqueAlbumCount:    a.UniqueAlbumCount,
			UniqueGenreCount:    a.UniqueGenreCount,
			UniquePlaylistCount: a.UniquePlaylistCount,
			UniqueStationCount:  a.UniqueStationCount,
			TopSongCount:        a.TopSongCount,
		}
		out.Months = append(out.Months, summary)
	}

	slices.SortFunc(out.Months, func(a, b ReplayMonthSummary) int {
		if a.Month != b.Month {
			return a.Month - b.Month
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, m := range out.Months {
		if m.Month >= 1 && m.Month <= 12 && strings.TrimSpace(m.Description) == "" {
			out.DefaultMonth = m.Month
		}
	}
	return out, nil
}

// ReplayMonthsAbridged fetches the abridged monthly top songs, artists, and albums
// for year. It omits format[resources]=map and timezone per Apple's wire contract.
func (c *Client) ReplayMonthsAbridged(ctx context.Context, mediaUserToken string, year int, opts ReplayOptions) ([]ReplayMonthAbridged, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	if err := validateReplayYear(year); err != nil {
		return nil, err
	}
	params := url.Values{
		"period":          {"month"},
		"year":            {strconv.Itoa(year)},
		"omit[resource]":  {"autos"},
		"include":         {"top-songs-abridged,top-albums-abridged,top-artists-abridged"},
		"fields[songs]":   {"name,artwork"},
		"fields[artists]": {"name,artwork"},
		"fields[albums]":  {"name,artwork"},
	}
	if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
		params.Set("l", lang)
	}

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries/search",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}

	out := make([]ReplayMonthAbridged, 0, len(doc.Data))
	for _, ref := range doc.Data {
		res := doc.resolve(ref)
		if res == nil {
			continue
		}
		a := res.attrs()
		mYear := int(a.Year)
		if mYear == 0 {
			mYear = year
		}
		item := ReplayMonthAbridged{
			ID:                  firstNonEmpty(res.ID, ref.ID),
			Year:                mYear,
			Month:               a.Month,
			Name:                a.Name,
			Description:         replayDescription(a.Description),
			ListenTimeInMinutes: a.ListenTimeInMinutes,
			UniqueArtistCount:   a.UniqueArtistCount,
			TopSongs:            doc.mediaRefsFromRel(res.rel("top-songs-abridged"), "songs"),
			TopArtists:          doc.mediaRefsFromRel(res.rel("top-artists-abridged"), "artists"),
			TopAlbums:           doc.mediaRefsFromRel(res.rel("top-albums-abridged"), "albums"),
		}
		out = append(out, item)
	}
	slices.SortFunc(out, func(a, b ReplayMonthAbridged) int {
		if a.Month != b.Month {
			return a.Month - b.Month
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// ReplayYear fetches the full yearly summary for year by running Apple's Page mode
// (format[resources]=map) and Highlights mode (inline JSON:API, no format[resources]=map)
// in parallel and merging both into one ReplayPeriod.
//
// If Page succeeds and Highlights fails with HTTP 404 or a non-501 5xx error,
// ReplayYear returns the Page result with HighlightsPartial=true. HTTP 401/403,
// HTTP 501 (query regression), and context errors are never swallowed.
func (c *Client) ReplayYear(ctx context.Context, mediaUserToken string, year int, opts ReplayOptions) (ReplayPeriod, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayPeriod{}, err
	}
	if err := validateReplayYear(year); err != nil {
		return ReplayPeriod{}, err
	}
	lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront)
	periodID := fmt.Sprintf("year-%d", year)
	endpoint := "/v1/me/music-summaries/" + periodID

	milestoneView := replayMilestoneView(year)
	pageParams := url.Values{
		"omit[resource]":                     {"autos"},
		"meta":                               {"highlightReel"},
		"format[resources]":                  {"map"},
		"views":                              {"top-songs,top-albums,top-artists,top-stations,top-playlists,top-genres,top-album-by-month,top-artist-by-month,top-song-by-month,year-summary-comparison," + milestoneView},
		"include[music-summaries]":           {"playlist"},
		"include[song-period-summaries]":     {"song"},
		"include[album-period-summaries]":    {"album"},
		"include[artist-period-summaries]":   {"artist"},
		"include[station-period-summaries]":  {"station"},
		"include[playlist-period-summaries]": {"playlist"},
		"include[genre-period-summaries]":    {"genre"},
		"extend":                             {"editorialArtwork,editorialVideo,hero"},
		"extend[playlists]":                  {"artistNames"},
		"extend[artists]":                    {"inFavorites"},
		"art[artists:url]":                   {"c"},
		"limit[top-songs]":                   {"16"},
		"limit[top-albums]":                  {"10"},
		"limit[top-artists]":                 {"10"},
		"limit[top-song-by-month]":           {"12"},
		"limit[top-album-by-month]":          {"12"},
		"limit[top-artist-by-month]":         {"12"},
		"limit[top-playlists]":               {"10"},
		"limit[top-stations]":                {"10"},
		"limit[" + milestoneView + "]":       {"25"},
	}
	highlightsParams := url.Values{
		"omit[resource]":                     {"autos"},
		"extend":                             {"editorialVideo,listeningStreaks,dailyAverageListenTimeInMinutes,editorialTags,achievedMilestoneCount"},
		"views":                              {"top-artists,top-albums,top-songs,top-stations,top-playlists,top-genres,all-time-top-artists"},
		"include[music-summaries]":           {"playlist,highest-milestones"},
		"include[artist-period-summaries]":   {"artist"},
		"include[album-period-summaries]":    {"album,top-song"},
		"include[song-period-summaries]":     {"song"},
		"include[playlist-period-summaries]": {"playlist"},
		"include[station-period-summaries]":  {"station"},
		"include[genre-period-summaries]":    {"genre"},
		"include[albums]":                    {"tracks"},
		"extend[genre-period-summaries]":     {"insightKinds"},
		"extend[artist-period-summaries]":    {"insightKinds,firstListenYear,insightHistory"},
		"extend[song-period-summaries]":      {"peakMonth"},
		"fields[songs]":                      {"name,artistName,artwork,previews,editorialVideo,genreNames,contentRating,url"},
		"fields[artists]":                    {"name,artwork,editorialVideo,url"},
		"fields[albums]":                     {"name,artwork,artistName,editorialVideo,contentRating,url,genreNames"},
		"fields[stations]":                   {"name,artwork,url"},
		"fields[playlists]":                  {"name,artwork,url,editorialVideo"},
	}
	if lang != "" {
		pageParams.Set("l", lang)
		highlightsParams.Set("l", lang)
	}

	var (
		wg      sync.WaitGroup
		pageDoc replayDocument
		hiDoc   replayDocument
		pageErr error
		hiErr   error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		pageErr = c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      endpoint,
			Query:          pageParams,
			MediaUserToken: mediaUserToken,
		}, &pageDoc)
	}()
	go func() {
		defer wg.Done()
		hiErr = c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      endpoint,
			Query:          highlightsParams,
			MediaUserToken: mediaUserToken,
		}, &hiDoc)
	}()
	wg.Wait()

	if pageErr != nil {
		return ReplayPeriod{}, pageErr
	}
	page, err := parseReplayPeriod(&pageDoc)
	if err != nil {
		return ReplayPeriod{}, err
	}
	if hiErr != nil {
		if isDowngradableHighlightsError(hiErr) {
			page.HighlightsPartial = true
			c.enrichReplayPrivatePlaylists(ctx, mediaUserToken, opts.Storefront, lang, replayPeriodPlaylistEntries(&page))
			return page, nil
		}
		return ReplayPeriod{}, hiErr
	}

	highlights, err := parseReplayPeriod(&hiDoc)
	if err != nil {
		if errors.Is(err, ErrReplayUnavailable) {
			page.HighlightsPartial = true
			c.enrichReplayPrivatePlaylists(ctx, mediaUserToken, opts.Storefront, lang, replayPeriodPlaylistEntries(&page))
			return page, nil
		}
		return ReplayPeriod{}, err
	}
	out := mergeReplayPeriods(page, highlights)
	c.enrichReplayPrivatePlaylists(ctx, mediaUserToken, opts.Storefront, lang, replayPeriodPlaylistEntries(&out))
	return out, nil
}

// ReplayMonth fetches one monthly Replay summary (/v1/me/music-summaries/month-{Y}-{M}).
func (c *Client) ReplayMonth(ctx context.Context, mediaUserToken string, year, month int, opts ReplayOptions) (ReplayPeriod, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayPeriod{}, err
	}
	if err := validateReplayYear(year); err != nil {
		return ReplayPeriod{}, err
	}
	if month < 1 || month > 12 {
		return ReplayPeriod{}, ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay month %d", month))
	}
	milestoneView := replayMilestoneView(year)
	params := url.Values{
		"omit[resource]":                         {"autos"},
		"with":                                   {"emptyMonths"},
		"format[resources]":                      {"map"},
		"views":                                  {"top-songs-for-months,top-albums,top-artists,top-genres,top-playlists,top-stations," + milestoneView},
		"include[monthly-song-period-summaries]": {"song"},
		"include[artist-period-summaries]":       {"artist"},
		"include[album-period-summaries]":        {"album"},
		"include[station-period-summaries]":      {"station"},
		"include[playlist-period-summaries]":     {"playlist"},
		"include[genre-period-summaries]":        {"genre"},
		"include[music-summaries]":               {"playlist"},
		"extend":                                 {"editorialVideo,editorialArtwork,hero"},
		"extend[playlists]":                      {"artistNames"},
		"extend[artists]":                        {"inFavorites"},
		"art[artists:url]":                       {"c"},
		"limit[top-songs-for-months]":            {"16"},
		"limit[top-albums]":                      {"15"},
		"limit[top-artists]":                     {"15"},
		"limit[top-playlists]":                   {"10"},
		"limit[top-stations]":                    {"10"},
		"limit[" + milestoneView + "]":           {"25"},
	}
	lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront)
	if lang != "" {
		params.Set("l", lang)
	}

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      fmt.Sprintf("/v1/me/music-summaries/month-%d-%d", year, month),
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return ReplayPeriod{}, err
	}
	out, err := parseReplayPeriod(&doc)
	if err != nil {
		return ReplayPeriod{}, err
	}
	c.enrichReplayPrivatePlaylists(ctx, mediaUserToken, opts.Storefront, lang, replayPeriodPlaylistEntries(&out))
	return out, nil
}

// ReplayAllTime fetches the user's All-Time Replay summary (/v1/me/music-summaries/all-time).
func (c *Client) ReplayAllTime(ctx context.Context, mediaUserToken string, opts ReplayOptions) (ReplayPeriod, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayPeriod{}, err
	}
	params := url.Values{
		"omit[resource]":                   {"autos"},
		"format[resources]":                {"map"},
		"views":                            {"top-songs,top-albums,top-artists"},
		"include[artist-period-summaries]": {"artist"},
		"include[album-period-summaries]":  {"album"},
		"include[song-period-summaries]":   {"song"},
		"include[music-summaries]":         {"playlist"},
		"extend":                           {"editorialArtwork,editorialVideo,hero"},
		"extend[artists]":                  {"inFavorites"},
		"extend[playlists]":                {"artistNames"},
		"art[artists:url]":                 {"c"},
		"limit[top-songs]":                 {"16"},
		"limit[top-albums]":                {"10"},
		"limit[top-artists]":               {"10"},
	}
	lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront)
	if lang != "" {
		params.Set("l", lang)
	}

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries/all-time",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return ReplayPeriod{}, err
	}
	out, err := parseReplayPeriod(&doc)
	if err != nil {
		return ReplayPeriod{}, err
	}
	c.enrichReplayPrivatePlaylists(ctx, mediaUserToken, opts.Storefront, lang, replayPeriodPlaylistEntries(&out))
	return out, nil
}

// ReplayViewPage fetches one paginated page of a Replay view
// (/v1/me/music-summaries/{periodID}/view/{viewName}) or follows opts.NextURL.
//
// It validates periodID, rejects year-summary-comparison (HTTP 500 on Apple),
// rejects simultaneous Offset > 0 and NextURL, validates NextURL as a relative
// path under /v1/me/music-summaries/, and clamps limit (<=100 for top-songs*,
// <=30 for all other views).
func (c *Client) ReplayViewPage(ctx context.Context, mediaUserToken, periodID, viewName string, opts ReplayViewOptions) (ReplayView, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayView{}, err
	}
	pid, err := validateReplayPeriodID(periodID)
	if err != nil {
		return ReplayView{}, err
	}
	view, err := validateReplayViewName(viewName)
	if err != nil {
		return ReplayView{}, err
	}
	if opts.Offset < 0 {
		return ReplayView{}, ampapi.NonRetryableError("library: Replay view offset must not be negative")
	}
	nextRaw := strings.TrimSpace(opts.NextURL)
	if opts.Offset > 0 && nextRaw != "" {
		return ReplayView{}, ampapi.NonRetryableError("library: ReplayViewOptions.Offset and NextURL are mutually exclusive")
	}

	maxLimit := replayViewMaxLimit(view)
	var (
		reqPath         string
		params          url.Values
		effectiveOffset int
	)

	if nextRaw != "" {
		u, err := validateReplayNextURL(nextRaw)
		if err != nil {
			return ReplayView{}, err
		}
		reqPath = u.Path
		params = u.Query()
		if offStr := strings.TrimSpace(params.Get("offset")); offStr != "" {
			if n, err := strconv.Atoi(offStr); err == nil && n >= 0 {
				effectiveOffset = n
			}
		}
		if opts.Limit > 0 {
			params.Set("limit", strconv.Itoa(min(opts.Limit, maxLimit)))
		} else if limStr := strings.TrimSpace(params.Get("limit")); limStr != "" {
			if n, err := strconv.Atoi(limStr); err == nil && n > maxLimit {
				params.Set("limit", strconv.Itoa(maxLimit))
			}
		}
		if strings.TrimSpace(opts.Language) != "" || !params.Has("l") {
			if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
				params.Set("l", lang)
			}
		}
	} else {
		reqPath = "/v1/me/music-summaries/" + pid + "/view/" + view
		params = url.Values{}
		limit := opts.Limit
		if limit <= 0 || limit > maxLimit {
			limit = maxLimit
		}
		params.Set("limit", strconv.Itoa(limit))
		if opts.Offset > 0 {
			params.Set("offset", strconv.Itoa(opts.Offset))
			effectiveOffset = opts.Offset
		}
		if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
			params.Set("l", lang)
		}
	}

	applyReplayViewQueryDefaults(params, pid, view)

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      reqPath,
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return ReplayView{}, err
	}

	out := ReplayView{
		Name: view,
		Next: doc.Next,
		Href: doc.Href,
	}
	if doc.Meta != nil {
		if doc.Meta.Count > 0 {
			out.Count = doc.Meta.Count
		} else if doc.Meta.Total > 0 {
			out.Count = doc.Meta.Total
		}
	}

	if isMilestoneView(view) || (len(doc.Data) > 0 && doc.Data[0] != nil && doc.Data[0].Type == "music-summaries-milestones") {
		out.Milestones = doc.parseMilestones(doc.Data)
		return out, nil
	}
	if isByMonthView(view) {
		out.Items = doc.parseByMonthEntries(doc.Data, effectiveOffset)
		return out, nil
	}
	out.Items = doc.parseViewEntries(doc.Data, effectiveOffset)
	if view == "top-playlists" {
		c.enrichReplayPrivatePlaylists(ctx, mediaUserToken, opts.Storefront, params.Get("l"), replayEntryPointers(out.Items))
	}
	return out, nil
}

// ReplayMilestones fetches achieved milestones for year together with their
// historical Top-3 artist, song, and album snapshots.
func (c *Client) ReplayMilestones(ctx context.Context, mediaUserToken string, year int, opts ReplayOptions) ([]ReplayMilestoneSnapshot, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return nil, err
	}
	if err := validateReplayYear(year); err != nil {
		return nil, err
	}
	params := url.Values{
		"ids":                                 {fmt.Sprintf("year-%d", year)},
		"include[music-summaries-milestones]": {"top-artists,top-songs,top-albums"},
	}
	if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
		params.Set("l", lang)
	}

	var doc replayDocument
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries/milestones",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}

	out := make([]ReplayMilestoneSnapshot, 0, len(doc.Data))
	for _, ref := range doc.Data {
		res := doc.resolve(ref)
		if res == nil {
			continue
		}
		out = append(out, ReplayMilestoneSnapshot{
			ReplayMilestone: parseMilestone(res),
			TopArtists:      doc.mediaRefsFromRel(res.rel("top-artists"), "artists"),
			TopSongs:        doc.mediaRefsFromRel(res.rel("top-songs"), "songs"),
			TopAlbums:       doc.mediaRefsFromRel(res.rel("top-albums"), "albums"),
		})
	}
	return out, nil
}

// ReplayShareAsset generates a server-rendered Replay share image URL for periodID
// and formats the {w}, {h}, {f} placeholders to 1080x1920 PNG.
func (c *Client) ReplayShareAsset(ctx context.Context, mediaUserToken, periodID string, opts ReplayShareAssetOptions) (ReplayShareAsset, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplayShareAsset{}, err
	}
	pid, err := validateReplayPeriodID(periodID)
	if err != nil {
		return ReplayShareAsset{}, err
	}
	assetKind := strings.TrimSpace(opts.AssetKind)
	if assetKind == "" {
		return ReplayShareAsset{}, ampapi.NonRetryableError("library: Replay share-asset requires AssetKind")
	}
	colorTheme := strings.ToLower(strings.TrimSpace(opts.ColorTheme))
	if colorTheme == "" {
		colorTheme = "dark"
	}
	if colorTheme != "dark" && colorTheme != "light" {
		return ReplayShareAsset{}, ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay share colorTheme %q", opts.ColorTheme))
	}
	scheme := strings.TrimSpace(opts.BackgroundColorScheme)
	if scheme == "" {
		scheme = ReplayColorScheme(pid)
	}

	params := url.Values{
		"action":                {"generate-url"},
		"assetKind":             {assetKind},
		"colorTheme":            {colorTheme},
		"backgroundColorScheme": {scheme},
	}
	if prior := strings.TrimSpace(opts.PriorYearBackgroundColorScheme); prior != "" {
		params.Set("priorYearBackgroundColorScheme", prior)
	}
	if val := strings.TrimSpace(opts.Value); val != "" {
		params.Set("value", val)
	}
	if lang := c.resolveReplayLanguage(ctx, opts.Language, opts.Storefront); lang != "" {
		params.Set("l", lang)
	}

	var resp struct {
		Results struct {
			ShareAsset *struct {
				URL string `json:"url"`
			} `json:"share-asset"`
		} `json:"results"`
	}
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries/" + pid + "/share-asset",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &resp); err != nil {
		return ReplayShareAsset{}, err
	}
	if resp.Results.ShareAsset == nil || strings.TrimSpace(resp.Results.ShareAsset.URL) == "" {
		return ReplayShareAsset{}, errors.New("library: missing Replay share-asset URL")
	}
	tmpl := strings.TrimSpace(resp.Results.ShareAsset.URL)
	formatted := strings.NewReplacer(
		"{w}", strconv.Itoa(replayShareWidth),
		"{h}", strconv.Itoa(replayShareHeight),
		"{f}", replayShareFormat,
	).Replace(tmpl)

	return ReplayShareAsset{
		TemplateURL: tmpl,
		URL:         formatted,
		Format:      replayShareFormat,
		Width:       replayShareWidth,
		Height:      replayShareHeight,
	}, nil
}

// ---------------------------------------------------------------------------
// Private Playlist Artwork Enrichment
// ---------------------------------------------------------------------------

type replayPlaylistArtwork struct {
	URL    string
	Colors ampapi.ArtworkColors
}

type replayCatalogPlaylistWire struct {
	ID         string `json:"id"`
	Attributes struct {
		Artwork *replayArtwork `json:"artwork"`
	} `json:"attributes"`
	Relationships struct {
		Library struct {
			Data []struct {
				Attributes struct {
					Artwork *replayArtwork `json:"artwork"`
				} `json:"attributes"`
			} `json:"data"`
		} `json:"library"`
	} `json:"relationships"`
}

type replayCatalogPlaylistDoc struct {
	Data []replayCatalogPlaylistWire `json:"data"`
}

func replayPeriodPlaylistEntries(p *ReplayPeriod) []*ReplayEntry {
	if p == nil {
		return nil
	}
	var out []*ReplayEntry
	if p.TopPlaylists != nil {
		out = append(out, replayEntryPointers(p.TopPlaylists.Items)...)
	}
	if p.YearComparison != nil {
		for i := range p.YearComparison.Cards {
			card := &p.YearComparison.Cards[i]
			if card.Current != nil {
				out = append(out, card.Current)
			}
			if card.Prior != nil {
				out = append(out, card.Prior)
			}
		}
	}
	return out
}

func replayEntryPointers(items []ReplayEntry) []*ReplayEntry {
	if len(items) == 0 {
		return nil
	}
	out := make([]*ReplayEntry, len(items))
	for i := range items {
		out[i] = &items[i]
	}
	return out
}

func extractReplayCatalogPlaylistArtwork(pl replayCatalogPlaylistWire) (replayPlaylistArtwork, bool) {
	for _, lib := range pl.Relationships.Library.Data {
		if lib.Attributes.Artwork == nil {
			continue
		}
		if u := normalizeReplayArtworkURL(lib.Attributes.Artwork.URL, false); u != "" {
			return replayPlaylistArtwork{
				URL:    u,
				Colors: lib.Attributes.Artwork.colors(),
			}, true
		}
	}
	if pl.Attributes.Artwork != nil {
		if u := normalizeReplayArtworkURL(pl.Attributes.Artwork.URL, false); u != "" {
			return replayPlaylistArtwork{
				URL:    u,
				Colors: pl.Attributes.Artwork.colors(),
			}, true
		}
	}
	return replayPlaylistArtwork{}, false
}

// enrichReplayPrivatePlaylists performs best-effort artwork resolution for
// user-created (pl.u-*) playlists whose Replay summary entries omit artwork.
// It queries /v1/catalog/{storefront}/playlists?ids=...&include=library in
// chunks of 25 and falls back to bounded per-ID lookups for any unresolved IDs.
// Errors are never propagated to the caller; work stops early on ctx cancellation.
func (c *Client) enrichReplayPrivatePlaylists(ctx context.Context, mediaUserToken, storefront, lang string, entries []*ReplayEntry) {
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if c == nil || c.api == nil || sf == "" || !ampapi.ValidStorefront(sf) || strings.TrimSpace(mediaUserToken) == "" || ctx.Err() != nil {
		return
	}

	byID := make(map[string][]*ReplayEntry)
	ids := make([]string, 0)
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		id := strings.TrimSpace(entry.Item.ID)
		if !strings.HasPrefix(id, "pl.u-") || strings.TrimSpace(entry.Item.ArtworkURL) != "" {
			continue
		}
		if _, seen := byID[id]; !seen {
			ids = append(ids, id)
		}
		byID[id] = append(byID[id], entry)
	}
	if len(ids) == 0 {
		return
	}

	lang = strings.TrimSpace(lang)
	resolved := make(map[string]replayPlaylistArtwork, len(ids))

	for start := 0; start < len(ids); start += replayPrivatePlaylistBatchSize {
		if ctx.Err() != nil {
			break
		}
		chunk := ids[start:min(start+replayPrivatePlaylistBatchSize, len(ids))]
		params := url.Values{
			"ids":     {strings.Join(chunk, ",")},
			"include": {"library"},
		}
		if lang != "" {
			params.Set("l", lang)
		}
		var doc replayCatalogPlaylistDoc
		if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      fmt.Sprintf("/v1/catalog/%s/playlists", sf),
			Query:          params,
			MediaUserToken: mediaUserToken,
		}, &doc); err != nil {
			continue
		}
		for _, pl := range doc.Data {
			plID := strings.TrimSpace(pl.ID)
			if _, want := byID[plID]; !want {
				continue
			}
			if art, ok := extractReplayCatalogPlaylistArtwork(pl); ok {
				resolved[plID] = art
			}
		}
	}

	if ctx.Err() == nil {
		unresolved := make([]string, 0, max(0, len(ids)-len(resolved)))
		for _, id := range ids {
			if _, ok := resolved[id]; !ok {
				unresolved = append(unresolved, id)
			}
		}
		if len(unresolved) > 0 {
			results := make([]replayPlaylistArtwork, len(unresolved))
			workers := min(replayPrivatePlaylistFallbackWorkers, len(unresolved))
			jobs := make(chan int, len(unresolved))
			for i := range unresolved {
				jobs <- i
			}
			close(jobs)

			var wg sync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for idx := range jobs {
						if ctx.Err() != nil {
							return
						}
						if art, ok := c.fetchSingleReplayPlaylistArtwork(ctx, mediaUserToken, sf, lang, unresolved[idx]); ok {
							results[idx] = art
						}
					}
				}()
			}
			wg.Wait()

			for i, art := range results {
				if art.URL != "" {
					resolved[unresolved[i]] = art
				}
			}
		}
	}

	for _, id := range ids {
		art, ok := resolved[id]
		if !ok || art.URL == "" {
			continue
		}
		for _, entry := range byID[id] {
			entry.Item.ArtworkURL = art.URL
			if entry.Item.ArtworkColors == (ampapi.ArtworkColors{}) {
				entry.Item.ArtworkColors = art.Colors
			}
		}
	}
}

func (c *Client) fetchSingleReplayPlaylistArtwork(ctx context.Context, mediaUserToken, sf, lang, id string) (replayPlaylistArtwork, bool) {
	params := url.Values{
		"include": {"library"},
	}
	if lang != "" {
		params.Set("l", lang)
	}
	var doc replayCatalogPlaylistDoc
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      fmt.Sprintf("/v1/catalog/%s/playlists/%s", sf, url.PathEscape(id)),
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return replayPlaylistArtwork{}, false
	}
	for _, pl := range doc.Data {
		if plID := strings.TrimSpace(pl.ID); plID != "" && plID != id {
			continue
		}
		if art, ok := extractReplayCatalogPlaylistArtwork(pl); ok {
			return art, true
		}
	}
	if len(doc.Data) > 0 {
		return extractReplayCatalogPlaylistArtwork(doc.Data[0])
	}
	return replayPlaylistArtwork{}, false
}

// ---------------------------------------------------------------------------
// Validation & Language Helpers
// ---------------------------------------------------------------------------

func (c *Client) resolveReplayLanguage(ctx context.Context, language, storefront string) string {
	lang := firstNonEmpty(strings.TrimSpace(language), c.api.Language())
	if lang == "" {
		return ""
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if sf == "" || !ampapi.ValidStorefront(sf) || ctx.Err() != nil {
		return lang
	}
	info, err := c.api.Storefront(ctx, sf)
	if err != nil {
		return lang
	}
	if resolved := ampapi.ResolveLanguage(lang, info); resolved != "" {
		return resolved
	}
	return lang
}

func validateReplayYear(year int) error {
	if year < replayMinYear || year > replayMaxYear {
		return ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay year %d", year))
	}
	return nil
}

func validateReplayPeriodID(periodID string) (string, error) {
	id := strings.TrimSpace(periodID)
	if id == "all-time" {
		return id, nil
	}
	if strings.HasPrefix(id, "year-") {
		ys := strings.TrimPrefix(id, "year-")
		if len(ys) == 4 && isASCIIAllDigits(ys) {
			if y, err := strconv.Atoi(ys); err == nil && validateReplayYear(y) == nil {
				return id, nil
			}
		}
		return "", ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay period ID %q", periodID))
	}
	if strings.HasPrefix(id, "month-") {
		rest := strings.TrimPrefix(id, "month-")
		ys, ms, ok := strings.Cut(rest, "-")
		if ok && len(ys) == 4 && isASCIIAllDigits(ys) && len(ms) >= 1 && len(ms) <= 2 && isASCIIAllDigits(ms) {
			y, yerr := strconv.Atoi(ys)
			m, merr := strconv.Atoi(ms)
			if yerr == nil && merr == nil && validateReplayYear(y) == nil && m >= 1 && m <= 12 && strconv.Itoa(m) == ms {
				return id, nil
			}
		}
		return "", ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay period ID %q", periodID))
	}
	return "", ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay period ID %q", periodID))
}

func validateReplayViewName(viewName string) (string, error) {
	view := strings.TrimSpace(viewName)
	if view == "" {
		return "", ampapi.NonRetryableError("library: Replay view name is required")
	}
	if view == "year-summary-comparison" {
		return "", ampapi.NonRetryableError("library: standalone year-summary-comparison view is unsupported by Apple Music; read it from ReplayYear")
	}
	for i := 0; i < len(view); i++ {
		ch := view[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
			return "", ampapi.NonRetryableError(fmt.Sprintf("library: invalid Replay view name %q", viewName))
		}
	}
	return view, nil
}

func validateReplayNextURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, ampapi.NonRetryableError("library: empty Replay next URL")
	}
	if strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n") {
		return nil, ampapi.NonRetryableError("library: invalid Replay next URL")
	}
	rawPath, _, _ := strings.Cut(s, "?")
	lowerRawPath := strings.ToLower(rawPath)
	if strings.Contains(rawPath, "..") || strings.Contains(lowerRawPath, "%2e") || strings.Contains(lowerRawPath, "%2f") || strings.Contains(lowerRawPath, "%5c") {
		return nil, ampapi.NonRetryableError("library: Replay next URL must not contain path traversal")
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil || u.Fragment != "" {
		return nil, ampapi.NonRetryableError("library: Replay next URL must be a relative path")
	}
	if !strings.HasPrefix(u.Path, replayNextURLPathPrefix) {
		return nil, ampapi.NonRetryableError("library: Replay next URL must start with /v1/me/music-summaries/")
	}
	if strings.Contains(u.Path, "..") || strings.Contains(u.EscapedPath(), "..") {
		return nil, ampapi.NonRetryableError("library: Replay next URL must not contain path traversal")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == ".." || seg == "." {
			return nil, ampapi.NonRetryableError("library: Replay next URL must not contain dot segments")
		}
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if trimmed == "" || path.Clean(u.Path) != trimmed {
		return nil, ampapi.NonRetryableError("library: Replay next URL must be canonical")
	}
	if strings.HasSuffix(trimmed, "/view/year-summary-comparison") {
		return nil, ampapi.NonRetryableError("library: standalone year-summary-comparison view is unsupported by Apple Music; read it from ReplayYear")
	}
	return u, nil
}

func replayViewMaxLimit(view string) int {
	if strings.HasPrefix(view, "top-songs") {
		return replayMaxSongsViewLimit
	}
	return replayMaxOtherViewLimit
}

func applyReplayViewQueryDefaults(params url.Values, periodID, view string) {
	setIfAbsent := func(k, v string) {
		if !params.Has(k) {
			params.Set(k, v)
		}
	}
	setIfAbsent("omit[resource]", "autos")
	isYear := strings.HasPrefix(periodID, "year-")
	switch view {
	case "top-songs":
		setIfAbsent("include[song-period-summaries]", "song")
		if isYear {
			setIfAbsent("extend[song-period-summaries]", "peakMonth")
		}
	case "top-songs-for-months":
		setIfAbsent("include[monthly-song-period-summaries]", "song")
	case "top-artists", "top-artists-for-months", "all-time-top-artists":
		setIfAbsent("include[artist-period-summaries]", "artist")
		setIfAbsent("extend[artists]", "inFavorites")
		if isYear && view == "top-artists" {
			setIfAbsent("extend[artist-period-summaries]", "insightKinds,firstListenYear,insightHistory")
		}
	case "top-albums", "top-albums-for-months":
		if isYear && view == "top-albums" {
			setIfAbsent("include[album-period-summaries]", "album,top-song")
		} else {
			setIfAbsent("include[album-period-summaries]", "album")
		}
	case "top-genres":
		setIfAbsent("include[genre-period-summaries]", "genre")
		setIfAbsent("extend[genre-period-summaries]", "insightKinds")
	case "top-playlists":
		setIfAbsent("include[playlist-period-summaries]", "playlist")
		setIfAbsent("extend[playlists]", "artistNames")
	case "top-stations":
		setIfAbsent("include[station-period-summaries]", "station")
	}
}

func replayMilestoneView(year int) string {
	if year >= time.Now().Year() {
		return "achieved-and-in-progress-milestones"
	}
	return "achieved-milestones"
}

func isDowngradableHighlightsError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var reqErr *ampapi.RequestError
	if !errors.As(err, &reqErr) {
		return false
	}
	if reqErr.StatusCode == http.StatusNotFound {
		return true
	}
	return reqErr.StatusCode >= 500 && reqErr.StatusCode < 600 && reqErr.StatusCode != http.StatusNotImplemented
}

func isMilestoneView(view string) bool {
	return view == "milestones" || view == "achieved-milestones" || view == "achieved-and-in-progress-milestones"
}

func isByMonthView(view string) bool {
	return view == "top-artist-by-month" || view == "top-song-by-month" || view == "top-album-by-month"
}

func isASCIIAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Private Wire Schema & Parsing (isolated from shared ampapi.Resource)
// ---------------------------------------------------------------------------

// flexInt decodes a JSON integer or numeric string (Apple encodes "year" as
// int on music-summaries and as string "2026" on period summaries and views).
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return err
		}
		*f = flexInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexInt(n)
	return nil
}

type replayDocument struct {
	Data      []*replayResource                     `json:"data"`
	Next      string                                `json:"next"`
	Href      string                                `json:"href"`
	Resources map[string]map[string]*replayResource `json:"resources"`
	Meta      *replayDocumentMeta                   `json:"meta"`
}

type replayDocumentMeta struct {
	LatestYear  int  `json:"latestYear"`
	IsEndOfYear bool `json:"isEndOfYear"`
	Count       int  `json:"count"`
	Total       int  `json:"total"`
}

type replayResource struct {
	ID            string                         `json:"id"`
	Type          string                         `json:"type"`
	Href          string                         `json:"href"`
	Attributes    *replayAttributes              `json:"attributes"`
	Relationships map[string]*replayRelationship `json:"relationships"`
	Views         map[string]*replayViewWire     `json:"views"`
	Meta          *replayResourceMeta            `json:"meta"`
}

type replayResourceMeta struct {
	Default       bool                     `json:"default"`
	Months        []int                    `json:"months"`
	Views         *replayViewsOrderWire    `json:"views"`
	HighlightReel *replayHighlightReelWire `json:"highlightReel"`
}

type replayViewsOrderWire struct {
	Order []string `json:"order"`
}

type replayHighlightReelWire struct {
	Title    string `json:"title"`
	CTATitle string `json:"ctaTitle"`
	URL      string `json:"url"`
	Artwork  *struct {
		DesktopFlavor *ampapi.Artwork `json:"desktopFlavor"`
		MobileFlavor  *ampapi.Artwork `json:"mobileFlavor"`
	} `json:"artwork"`
}

type replayRelationship struct {
	Href string            `json:"href"`
	Next string            `json:"next"`
	Data []*replayResource `json:"data"`
	Meta *struct {
		Title string `json:"title"`
	} `json:"meta"`
}

type replayViewWire struct {
	Href       string            `json:"href"`
	Next       string            `json:"next"`
	Data       []*replayResource `json:"data"`
	Attributes *struct {
		Title      string                    `json:"title"`
		ShortTitle string                    `json:"shortTitle"`
		Subtitle   string                    `json:"subtitle"`
		Year       flexInt                   `json:"year"`
		PriorYear  flexInt                   `json:"priorYear"`
		Highlights []replayViewHighlightWire `json:"highlights"`
	} `json:"attributes"`
	Meta *struct {
		Count           int                         `json:"count"`
		Types           []string                    `json:"types"`
		ComparisonOrder []replayComparisonOrderWire `json:"comparisonOrder"`
	} `json:"meta"`
}

type replayViewHighlightWire struct {
	Kind        string `json:"kind"`
	CurrentYear int    `json:"currentYear"`
	PastYear    int    `json:"pastYear"`
}

type replayComparisonOrderWire struct {
	Type  string `json:"type"`
	Title string `json:"title"`
}

type replayArtworkFlavor struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type replayArtwork struct {
	URL         string               `json:"url"`
	Width       int                  `json:"width"`
	Height      int                  `json:"height"`
	BgColor     string               `json:"bgColor"`
	TextColor1  string               `json:"textColor1"`
	TextColor2  string               `json:"textColor2"`
	TextColor3  string               `json:"textColor3"`
	TextColor4  string               `json:"textColor4"`
	DarkFlavor  *replayArtworkFlavor `json:"darkFlavor"`
	LightFlavor *replayArtworkFlavor `json:"lightFlavor"`
}

func (a *replayArtwork) colors() ampapi.ArtworkColors {
	if a == nil {
		return ampapi.ArtworkColors{}
	}
	return ampapi.ArtworkColors{
		BgColor:    a.BgColor,
		TextColor1: a.TextColor1,
		TextColor2: a.TextColor2,
		TextColor3: a.TextColor3,
		TextColor4: a.TextColor4,
	}
}

type replayStreakWire struct {
	LengthInDays int    `json:"lengthInDays"`
	StartDate    string `json:"startDate"`
	EndDate      string `json:"endDate"`
}

type replayEditorialTagWire struct {
	Tag       string  `json:"tag"`
	Frequency float64 `json:"frequency"`
}

type replayInsightHistoryWire struct {
	Kind            string `json:"kind"`
	AchievedYears   []int  `json:"achievedYears"`
	OccurrenceCount int    `json:"occurrenceCount"`
}

type replayAttributes struct {
	// music-summaries fields
	Period                          string                   `json:"period"`
	Year                            flexInt                  `json:"year"`
	Month                           int                      `json:"month"`
	Name                            string                   `json:"name"`
	Description                     *ampapi.EditorialNotes   `json:"description"`
	ListenTimeInMinutes             int                      `json:"listenTimeInMinutes"`
	PreviousYearListenTimeInMinutes int                      `json:"previousYearListenTimeInMinutes"`
	DailyAverageListenTimeInMinutes int                      `json:"dailyAverageListenTimeInMinutes"`
	UniqueSongCount                 int                      `json:"uniqueSongCount"`
	UniqueArtistCount               int                      `json:"uniqueArtistCount"`
	UniqueAlbumCount                int                      `json:"uniqueAlbumCount"`
	UniqueGenreCount                int                      `json:"uniqueGenreCount"`
	UniquePlaylistCount             int                      `json:"uniquePlaylistCount"`
	UniqueStationCount              int                      `json:"uniqueStationCount"`
	TopSongCount                    int                      `json:"topSongCount"`
	AchievedMilestoneCount          int                      `json:"achievedMilestoneCount"`
	ListeningStreaks                []replayStreakWire       `json:"listeningStreaks"`
	EditorialTags                   []replayEditorialTagWire `json:"editorialTags"`

	// period summary fields
	PlayCount       int                        `json:"playCount"`
	FirstPlayed     string                     `json:"firstPlayed"`
	LastPlayed      string                     `json:"lastPlayed"`
	PeakMonth       int                        `json:"peakMonth"`
	FirstListenYear int                        `json:"firstListenYear"`
	InsightKinds    []string                   `json:"insightKinds"`
	InsightHistory  []replayInsightHistoryWire `json:"insightHistory"`
	GenreName       string                     `json:"genreName"`
	ParentID        string                     `json:"parentId"`
	ParentName      string                     `json:"parentName"`

	// milestone fields
	Kind        string            `json:"kind"`
	Status      string            `json:"status"`
	Value       ampapi.FlexString `json:"value"`
	DateReached string            `json:"dateReached"`

	// catalog resource fields
	ArtistName       string                                `json:"artistName"`
	CuratorName      string                                `json:"curatorName"`
	ArtistNames      string                                `json:"artistNames"`
	AlbumName        string                                `json:"albumName"`
	PlaylistType     string                                `json:"playlistType"`
	URL              string                                `json:"url"`
	ContentRating    string                                `json:"contentRating"`
	GenreNames       []string                              `json:"genreNames"`
	InFavorites      bool                                  `json:"inFavorites"`
	Artwork          *replayArtwork                        `json:"artwork"`
	Previews         []ampapi.Preview                      `json:"previews"`
	EditorialArtwork map[string]*ampapi.Artwork            `json:"editorialArtwork"`
	EditorialVideo   map[string]*ampapi.EditorialVideoClip `json:"editorialVideo"`
}

func (r *replayResource) attrs() *replayAttributes {
	if r == nil || r.Attributes == nil {
		return &replayAttributes{}
	}
	return r.Attributes
}

func (r *replayResource) rel(name string) *replayRelationship {
	if r == nil || r.Relationships == nil {
		return nil
	}
	return r.Relationships[name]
}

func (d *replayDocument) resolve(ref *replayResource) *replayResource {
	if ref == nil {
		return nil
	}
	if d != nil && ref.Type != "" && ref.ID != "" {
		if byID := d.Resources[ref.Type]; byID != nil {
			if full := byID[ref.ID]; full != nil {
				return full
			}
		}
	}
	return ref
}

func replayDescription(n *ampapi.EditorialNotes) string {
	if n == nil {
		return ""
	}
	return strings.TrimSpace(n.Long())
}

func parseReplayPeriod(doc *replayDocument) (ReplayPeriod, error) {
	if doc == nil || len(doc.Data) == 0 {
		return ReplayPeriod{}, ErrReplayUnavailable
	}
	root := doc.resolve(doc.Data[0])
	if root == nil || (root.Type != "" && root.Type != "music-summaries") {
		return ReplayPeriod{}, ErrReplayUnavailable
	}

	a := root.attrs()
	p := ReplayPeriod{
		ID:                              firstNonEmpty(root.ID, doc.Data[0].ID),
		Period:                          a.Period,
		Name:                            a.Name,
		Description:                     replayDescription(a.Description),
		Year:                            int(a.Year),
		Month:                           a.Month,
		ListenTimeInMinutes:             a.ListenTimeInMinutes,
		PreviousYearListenTimeInMinutes: a.PreviousYearListenTimeInMinutes,
		DailyAverageListenTimeInMinutes: a.DailyAverageListenTimeInMinutes,
		UniqueSongCount:                 a.UniqueSongCount,
		UniqueArtistCount:               a.UniqueArtistCount,
		UniqueAlbumCount:                a.UniqueAlbumCount,
		UniqueGenreCount:                a.UniqueGenreCount,
		UniquePlaylistCount:             a.UniquePlaylistCount,
		UniqueStationCount:              a.UniqueStationCount,
		TopSongCount:                    a.TopSongCount,
		AchievedMilestoneCount:          a.AchievedMilestoneCount,
	}

	if len(a.ListeningStreaks) > 0 {
		p.ListeningStreaks = make([]ReplayStreak, 0, len(a.ListeningStreaks))
		for _, s := range a.ListeningStreaks {
			p.ListeningStreaks = append(p.ListeningStreaks, ReplayStreak{
				LengthInDays: s.LengthInDays,
				StartDate:    s.StartDate,
				EndDate:      s.EndDate,
			})
		}
	}
	if len(a.EditorialTags) > 0 {
		p.EditorialTags = make([]ReplayEditorialTag, 0, len(a.EditorialTags))
		for _, t := range a.EditorialTags {
			p.EditorialTags = append(p.EditorialTags, ReplayEditorialTag{
				Tag:       t.Tag,
				Frequency: t.Frequency,
			})
		}
	}

	if root.Meta != nil {
		if root.Meta.Views != nil && len(root.Meta.Views.Order) > 0 {
			p.ViewOrder = slices.Clone(root.Meta.Views.Order)
		}
		if hr := root.Meta.HighlightReel; hr != nil {
			meta := &ReplayHighlightReelMeta{
				Title:    cleanReplayText(hr.Title),
				CTATitle: hr.CTATitle,
				URL:      hr.URL,
			}
			if hr.Artwork != nil {
				if hr.Artwork.DesktopFlavor != nil {
					meta.DesktopArtwork = *hr.Artwork.DesktopFlavor
					meta.DesktopArtwork.URL = normalizeReplayArtworkURL(meta.DesktopArtwork.URL, false)
				}
				if hr.Artwork.MobileFlavor != nil {
					meta.MobileArtwork = *hr.Artwork.MobileFlavor
					meta.MobileArtwork.URL = normalizeReplayArtworkURL(meta.MobileArtwork.URL, false)
				}
			}
			p.HighlightReel = meta
		}
	}

	if rel := root.rel("playlist"); rel != nil && len(rel.Data) > 0 {
		p.Playlist = doc.parsePlaylistRef(rel)
	}
	if rel := root.rel("highest-milestones"); rel != nil && len(rel.Data) > 0 {
		p.HighestMilestones = doc.parseMilestones(rel.Data)
	}

	for name, vw := range root.Views {
		if vw == nil {
			continue
		}
		switch name {
		case "top-songs", "top-songs-for-months":
			p.TopSongs = doc.parseView(name, vw)
		case "top-artists", "top-artists-for-months":
			p.TopArtists = doc.parseView(name, vw)
		case "top-albums", "top-albums-for-months":
			p.TopAlbums = doc.parseView(name, vw)
		case "top-genres":
			p.TopGenres = doc.parseView(name, vw)
		case "top-playlists":
			p.TopPlaylists = doc.parseView(name, vw)
		case "top-stations":
			p.TopStations = doc.parseView(name, vw)
		case "top-artist-by-month":
			p.TopArtistByMonth = doc.parseView(name, vw)
		case "top-song-by-month":
			p.TopSongByMonth = doc.parseView(name, vw)
		case "top-album-by-month":
			p.TopAlbumByMonth = doc.parseView(name, vw)
		case "achieved-and-in-progress-milestones", "achieved-milestones", "milestones":
			if p.Milestones == nil || name == "achieved-and-in-progress-milestones" {
				p.Milestones = doc.parseView(name, vw)
			}
		case "year-summary-comparison":
			p.YearComparison = doc.parseYearComparison(vw)
		case "all-time-top-artists":
			p.AllTimeTopArtists = doc.parseViewEntries(vw.Data, 0)
		}
	}
	return p, nil
}

func (d *replayDocument) parseView(name string, vw *replayViewWire) *ReplayView {
	v := &ReplayView{
		Name: name,
		Next: vw.Next,
		Href: vw.Href,
	}
	if vw.Attributes != nil {
		v.Title = vw.Attributes.Title
		v.ShortTitle = vw.Attributes.ShortTitle
		v.Subtitle = vw.Attributes.Subtitle
		if len(vw.Attributes.Highlights) > 0 {
			v.Highlights = make([]ReplayViewHighlight, 0, len(vw.Attributes.Highlights))
			for _, h := range vw.Attributes.Highlights {
				v.Highlights = append(v.Highlights, ReplayViewHighlight{
					Kind:        h.Kind,
					CurrentYear: h.CurrentYear,
					PastYear:    h.PastYear,
				})
			}
		}
	}
	if vw.Meta != nil {
		v.Count = vw.Meta.Count
	}
	switch {
	case isMilestoneView(name):
		v.Milestones = d.parseMilestones(vw.Data)
	case isByMonthView(name):
		v.Items = d.parseByMonthEntries(vw.Data, 0)
	default:
		v.Items = d.parseViewEntries(vw.Data, 0)
	}
	return v
}

func (d *replayDocument) parseViewEntries(refs []*replayResource, baseOffset int) []ReplayEntry {
	out := make([]ReplayEntry, 0, len(refs))
	for i, ref := range refs {
		if ref == nil {
			continue
		}
		entry, ok := d.parseEntry(ref, baseOffset+i+1)
		if !ok {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (d *replayDocument) parseByMonthEntries(refs []*replayResource, baseOffset int) []ReplayEntry {
	out := make([]ReplayEntry, 0, len(refs))
	byKey := make(map[string]int, len(refs))
	for _, ref := range refs {
		if ref == nil {
			continue
		}
		res := d.resolve(ref)
		var months []int
		if ref.Meta != nil && len(ref.Meta.Months) > 0 {
			months = slices.Clone(ref.Meta.Months)
		} else if res != nil && res.Meta != nil && len(res.Meta.Months) > 0 {
			months = slices.Clone(res.Meta.Months)
		}
		media := d.parseMediaRef(ref, "")
		if media.ID != "" {
			key := media.Type + ":" + media.ID
			if idx, exists := byKey[key]; exists {
				out[idx].Months = mergeSortedInts(out[idx].Months, months)
				continue
			}
			byKey[key] = len(out)
		}
		out = append(out, ReplayEntry{
			Rank:   baseOffset + len(out) + 1,
			Months: mergeSortedInts(nil, months),
			Item:   media,
		})
	}
	return out
}

func (d *replayDocument) parseEntry(ref *replayResource, rank int) (ReplayEntry, bool) {
	if ref == nil {
		return ReplayEntry{}, false
	}
	res := d.resolve(ref)
	if res == nil {
		return ReplayEntry{}, false
	}
	if res.ID == "" && res.Attributes == nil {
		return ReplayEntry{}, false
	}
	a := res.attrs()
	entry := ReplayEntry{
		SummaryID:           firstNonEmpty(res.ID, ref.ID),
		Rank:                rank,
		Year:                int(a.Year),
		ListenTimeInMinutes: a.ListenTimeInMinutes,
		PlayCount:           a.PlayCount,
		PeakMonth:           a.PeakMonth,
		FirstListenYear:     a.FirstListenYear,
		FirstPlayed:         a.FirstPlayed,
		LastPlayed:          a.LastPlayed,
		GenreName:           a.GenreName,
		InsightKinds:        slices.Clone(a.InsightKinds),
	}
	if len(a.InsightHistory) > 0 {
		entry.InsightHistory = make([]ReplayInsightHistory, 0, len(a.InsightHistory))
		for _, ih := range a.InsightHistory {
			entry.InsightHistory = append(entry.InsightHistory, ReplayInsightHistory{
				Kind:            ih.Kind,
				AchievedYears:   slices.Clone(ih.AchievedYears),
				OccurrenceCount: ih.OccurrenceCount,
			})
		}
	}

	switch res.Type {
	case "song-period-summaries", "monthly-song-period-summaries":
		entry.Item = d.firstMediaRef(res.rel("song"), "songs")
	case "artist-period-summaries":
		entry.Item = d.firstMediaRef(res.rel("artist"), "artists")
	case "album-period-summaries":
		albumRel := res.rel("album")
		entry.Item = d.firstMediaRef(albumRel, "albums")
		if topSongRel := res.rel("top-song"); topSongRel != nil && len(topSongRel.Data) > 0 {
			ts := d.parseMediaRef(topSongRel.Data[0], "songs")
			if !ts.Unavailable {
				entry.TopSong = &ts
			}
		}
		if albumRel != nil && len(albumRel.Data) > 0 {
			if albumRes := d.resolve(albumRel.Data[0]); albumRes != nil {
				if tracksRel := albumRes.rel("tracks"); tracksRel != nil && len(tracksRel.Data) > 0 {
					entry.TrackPreviews = d.mediaRefsFromRel(tracksRel, "songs")
				}
			}
		}
	case "genre-period-summaries":
		genreRel := res.rel("genre")
		entry.Item = d.firstMediaRef(genreRel, "genres")
		if genreRel != nil && len(genreRel.Data) > 0 {
			if gr := d.resolve(genreRel.Data[0]); gr != nil {
				ga := gr.attrs()
				entry.GenreID = gr.ID
				entry.GenreName = firstNonEmpty(entry.GenreName, ga.Name)
				entry.ParentID = ga.ParentID
				entry.ParentName = ga.ParentName
			}
		}
	case "playlist-period-summaries":
		plRel := res.rel("playlist")
		entry.Item = d.firstMediaRef(plRel, "playlists")
		if plRel != nil && len(plRel.Data) > 0 {
			if pr := d.resolve(plRel.Data[0]); pr != nil {
				pa := pr.attrs()
				entry.ArtistNames = pa.ArtistNames
				entry.PlaylistType = pa.PlaylistType
			}
		}
	case "station-period-summaries":
		entry.Item = d.firstMediaRef(res.rel("station"), "stations")
	default:
		// Direct catalog resource fallback (e.g. direct song/artist/album).
		entry.SummaryID = ""
		entry.Item = d.parseMediaRef(ref, res.Type)
	}
	return entry, true
}

func (d *replayDocument) parseYearComparison(vw *replayViewWire) *ReplayYearComparison {
	if vw == nil {
		return nil
	}
	comp := &ReplayYearComparison{}
	if vw.Attributes != nil {
		comp.Title = cleanReplayText(vw.Attributes.Title)
		comp.Year = int(vw.Attributes.Year)
		comp.PriorYear = int(vw.Attributes.PriorYear)
	}

	type pair struct {
		current *ReplayEntry
		prior   *ReplayEntry
		seen    int
	}
	byType := make(map[string]*pair, 3)
	for _, ref := range vw.Data {
		if ref == nil || ref.Type == "" {
			continue
		}
		p := byType[ref.Type]
		if p == nil {
			p = &pair{}
			byType[ref.Type] = p
		}
		slot := p.seen
		p.seen++

		entry, ok := d.parseEntry(ref, 1)
		if !ok {
			continue
		}
		entryCopy := entry
		switch {
		case comp.Year > 0 && entry.Year == comp.Year && p.current == nil:
			p.current = &entryCopy
		case comp.PriorYear > 0 && entry.Year == comp.PriorYear && p.prior == nil:
			p.prior = &entryCopy
		case slot == 0 && p.current == nil:
			p.current = &entryCopy
		case p.prior == nil:
			p.prior = &entryCopy
		}
	}

	order := []replayComparisonOrderWire{
		{Type: "artist-period-summaries"},
		{Type: "song-period-summaries"},
		{Type: "album-period-summaries"},
	}
	if vw.Meta != nil && len(vw.Meta.ComparisonOrder) > 0 {
		order = vw.Meta.ComparisonOrder
	}
	for _, spec := range order {
		p := byType[spec.Type]
		if p == nil || (p.current == nil && p.prior == nil) {
			continue
		}
		comp.Cards = append(comp.Cards, ReplayComparisonCard{
			Type:    spec.Type,
			Title:   cleanReplayText(spec.Title),
			Current: p.current,
			Prior:   p.prior,
		})
	}
	if len(comp.Cards) == 0 && comp.Title == "" {
		return nil
	}
	return comp
}

func (d *replayDocument) parsePlaylistRef(rel *replayRelationship) *ReplayPlaylistRef {
	if rel == nil || len(rel.Data) == 0 || rel.Data[0] == nil {
		return nil
	}
	res := d.resolve(rel.Data[0])
	if res == nil {
		return nil
	}
	a := res.attrs()
	ref := &ReplayPlaylistRef{
		ID:           firstNonEmpty(res.ID, rel.Data[0].ID),
		Name:         a.Name,
		ArtistNames:  a.ArtistNames,
		PlaylistType: a.PlaylistType,
		URL:          a.URL,
	}
	if rel.Meta != nil {
		ref.Title = rel.Meta.Title
	}
	if a.Artwork != nil {
		ref.ArtworkURL = normalizeReplayArtworkURL(a.Artwork.URL, false)
		ref.ArtworkColors = a.Artwork.colors()
	}
	if a.EditorialArtwork != nil {
		if w := a.EditorialArtwork["superHeroWide"]; w != nil {
			ref.SuperHeroWideURL = normalizeReplayArtworkURL(w.URL, false)
		}
		if t := a.EditorialArtwork["superHeroTall"]; t != nil {
			ref.SuperHeroTallURL = normalizeReplayArtworkURL(t.URL, false)
		}
	}
	square, wide, tall, preview := extractEditorialVideos(a.EditorialVideo)
	ref.SquareVideoURL = square
	ref.WideVideoURL = wide
	ref.TallVideoURL = tall
	ref.VideoPreviewURL = normalizeReplayArtworkURL(preview, false)
	return ref
}

func (d *replayDocument) parseMilestones(refs []*replayResource) []ReplayMilestone {
	out := make([]ReplayMilestone, 0, len(refs))
	for _, ref := range refs {
		res := d.resolve(ref)
		if res == nil {
			continue
		}
		out = append(out, parseMilestone(res))
	}
	return out
}

func parseMilestone(res *replayResource) ReplayMilestone {
	a := res.attrs()
	m := ReplayMilestone{
		ID:                  res.ID,
		Href:                res.Href,
		Kind:                a.Kind,
		Status:              a.Status,
		Name:                a.Name,
		Value:               string(a.Value),
		DateReached:         a.DateReached,
		ListenTimeInMinutes: a.ListenTimeInMinutes,
	}
	if a.Artwork != nil {
		if a.Artwork.DarkFlavor != nil {
			m.ArtworkDarkURL = normalizeReplayArtworkURL(a.Artwork.DarkFlavor.URL, false)
		}
		if a.Artwork.LightFlavor != nil {
			m.ArtworkLightURL = normalizeReplayArtworkURL(a.Artwork.LightFlavor.URL, false)
		}
	}
	return m
}

func (d *replayDocument) firstMediaRef(rel *replayRelationship, fallbackType string) ReplayMediaRef {
	if rel == nil || len(rel.Data) == 0 || rel.Data[0] == nil {
		return ReplayMediaRef{Type: fallbackType, Unavailable: true}
	}
	return d.parseMediaRef(rel.Data[0], fallbackType)
}

func (d *replayDocument) mediaRefsFromRel(rel *replayRelationship, fallbackType string) []ReplayMediaRef {
	if rel == nil || len(rel.Data) == 0 {
		return nil
	}
	out := make([]ReplayMediaRef, 0, len(rel.Data))
	for _, ref := range rel.Data {
		if ref == nil {
			continue
		}
		out = append(out, d.parseMediaRef(ref, fallbackType))
	}
	return out
}

func (d *replayDocument) parseMediaRef(ref *replayResource, fallbackType string) ReplayMediaRef {
	if ref == nil {
		return ReplayMediaRef{Type: fallbackType, Unavailable: true}
	}
	res := d.resolve(ref)
	if res == nil || res.Attributes == nil {
		return ReplayMediaRef{
			ID:          ref.ID,
			Type:        firstNonEmpty(ref.Type, fallbackType),
			Unavailable: true,
		}
	}
	a := res.Attributes
	square, wide, tall, videoPreview := extractEditorialVideos(a.EditorialVideo)
	out := ReplayMediaRef{
		ID:              firstNonEmpty(res.ID, ref.ID),
		Type:            firstNonEmpty(res.Type, ref.Type, fallbackType),
		Name:            a.Name,
		ArtistName:      firstNonEmpty(a.ArtistName, a.CuratorName),
		AlbumName:       a.AlbumName,
		URL:             a.URL,
		ContentRating:   a.ContentRating,
		SquareVideoURL:  square,
		WideVideoURL:    wide,
		TallVideoURL:    tall,
		VideoPreviewURL: normalizeReplayArtworkURL(videoPreview, false),
		GenreNames:      slices.Clone(a.GenreNames),
		InFavorites:     a.InFavorites,
	}
	if a.Artwork != nil {
		out.ArtworkURL = normalizeReplayArtworkURL(a.Artwork.URL, out.Type == "artists")
		out.ArtworkColors = a.Artwork.colors()
	}
	for _, p := range a.Previews {
		if u := strings.TrimSpace(p.URL); u != "" {
			out.PreviewURL = u
			break
		}
	}
	return out
}

func extractEditorialVideos(ev map[string]*ampapi.EditorialVideoClip) (square, wide, tall, preview string) {
	if len(ev) == 0 {
		return "", "", "", ""
	}
	pick := func(keys ...string) (string, string) {
		for _, k := range keys {
			clip := ev[k]
			if clip == nil || clip.Video == "" {
				continue
			}
			pf := ""
			if clip.PreviewFrame != nil {
				pf = clip.PreviewFrame.URL
			}
			return clip.Video, pf
		}
		return "", ""
	}
	var pSq, pWide, pTall string
	square, pSq = pick("motionArtistSquare1x1", "motionSquareVideo1x1", "motionDetailSquare")
	wide, pWide = pick("motionWideVideo21x9", "motionArtistWide16x9", "motionArtistFullscreen16x9", "motionMediumVideo16x9", "motionArtistSingular16x9")
	tall, pTall = pick("motionTallVideo3x4", "motionDetailTall")
	preview = firstNonEmpty(pSq, pWide, pTall)
	return square, wide, tall, preview
}

// ---------------------------------------------------------------------------
// Merge Page + Highlights for ReplayYear
// ---------------------------------------------------------------------------

func mergeReplayPeriods(page, hi ReplayPeriod) ReplayPeriod {
	out := page
	if out.Name == "" {
		out.Name = hi.Name
	}
	if out.Description == "" {
		out.Description = hi.Description
	}
	if out.ListenTimeInMinutes == 0 {
		out.ListenTimeInMinutes = hi.ListenTimeInMinutes
	}
	if hi.PreviousYearListenTimeInMinutes > 0 {
		out.PreviousYearListenTimeInMinutes = hi.PreviousYearListenTimeInMinutes
	}
	if hi.DailyAverageListenTimeInMinutes > 0 {
		out.DailyAverageListenTimeInMinutes = hi.DailyAverageListenTimeInMinutes
	}
	if out.UniqueSongCount == 0 {
		out.UniqueSongCount = hi.UniqueSongCount
	}
	if out.UniqueArtistCount == 0 {
		out.UniqueArtistCount = hi.UniqueArtistCount
	}
	if out.UniqueAlbumCount == 0 {
		out.UniqueAlbumCount = hi.UniqueAlbumCount
	}
	if out.UniqueGenreCount == 0 {
		out.UniqueGenreCount = hi.UniqueGenreCount
	}
	if out.UniquePlaylistCount == 0 {
		out.UniquePlaylistCount = hi.UniquePlaylistCount
	}
	if out.UniqueStationCount == 0 {
		out.UniqueStationCount = hi.UniqueStationCount
	}
	if out.TopSongCount == 0 {
		out.TopSongCount = hi.TopSongCount
	}
	if hi.AchievedMilestoneCount > 0 {
		out.AchievedMilestoneCount = hi.AchievedMilestoneCount
	}
	if len(hi.ListeningStreaks) > 0 {
		out.ListeningStreaks = hi.ListeningStreaks
	}
	if len(hi.EditorialTags) > 0 {
		out.EditorialTags = hi.EditorialTags
	}
	if len(out.ViewOrder) == 0 && len(hi.ViewOrder) > 0 {
		out.ViewOrder = hi.ViewOrder
	}
	if len(hi.HighestMilestones) > 0 {
		out.HighestMilestones = hi.HighestMilestones
	}
	if len(hi.AllTimeTopArtists) > 0 {
		out.AllTimeTopArtists = hi.AllTimeTopArtists
	}
	out.Playlist = mergePlaylistRef(out.Playlist, hi.Playlist)

	out.TopSongs = mergeReplayView(out.TopSongs, hi.TopSongs)
	out.TopArtists = mergeReplayView(out.TopArtists, hi.TopArtists)
	out.TopAlbums = mergeReplayView(out.TopAlbums, hi.TopAlbums)
	out.TopGenres = mergeReplayView(out.TopGenres, hi.TopGenres)
	out.TopPlaylists = mergeReplayView(out.TopPlaylists, hi.TopPlaylists)
	out.TopStations = mergeReplayView(out.TopStations, hi.TopStations)
	return out
}

func mergePlaylistRef(page, hi *ReplayPlaylistRef) *ReplayPlaylistRef {
	if page == nil {
		return hi
	}
	if hi == nil {
		return page
	}
	cp := *page
	cp.Name = firstNonEmpty(cp.Name, hi.Name)
	cp.Title = firstNonEmpty(cp.Title, hi.Title)
	cp.ArtistNames = firstNonEmpty(cp.ArtistNames, hi.ArtistNames)
	cp.PlaylistType = firstNonEmpty(cp.PlaylistType, hi.PlaylistType)
	cp.URL = firstNonEmpty(cp.URL, hi.URL)
	cp.ArtworkURL = firstNonEmpty(cp.ArtworkURL, hi.ArtworkURL)
	if cp.ArtworkColors == (ampapi.ArtworkColors{}) {
		cp.ArtworkColors = hi.ArtworkColors
	}
	cp.SuperHeroWideURL = firstNonEmpty(cp.SuperHeroWideURL, hi.SuperHeroWideURL)
	cp.SuperHeroTallURL = firstNonEmpty(cp.SuperHeroTallURL, hi.SuperHeroTallURL)
	cp.SquareVideoURL = firstNonEmpty(cp.SquareVideoURL, hi.SquareVideoURL)
	cp.WideVideoURL = firstNonEmpty(cp.WideVideoURL, hi.WideVideoURL)
	cp.TallVideoURL = firstNonEmpty(cp.TallVideoURL, hi.TallVideoURL)
	cp.VideoPreviewURL = firstNonEmpty(cp.VideoPreviewURL, hi.VideoPreviewURL)
	return &cp
}

func mergeReplayView(page, hi *ReplayView) *ReplayView {
	if page == nil {
		return hi
	}
	if hi == nil {
		return page
	}
	out := *page
	out.Name = firstNonEmpty(out.Name, hi.Name)
	out.Title = firstNonEmpty(out.Title, hi.Title)
	out.ShortTitle = firstNonEmpty(out.ShortTitle, hi.ShortTitle)
	out.Subtitle = firstNonEmpty(out.Subtitle, hi.Subtitle)
	out.Href = firstNonEmpty(out.Href, hi.Href)
	if len(out.Highlights) == 0 && len(hi.Highlights) > 0 {
		out.Highlights = hi.Highlights
	}
	if hi.Count > out.Count {
		out.Count = hi.Count
	}

	// Prefer the richer slice (Highlights typically returns full view caps with
	// peakMonth/firstListenYear/insights/topSong/previews), while enriching each
	// entry with fields from the companion response (inFavorites, artistNames, etc.).
	if len(hi.Items) >= len(page.Items) && len(hi.Items) > 0 {
		byKey := indexReplayEntries(page.Items)
		merged := make([]ReplayEntry, len(hi.Items))
		for i, item := range hi.Items {
			if p, ok := lookupReplayEntry(byKey, item); ok {
				merged[i] = mergeReplayEntry(item, p)
			} else {
				merged[i] = item
			}
			merged[i].Rank = i + 1
		}
		out.Items = merged
		out.Next = hi.Next
	} else if len(page.Items) > 0 {
		byKey := indexReplayEntries(hi.Items)
		merged := make([]ReplayEntry, len(page.Items))
		for i, item := range page.Items {
			if h, ok := lookupReplayEntry(byKey, item); ok {
				merged[i] = mergeReplayEntry(h, item)
			} else {
				merged[i] = item
			}
			merged[i].Rank = i + 1
		}
		out.Items = merged
		out.Next = page.Next
	}
	if len(out.Items) > out.Count {
		out.Count = len(out.Items)
	}
	return &out
}

func indexReplayEntries(items []ReplayEntry) map[string]ReplayEntry {
	m := make(map[string]ReplayEntry, len(items)*2)
	for _, it := range items {
		if it.SummaryID != "" {
			m["s:"+it.SummaryID] = it
		}
		if it.Item.ID != "" {
			m["i:"+it.Item.Type+":"+it.Item.ID] = it
		}
	}
	return m
}

func lookupReplayEntry(m map[string]ReplayEntry, target ReplayEntry) (ReplayEntry, bool) {
	if target.SummaryID != "" {
		if v, ok := m["s:"+target.SummaryID]; ok {
			return v, true
		}
	}
	if target.Item.ID != "" {
		if v, ok := m["i:"+target.Item.Type+":"+target.Item.ID]; ok {
			return v, true
		}
	}
	return ReplayEntry{}, false
}

// mergeReplayEntry combines primary (Highlights) and secondary (Page) entries.
func mergeReplayEntry(primary, secondary ReplayEntry) ReplayEntry {
	out := primary
	out.SummaryID = firstNonEmpty(out.SummaryID, secondary.SummaryID)
	if out.Year == 0 {
		out.Year = secondary.Year
	}
	if out.ListenTimeInMinutes == 0 {
		out.ListenTimeInMinutes = secondary.ListenTimeInMinutes
	}
	if out.PlayCount == 0 {
		out.PlayCount = secondary.PlayCount
	}
	if out.PeakMonth == 0 {
		out.PeakMonth = secondary.PeakMonth
	}
	if out.FirstListenYear == 0 {
		out.FirstListenYear = secondary.FirstListenYear
	}
	out.FirstPlayed = firstNonEmpty(out.FirstPlayed, secondary.FirstPlayed)
	out.LastPlayed = firstNonEmpty(out.LastPlayed, secondary.LastPlayed)
	out.GenreID = firstNonEmpty(out.GenreID, secondary.GenreID)
	out.GenreName = firstNonEmpty(out.GenreName, secondary.GenreName)
	out.ParentID = firstNonEmpty(out.ParentID, secondary.ParentID)
	out.ParentName = firstNonEmpty(out.ParentName, secondary.ParentName)
	out.ArtistNames = firstNonEmpty(out.ArtistNames, secondary.ArtistNames)
	out.PlaylistType = firstNonEmpty(out.PlaylistType, secondary.PlaylistType)
	if len(out.InsightKinds) == 0 && len(secondary.InsightKinds) > 0 {
		out.InsightKinds = secondary.InsightKinds
	}
	if len(out.InsightHistory) == 0 && len(secondary.InsightHistory) > 0 {
		out.InsightHistory = secondary.InsightHistory
	}
	if out.TopSong == nil && secondary.TopSong != nil {
		out.TopSong = secondary.TopSong
	}
	if len(out.TrackPreviews) == 0 && len(secondary.TrackPreviews) > 0 {
		out.TrackPreviews = secondary.TrackPreviews
	}
	out.Item = mergeMediaRef(out.Item, secondary.Item)
	return out
}

func mergeMediaRef(primary, secondary ReplayMediaRef) ReplayMediaRef {
	if primary.Unavailable && !secondary.Unavailable {
		return secondary
	}
	out := primary
	out.ID = firstNonEmpty(out.ID, secondary.ID)
	out.Type = firstNonEmpty(out.Type, secondary.Type)
	out.Name = firstNonEmpty(out.Name, secondary.Name)
	out.ArtistName = firstNonEmpty(out.ArtistName, secondary.ArtistName)
	out.AlbumName = firstNonEmpty(out.AlbumName, secondary.AlbumName)
	out.URL = firstNonEmpty(out.URL, secondary.URL)
	out.ArtworkURL = firstNonEmpty(out.ArtworkURL, secondary.ArtworkURL)
	out.PreviewURL = firstNonEmpty(out.PreviewURL, secondary.PreviewURL)
	out.ContentRating = firstNonEmpty(out.ContentRating, secondary.ContentRating)
	out.SquareVideoURL = firstNonEmpty(out.SquareVideoURL, secondary.SquareVideoURL)
	out.WideVideoURL = firstNonEmpty(out.WideVideoURL, secondary.WideVideoURL)
	out.TallVideoURL = firstNonEmpty(out.TallVideoURL, secondary.TallVideoURL)
	out.VideoPreviewURL = firstNonEmpty(out.VideoPreviewURL, secondary.VideoPreviewURL)
	if out.ArtworkColors == (ampapi.ArtworkColors{}) {
		out.ArtworkColors = secondary.ArtworkColors
	}
	if len(out.GenreNames) == 0 && len(secondary.GenreNames) > 0 {
		out.GenreNames = secondary.GenreNames
	}
	out.InFavorites = out.InFavorites || secondary.InFavorites
	out.Unavailable = out.Unavailable && secondary.Unavailable
	return out
}

func normalizeReplayArtworkURL(raw string, isArtist bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	crop := "bb"
	if isArtist {
		crop = "cc"
	}
	format := "jpg"
	if strings.Contains(raw, "AMRply.") || strings.Contains(raw, "share-asset") {
		format = "png"
	}
	return strings.NewReplacer("{c}", crop, "{f}", format).Replace(raw)
}

func cleanReplayText(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\n`, " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = ampapi.StripHTML(s)
	return strings.Join(strings.Fields(s), " ")
}

func mergeSortedInts(a, b []int) []int {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make([]int, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	slices.Sort(out)
	return slices.Compact(out)
}
