package browse

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

const listenNowResourceTypes = "activities,albums,apple-curators,artists,curators,editorial-items,library-albums,library-playlists,music-movies,music-videos,playlists,stations,uploaded-audios,uploaded-videos"

// recommendationStyles maps Apple Music's personal-recommendation display.kind
// values to ShelfStyle. Empty string explicitly suppresses social, empty
// concert, and upsell shelves.
var recommendationStyles = map[string]ShelfStyle{
	"MusicSuperHeroShelf":       ShelfPortrait,
	"MusicNotesHeroShelf":       ShelfPortrait,
	"MusicCoverShelf":           ShelfSquare,
	"MusicCardShelf":            ShelfSquare,
	"MusicHorizontalLockupGrid": ShelfSquare,
	"MusicCoverGrid":            ShelfGrid,
	"MusicCircleCoverShelf":     ShelfCircle,
	"MusicCircleCoverGrid":      ShelfCircle,
	"MusicNamedBrickShelf":      ShelfBrick,
	"MusicSocialCardShelf":      "",
	"MusicConcertsEmptyShelf":   "",
	"MusicUpsellShelf":          "",
}

// ListenNowOptions configures Client.ListenNow and Client.RecommendationSeeAll.
type ListenNowOptions struct {
	// Timezone is the UTC offset formatted as "+08:00" / "-07:00". When empty,
	// defaults to the local system timezone offset (time.Now().Format("-07:00")).
	Timezone string
	// Language overrides the client's default language tag.
	Language string
}

func resolveTimezone(tz string) string {
	if s := strings.TrimSpace(tz); s != "" {
		return s
	}
	return time.Now().Format("-07:00")
}

// ListenNow fetches Apple Music's personalized Home / Listen Now shelves via
// GET /v1/me/recommendations?name=listen-now, automatically including the
// timezone offset, filtering out empty/social/upsell shelves, extracting
// primary-content Seed cards + TitleWithoutName kickers, and attaching
// per-item recommendation reasons (meta.reason) to Item.Badge.
func (c *Client) ListenNow(ctx context.Context, mediaUserToken string, opts ListenNowOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(mediaUserToken) == "" {
		return nil, ampapi.NonRetryableError("browse: ListenNow requires a media-user-token")
	}
	params := mappedBaseQuery(c.resolveLang(opts.Language))
	params.Set("name", "listen-now")
	params.Set("timezone", resolveTimezone(opts.Timezone))
	params.Set("extend[albums]", "editorialVideo")
	params.Set("extend[playlists]", "artistNames,editorialArtwork,editorialVideo")
	params.Set("extend[stations]", "airTime,supportsAirTimeUpdates,editorialArtwork,editorialVideo")
	params.Set("meta[stations]", "inflectionPoints")
	params.Set("include[albums]", "artists")
	params.Set("include[library-playlists]", "catalog")
	params.Set("include[stations]", "radio-show")
	params.Set("include[personal-recommendation]", "primary-content")
	params.Set("fields[artists]", "name,artwork,url")
	params.Set("displayFilter[kind]", "MusicCircleCoverShelf,MusicConcertsEmptyShelf,MusicCoverShelf,MusicCoverGrid,MusicNotesHeroShelf,MusicSuperHeroShelf,MusicSocialCardShelf")
	params.Set("types", listenNowResourceTypes)
	params.Set("art[url]", "f")
	params.Set("omit[resource]", "autos")

	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/recommendations",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}
	return &Page{
		Title:    "Home",
		Sections: buildRecommendationSections(&doc),
	}, nil
}

// RecommendationSeeAll fetches the full expanded list for one Listen Now shelf
// via GET /v1/me/recommendations/{recID}/view/see-all.
func (c *Client) RecommendationSeeAll(ctx context.Context, mediaUserToken, recID string, opts ListenNowOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(mediaUserToken) == "" {
		return nil, ampapi.NonRetryableError("browse: RecommendationSeeAll requires a media-user-token")
	}
	if strings.TrimSpace(recID) == "" {
		return nil, ampapi.NonRetryableError("browse: recommendation ID is required")
	}
	params := mappedBaseQuery(c.resolveLang(opts.Language))
	params.Set("action", "refresh")
	params.Set("name", "listen-now")
	params.Set("extend", "artistUrl")
	params.Set("include[personal-recommendation]", "contents")
	params.Set("include[library-playlists]", "catalog")
	params.Set("limit[contents]", "100")
	params.Set("types", listenNowResourceTypes)
	params.Set("timezone", resolveTimezone(opts.Timezone))

	var doc ampapi.Document
	if err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/recommendations/" + url.PathEscape(recID) + "/view/see-all",
		Query:          params,
		MediaUserToken: mediaUserToken,
	}, &doc); err != nil {
		return nil, err
	}
	page := &Page{}
	var refs []*ampapi.Resource
	for _, r := range doc.All(doc.Data) {
		if r.Type == "personal-recommendation" {
			page.Title = string(r.Attrs().Title)
			refs = append(refs, r.Related("contents").Data...)
		} else {
			refs = append(refs, r)
		}
	}
	items := mapItems(&doc, refs)
	page.Sections = []Section{{
		ID:    recID,
		Title: page.Title,
		Style: gridStyle(items),
		Items: items,
	}}
	return page, nil
}

func buildRecommendationSections(doc *ampapi.Document) []Section {
	var out []Section
	for _, rec := range doc.All(doc.Data) {
		a := rec.Attrs()
		kind := ""
		if a.Display != nil {
			kind = a.Display.Kind
		}
		style, known := recommendationStyles[kind]
		if known && style == "" {
			continue
		}
		items := mapItems(doc, rec.Related("contents").Data)
		if len(items) == 0 {
			continue
		}
		if !known || shelfStyle(items) == ShelfTracks {
			style = shelfStyle(items)
		}
		sec := Section{
			ID:    rec.ID,
			Title: string(a.Title),
			Style: style,
			Items: items,
		}
		if a.TitleWithoutName != "" {
			if seeds := mapItems(doc, rec.Related("primary-content").Data); len(seeds) > 0 {
				seed := seeds[0]
				sec.Seed = &seed
				sec.Kicker = string(a.TitleWithoutName)
			}
		}
		if a.HasSeeAll {
			sec.MoreTarget = &StoreTarget{Kind: TargetRecommendation, ID: rec.ID}
		}
		out = append(out, sec)
	}
	return out
}
