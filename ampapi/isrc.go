package ampapi

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

type isrcNotFoundErr string

func (e isrcNotFoundErr) Error() string    { return string(e) }
func (isrcNotFoundErr) NotFound() bool     { return true }
func (isrcNotFoundErr) NonRetryable() bool { return true }

// ErrISRCNotFound signals that Apple Music returned no catalog songs for an
// ISRC in the requested storefront. It implements NotFound() bool so IsNotFound
// classifies it identically to an HTTP 404.
var ErrISRCNotFound error = isrcNotFoundErr("ampapi: ISRC not found")

// ISRCNotFoundError returns a formatted error wrapping ErrISRCNotFound.
func ISRCNotFoundError(storefront, isrc string) error {
	return fmt.Errorf("%w: %s in storefront %s", ErrISRCNotFound, isrc, storefront)
}

// SongsByISRC queries Apple Music's native
// GET /v1/catalog/{storefront}/songs?filter[isrc]={isrc} endpoint with
// include=albums,artists and extend=extendedAssetUrls. Results are stably
// partitioned so non-compilation releases rank ahead of compilations while
// preserving Apple's ordering within each tier.
//
// Apple answers HTTP 200 with an empty data array when no song matches;
// SongsByISRC returns an empty slice and nil error so search callers can render
// zero hits while single-target callers can wrap ErrISRCNotFound.
func (c *Client) SongsByISRC(ctx context.Context, storefront, isrc string) ([]Song, error) {
	code := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(isrc), "-", ""))
	if !isrcPattern.MatchString(code) {
		return nil, fmt.Errorf("ampapi: invalid ISRC %q", isrc)
	}
	params := url.Values{
		"filter[isrc]": {code},
		"include":      {"albums,artists"},
		"extend":       {"extendedAssetUrls"},
		"l":            {c.language},
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs", c.apiBase, storefront)
	var resp struct {
		Data []rawSong `json:"data"`
	}
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return nil, err
	}

	var primary, compilations []Song
	seen := make(map[string]struct{}, len(resp.Data))
	for _, raw := range resp.Data {
		if raw.ID == "" || (raw.Type != "" && raw.Type != "songs") {
			continue
		}
		if _, dup := seen[raw.ID]; dup {
			continue
		}
		seen[raw.ID] = struct{}{}
		s := mapSong(raw)
		s.ExtendedAssetURLsResolved = true
		isCompilation := len(raw.Relationships.Albums.Data) > 0 && raw.Relationships.Albums.Data[0].Attributes.IsCompilation
		if isCompilation {
			compilations = append(compilations, s)
		} else {
			primary = append(primary, s)
		}
	}
	out := make([]Song, 0, len(primary)+len(compilations))
	out = append(out, primary...)
	out = append(out, compilations...)
	return out, nil
}
