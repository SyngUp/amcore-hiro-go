package ampapi

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
)

const (
	// maxISRCBatchSize matches Apple Music's live-enforced filter[isrc] limit
	// (26+ values return HTTP 400 code 40005).
	maxISRCBatchSize = 25

	// maxISRCBatchConcurrency caps concurrent chunk fetches inside
	// SongsByISRCBatch; actual request pacing still flows through Client.gate.
	maxISRCBatchConcurrency = 4
)

type isrcNotFoundErr string

func (e isrcNotFoundErr) Error() string      { return string(e) }
func (e isrcNotFoundErr) NotFound() bool     { return true }
func (e isrcNotFoundErr) NonRetryable() bool { return true }

// ErrISRCNotFound signals that Apple Music returned no catalog songs for an
// ISRC in the requested storefront. It implements NotFound() bool so IsNotFound
// classifies it identically to an HTTP 404.
var ErrISRCNotFound error = isrcNotFoundErr("ampapi: ISRC not found")

// ISRCNotFoundError returns a formatted error wrapping ErrISRCNotFound.
func ISRCNotFoundError(storefront, isrc string) error {
	return fmt.Errorf("%w: %s in storefront %s", ErrISRCNotFound, isrc, storefront)
}

// NormalizeISRC strips whitespace and hyphens, uppercases raw, and reports
// whether it matches the 12-character ISO 3901 ISRC format.
func NormalizeISRC(raw string) (string, bool) {
	code := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""))
	if !isrcPattern.MatchString(code) {
		return "", false
	}
	return code, true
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
	code, ok := NormalizeISRC(isrc)
	if !ok {
		return nil, fmt.Errorf("ampapi: invalid ISRC %q", isrc)
	}
	res, err := c.fetchISRCChunk(ctx, storefront, []string{code})
	if err != nil {
		return nil, err
	}
	return res[code], nil
}

// SongsByISRCBatch queries Apple Music's native multi-value filter[isrc]
// endpoint in chunks of up to 25 unique valid ISRCs (Apple's hard parameter
// cap), with bounded concurrency across chunks and full pagination support.
//
// Every normalized valid ISRC in isrcs is present as a key in the returned map;
// ISRCs with no catalog matches in storefront map to an empty slice so callers
// can distinguish negative results from unfetched keys. Results per ISRC use
// the same deduplication and non-compilation-first ordering as SongsByISRC.
func (c *Client) SongsByISRCBatch(ctx context.Context, storefront string, isrcs []string) (map[string][]Song, error) {
	unique := make([]string, 0, len(isrcs))
	seen := make(map[string]struct{}, len(isrcs))
	for _, raw := range isrcs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		code, ok := NormalizeISRC(raw)
		if !ok {
			return nil, fmt.Errorf("ampapi: invalid ISRC %q", raw)
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		unique = append(unique, code)
	}
	if len(unique) == 0 {
		return map[string][]Song{}, nil
	}
	if len(unique) <= maxISRCBatchSize {
		return c.fetchISRCChunk(ctx, storefront, unique)
	}

	var chunks [][]string
	for chunk := range slices.Chunk(unique, maxISRCBatchSize) {
		chunks = append(chunks, chunk)
	}

	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	out := make(map[string][]Song, len(unique))
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	workers := min(maxISRCBatchConcurrency, len(chunks))
	jobs := make(chan []string, len(chunks))
	for _, chunk := range chunks {
		jobs <- chunk
	}
	close(jobs)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range jobs {
				if batchCtx.Err() != nil {
					return
				}
				part, err := c.fetchISRCChunk(batchCtx, storefront, chunk)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					mu.Unlock()
					return
				}
				mu.Lock()
				for k, v := range part {
					out[k] = v
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

type isrcSongCandidate struct {
	song          Song
	isCompilation bool
}

type rawISRCPage struct {
	Data []rawSong `json:"data"`
	Next string    `json:"next"`
	Meta struct {
		Filters struct {
			ISRC map[string][]struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"isrc"`
		} `json:"filters"`
	} `json:"meta"`
}

func (c *Client) resolveISRCNextURL(next string) (string, error) {
	resolved, err := c.resolveNextURL(next)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(resolved)
	if err != nil {
		return resolved, nil
	}
	q := u.Query()
	ensureCSVQueryToken(q, "include", "albums")
	ensureCSVQueryToken(q, "include", "artists")
	ensureCSVQueryToken(q, "extend", "extendedAssetUrls")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *Client) fetchISRCChunk(ctx context.Context, storefront string, codes []string) (map[string][]Song, error) {
	params := c.catalogQuery(url.Values{
		"filter[isrc]": {strings.Join(codes, ",")},
		"include":      {"albums,artists"},
		"extend":       {"extendedAssetUrls"},
	})
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs", c.apiBase, url.PathEscape(storefront))

	byID := make(map[string]isrcSongCandidate)
	metaRefs := make(map[string][]string, len(codes))
	byAttr := make(map[string][]string, len(codes))
	seenPages := make(map[string]struct{})

	processPage := func(page *rawISRCPage) {
		inMeta := make(map[string]struct{})
		for rawKey, refs := range page.Meta.Filters.ISRC {
			key, ok := NormalizeISRC(rawKey)
			if !ok {
				continue
			}
			for _, ref := range refs {
				if ref.ID == "" || (ref.Type != "" && ref.Type != "songs") {
					continue
				}
				inMeta[ref.ID] = struct{}{}
				metaRefs[key] = append(metaRefs[key], ref.ID)
			}
		}
		for _, raw := range page.Data {
			if raw.ID == "" || (raw.Type != "" && raw.Type != "songs") {
				continue
			}
			if _, exists := byID[raw.ID]; !exists {
				s := mapSong(raw)
				s.ExtendedAssetURLsResolved = true
				isComp := len(raw.Relationships.Albums.Data) > 0 && raw.Relationships.Albums.Data[0].Attributes.IsCompilation
				byID[raw.ID] = isrcSongCandidate{song: s, isCompilation: isComp}
			}
			if _, listed := inMeta[raw.ID]; !listed {
				if attrCode, ok := NormalizeISRC(raw.Attributes.ISRC); ok {
					byAttr[attrCode] = append(byAttr[attrCode], raw.ID)
				} else if len(codes) == 1 {
					byAttr[codes[0]] = append(byAttr[codes[0]], raw.ID)
				}
			}
		}
	}

	var page rawISRCPage
	if err := c.get(ctx, endpoint, params, &page); err != nil {
		return nil, err
	}
	processPage(&page)

	for next := strings.TrimSpace(page.Next); next != ""; {
		nextURL, err := c.resolveISRCNextURL(next)
		if err != nil {
			return nil, err
		}
		if _, dup := seenPages[nextURL]; dup {
			return nil, ErrRepeatedPage
		}
		seenPages[nextURL] = struct{}{}
		page = rawISRCPage{}
		if err := c.get(ctx, nextURL, nil, &page); err != nil {
			return nil, err
		}
		processPage(&page)
		next = strings.TrimSpace(page.Next)
	}

	out := make(map[string][]Song, len(codes))
	for _, code := range codes {
		var primary, compilations []Song
		seenID := make(map[string]struct{})
		appendIDs := func(ids []string) {
			for _, id := range ids {
				if _, dup := seenID[id]; dup {
					continue
				}
				cand, ok := byID[id]
				if !ok {
					continue
				}
				seenID[id] = struct{}{}
				if cand.isCompilation {
					compilations = append(compilations, cand.song)
				} else {
					primary = append(primary, cand.song)
				}
			}
		}
		appendIDs(metaRefs[code])
		appendIDs(byAttr[code])
		songs := make([]Song, 0, len(primary)+len(compilations))
		songs = append(songs, primary...)
		songs = append(songs, compilations...)
		out[code] = songs
	}
	return out, nil
}
