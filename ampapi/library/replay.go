package library

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// ErrReplayUnavailable indicates a successful response with no annual summary.
var ErrReplayUnavailable error = ampapi.NonRetryableError("library: no annual Replay summary available")

// ReplaySummary is the latest eligible year's music summary, not a playlist.
// Each optional view contains period summaries in server order, with its own
// Next cursor. Their IDs identify summaries, not catalog resources. For
// example, a song summary may include the catalog song in Related("song").
type ReplaySummary struct {
	ID         string
	Type       string
	Href       string
	Year       int
	Period     string
	TopSongs   *ampapi.Relationship
	TopArtists *ampapi.Relationship
	TopAlbums  *ampapi.Relationship
	// Raw retains the complete response, including fields not modeled above.
	Raw json.RawMessage `json:"-"`
}

// Replay fetches the latest eligible annual summary and the first page of
// each top view. HTTP errors, including access restrictions, pass through as
// *ampapi.RequestError without an anonymous retry or playlist fallback.
func (c *Client) Replay(ctx context.Context, mediaUserToken string) (ReplaySummary, error) {
	if err := c.requireClientAndToken(mediaUserToken); err != nil {
		return ReplaySummary{}, err
	}
	params := url.Values{
		"filter[year]": {"latest"},
		"views":        {"top-artists,top-albums,top-songs"},
	}
	if lang := c.api.Language(); lang != "" {
		params.Set("l", lang)
	}
	raw, _, err := c.api.DoRaw(ctx, ampapi.RequestOptions{
		Method:         http.MethodGet,
		PathOrURL:      "/v1/me/music-summaries",
		MediaUserToken: mediaUserToken,
		Query:          params,
	})
	if err != nil {
		return ReplaySummary{}, err
	}
	var resp struct {
		Data []struct {
			ampapi.Ref
			Attributes struct {
				Year   int    `json:"year"`
				Period string `json:"period"`
			} `json:"attributes"`
			Views struct {
				TopSongs   *ampapi.Relationship `json:"top-songs"`
				TopArtists *ampapi.Relationship `json:"top-artists"`
				TopAlbums  *ampapi.Relationship `json:"top-albums"`
			} `json:"views"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ReplaySummary{}, err
	}
	if resp.Data == nil {
		return ReplaySummary{}, errors.New("library: missing Replay data")
	}
	var latest ReplaySummary
	for _, r := range resp.Data {
		if r.Type != "music-summaries" || r.ID == "" {
			return ReplaySummary{}, errors.New("library: invalid Replay resource")
		}
		if r.Attributes.Period != "year" || r.Attributes.Year <= latest.Year {
			continue
		}
		latest = ReplaySummary{
			ID:         r.ID,
			Type:       r.Type,
			Href:       r.Href,
			Year:       r.Attributes.Year,
			Period:     r.Attributes.Period,
			TopSongs:   r.Views.TopSongs,
			TopArtists: r.Views.TopArtists,
			TopAlbums:  r.Views.TopAlbums,
			Raw:        raw,
		}
	}
	if latest.Year == 0 {
		return ReplaySummary{}, ErrReplayUnavailable
	}
	return latest, nil
}
