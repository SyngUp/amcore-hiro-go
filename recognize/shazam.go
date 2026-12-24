package recognize

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const defaultShazamBaseURL = "https://amp.shazam.com"

var (
	// ErrRateLimited reports HTTP 429 from the upstream recognition service.
	ErrRateLimited = errors.New("recognize: upstream rate-limited")
	// ErrUpstream reports a non-2xx or malformed response from upstream.
	ErrUpstream = errors.New("recognize: upstream error")

	appleMusicSongIDRe = regexp.MustCompile(`(?i)music\.apple\.com/[^/]+/(?:album/[^/]+/\d+\?[^#\s]*i=|song/[^/]+/)(\d+)`)
)

// EncodedSignature is a wire-ready Shazam signature submitted directly or
// generated from decoded audio.
type EncodedSignature struct {
	URI      string  `json:"uri"`
	SampleMS int     `json:"sample_ms"`
	StartSec float64 `json:"start_sec,omitempty"`
}

// Match is the normalized result from a Shazam recognition call.
type Match struct {
	Matched      bool    `json:"matched"`
	ShazamKey    string  `json:"shazam_key,omitempty"`
	Title        string  `json:"title,omitempty"`
	Artist       string  `json:"artist,omitempty"`
	Album        string  `json:"album,omitempty"`
	ISRC         string  `json:"isrc,omitempty"`
	AppleMusicID string  `json:"apple_music_id,omitempty"`
	CoverURL     string  `json:"cover_url,omitempty"`
	OffsetSec    float64 `json:"offset_sec,omitempty"`
	WindowStart  float64 `json:"window_start_sec,omitempty"`
	RetryMS      int     `json:"retry_ms,omitempty"`
}

// ShazamClient queries Shazam's discovery endpoint with acoustic signatures.
type ShazamClient struct {
	HTTP    *http.Client
	BaseURL string
}

// NewShazamClient creates a Shazam recognition client. When httpClient is nil,
// a default client with a 15-second timeout is used.
func NewShazamClient(httpClient *http.Client) *ShazamClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &ShazamClient{
		HTTP:    httpClient,
		BaseURL: defaultShazamBaseURL,
	}
}

// RecognizeSignature encodes sig and queries Shazam.
func (c *ShazamClient) RecognizeSignature(ctx context.Context, sig Signature) (Match, error) {
	uri, err := sig.EncodeURI()
	if err != nil {
		return Match{}, err
	}
	return c.RecognizeEncoded(ctx, EncodedSignature{
		URI:      uri,
		SampleMS: sig.DurationMS(),
	})
}

// RecognizeEncoded queries Shazam using an already-encoded data URI signature.
func (c *ShazamClient) RecognizeEncoded(ctx context.Context, sig EncodedSignature) (Match, error) {
	if _, err := DecodeURI(sig.URI); err != nil {
		return Match{}, err
	}
	sampleMS := sig.SampleMS
	if sampleMS <= 0 {
		sampleMS = WindowSeconds * 1000
	}

	nowMS := time.Now().UnixMilli()
	payload := map[string]any{
		"geolocation": map[string]any{
			"altitude":  300,
			"latitude":  45,
			"longitude": 2,
		},
		"signature": map[string]any{
			"samplems":  sampleMS,
			"timestamp": nowMS,
			"uri":       sig.URI,
		},
		"timestamp": nowMS,
		"timezone":  "UTC",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Match{}, err
	}

	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = defaultShazamBaseURL
	}
	endpoint := fmt.Sprintf(
		"%s/discovery/v5/en-US/US/iphone/-/tag/%s/%s?sync=true&webv3=true&sampling=true&connected=&shazamapiversion=v3&sharehub=true&hubv5minorversion=v5.1&hidelb=true&video=v3",
		base, strings.ToUpper(randomUUID()), randomUUID(),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Match{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Language", "en_US")
	req.Header.Set("User-Agent", "Shazam/15.32.0 (iPhone; iOS 17.5; Scale/3.00)")

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return Match{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Match{}, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return Match{}, fmt.Errorf("%w: status 429", ErrRateLimited)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Match{}, fmt.Errorf("%w: status %d", ErrUpstream, resp.StatusCode)
	}

	m, err := parseShazamResponse(raw)
	if err != nil {
		return Match{}, err
	}
	m.WindowStart = sig.StartSec
	return m, nil
}

// RecognizeBest tries up to len(sigs) candidate window signatures in order and
// returns the first confirmed match.
func (c *ShazamClient) RecognizeBest(ctx context.Context, sigs []EncodedSignature) (Match, error) {
	if len(sigs) == 0 {
		return Match{}, ErrInvalidSignature
	}
	var last Match
	for _, s := range sigs {
		m, err := c.RecognizeEncoded(ctx, s)
		if err != nil {
			return Match{}, err
		}
		if m.Matched {
			return m, nil
		}
		last = m
	}
	return last, nil
}

// IsLikelyDirtyISRCCollision reports whether a catalog candidate returned by
// an ISRC lookup is likely an unrelated track colliding on a misassigned ISRC
// (unrelated artist and title in the same script), while preserving localized
// CJK/Latin titles and Shazam's canonical Apple Music ID.
func IsLikelyDirtyISRCCollision(songID, songTitle, songArtist string, m Match) bool {
	if m.AppleMusicID != "" && songID == m.AppleMusicID {
		return false
	}
	if strings.TrimSpace(m.Artist) == "" || strings.TrimSpace(m.Title) == "" {
		return false
	}
	if hasTokenOverlap(songArtist, m.Artist) || hasTokenOverlap(songTitle, m.Title) {
		return false
	}
	if hasNonLatin(songArtist) != hasNonLatin(m.Artist) {
		return false
	}
	return true
}

func hasTokenOverlap(a, b string) bool {
	ta := normalizeTokens(a)
	tb := normalizeTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(ta))
	for _, tok := range ta {
		set[tok] = struct{}{}
	}
	for _, tok := range tb {
		if _, ok := set[tok]; ok {
			return true
		}
	}
	return false
}

func normalizeTokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func hasNonLatin(s string) bool {
	for _, r := range s {
		if r > 0x024F && unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

type shazamResponse struct {
	Matches []struct {
		ID     string  `json:"id"`
		Offset float64 `json:"offset"`
	} `json:"matches"`
	RetryMS int          `json:"retryms"`
	Track   *shazamTrack `json:"track"`
}

type shazamTrack struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	ISRC     string `json:"isrc"`
	Images   struct {
		CoverArtHQ string `json:"coverarthq"`
		CoverArt   string `json:"coverart"`
	} `json:"images"`
	Hub struct {
		Actions []struct {
			Name string `json:"name"`
			Type string `json:"type"`
			ID   string `json:"id"`
			URI  string `json:"uri"`
		} `json:"actions"`
		Options []struct {
			BeaconData struct {
				Type   string `json:"type"`
				AdamID string `json:"adamid"`
			} `json:"beacondata"`
			Actions []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				URI  string `json:"uri"`
			} `json:"actions"`
		} `json:"options"`
	} `json:"hub"`
	Sections []struct {
		Type     string `json:"type"`
		Metadata []struct {
			Title string `json:"title"`
			Text  string `json:"text"`
		} `json:"metadata"`
	} `json:"sections"`
}

func parseShazamResponse(raw []byte) (Match, error) {
	var resp shazamResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return Match{}, fmt.Errorf("%w: decode json: %v", ErrUpstream, err)
	}
	if resp.Track == nil || strings.TrimSpace(resp.Track.Title) == "" {
		return Match{Matched: false, RetryMS: resp.RetryMS}, nil
	}
	tr := resp.Track
	m := Match{
		Matched:      true,
		ShazamKey:    strings.TrimSpace(tr.Key),
		Title:        strings.TrimSpace(tr.Title),
		Artist:       strings.TrimSpace(tr.Subtitle),
		ISRC:         strings.ToUpper(strings.TrimSpace(tr.ISRC)),
		AppleMusicID: extractAppleMusicID(tr),
		CoverURL:     strings.TrimSpace(tr.Images.CoverArtHQ),
		RetryMS:      resp.RetryMS,
	}
	if m.CoverURL == "" {
		m.CoverURL = strings.TrimSpace(tr.Images.CoverArt)
	}
	if len(resp.Matches) > 0 {
		if off := resp.Matches[0].Offset; !math.IsNaN(off) && !math.IsInf(off, 0) {
			m.OffsetSec = off
		}
	}
	for _, sec := range tr.Sections {
		if sec.Type != "SONG" {
			continue
		}
		for _, meta := range sec.Metadata {
			if strings.EqualFold(meta.Title, "Album") && strings.TrimSpace(meta.Text) != "" {
				m.Album = strings.TrimSpace(meta.Text)
				break
			}
		}
	}
	return m, nil
}

func extractAppleMusicID(tr *shazamTrack) string {
	for _, a := range tr.Hub.Actions {
		if strings.EqualFold(a.Type, "applemusicplay") && isDigits(a.ID) {
			return a.ID
		}
	}
	for _, a := range tr.Hub.Actions {
		if strings.EqualFold(a.Name, "apple") && isDigits(a.ID) {
			return a.ID
		}
	}
	for _, opt := range tr.Hub.Options {
		if isDigits(opt.BeaconData.AdamID) {
			return opt.BeaconData.AdamID
		}
		for _, a := range opt.Actions {
			if isDigits(a.ID) && strings.Contains(strings.ToLower(a.Type), "apple") {
				return a.ID
			}
			if sub := appleMusicSongIDRe.FindStringSubmatch(a.URI); len(sub) == 2 {
				return sub[1]
			}
		}
	}
	for _, a := range tr.Hub.Actions {
		if sub := appleMusicSongIDRe.FindStringSubmatch(a.URI); len(sub) == 2 {
			return sub[1]
		}
	}
	return ""
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
