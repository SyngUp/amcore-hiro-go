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

// KindMusicVideos is supported by Search, not by Items or Sync.
const KindMusicVideos Kind = "music-videos"

// Search returns one page of matches for a single library kind, in Apple's
// relevance order. The limit defaults to 5 and is capped at 25. Total is zero
// when Apple omits the count; use HasMore and Next for pagination.
func (c *Client) Search(ctx context.Context, mediaUserToken, term string, kind Kind, offset, limit int) (Page, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return Page{}, err
	}
	term = strings.TrimSpace(term)
	if term == "" {
		return Page{}, ampapi.NonRetryableError("library: search term is required")
	}
	switch kind {
	case KindAlbums, KindArtists, KindPlaylists, KindSongs, KindMusicVideos:
	default:
		return Page{}, ampapi.NonRetryableError(fmt.Sprintf("library: unsupported search kind %q", kind))
	}
	if limit <= 0 {
		limit = 5
	}
	typ := "library-" + string(kind)
	params := url.Values{
		"term":  {term},
		"types": {typ},
		"limit": {strconv.Itoa(min(limit, 25))},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	if offset > 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	var resp struct {
		Results   map[string]ampapi.Document             `json:"results"`
		Resources map[string]map[string]*ampapi.Resource `json:"resources"`
	}
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/library/search",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &resp); err != nil {
		return Page{}, err
	}
	if resp.Results == nil {
		return Page{}, ErrUnstablePage
	}
	doc, ok := resp.Results[typ]
	if !ok {
		return Page{Items: []Item{}}, nil
	}
	if doc.Data == nil {
		return Page{}, ErrUnstablePage
	}
	if doc.Resources == nil {
		doc.Resources = resp.Resources
	}
	next := strings.TrimSpace(doc.Next)
	page := Page{Items: make([]Item, 0, len(doc.Data)), Total: doc.Total(), Next: next, HasMore: next != ""}
	for _, ref := range doc.Data {
		r := doc.Resolve(ref)
		if r == nil || strings.TrimSpace(r.ID) == "" {
			return Page{}, ErrUnstablePage
		}
		page.Items = append(page.Items, mapResourceToItem(&doc, r))
	}
	return page, nil
}
