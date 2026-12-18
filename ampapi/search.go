package ampapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

const (
	defaultSearchTypes = "songs,albums,playlists,artists"
	bubbleSearchTypes  = "activities,albums,apple-curators,artists,curators,editorial-items,music-movies,music-videos,playlists,record-labels,songs,stations,tv-episodes,uploaded-videos"
)

// SearchOptions selects one page of catalog search results.
type SearchOptions struct {
	// Types defaults to songs, albums, playlists and artists for a flat
	// search, or the full web player set for server bubbles.
	Types []string
	// Groups restricts the web player's grouped search and implies ServerBubbles.
	Groups        []string
	ServerBubbles bool
	// Mapped requests the web player's resource map instead of inline
	// resources. ServerBubbles implies Mapped.
	Mapped bool
	// Limit is per group (default 25, or 21 for server bubbles).
	Limit  int
	Offset int
	// Language overrides Client.Language. If both are empty, Apple chooses.
	Language string
	// MediaUserToken optionally requests library membership annotations.
	MediaUserToken string
}

// SearchGroup retains Apple's hits in relevance order, including their
// relationships. NextOffset is zero for the last page. Next retains the
// original link even when its offset needs to be inferred from the page size.
type SearchGroup struct {
	Name       string      `json:"name"`
	Href       string      `json:"href"`
	Next       string      `json:"next"`
	Data       []*Resource `json:"data"`
	NextOffset int         `json:"-"`
}

// SearchResult contains every returned group keyed by resource type or bubble
// name. Use Resolve on hits and relationship entries to follow mapped pointers.
// A resource's Attrs().InLibraryKnown reports whether Apple supplied a mark.
type SearchResult struct {
	Document
	Results map[string]*SearchGroup `json:"results"`
}

// Search fetches one page of catalog resources without projecting them into
// browse items. If Apple rejects the user token after any configured renewal,
// it retries once without the token or user-only extensions.
func (c *Client) Search(ctx context.Context, storefront, term string, opts SearchOptions) (SearchResult, error) {
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ValidStorefront(sf) {
		return SearchResult{}, fmt.Errorf("ampapi: invalid storefront %q", storefront)
	}
	opts.ServerBubbles = opts.ServerBubbles || len(opts.Groups) > 0
	if opts.Limit <= 0 {
		opts.Limit = 25
		if opts.ServerBubbles {
			opts.Limit = 21
		}
	}
	opts.Language = firstNonEmpty(strings.TrimSpace(opts.Language), c.Language())
	opts.MediaUserToken = strings.TrimSpace(opts.MediaUserToken)
	body, headers, err := c.DoRaw(ctx, opts.request(sf, term))
	// Only a rejection from the search endpoint has response headers. A
	// credential provider can itself fail with 401/403; preserve that error.
	if opts.MediaUserToken != "" && headers != nil && IsUserTokenRejected(err) {
		// AllowAnonymousFallback alone would still send extend=inLibrary.
		opts.MediaUserToken = ""
		body, _, err = c.DoRaw(ctx, opts.request(sf, term))
	}
	if err != nil || len(body) == 0 {
		return SearchResult{}, err
	}
	var result SearchResult
	if err := json.Unmarshal(body, &result); err != nil {
		return SearchResult{}, err
	}
	for _, group := range result.Results {
		if group != nil {
			group.NextOffset = parseNextOffset(group.Next, max(0, opts.Offset)+opts.Limit)
		}
	}
	return result, nil
}

func (opts SearchOptions) request(sf, term string) RequestOptions {
	types := strings.Join(opts.Types, ",")
	if len(opts.Types) == 0 {
		types = defaultSearchTypes
		if opts.ServerBubbles {
			types = bubbleSearchTypes
		}
	}
	q := url.Values{
		"term":  {term},
		"types": {types},
		"limit": {strconv.Itoa(opts.Limit)},
	}
	if opts.Language != "" {
		q.Set("l", opts.Language)
	}
	if opts.Offset > 0 {
		q.Set("offset", strconv.Itoa(opts.Offset))
	}
	if opts.Mapped || opts.ServerBubbles {
		q.Set("platform", "web")
		q.Set("format[resources]", "map")
		q.Set("extend", "artistUrl")
	}
	if opts.ServerBubbles {
		q.Set("with", "serverBubbles")
		q.Set("art[url]", "f")
		q.Set("art[music-videos:url]", "c")
		q.Set("relate[albums]", "artists")
		q.Set("relate[songs]", "albums")
		q.Set("include[albums]", "artists")
		q.Set("include[music-videos]", "artists")
		q.Set("include[stations]", "radio-show")
		q.Set("include[songs]", "artists")
		q.Set("fields[artists]", "url,name,artwork")
		q.Set("omit[resource]", "autos")
		if len(opts.Groups) > 0 {
			q.Set("groups", strings.Join(opts.Groups, ","))
		}
		if opts.MediaUserToken != "" {
			q.Set("extend[songs]", "extendedAssetUrls,inLibrary")
		}
	} else {
		for typ := range strings.SplitSeq(types, ",") {
			switch typ {
			case "songs":
				q.Set("include[songs]", "albums,artists")
			case "albums":
				q.Set("include[albums]", "artists")
			case "music-videos":
				q.Set("include[music-videos]", "albums,artists")
			}
		}
		if opts.MediaUserToken != "" {
			ensureCSVQueryToken(q, "extend", "inLibrary")
		}
	}
	return RequestOptions{
		PathOrURL:      "/v1/catalog/" + sf + "/search",
		Query:          q,
		MediaUserToken: opts.MediaUserToken,
	}
}
