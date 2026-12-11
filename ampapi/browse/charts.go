package browse

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

var defaultChartGroups = []string{
	"songs", "cityCharts", "dailyGlobalTopCharts", "playlists", "albums", "music-videos",
}

// ChartsOptions configures Client.Charts and Client.ChartPage.
type ChartsOptions struct {
	Genre          string
	Limit          int
	Language       string
	MediaUserToken string
}

func chartBaseParams(lang string, limit int) url.Values {
	if limit <= 0 {
		limit = 50
	}
	q := mappedBaseQuery(lang)
	q.Set("types", "albums,songs,music-videos,playlists")
	q.Set("limit", strconv.Itoa(limit))
	q.Set("include[songs]", "artists")
	q.Set("relate[songs]", "albums")
	q.Set("include[albums]", "artists")
	q.Set("include[music-videos]", "artists")
	q.Set("with", "cityCharts,dailyGlobalTopCharts")
	q.Set("extend", "artistUrl")
	q.Set("extend[songs]", "extendedAssetUrls")
	q.Set("art[url]", "f")
	return q
}

// Charts fetches the storefront's charts (optionally filtered by opts.Genre),
// including cityCharts and dailyGlobalTopCharts, ordered by meta.results.order
// ("{chart}:{key}") with fallback to Apple's default chart group order.
func (c *Client) Charts(ctx context.Context, storefront string, opts ChartsOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	params := chartBaseParams(c.resolveLang(opts.Language), opts.Limit)
	if g := strings.TrimSpace(opts.Genre); g != "" {
		params.Set("genre", g)
	}

	var resp rawGroupedResponse[[]*rawGroupList]
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              fmt.Sprintf("/v1/catalog/%s/charts", sf),
		Query:                  params,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &resp)
	if err != nil {
		return nil, err
	}

	type entry struct {
		key string
		c   *rawGroupList
	}
	var entries []entry
	seen := make(map[*rawGroupList]bool)
	add := func(key string, g *rawGroupList) {
		if g != nil && !seen[g] {
			seen[g] = true
			entries = append(entries, entry{key: key, c: g})
		}
	}

	for _, ord := range resp.order() {
		chartName, key, ok := strings.Cut(ord, ":")
		if !ok {
			continue
		}
		for _, g := range resp.Results[key] {
			if g != nil && g.Chart == chartName {
				add(key, g)
			}
		}
	}
	for _, key := range defaultChartGroups {
		for _, g := range resp.Results[key] {
			add(key, g)
		}
	}

	doc := resp.doc()
	page := &Page{Title: "Charts"}
	for _, e := range entries {
		items := mapItems(doc, e.c.Data)
		if len(items) == 0 {
			continue
		}
		style := shelfStyle(items)
		if e.key == "songs" {
			style = ShelfTracks
		}
		sec := Section{
			ID:    e.c.Chart,
			Title: e.c.Name,
			Style: style,
			Items: items,
			Next:  strings.TrimSpace(e.c.Next),
		}
		if chartPath := chartStartPath(e.c); chartPath != "" {
			sec.MoreURL = chartPath
			sec.MoreTarget = &StoreTarget{Kind: TargetChart, Path: chartPath}
		}
		page.Sections = append(page.Sections, sec)
	}
	return page, nil
}

func chartStartPath(g *rawGroupList) string {
	next := firstNonEmpty(g.Next, g.Href)
	if next == "" {
		return ""
	}
	u, err := url.Parse(next)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Del("offset")
	u.RawQuery = q.Encode()
	return u.RequestURI()
}

// ChartPage fetches a full chart or continuation page using a chart Href/Next
// path returned by Charts.
func (c *Client) ChartPage(ctx context.Context, path string, opts ChartsOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(path) == "" {
		return nil, ampapi.NonRetryableError("browse: chart path is required")
	}
	base := chartBaseParams(c.resolveLang(opts.Language), opts.Limit)
	base.Del("types")
	base.Del("with")

	var resp rawGroupedResponse[[]*rawGroupList]
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              ampapi.ContinueNextURL(path, base),
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &resp)
	if err != nil {
		return nil, err
	}

	doc := resp.doc()
	page := &Page{}
	for _, list := range resp.Results {
		for _, g := range list {
			if g == nil || len(g.Data) == 0 || len(page.Sections) > 0 {
				continue
			}
			items := mapItems(doc, g.Data)
			page.Title = g.Name
			page.Sections = []Section{{
				ID:    g.Chart,
				Title: g.Name,
				Style: gridStyle(items),
				Items: items,
				Next:  strings.TrimSpace(g.Next),
			}}
			page.Next = strings.TrimSpace(g.Next)
		}
	}
	return page, nil
}
