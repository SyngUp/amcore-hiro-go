package browse

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

const (
	defaultSearchLimit     = 21
	defaultBubbleTypes     = "activities,albums,apple-curators,artists,curators,editorial-items,music-movies,music-videos,playlists,record-labels,songs,stations,tv-episodes,uploaded-videos"
	defaultFlatSearchTypes = "songs,albums,playlists,artists"
)

var defaultSearchGroupOrder = []string{
	"top", "artist", "album", "song", "playlist",
	"radio_episode", "station", "music_video", "video_extra", "category",
	"songs", "albums", "playlists", "artists",
}

var searchGroupStyles = map[string]ShelfStyle{
	"top":           ShelfSquare,
	"artist":        ShelfCircle,
	"artists":       ShelfCircle,
	"album":         ShelfSquare,
	"albums":        ShelfSquare,
	"playlist":      ShelfSquare,
	"playlists":     ShelfSquare,
	"song":          ShelfTracks,
	"songs":         ShelfTracks,
	"music_video":   ShelfBrick,
	"video_extra":   ShelfBrick,
	"station":       ShelfSquare,
	"radio_episode": ShelfSquare,
	"category":      ShelfBrick,
}

// SearchOptions configures Client.Search, SearchSuggestions, and SearchLanding.
type SearchOptions struct {
	// Types specifies the catalog resource types to query (e.g. "songs", "albums",
	// "playlists", "artists"). When empty, defaults to Apple's full web set when
	// ServerBubbles is true, or ["songs","albums","playlists","artists"] otherwise.
	Types []string
	// Groups restricts serverBubbles search to specific group keys (e.g. "song", "album").
	Groups []string
	// ServerBubbles enables Apple's web player grouped search ("with=serverBubbles").
	ServerBubbles bool
	// Limit controls hits per group (defaults to 21 for serverBubbles, 25 otherwise).
	Limit int
	// Offset sets the pagination offset.
	Offset int
	// Language overrides the client's default language tag.
	Language string
	// MediaUserToken optionally annotates results with inLibrary status. If Apple
	// rejects the token with HTTP 401/403, Search automatically falls back to an
	// anonymous catalog search so a stale token never breaks search.
	MediaUserToken string
}

// SearchGroup is one result group returned by Search.
type SearchGroup struct {
	Key        string
	Name       string
	Style      ShelfStyle
	Items      []Item
	Next       string
	NextOffset int
}

// SearchResult holds grouped search hits, per-group next offsets, and optional
// per-group inLibrary flags (populated when MediaUserToken was accepted).
type SearchResult struct {
	Term       string
	Groups     []SearchGroup
	NextOffset map[string]int
	InLibrary  map[string]map[string]bool
}

type rawGroupList struct {
	Chart   string             `json:"chart"`
	ChartID ampapi.FlexString  `json:"chartId"`
	Name    string             `json:"name"`
	Href    string             `json:"href"`
	Next    string             `json:"next"`
	Data    []*ampapi.Resource `json:"data"`
}

type rawGroupedResponse[G any] struct {
	Results   map[string]G                           `json:"results"`
	Resources map[string]map[string]*ampapi.Resource `json:"resources"`
	Meta      *struct {
		Results struct {
			Order []string `json:"order"`
		} `json:"results"`
	} `json:"meta"`
}

func (g *rawGroupedResponse[G]) doc() *ampapi.Document {
	return &ampapi.Document{Resources: g.Resources}
}

func (g *rawGroupedResponse[G]) order() []string {
	if g == nil || g.Meta == nil {
		return nil
	}
	return g.Meta.Results.Order
}

// Search queries /v1/catalog/{storefront}/search supporting both flat typed
// search and Apple Music web player's serverBubbles grouped search. When
// opts.MediaUserToken is supplied and Apple responds 401/403, Search
// automatically retries anonymously without the user token.
func (c *Client) Search(ctx context.Context, storefront, term string, opts SearchOptions) (SearchResult, error) {
	if err := c.requireClient(); err != nil {
		return SearchResult{}, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return SearchResult{}, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	limit := opts.Limit
	if limit <= 0 {
		if opts.ServerBubbles || len(opts.Groups) > 0 {
			limit = defaultSearchLimit
		} else {
			limit = 25
		}
	}
	typesParam := defaultFlatSearchTypes
	if len(opts.Types) > 0 {
		typesParam = strings.Join(opts.Types, ",")
	} else if opts.ServerBubbles || len(opts.Groups) > 0 {
		typesParam = defaultBubbleTypes
	}

	params := url.Values{
		"term":              {term},
		"types":             {typesParam},
		"limit":             {strconv.Itoa(limit)},
		"extend":            {"artistUrl"},
		"platform":          {"web"},
		"format[resources]": {"map"},
	}
	if lang := c.resolveLang(opts.Language); lang != "" {
		params.Set("l", lang)
	}
	if opts.Offset > 0 {
		params.Set("offset", strconv.Itoa(opts.Offset))
	}
	if opts.ServerBubbles || len(opts.Groups) > 0 {
		params.Set("with", "serverBubbles")
		params.Set("art[url]", "f")
		params.Set("art[music-videos:url]", "c")
		params.Set("relate[albums]", "artists")
		params.Set("relate[songs]", "albums")
		params.Set("include[albums]", "artists")
		params.Set("include[music-videos]", "artists")
		params.Set("include[stations]", "radio-show")
		params.Set("include[songs]", "artists")
		params.Set("fields[artists]", "url,name,artwork")
		params.Set("omit[resource]", "autos")
	} else {
		if strings.Contains(typesParam, "songs") {
			params.Set("include[songs]", "albums,artists")
		}
		if strings.Contains(typesParam, "albums") {
			params.Set("include[albums]", "artists")
		}
	}
	if len(opts.Groups) > 0 {
		params.Set("groups", strings.Join(opts.Groups, ","))
	}

	path := fmt.Sprintf("/v1/catalog/%s/search", sf)
	var resp rawGroupedResponse[*rawGroupList]
	var err error
	if mut := strings.TrimSpace(opts.MediaUserToken); mut != "" {
		authedParams := cloneValues(params)
		if !opts.ServerBubbles && len(opts.Groups) == 0 {
			authedParams.Set("extend", "artistUrl,inLibrary")
		} else {
			authedParams.Set("extend[songs]", "extendedAssetUrls,inLibrary")
		}
		err = c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      path,
			Query:          authedParams,
			MediaUserToken: mut,
		}, &resp)
		if err != nil && ampapi.IsUserTokenRejected(err) {
			resp = rawGroupedResponse[*rawGroupList]{}
			err = c.api.DoJSON(ctx, ampapi.RequestOptions{
				Method:    http.MethodGet,
				PathOrURL: path,
				Query:     params,
			}, &resp)
		}
	} else {
		err = c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:    http.MethodGet,
			PathOrURL: path,
			Query:     params,
		}, &resp)
	}
	if err != nil {
		return SearchResult{}, err
	}

	order := resp.order()
	if len(order) == 0 {
		order = make([]string, 0, len(resp.Results))
		for _, k := range defaultSearchGroupOrder {
			if _, ok := resp.Results[k]; ok {
				order = append(order, k)
			}
		}
		for k := range resp.Results {
			if !slices.Contains(order, k) {
				order = append(order, k)
			}
		}
	}

	doc := resp.doc()
	res := SearchResult{
		Term:       term,
		NextOffset: make(map[string]int),
		InLibrary:  make(map[string]map[string]bool),
	}
	for _, key := range order {
		g := resp.Results[key]
		if g == nil {
			continue
		}
		items := mapItems(doc, g.Data)
		if len(items) == 0 {
			continue
		}
		style := searchGroupStyles[key]
		if style == "" {
			style = shelfStyle(items)
		}
		nextOff := parseNextOffset(g.Next, opts.Offset+limit)
		if nextOff > 0 {
			res.NextOffset[key] = nextOff
		}
		for _, ref := range g.Data {
			if r := doc.Resolve(ref); r != nil && r.Attributes != nil && r.Attrs().InLibrary {
				if res.InLibrary[key] == nil {
					res.InLibrary[key] = make(map[string]bool)
				}
				res.InLibrary[key][r.ID] = true
			}
		}
		res.Groups = append(res.Groups, SearchGroup{
			Key:        key,
			Name:       g.Name,
			Style:      style,
			Items:      items,
			Next:       strings.TrimSpace(g.Next),
			NextOffset: nextOff,
		})
	}
	return res, nil
}

// SearchSuggestions fetches search autocomplete terms from
// /v1/catalog/{storefront}/search/suggestions.
func (c *Client) SearchSuggestions(ctx context.Context, storefront, term string, opts SearchOptions) ([]string, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(term) == "" {
		return []string{}, nil
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	params := url.Values{
		"term":  {term},
		"kinds": {"terms"},
		"limit": {strconv.Itoa(limit)},
	}
	if lang := c.resolveLang(opts.Language); lang != "" {
		params.Set("l", lang)
	}
	var resp struct {
		Results struct {
			Suggestions []struct {
				DisplayTerm string `json:"displayTerm"`
				SearchTerm  string `json:"searchTerm"`
			} `json:"suggestions"`
		} `json:"results"`
	}
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              fmt.Sprintf("/v1/catalog/%s/search/suggestions", sf),
		Query:                  params,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &resp)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(resp.Results.Suggestions))
	for _, s := range resp.Results.Suggestions {
		if t := firstNonEmpty(s.DisplayTerm, s.SearchTerm); t != "" {
			out = append(out, t)
		}
	}
	return out, nil
}

// SearchLanding fetches the browse categories shown before typing a search term
// via /v1/recommendations/{storefront}?name=search-landing.
func (c *Client) SearchLanding(ctx context.Context, storefront string, opts SearchOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	params := mappedBaseQuery(c.resolveLang(opts.Language))
	params.Set("name", "search-landing")
	params.Set("extend", "editorialArtwork")
	params.Set("art[url]", "c,f")
	params.Set("types", "activities,apple-curators,editorial-items")
	params.Set("omit[resource]", "autos")

	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              fmt.Sprintf("/v1/recommendations/%s", sf),
		Query:                  params,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &doc)
	if err != nil {
		return nil, err
	}
	return &Page{
		Title:    "Search",
		Sections: buildRecommendationSections(&doc),
	}, nil
}

func cloneValues(in url.Values) url.Values {
	out := make(url.Values, len(in))
	for k, vals := range in {
		out[k] = slices.Clone(vals)
	}
	return out
}
