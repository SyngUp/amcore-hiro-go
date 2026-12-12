package browse

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// The 16 Apple Music editorialElementKind identifiers used across New, Radio,
// Genre groupings, Multirooms, and Curators.
const (
	EditorialKindHeroList    = "316" // HeroListShelf
	EditorialKindHero        = "317" // Hero
	EditorialKindHeroCustom  = "320" // HeroCustom
	EditorialKindGenreLinks  = "322" // GenreLinks
	EditorialKindSwoosh      = "326" // CopperSwoosh
	EditorialKindTrackSwoosh = "327" // CopperTrackSwoosh
	EditorialKindRecentRadio = "332" // RecentlyPlayedRadioMarker
	EditorialKindRoomSwoosh  = "345" // RoomSwoosh
	EditorialKindTabRoot     = "382" // TabRoot
	EditorialKindAMOneHero   = "383" // AppleMusicOneHero
	EditorialKindBrickSwoosh = "385" // BrickSwoosh
	EditorialKindBrick       = "386" // Brick
	EditorialKindLinkList    = "391" // LinkList
	EditorialKindCustomBrick = "394" // CustomBrick
	EditorialKindParagraph   = "404" // Paragraph
	EditorialKindLiveShelf   = "488" // LiveRadioShelf (containing 489 LiveRadioShelfItem)
)

// EditorialOptions configures editorial grouping, room, multiroom, and curator fetches.
type EditorialOptions struct {
	// Subscriber selects tabs=subscriber (true) vs tabs=nonsubscriber (false) on groupings.
	Subscriber bool
	// Language overrides the client's default language tag.
	Language string
	// MediaUserToken is optionally sent on editorial/curator requests (with anonymous fallback).
	MediaUserToken string
}

func groupingParams(lang string, subscriber bool) url.Values {
	q := mappedBaseQuery(lang)
	if subscriber {
		q.Set("tabs", "subscriber")
	} else {
		q.Set("tabs", "nonsubscriber")
	}
	q.Set("art[url]", "f")
	q.Set("extend", "editorialArtwork,artistUrl,plainEditorialNotes")
	q.Set("omit[resource:artists]", "autos")
	q.Set("relate[songs]", "albums")
	q.Set("include[albums]", "artists")
	q.Set("include[songs]", "artists")
	q.Set("include[music-videos]", "artists")
	q.Set("include[stations]", "events,radio-show")
	q.Set("include[groupings]", "curator")
	q.Set("extend[station-events]", "editorialVideo")
	q.Set("fields[artists]", "name,url,artwork,editorialArtwork,genreNames,plainEditorialNotes")
	q.Set("fields[albums]", "artistName,artistUrl,artwork,contentRating,editorialArtwork,plainEditorialNotes,name,playParams,releaseDate,url,trackCount")
	return q
}

func roomParams(lang string) url.Values {
	q := mappedBaseQuery(lang)
	q.Set("omit[resource:artists]", "autos")
	q.Set("relate[songs]", "albums")
	q.Set("include[albums]", "artists")
	q.Set("include[songs]", "artists")
	q.Set("fields[albums]", "artistName,artistUrl,artwork,contentRating,editorialArtwork,editorialNotes,name,playParams,releaseDate,url,trackCount")
	q.Set("extend[albums]", "artistUrl")
	q.Set("art[url]", "f")
	return q
}

// Grouping fetches an editorial grouping page from /v1/editorial/{sf}/groupings.
// When nameOrID is a numeric grouping ID (e.g. a genre page), it queries
// /groupings/{id}; otherwise it queries /groupings?name={name} (e.g. "music"
// for New or "radio" for Radio).
func (c *Client) Grouping(ctx context.Context, storefront, nameOrID string, opts EditorialOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	target := strings.TrimSpace(nameOrID)
	if target == "" {
		return nil, ampapi.NonRetryableError("browse: grouping name or ID is required")
	}
	params := groupingParams(c.resolveLang(opts.Language), opts.Subscriber)
	path := fmt.Sprintf("/v1/editorial/%s/groupings", sf)
	if ampapi.IsCatalogID(target) {
		path += "/" + target
	} else {
		params.Set("name", target)
	}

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
	g := doc.Resolve(doc.Data[0])
	if g == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	page := &Page{Title: g.Attrs().Name}
	for _, tab := range doc.All(g.Related("tabs").Data) {
		if tab.Attrs().EditorialElementKind == EditorialKindTabRoot || len(tab.Related("children").Data) > 0 {
			page.Sections = append(page.Sections, parseEditorialSections(&doc, tab.Related("children").Data)...)
		} else {
			page.Sections = append(page.Sections, parseEditorialElement(&doc, tab)...)
		}
	}
	return page, nil
}

// Room fetches an editorial See All room from /v1/editorial/{sf}/rooms/{roomID}.
func (c *Client) Room(ctx context.Context, storefront, roomID string, opts EditorialOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	id := strings.TrimSpace(roomID)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: roomID is required")
	}
	path := fmt.Sprintf("/v1/editorial/%s/rooms/%s", sf, url.PathEscape(id))
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  roomParams(c.resolveLang(opts.Language)),
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &doc)
	if err != nil {
		return nil, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	r := doc.Resolve(doc.Data[0])
	if r == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	contents := r.Related("contents")
	items := mapItems(&doc, contents.Data)
	next := strings.TrimSpace(contents.Next)
	return &Page{
		Title: string(r.Attrs().Title),
		Sections: []Section{{
			ID:    r.ID,
			Title: string(r.Attrs().Title),
			Style: gridStyle(items),
			Items: items,
			Next:  next,
		}},
		Next: next,
	}, nil
}

// RoomNext fetches the next page of an editorial room from its Next cursor URL.
func (c *Client) RoomNext(ctx context.Context, nextPath string, opts EditorialOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(nextPath) == "" {
		return nil, ampapi.NonRetryableError("browse: nextPath is required")
	}
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              ampapi.ContinueNextURL(nextPath, roomParams(c.resolveLang(opts.Language))),
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &doc)
	if err != nil {
		return nil, err
	}
	items := mapItems(&doc, doc.Data)
	next := strings.TrimSpace(doc.Next)
	return &Page{
		Sections: []Section{{
			Style: gridStyle(items),
			Items: items,
			Next:  next,
		}},
		Next: next,
	}, nil
}

// MultiRoom fetches an editorial multiroom feature page from
// /v1/editorial/{sf}/multirooms/{multiRoomID}, including Uber header art/colors.
func (c *Client) MultiRoom(ctx context.Context, storefront, multiRoomID string, opts EditorialOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	id := strings.TrimSpace(multiRoomID)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: multiRoomID is required")
	}
	params := mappedBaseQuery(c.resolveLang(opts.Language))
	params.Set("extend", "editorialArtwork,uber,lockupStyle")
	params.Set("art[url]", "f")

	path := fmt.Sprintf("/v1/editorial/%s/multirooms/%s", sf, url.PathEscape(id))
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
	m := doc.Resolve(doc.Data[0])
	if m == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: path}
	}
	a := m.Attrs()
	page := &Page{
		Title:    string(a.Title),
		Sections: parseEditorialSections(&doc, m.Related("children").Data),
	}
	if u := a.Uber; u != nil && u.MasterArt != nil {
		page.WideURL = u.MasterArt.URL
		page.Colors = u.MasterArt.Colors()
		if page.Colors.TextColor1 == "" {
			page.Colors.TextColor1 = firstNonEmpty(u.TitleTextColor, u.PrimaryTextColor)
		}
	}
	return page, nil
}

// Curator fetches an Apple Music curator or radio show page, trying
// ids[apple-curators] first and falling back to ids[curators] when empty.
// If the curator links to an editorial grouping, that grouping's sections are
// loaded; otherwise the curator's playlists relationship is rendered.
func (c *Client) Curator(ctx context.Context, storefront, curatorID string, opts EditorialOptions) (*Page, error) {
	if err := c.requireClient(); err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if !ampapi.ValidStorefront(sf) {
		return nil, fmt.Errorf("browse: invalid storefront %q", storefront)
	}
	id := strings.TrimSpace(curatorID)
	if id == "" {
		return nil, ampapi.NonRetryableError("browse: curatorID is required")
	}

	lang := c.resolveLang(opts.Language)
	params := mappedBaseQuery(lang)
	params.Set("ids[apple-curators]", id)
	params.Set("include", "grouping,playlists")
	params.Set("extend", "editorialArtwork")
	params.Set("extend[apple-curators]", "playlistCount")
	params.Set("art[url]", "f")
	params.Set("omit[resource]", "autos")

	path := fmt.Sprintf("/v1/catalog/%s", sf)
	var doc ampapi.Document
	err := c.api.DoJSON(ctx, ampapi.RequestOptions{
		Method:                 http.MethodGet,
		PathOrURL:              path,
		Query:                  params,
		MediaUserToken:         opts.MediaUserToken,
		AllowAnonymousFallback: opts.MediaUserToken != "",
	}, &doc)
	if err == nil && len(doc.Data) == 0 {
		fb := mappedBaseQuery(lang)
		fb.Set("ids[curators]", id)
		fb.Set("include", "grouping,playlists")
		fb.Set("extend", "editorialArtwork")
		fb.Set("art[url]", "f")
		err = c.api.DoJSON(ctx, ampapi.RequestOptions{
			Method:                 http.MethodGet,
			PathOrURL:              path,
			Query:                  fb,
			MediaUserToken:         opts.MediaUserToken,
			AllowAnonymousFallback: opts.MediaUserToken != "",
		}, &doc)
	}
	if err != nil {
		return nil, err
	}
	if len(doc.Data) == 0 || doc.Data[0] == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/curators/%s", sf, id)}
	}
	cur := doc.Resolve(doc.Data[0])
	if cur == nil {
		return nil, &ampapi.RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/curators/%s", sf, id)}
	}
	a := cur.Attrs()
	desc := ampapi.StripHTML(a.PlainEditorialNotes.Brief())
	if desc == "" {
		desc = ampapi.StripHTML(a.EditorialNotes.Brief())
	}
	page := &Page{
		Title:       a.Name,
		Description: desc,
	}
	if u, w := pickEditorialArt(a, "bannerUber", "epicStageWide", "musicFullscreenStatic16x9", "subscriptionHero"); u != "" {
		page.WideURL = u
		page.Colors = w.Colors()
	} else {
		page.ImageURL = artworkURL(a.Artwork)
		page.Colors = a.Artwork.Colors()
	}
	if g := cur.Related("grouping").Data; len(g) > 0 && g[0] != nil && g[0].ID != "" {
		if gPage, gErr := c.Grouping(ctx, sf, g[0].ID, opts); gErr == nil && len(gPage.Sections) > 0 {
			page.Sections = gPage.Sections
			return page, nil
		}
	}
	items := mapItems(&doc, cur.Related("playlists").Data)
	if len(items) > 0 {
		page.Sections = []Section{{
			Title: "Playlists",
			Style: ShelfGrid,
			Items: items,
		}}
	}
	return page, nil
}

func parseEditorialSections(doc *ampapi.Document, refs []*ampapi.Resource) []Section {
	var out []Section
	for _, elem := range doc.All(refs) {
		out = append(out, parseEditorialElement(doc, elem)...)
	}
	return out
}

func parseEditorialElement(doc *ampapi.Document, elem *ampapi.Resource) []Section {
	if elem == nil {
		return nil
	}
	a := elem.Attrs()
	title := firstNonEmpty(a.Name, string(a.Title))
	switch k := a.EditorialElementKind; k {
	case EditorialKindTabRoot:
		return parseEditorialSections(doc, elem.Related("children").Data)
	case EditorialKindHeroList:
		var items []Item
		for _, child := range doc.All(elem.Related("children").Data) {
			if it, ok := parseEditorialHero(doc, child); ok {
				items = append(items, it)
			}
		}
		return singleSection(Section{ID: elem.ID, Title: title, Style: ShelfHero, Items: items})
	case EditorialKindHero, EditorialKindHeroCustom, EditorialKindAMOneHero:
		if it, ok := parseEditorialHero(doc, elem); ok {
			return singleSection(Section{ID: elem.ID, Title: title, Style: ShelfHero, Items: []Item{it}})
		}
		return nil
	case EditorialKindSwoosh, EditorialKindRoomSwoosh, EditorialKindTrackSwoosh,
		EditorialKindBrickSwoosh, EditorialKindBrick, EditorialKindCustomBrick:
		items := mapItems(doc, elem.Related("contents").Data)
		style := shelfStyle(items)
		switch k {
		case EditorialKindTrackSwoosh:
			style = ShelfTracks
		case EditorialKindBrickSwoosh, EditorialKindBrick, EditorialKindCustomBrick:
			style = ShelfBrick
		}
		sec := Section{ID: elem.ID, Title: title, Style: style, Items: items}
		if rooms := elem.Related("room").Data; len(rooms) > 0 && rooms[0] != nil && rooms[0].ID != "" {
			sec.MoreTarget = &StoreTarget{Kind: TargetRoom, ID: rooms[0].ID}
		}
		return singleSection(sec)
	case EditorialKindLinkList, EditorialKindGenreLinks:
		items := make([]Item, 0, len(a.Links))
		for _, l := range a.Links {
			it := Item{Kind: ItemLink, Title: l.Label, URL: l.URL}
			if tgt, ok := ParseStoreLink(l.URL); ok {
				it.Target = &tgt
			}
			items = append(items, it)
		}
		return singleSection(Section{ID: elem.ID, Title: title, Style: ShelfLinks, Items: items})
	case EditorialKindLiveShelf:
		items := mapItems(doc, elem.Related("contents").Data)
		for _, child := range doc.All(elem.Related("children").Data) {
			items = append(items, mapItems(doc, child.Related("contents").Data)...)
		}
		return singleSection(Section{ID: elem.ID, Title: title, Style: ShelfLive, Items: items})
	case EditorialKindParagraph:
		return singleSection(Section{
			ID:       elem.ID,
			Title:    title,
			Style:    ShelfText,
			Subtitle: ampapi.StripHTML(a.Description.Long()),
		})
	case EditorialKindRecentRadio:
		return nil
	default:
		return nil
	}
}

func singleSection(sec Section) []Section {
	if len(sec.Items) == 0 && sec.Subtitle == "" {
		return nil
	}
	return []Section{sec}
}

func parseEditorialHero(doc *ampapi.Document, elem *ampapi.Resource) (Item, bool) {
	a := elem.Attrs()
	contents := doc.All(elem.Related("contents").Data)
	var it Item
	ok := false
	if len(contents) > 0 {
		it, ok = mapItem(doc, contents[0])
	}
	if !ok {
		var linkURL string
		var tgt *StoreTarget
		if a.Link != nil {
			linkURL = a.Link.URL
			if parsed, parsedOK := ParseStoreLink(linkURL); parsedOK {
				tgt = &parsed
			}
		}
		if tgt == nil && linkURL == "" {
			return Item{}, false
		}
		it = Item{
			Kind:   ItemLink,
			ID:     elem.ID,
			Title:  firstNonEmpty(a.DesignTag, a.Name, a.DesignBadge),
			URL:    linkURL,
			Target: tgt,
		}
	} else if a.DesignTag != "" {
		it.Note = a.DesignTag
	}
	it.Badge = a.DesignBadge

	var w *ampapi.Artwork
	if a.Artwork != nil && a.Artwork.URL != "" {
		w = a.Artwork
	} else {
		_, w = pickEditorialArt(a, heroArtKeys...)
		if w == nil && len(contents) > 0 {
			_, w = pickEditorialArt(contents[0].Attrs(), heroArtKeys...)
		}
	}
	if w != nil {
		it.WideURL = w.URL
		it.Colors = w.Colors()
	}
	if len(contents) > 0 {
		if v, _ := pickEditorialMotion(contents[0].Attrs(), wideMoveKeys...); v != "" {
			it.VideoURL = v
		}
	}
	return it, true
}
