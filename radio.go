package amcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

const (
	// RadioKeyURIPrefix is the FairPlay key URI prefix used by Apple Music live radio streams.
	RadioKeyURIPrefix = "skd://linear/"
	// RadioFPSURL is Apple's live radio FairPlay key delivery endpoint.
	RadioFPSURL = "https://linear.tv.apple.com/v1/radio/streaming-key-delivery"
	// RadioPlayAssetsURL resolves radio CMAF HLS URLs, key servers, and FPS certificates.
	RadioPlayAssetsURL = "https://amp-api.music.apple.com/v1/play/assets"
	// RadioStationURLTemplate fetches station metadata and playParams from the AMP catalog API.
	RadioStationURLTemplate = "https://amp-api.music.apple.com/v1/catalog/%s/stations/%s"
	// RadioNextTracksURLTemplate fetches upcoming tracks from a tracks-based radio station.
	RadioNextTracksURLTemplate = "https://amp-api.music.apple.com/v1/me/stations/next-tracks/%s"

	RadioKeySystem     = "com.apple.fps"
	RadioDefaultEvent  = "beats1"
	RadioPlayKeyFormat = "web"

	DefaultRadioTrackLimit   = 10
	MaxRadioTrackLimit       = 100
	RadioNextTracksBatchSize = 10

	// StationType constants returned by ClassifyStation / RadioStationInfo.StationType.
	StationTypeTracks  = "tracks"
	StationTypeLive    = "live"
	StationTypeEpisode = "episode"
	StationTypeStream  = "stream"

	// Radio license request dialects returned by RadioLicenseFormat.
	RadioLicenseFormatRadio     = "radio"
	RadioLicenseFormatStreaming = "streaming"
	RadioLicenseFormatPodcast   = "podcast"

	maxRadioResponseBytes = 4 << 20
	maxRadioCertBytes     = 1 << 20
)

var (
	radioLicenseAllowedPaths = map[string]struct{}{
		"/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense":        {},
		"/WebObjects/MZPlay.woa/web/radio/versions/1/license":        {},
		"/v1/radio/streaming-key-delivery":                           {},
		"/v1/hls/streaming-key-delivery":                             {},
		"/v1/hls/anonymous/streaming-key-delivery":                   {},
		"/WebObjects/MZPlay.woa/wa/fpsRequest":                       {},
		"/WebObjects/MZPlayLocal.woa/wa/fpsRequest":                  {},
		"/WebObjects/MZPlay.woa/podcast/hls/license/streaming/start": {},
	}

	radioCertAllowedDomains = []string{
		"apple.com",
		"mzstatic.com",
		"applemusic.com",
	}

	tracksStationKinds = map[string]struct{}{
		"editorial":    {},
		"artistseeded": {},
		"query":        {},
		"user":         {},
		"algorithmic":  {},
	}
)

// RadioStationInfo holds normalized AMP catalog metadata and playParams for an Apple Music station.
type RadioStationInfo struct {
	StationID             string         `json:"station_id"`
	Name                  string         `json:"name"`
	Storefront            string         `json:"storefront"`
	IsLive                bool           `json:"is_live"`
	Kind                  string         `json:"kind"`
	PlayParams            map[string]any `json:"play_params"`
	URL                   string         `json:"url,omitempty"`
	ProviderName          string         `json:"provider_name,omitempty"`
	ArtworkURL            string         `json:"artwork_url,omitempty"`
	SupportedDRMs         []string       `json:"supported_drms,omitempty"`
	StreamingRadioSubType string         `json:"streaming_radio_subtype,omitempty"`
	MediaKind             string         `json:"media_kind,omitempty"`
	DurationMillis        int            `json:"duration_ms,omitempty"`
	AirTimeStart          string         `json:"air_time_start,omitempty"`
	AirTimeEnd            string         `json:"air_time_end,omitempty"`
	ShowName              string         `json:"show_name,omitempty"`
	ShowHost              string         `json:"show_host,omitempty"`
	EpisodeNumber         int            `json:"episode_number,omitempty"`
	RequiresSubscription  *bool          `json:"requires_subscription,omitempty"`
}

// StationType returns the normalized station category: "tracks", "live", "episode", or "stream".
func (s *RadioStationInfo) StationType() string {
	stype, _ := ClassifyStation(s)
	return stype
}

// IsVideo reports whether this station represents a video broadcast or video episode.
func (s *RadioStationInfo) IsVideo() bool {
	_, video := ClassifyStation(s)
	return video
}

// ClassifyStation classifies an Apple Music station into (stationType, isVideo)
// matching MusicKit and Hiro semantics.
func ClassifyStation(info *RadioStationInfo) (stationType string, isVideo bool) {
	if info == nil {
		return StationTypeStream, false
	}
	pp := info.PlayParams
	if strings.EqualFold(strings.TrimSpace(info.MediaKind), "video") {
		isVideo = true
	} else if rawMT, ok := pp["mediaType"]; ok {
		switch mt := rawMT.(type) {
		case float64:
			isVideo = mt == 1
		case int:
			isVideo = mt == 1
		case int64:
			isVideo = mt == 1
		}
	}
	fmtVal := strings.ToLower(strings.TrimSpace(anyString(pp["format"])))
	if fmtVal == "tracks" {
		return StationTypeTracks, false
	}
	if info.IsLive {
		return StationTypeLive, isVideo
	}
	if strings.EqualFold(strings.TrimSpace(info.StreamingRadioSubType), "episode") {
		return StationTypeEpisode, isVideo
	}
	if fmtVal == "stream" {
		return StationTypeStream, isVideo
	}
	if _, ok := tracksStationKinds[strings.ToLower(strings.TrimSpace(info.Kind))]; ok {
		return StationTypeTracks, false
	}
	return StationTypeStream, isVideo
}

// RadioTrack holds normalized catalog metadata for a track returned by a
// format=tracks radio station's next-tracks queue.
type RadioTrack struct {
	ID             string         `json:"id"`
	Kind           string         `json:"kind,omitempty"`
	Name           string         `json:"name"`
	ArtistName     string         `json:"artist_name,omitempty"`
	AlbumName      string         `json:"album_name,omitempty"`
	DurationMillis int            `json:"duration_ms,omitempty"`
	TrackNumber    int            `json:"track_number,omitempty"`
	DiscNumber     int            `json:"disc_number,omitempty"`
	ISRC           string         `json:"isrc,omitempty"`
	ArtworkURL     string         `json:"artwork_url,omitempty"`
	URL            string         `json:"url,omitempty"`
	Raw            map[string]any `json:"-"`
}

// RadioAsset holds the resolved radio CMAF/HLS URL, optional validated key server URL,
// and FairPlay certificate URL returned by /v1/play/assets.
type RadioAsset struct {
	HLSURL                   string         `json:"hls_url"`
	KeyServerURL             string         `json:"key_server_url"`
	CertURL                  string         `json:"cert_url"`
	HasDRM                   bool           `json:"has_drm"`
	KeyServerQueryParameters map[string]any `json:"key_server_query_parameters,omitempty"`
	Raw                      map[string]any `json:"-"`
}

// RadioKeyOptions configures multi-endpoint radio FPS license acquisition.
type RadioKeyOptions struct {
	KeyServerURL             string
	Event                    string
	StationID                string
	KeyServerQueryParameters map[string]any
}

// ResolvedRadioStream describes the resolved HLS media playlist URL(s) for a radio station.
type ResolvedRadioStream struct {
	HLSURL                 string
	MediaURL               string
	AudioURL               string
	IsVideo                bool
	IsDualTrack            bool
	IsDirectMedia          bool
	Geoblocked             bool
	SelectedVideoVariant   *hls.VideoVariant
	SelectedAudioVariant   *hls.AudioVariant
	SelectedAudioRendition *hls.MediaRendition
	DirectPlaylist         *hls.MediaPlaylist
}

// IsRadioKeyURI reports whether keyURI uses the live-radio skd://linear/ scheme.
func IsRadioKeyURI(keyURI string) bool {
	return strings.HasPrefix(keyURI, RadioKeyURIPrefix)
}

// IsAllowedRadioKeyServer validates that rawURL is an allowlisted Apple HTTPS
// radio/HLS license endpoint without userinfo, non-443 ports, or path traversal.
func IsAllowedRadioKeyServer(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "apple.com" && !strings.HasSuffix(host, ".apple.com") {
		return false
	}
	if strings.Contains(strings.ToLower(u.RawPath), "%2e") || strings.Contains(strings.ToLower(u.Path), "%2e") {
		return false
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == ".." {
			return false
		}
	}
	_, ok := radioLicenseAllowedPaths[u.Path]
	return ok
}

// IsAllowedRadioCertURL validates that rawURL is an allowlisted Apple HTTPS
// FairPlay certificate endpoint.
func IsAllowedRadioCertURL(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, dom := range radioCertAllowedDomains {
		if host == dom || strings.HasSuffix(host, "."+dom) {
			return true
		}
	}
	return false
}

// RadioLicenseFormat returns the MusicKit license payload dialect ("radio",
// "streaming", or "podcast") for keyServerURL.
func RadioLicenseFormat(keyServerURL string) string {
	u, err := url.Parse(strings.TrimSpace(keyServerURL))
	if err != nil {
		return RadioLicenseFormatRadio
	}
	p := u.Path
	if strings.HasSuffix(p, "/podcast/hls/license/streaming/start") {
		return RadioLicenseFormatPodcast
	}
	if strings.HasSuffix(p, "/fpsRequest") ||
		strings.HasSuffix(p, "/v1/hls/streaming-key-delivery") ||
		strings.HasSuffix(p, "/v1/hls/anonymous/streaming-key-delivery") {
		return RadioLicenseFormatStreaming
	}
	return RadioLicenseFormatRadio
}

// IsGeoblockedRadioURL reports whether an Apple event CDN playlist URL points
// to a /nogeo/ unavailable placeholder slate.
func IsGeoblockedRadioURL(rawURL string) bool {
	if strings.TrimSpace(rawURL) == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return strings.HasSuffix(host, ".applemusic.com") && strings.Contains(strings.ToLower(u.Path), "/nogeo/")
}

// ParseRadioHexIV parses an HLS IV=0x... hex string into a 16-byte IV.
func ParseRadioHexIV(ivText string) ([]byte, error) {
	raw := strings.TrimSpace(ivText)
	if raw == "" {
		return nil, nil
	}
	if strings.HasPrefix(strings.ToLower(raw), "0x") {
		raw = raw[2:]
	}
	if raw == "" || len(raw) > 32 {
		return nil, fmt.Errorf("amcore: invalid radio hex IV %q", ivText)
	}
	padded := strings.Repeat("0", 32-len(raw)) + raw
	out, err := hex.DecodeString(padded)
	if err != nil {
		return nil, fmt.Errorf("amcore: invalid radio hex IV %q: %w", ivText, err)
	}
	return out, nil
}

// BuildRadioLicensePayload builds the JSON request payload matching the target
// Apple radio/HLS license server dialect.
func BuildRadioLicensePayload(spcBytes []byte, keyURI string, opts RadioKeyOptions) ([]byte, error) {
	if len(spcBytes) == 0 {
		return nil, errors.New("amcore: radio SPC payload must not be empty")
	}
	if !strings.HasPrefix(keyURI, "skd://") {
		return nil, fmt.Errorf("amcore: radio FPS key URI must start with skd://, got %q", keyURI)
	}
	keyServerURL := strings.TrimSpace(opts.KeyServerURL)
	if keyServerURL == "" {
		keyServerURL = RadioFPSURL
	}
	event := strings.TrimSpace(opts.Event)
	if event == "" {
		event = RadioDefaultEvent
	}
	challenge := base64.StdEncoding.EncodeToString(spcBytes)
	fmtKind := RadioLicenseFormat(keyServerURL)
	u, _ := url.Parse(keyServerURL)
	path := ""
	if u != nil {
		path = u.Path
	}

	switch fmtKind {
	case RadioLicenseFormatStreaming:
		entry := map[string]any{
			"lease-action": "start",
			"id":           1,
			"challenge":    challenge,
			"uri":          keyURI,
			"key-system":   RadioKeySystem,
		}
		for k, v := range opts.KeyServerQueryParameters {
			if _, exists := entry[k]; !exists && v != nil {
				entry[k] = v
			}
		}
		return json.Marshal(map[string]any{
			"streaming-request": map[string]any{
				"version":        1,
				"streaming-keys": []any{entry},
			},
		})
	case RadioLicenseFormatPodcast:
		return json.Marshal(map[string]any{
			"version": 1,
			"license-requests": []any{
				map[string]any{
					"id":         1,
					"adam-id":    opts.StationID,
					"challenge":  challenge,
					"uri":        keyURI,
					"key-system": RadioKeySystem,
				},
			},
		})
	default:
		if strings.HasSuffix(path, "/v1/radio/streaming-key-delivery") {
			if !IsRadioKeyURI(keyURI) {
				return nil, fmt.Errorf("amcore: radio key URI must start with %s", RadioKeyURIPrefix)
			}
			return json.Marshal(map[string]string{
				"challenge":  challenge,
				"uri":        keyURI,
				"key-system": RadioKeySystem,
				"event":      event,
			})
		}
		payload := map[string]any{
			"challenge":      challenge,
			"uri":            keyURI,
			"key-system":     RadioKeySystem,
			"isLibrary":      false,
			"user-initiated": true,
		}
		if opts.StationID != "" {
			payload["adamId"] = opts.StationID
		}
		return json.Marshal(payload)
	}
}

// NormalizeStationID normalizes an Apple Music station URL, ra.* ID, or bare numeric ID
// into (stationID, optionalStorefront).
func NormalizeStationID(raw string) (stationID, storefront string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("amcore: empty radio station identifier")
	}
	if strings.Contains(s, "://") {
		u, perr := url.Parse(s)
		if perr != nil {
			return "", "", fmt.Errorf("amcore: parse station URL %q: %w", raw, perr)
		}
		segs := splitNonEmptyPath(u.Path)
		idx := -1
		for i, seg := range segs {
			if seg == "station" {
				idx = i
				break
			}
		}
		if idx < 0 || idx+1 >= len(segs) {
			return "", "", fmt.Errorf("amcore: URL %q is not a station link", raw)
		}
		if idx > 0 && len(segs[idx-1]) == 2 {
			storefront = strings.ToLower(segs[idx-1])
		}
		last := segs[len(segs)-1]
		id, _, nerr := NormalizeStationID(last)
		if nerr != nil {
			return "", "", nerr
		}
		return id, storefront, nil
	}
	if isAllDigits(s) {
		return "ra." + s, "", nil
	}
	if strings.HasPrefix(s, "ra.") && len(s) > 3 {
		for _, r := range s[3:] {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '.' || r == '_' || r == '-') {
				return "", "", fmt.Errorf("amcore: invalid radio station identifier %q", raw)
			}
		}
		return s, "", nil
	}
	return "", "", fmt.Errorf("amcore: invalid radio station identifier %q", raw)
}

func splitNonEmptyPath(p string) []string {
	var out []string
	for _, seg := range strings.Split(p, "/") {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (c *Client) androidAMPTokens(ctx context.Context, forceRefresh bool) (apiTok, mut string, err error) {
	mut, _, _, err = c.MediaUserToken(ctx, forceRefresh)
	if err != nil {
		return "", "", err
	}
	c.tokMu.Lock()
	cachedAPI := c.apiToken
	cachedExp := c.apiTokenExp
	c.tokMu.Unlock()
	if account.IsAPITokenFresh(cachedAPI, cachedExp, time.Now(), account.DefaultTokenExpirySkew) {
		return cachedAPI, mut, nil
	}
	apiTok, err = c.DeveloperToken(ctx)
	if err != nil {
		return "", "", err
	}
	return apiTok, mut, nil
}

func (c *Client) doAndroidAMPRequest(ctx context.Context, method, rawURL string, reqBody []byte, extraHeaders map[string]string) ([]byte, error) {
	ua := c.session.UserAgent
	if strings.TrimSpace(ua) == "" {
		ua = account.DefaultAgent
	}
	for attempt := 0; attempt < 2; attempt++ {
		apiTok, mut, err := c.androidAMPTokens(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		var bodyReader io.Reader
		if len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiTok))
		req.Header.Set("Media-User-Token", strings.TrimSpace(mut))
		req.Header.Set("User-Agent", strings.TrimSpace(ua))
		req.Header.Set("Accept", "application/json")
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRadioResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if len(body) > maxRadioResponseBytes {
			return nil, fmt.Errorf("amcore: radio AMP response exceeded %d bytes", maxRadioResponseBytes)
		}
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && attempt == 0 {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, newStoreStatusError("radio AMP", resp.StatusCode, resp.Header)
		}
		return body, nil
	}
	return nil, errors.New("amcore: radio AMP authentication failed")
}

func (c *Client) doAndroidAMPGet(ctx context.Context, rawURL string) ([]byte, error) {
	return c.doAndroidAMPRequest(ctx, http.MethodGet, rawURL, nil, nil)
}

func extractRadioShowInfo(entry map[string]any) (showName, showHost string) {
	rels, _ := entry["relationships"].(map[string]any)
	showRel, _ := rels["radio-show"].(map[string]any)
	data, _ := showRel["data"].([]any)
	for _, item := range data {
		m, _ := item.(map[string]any)
		attrs, _ := m["attributes"].(map[string]any)
		if attrs == nil {
			continue
		}
		name := strings.TrimSpace(anyString(attrs["name"]))
		if name == "" {
			name = strings.TrimSpace(anyString(attrs["shortName"]))
		}
		host := strings.TrimSpace(anyString(attrs["showHostName"]))
		if name != "" || host != "" {
			return name, host
		}
	}
	return "", ""
}

func positiveIntFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return int(x)
		}
	case int:
		if x > 0 {
			return x
		}
	case int64:
		if x > 0 {
			return int(x)
		}
	}
	return 0
}

// RadioStation fetches radio station metadata, playParams, and optional radio-show
// relationships from the AMP catalog API using Android-native headers.
func (c *Client) RadioStation(ctx context.Context, stationID, storefront string) (*RadioStationInfo, error) {
	normID, urlSF, err := NormalizeStationID(stationID)
	if err != nil {
		return nil, err
	}
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if sf == "" {
		sf = urlSF
	}
	if sf == "" {
		sf = c.Region(ctx)
	}
	if reg := account.RegionFromStorefront(sf); reg != "" {
		sf = reg
	}
	if sf == "" {
		sf = "us"
	}

	targetURL := fmt.Sprintf(RadioStationURLTemplate, url.PathEscape(sf), url.PathEscape(normID)) + "?include=radio-show"
	raw, err := c.doAndroidAMPGet(ctx, targetURL)
	if err != nil {
		return nil, fmt.Errorf("amcore: radio station %s: %w", normID, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("amcore: decode radio station reply: %w", err)
	}
	data, _ := doc["data"].([]any)
	if len(data) == 0 {
		return nil, fmt.Errorf("amcore: radio station %s response contained no data", normID)
	}
	entry, _ := data[0].(map[string]any)
	attrs, _ := entry["attributes"].(map[string]any)
	if attrs == nil {
		return nil, fmt.Errorf("amcore: radio station %s missing attributes", normID)
	}
	playParams, _ := attrs["playParams"].(map[string]any)
	if len(playParams) == 0 {
		return nil, fmt.Errorf("amcore: radio station %s missing playParams", normID)
	}
	idStr, _ := entry["id"].(string)
	if idStr == "" {
		idStr = normID
	}
	isLive, _ := attrs["isLive"].(bool)
	var artURL string
	if art, ok := attrs["artwork"].(map[string]any); ok {
		if u, ok := art["url"].(string); ok {
			artURL = strings.TrimSpace(u)
		}
	}
	var drms []string
	if rawDRMs, ok := attrs["supportedDrms"].([]any); ok {
		for _, item := range rawDRMs {
			if s, ok := item.(string); ok && s != "" {
				drms = append(drms, s)
			}
		}
	}
	airTime, _ := attrs["airTime"].(map[string]any)
	showName, showHost := extractRadioShowInfo(entry)
	var reqSub *bool
	if b, ok := attrs["requiresSubscription"].(bool); ok {
		val := b
		reqSub = &val
	}
	paramsCopy := make(map[string]any, len(playParams))
	for k, v := range playParams {
		paramsCopy[k] = v
	}
	return &RadioStationInfo{
		StationID:             idStr,
		Name:                  anyString(attrs["name"]),
		Storefront:            sf,
		IsLive:                isLive,
		Kind:                  anyString(attrs["kind"]),
		PlayParams:            paramsCopy,
		URL:                   anyString(attrs["url"]),
		ProviderName:          anyString(attrs["stationProviderName"]),
		ArtworkURL:            artURL,
		SupportedDRMs:         drms,
		StreamingRadioSubType: anyString(attrs["streamingRadioSubType"]),
		MediaKind:             anyString(attrs["mediaKind"]),
		DurationMillis:        positiveIntFromAny(attrs["durationInMillis"]),
		AirTimeStart:          anyString(airTime["start"]),
		AirTimeEnd:            anyString(airTime["end"]),
		ShowName:              showName,
		ShowHost:              showHost,
		EpisodeNumber:         positiveIntFromAny(attrs["episodeNumber"]),
		RequiresSubscription:  reqSub,
	}, nil
}

// RadioStationNextTracks fetches up to limit upcoming tracks from a format=tracks
// radio station via POST /v1/me/stations/next-tracks/{stationID}?limit={batch}.
func (c *Client) RadioStationNextTracks(ctx context.Context, stationID string, limit int) ([]RadioTrack, error) {
	normID, _, err := NormalizeStationID(stationID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultRadioTrackLimit
	}
	if limit > MaxRadioTrackLimit {
		return nil, fmt.Errorf("amcore: radio track limit must be between 1 and %d, got %d", MaxRadioTrackLimit, limit)
	}
	reqLimit := max(3, (limit/RadioNextTracksBatchSize)+3)
	seen := make(map[string]struct{}, limit)
	out := make([]RadioTrack, 0, limit)
	emptyRounds := 0

	for round := 0; round < reqLimit && len(out) < limit; round++ {
		remaining := limit - len(out)
		batchSize := min(RadioNextTracksBatchSize, max(1, remaining))
		targetURL := fmt.Sprintf(RadioNextTracksURLTemplate, url.PathEscape(normID)) + "?limit=" + strconv.Itoa(batchSize)
		raw, err := c.doAndroidAMPRequest(ctx, http.MethodPost, targetURL, nil, map[string]string{
			"Content-Type": "application/json",
		})
		if err != nil {
			return nil, fmt.Errorf("amcore: radio next-tracks %s: %w", normID, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("amcore: decode radio next-tracks reply: %w", err)
		}
		items, _ := doc["data"].([]any)
		if len(items) == 0 {
			break
		}
		added := 0
		for _, rawItem := range items {
			entry, _ := rawItem.(map[string]any)
			if entry == nil {
				continue
			}
			id := strings.TrimSpace(anyString(entry["id"]))
			attrs, _ := entry["attributes"].(map[string]any)
			if id == "" || attrs == nil {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			var artURL string
			if art, ok := attrs["artwork"].(map[string]any); ok {
				artURL = strings.TrimSpace(anyString(art["url"]))
			}
			out = append(out, RadioTrack{
				ID:             id,
				Kind:           anyString(entry["type"]),
				Name:           anyString(attrs["name"]),
				ArtistName:     anyString(attrs["artistName"]),
				AlbumName:      anyString(attrs["albumName"]),
				DurationMillis: positiveIntFromAny(attrs["durationInMillis"]),
				TrackNumber:    positiveIntFromAny(attrs["trackNumber"]),
				DiscNumber:     positiveIntFromAny(attrs["discNumber"]),
				ISRC:           anyString(attrs["isrc"]),
				ArtworkURL:     artURL,
				URL:            anyString(attrs["url"]),
				Raw:            entry,
			})
			added++
			if len(out) >= limit {
				break
			}
		}
		if added == 0 {
			emptyRounds++
			if emptyRounds >= 2 {
				break
			}
		} else {
			emptyRounds = 0
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("amcore: radio next-tracks %s returned no playable tracks", normID)
	}
	return out, nil
}

// RadioPlayAsset resolves a radio station's CMAF/HLS URL, validated Apple license
// server URL (optional for hasDrm=false clear streams), and FPS certificate URL.
func (c *Client) RadioPlayAsset(ctx context.Context, playParams map[string]any) (*RadioAsset, error) {
	if len(playParams) == 0 {
		return nil, errors.New("amcore: empty radio playParams")
	}
	q := encodeRadioPlayParams(playParams, RadioPlayKeyFormat)
	targetURL := RadioPlayAssetsURL + "?" + q
	raw, err := c.doAndroidAMPGet(ctx, targetURL)
	if err != nil {
		return nil, fmt.Errorf("amcore: radio play/assets: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("amcore: decode radio play/assets: %w", err)
	}
	var assets []any
	if res, ok := doc["results"].(map[string]any); ok {
		assets, _ = res["assets"].([]any)
	}
	if len(assets) == 0 {
		assets, _ = doc["assets"].([]any)
	}
	if len(assets) == 0 {
		return nil, errors.New("amcore: radio play/assets returned no playable assets")
	}
	asset, _ := assets[0].(map[string]any)
	if asset == nil {
		return nil, errors.New("amcore: radio play/assets returned invalid asset entry")
	}
	hlsURL := strings.TrimSpace(anyString(asset["url"]))
	if hlsURL == "" {
		hlsURL = strings.TrimSpace(anyString(asset["hlsUrl"]))
	}
	keyServerURL := strings.TrimSpace(anyString(asset["keyServerUrl"]))
	certURL := extractRadioCertURL(asset)
	var keyServerQP map[string]any
	if rawQP, ok := asset["keyServerQueryParameters"].(map[string]any); ok && len(rawQP) > 0 {
		keyServerQP = make(map[string]any, len(rawQP))
		for k, v := range rawQP {
			keyServerQP[k] = v
		}
	}

	if !strings.HasPrefix(hlsURL, "https://") {
		return nil, errors.New("amcore: radio play/assets returned no valid HLS URL")
	}

	hasDRM := true
	if keyServerURL != "" {
		if !IsAllowedRadioKeyServer(keyServerURL) {
			return nil, fmt.Errorf("amcore: unsupported radio key server %q", keyServerURL)
		}
		if !IsAllowedRadioCertURL(certURL) {
			return nil, fmt.Errorf("amcore: radio play/assets returned invalid FPS certificate URL %q", certURL)
		}
	} else if hint, ok := playParams["hasDrm"].(bool); ok && !hint {
		hasDRM = false
		certURL = ""
	} else {
		return nil, errors.New("amcore: unsupported radio key server \"\"")
	}

	rawCopy := make(map[string]any, len(asset))
	for k, v := range asset {
		rawCopy[k] = v
	}
	return &RadioAsset{
		HLSURL:                   hlsURL,
		KeyServerURL:             keyServerURL,
		CertURL:                  certURL,
		HasDRM:                   hasDRM,
		KeyServerQueryParameters: keyServerQP,
		Raw:                      rawCopy,
	}, nil
}

func encodeRadioPlayParams(playParams map[string]any, keyFormat string) string {
	keys := make([]string, 0, len(playParams))
	for k := range playParams {
		if k == "keyFormat" && keyFormat != "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := url.Values{}
	for _, k := range keys {
		v := playParams[k]
		if v == nil {
			continue
		}
		switch x := v.(type) {
		case bool:
			if x {
				vals.Set(k, "true")
			} else {
				vals.Set(k, "false")
			}
		default:
			vals.Set(k, anyString(x))
		}
	}
	if keyFormat != "" {
		vals.Set("keyFormat", keyFormat)
	}
	return vals.Encode()
}

func extractRadioCertURL(asset map[string]any) string {
	if s, ok := asset["fairPlayKeyCertificateUrl"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	for k, v := range asset {
		s, ok := v.(string)
		if !ok {
			continue
		}
		low := strings.ToLower(k)
		if strings.Contains(low, "cert") && (strings.Contains(low, "fairplay") || strings.Contains(low, "fps") || strings.Contains(low, "skd") || low == "certurl" || low == "certificateurl" || low == "keycertificateurl") {
			if IsAllowedRadioCertURL(s) {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// RadioCertificate downloads (and caches in memory by URL) a DER-encoded live-radio
// FairPlay Streaming certificate, deduplicating concurrent fetches via singleflight.
func (c *Client) RadioCertificate(ctx context.Context, certURL string) ([]byte, error) {
	certURL = strings.TrimSpace(certURL)
	if !IsAllowedRadioCertURL(certURL) {
		return nil, fmt.Errorf("amcore: radio FPS certificate URL must be an allowed https endpoint, got %q", certURL)
	}
	c.certMu.Lock()
	if cached, ok := c.radioCerts[certURL]; ok && len(cached) > 0 {
		out := append([]byte(nil), cached...)
		c.certMu.Unlock()
		return out, nil
	}
	if f := c.radioCertFlights[certURL]; f != nil {
		c.certMu.Unlock()
		select {
		case <-f.done:
			if f.err != nil {
				return nil, f.err
			}
			return append([]byte(nil), f.data...), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &bytesFlight{done: make(chan struct{})}
	if c.radioCertFlights == nil {
		c.radioCertFlights = make(map[string]*bytesFlight)
	}
	c.radioCertFlights[certURL] = f
	c.certMu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		raw, err := c.fetchRadioCertificate(fetchCtx, certURL)
		f.data, f.err = raw, err
		c.certMu.Lock()
		if err == nil && len(raw) > 0 {
			if c.radioCerts == nil {
				c.radioCerts = make(map[string][]byte)
			}
			c.radioCerts[certURL] = append([]byte(nil), raw...)
		}
		if c.radioCertFlights[certURL] == f {
			delete(c.radioCertFlights, certURL)
		}
		c.certMu.Unlock()
		close(f.done)
	}()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return append([]byte(nil), f.data...), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) fetchRadioCertificate(ctx context.Context, certURL string) ([]byte, error) {
	ua := c.session.UserAgent
	if strings.TrimSpace(ua) == "" {
		ua = account.DefaultAgent
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, certURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", strings.TrimSpace(ua))
	req.Header.Set("Accept", "*/*")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("amcore: fetch radio FPS cert: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRadioCertBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newStoreStatusError("fetch radio FPS cert", resp.StatusCode, resp.Header)
	}
	if len(raw) == 0 || len(raw) > maxRadioCertBytes {
		return nil, fmt.Errorf("amcore: invalid radio FPS cert size %d", len(raw))
	}
	if raw[0] != 0x30 {
		return nil, errors.New("amcore: radio FPS certificate is not a valid DER payload")
	}
	if _, err := fairplay.SelectLeafCert(raw); err != nil {
		return nil, fmt.Errorf("amcore: validate radio FPS cert: %w", err)
	}
	return raw, nil
}

func radioLicenseCode(v any) string {
	if v == nil {
		return ""
	}
	if _, isBool := v.(bool); isBool {
		return ""
	}
	switch x := v.(type) {
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return strings.TrimSpace(anyString(v))
	}
}

func formatRadioLicenseDetail(statusText, code, failureType, message string) string {
	var parts []string
	if statusText != "" {
		parts = append(parts, "status="+statusText)
	}
	if code != "" {
		parts = append(parts, "code="+code)
	}
	if failureType != "" {
		parts = append(parts, "failureType="+failureType)
	}
	detail := "amcore: radio streaming-key-delivery rejected the SPC"
	if len(parts) > 0 {
		detail += " (" + strings.Join(parts, ", ") + ")"
	}
	if message != "" {
		detail += ": " + message
	}
	return detail
}

func radioLicenseFields(doc map[string]any) (failureType, code, statusText, message string, statusInt int) {
	failureType = radioLicenseCode(doc["failureType"])
	code = radioLicenseCode(doc["errorCode"])
	if code == "0" {
		code = ""
	}
	statusText = radioLicenseCode(doc["status"])
	statusInt, _ = strconv.Atoi(statusText)
	message = strings.TrimSpace(anyString(doc["customerMessage"]))
	if message == "" {
		if dialog, ok := doc["dialog"].(map[string]any); ok {
			message = strings.TrimSpace(anyString(dialog["message"]))
		}
	}
	return failureType, code, statusText, message, statusInt
}

func classifyRadioLicenseSpecificError(doc map[string]any, httpStatus int) error {
	if doc == nil {
		return nil
	}
	if account.IsDeviceLimitDoc(doc) {
		return fmt.Errorf("%w: radio streaming-key-delivery", ErrDeviceLimitReached)
	}

	failureType, code, statusText, message, statusInt := radioLicenseFields(doc)
	detail := formatRadioLicenseDetail(statusText, code, failureType, message)

	// Check regional refusals across failureType, errorCode, and status
	// regardless of whether status is present or zero.
	for _, c := range []string{failureType, code, statusText} {
		switch c {
		case "3076", "3077":
			pe := ampapi.PlaybackError{
				Endpoint:        "streaming-key-delivery",
				FailureType:     c,
				CustomerMessage: message,
			}
			return &regionalUnavailableError{
				msg:   fmt.Sprintf("%s: %s", detail, pe.Error()),
				cause: pe,
			}
		case "3046", "-1002":
			le := ampapi.LicenseError{
				KeySystem:       ampapi.KeySystemFairPlay,
				Status:          statusInt,
				ErrorCode:       code,
				CustomerMessage: message,
			}
			return &regionalUnavailableError{
				msg:   fmt.Sprintf("%s: %s", detail, le.Error()),
				cause: le,
			}
		}
	}

	// Preserve PlaybackError(2002) alongside ErrSessionExpired so callers can
	// match both errors.Is(_, ErrSessionExpired) and ampapi.IsUserTokenRejected.
	if failureType == "2002" || code == "2002" || statusText == "2002" {
		pe := ampapi.PlaybackError{
			Endpoint:        "streaming-key-delivery",
			FailureType:     "2002",
			CustomerMessage: message,
		}
		return fmt.Errorf("%w: %s: %w", ErrSessionExpired, detail, pe)
	}

	if sf := account.ClassifySessionFailure(httpStatus, doc); sf != nil {
		return fmt.Errorf("%w: radio streaming-key-delivery %s", ErrSessionExpired, sf.Reason)
	}
	return nil
}

func classifyRadioLicenseGenericStatus(doc map[string]any) error {
	if doc == nil {
		return nil
	}
	st, ok := doc["status"]
	if !ok || st == nil {
		return nil
	}
	failureType, code, statusText, message, statusInt := radioLicenseFields(doc)
	rejected := false
	if b, isBool := st.(bool); isBool {
		rejected = b
		if rejected && statusText == "" {
			statusText = "true"
		}
	} else if f, ok := st.(float64); ok && int(f) != 0 {
		rejected = true
	} else if s, ok := st.(string); ok && strings.TrimSpace(s) != "" && strings.TrimSpace(s) != "0" {
		rejected = true
	}
	if !rejected {
		return nil
	}
	detail := formatRadioLicenseDetail(statusText, code, failureType, message)
	return fmt.Errorf("%s: %w", detail, ampapi.LicenseError{
		KeySystem:       ampapi.KeySystemFairPlay,
		Status:          statusInt,
		ErrorCode:       code,
		CustomerMessage: message,
	})
}

func extractRadioLicenseCKC(rawDoc map[string]any, fmtKind string, httpStatus int) ([]byte, error) {
	if err := classifyRadioLicenseSpecificError(rawDoc, httpStatus); err != nil {
		return nil, err
	}
	var entry map[string]any
	switch fmtKind {
	case RadioLicenseFormatStreaming:
		if sr, ok := rawDoc["streaming-response"].(map[string]any); ok {
			if keys, ok := sr["streaming-keys"].([]any); ok && len(keys) > 0 {
				entry, _ = keys[0].(map[string]any)
			}
		}
	case RadioLicenseFormatPodcast:
		if resps, ok := rawDoc["license-responses"].([]any); ok && len(resps) > 0 {
			entry, _ = resps[0].(map[string]any)
		}
	default:
		entry = rawDoc
	}
	if entry == nil {
		if err := classifyRadioLicenseGenericStatus(rawDoc); err != nil {
			return nil, err
		}
		return nil, errors.New("amcore: radio streaming-key-delivery returned no license entry")
	}
	if fmtKind != RadioLicenseFormatRadio {
		if err := classifyRadioLicenseSpecificError(entry, httpStatus); err != nil {
			return nil, err
		}
		if err := classifyRadioLicenseGenericStatus(entry); err != nil {
			return nil, err
		}
	}
	if err := classifyRadioLicenseGenericStatus(rawDoc); err != nil {
		return nil, err
	}
	encoded := strings.TrimSpace(anyString(entry["license"]))
	if encoded == "" {
		encoded = strings.TrimSpace(anyString(entry["ckc"]))
	}
	if encoded == "" {
		return nil, errors.New("amcore: radio streaming-key-delivery returned no license CKC")
	}
	ckcBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("amcore: decode radio CKC base64: %w", err)
	}
	return ckcBytes, nil
}

// FetchRadioKeyWithOptions builds an SPC v2 for keyURI, posts an unsigned
// Android-native Store request to any allowlisted Apple radio/HLS license
// endpoint, and unwraps the returned CKC into a hardware-accelerated *fairplay.Key.
func (c *Client) FetchRadioKeyWithOptions(ctx context.Context, keyURI string, certDER []byte, opts RadioKeyOptions) (*KeyMaterial, error) {
	keyServerURL := strings.TrimSpace(opts.KeyServerURL)
	if keyServerURL == "" {
		keyServerURL = RadioFPSURL
	}
	if !IsAllowedRadioKeyServer(keyServerURL) {
		return nil, fmt.Errorf("amcore: unsupported radio key server %q", keyServerURL)
	}
	u, _ := url.Parse(keyServerURL)
	if u != nil && strings.HasSuffix(u.Path, "/v1/radio/streaming-key-delivery") {
		if !IsRadioKeyURI(keyURI) {
			return nil, fmt.Errorf("amcore: radio key URI must start with %s", RadioKeyURIPrefix)
		}
	} else if !strings.HasPrefix(keyURI, "skd://") {
		return nil, fmt.Errorf("amcore: radio key URI must start with skd://, got %q", keyURI)
	}
	if len(certDER) == 0 {
		return nil, errors.New("amcore: radio FPS certificate DER is required")
	}
	art, err := fairplay.BuildSPC(fairplay.SPCRequest{
		CertDER: certDER,
		KeyURI:  keyURI,
		AdamID:  0,
	})
	if err != nil {
		return nil, fmt.Errorf("amcore: build radio SPC: %w", err)
	}
	opts.KeyServerURL = keyServerURL
	body, err := BuildRadioLicensePayload(art.Data, keyURI, opts)
	if err != nil {
		return nil, err
	}
	status, respHdr, respBody, err := c.doStoreRequest(
		ctx,
		http.MethodPost,
		keyServerURL,
		map[string]string{
			"Content-Type": "application/json",
			"Accept":       "*/*",
		},
		body,
		account.RequestOptions{NoSign: true},
	)
	if err != nil {
		return nil, fmt.Errorf("amcore: radio streaming-key-delivery request: %w", err)
	}
	if status != http.StatusOK {
		if sf := account.ClassifySessionFailure(status, nil); sf != nil {
			return nil, fmt.Errorf("%w: radio streaming-key-delivery %s", ErrSessionExpired, sf.Reason)
		}
		return nil, newStoreStatusError("radio streaming-key-delivery", status, respHdr)
	}
	var rawDoc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(respBody), &rawDoc); err != nil {
		return nil, fmt.Errorf("amcore: decode radio streaming-key-delivery reply: %w", err)
	}
	fmtKind := RadioLicenseFormat(keyServerURL)
	ckcBytes, err := extractRadioLicenseCKC(rawDoc, fmtKind, status)
	if err != nil {
		return nil, err
	}
	return unwrapCKCKeyMaterial(ckcBytes, art.Materials.R1, art.Materials.AntiReplaySeed, art.Materials.SK, keyURI)
}

// FetchRadioKey builds an SPC v2 for a radio key URI, posts an unsigned
// Android-native Store request to keyServerURL, and unwraps the returned CKC.
func (c *Client) FetchRadioKey(ctx context.Context, keyURI string, certDER []byte, keyServerURL, event string) (*KeyMaterial, error) {
	return c.FetchRadioKeyWithOptions(ctx, keyURI, certDER, RadioKeyOptions{
		KeyServerURL: keyServerURL,
		Event:        event,
	})
}

// ResolveRadioPlaylist fetches hlsURL and resolves either a direct media playlist,
// an audio variant, or a dual-track video+audio pair from an HLS master playlist.
func (c *Client) ResolveRadioPlaylist(ctx context.Context, hlsURL, audioCodec, videoQuality string, preferVideo bool) (*ResolvedRadioStream, error) {
	ua := c.session.UserAgent
	if strings.TrimSpace(ua) == "" {
		ua = account.DefaultAgent
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hlsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", strings.TrimSpace(ua))
	req.Header.Set("Accept", "*/*")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("amcore: fetch radio playlist: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRadioResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newStoreStatusError("radio playlist", resp.StatusCode, resp.Header)
	}
	if len(raw) > maxRadioResponseBytes {
		return nil, fmt.Errorf("amcore: radio playlist exceeded %d bytes", maxRadioResponseBytes)
	}
	baseURL := hlsURL
	if resp.Request != nil && resp.Request.URL != nil {
		baseURL = resp.Request.URL.String()
	}
	text := string(raw)

	if !hls.IsMasterPlaylist(text) {
		pl, err := hls.ParseMediaPlaylist(text, baseURL)
		if err != nil {
			return nil, fmt.Errorf("amcore: parse direct radio media playlist: %w", err)
		}
		return &ResolvedRadioStream{
			HLSURL:         hlsURL,
			MediaURL:       baseURL,
			IsVideo:        preferVideo,
			IsDirectMedia:  true,
			Geoblocked:     IsGeoblockedRadioURL(baseURL),
			DirectPlaylist: &pl,
		}, nil
	}

	master, err := hls.ParseMasterPlaylist(text, baseURL)
	if err != nil {
		return nil, fmt.Errorf("amcore: parse radio master playlist: %w", err)
	}
	var videoVars []hls.VideoVariant
	var nonVideoVars []hls.VideoVariant
	videoURIs := make(map[string]struct{})
	for _, v := range master.Variants {
		if v.IsVideo() {
			videoVars = append(videoVars, v)
			videoURIs[v.URI] = struct{}{}
		} else {
			nonVideoVars = append(nonVideoVars, v)
		}
	}
	if len(videoVars) > 0 && (preferVideo || len(nonVideoVars) == 0) {
		tier := strings.ToLower(strings.TrimSpace(videoQuality))
		switch tier {
		case "hdmv":
			tier = "1080p"
		case "sdmv":
			tier = "sd"
		case "":
			tier = "best"
		}
		chosen, serr := hls.SelectVideoByQuality(videoVars, tier, true)
		if serr != nil {
			chosen, serr = hls.SelectVideoByQuality(videoVars, "best", true)
			if serr != nil {
				chosen = videoVars[0]
			}
		}
		out := &ResolvedRadioStream{
			HLSURL:               hlsURL,
			MediaURL:             chosen.URI,
			IsVideo:              true,
			Geoblocked:           IsGeoblockedRadioURL(chosen.URI),
			SelectedVideoVariant: &chosen,
		}
		if rend, ok := master.SelectAudioFor(chosen); ok && rend.URI != "" {
			out.AudioURL = rend.URI
			out.IsDualTrack = true
			rendCopy := rend
			out.SelectedAudioRendition = &rendCopy
		}
		return out, nil
	}

	rawAudioVars := hls.ParseAudioMaster(text, baseURL)
	audioVars := make([]hls.AudioVariant, 0, len(rawAudioVars))
	for _, av := range rawAudioVars {
		if _, isVid := videoURIs[av.URI]; isVid {
			continue
		}
		audioVars = append(audioVars, av)
	}
	if len(audioVars) == 0 {
		chosen := master.Variants[0]
		if len(nonVideoVars) > 0 {
			chosen = nonVideoVars[0]
		}
		return &ResolvedRadioStream{
			HLSURL:               hlsURL,
			MediaURL:             chosen.URI,
			Geoblocked:           IsGeoblockedRadioURL(chosen.URI),
			SelectedVideoVariant: &chosen,
		}, nil
	}
	var chosenAudio hls.AudioVariant
	var picked bool
	if strings.TrimSpace(audioCodec) != "" && !strings.EqualFold(audioCodec, "auto") {
		if v, err := hls.SelectAudioVariant(audioVars, audioCodec, hls.SelectOptions{}); err == nil {
			chosenAudio, picked = v, true
		}
	}
	if !picked {
		for _, cand := range []string{hls.CodecALAC, hls.CodecEC3, hls.CodecAC3, hls.CodecAAC, hls.CodecHE} {
			if v, err := hls.SelectAudioVariant(audioVars, cand, hls.SelectOptions{}); err == nil {
				chosenAudio, picked = v, true
				break
			}
		}
	}
	if !picked {
		chosenAudio = audioVars[0]
		for _, v := range audioVars[1:] {
			if v.Bandwidth > chosenAudio.Bandwidth {
				chosenAudio = v
			}
		}
	}
	return &ResolvedRadioStream{
		HLSURL:               hlsURL,
		MediaURL:             chosenAudio.URI,
		Geoblocked:           IsGeoblockedRadioURL(chosenAudio.URI),
		SelectedAudioVariant: &chosenAudio,
	}, nil
}

// RadioStation fetches live-radio station metadata and playParams for the selected account.
func (m *Manager) RadioStation(ctx context.Context, selector, stationID, storefront string) (*RadioStationInfo, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.RadioStation(ctx, stationID, storefront)
}

// RadioStationNextTracks fetches upcoming tracks for a tracks-based radio station.
func (m *Manager) RadioStationNextTracks(ctx context.Context, selector, stationID string, limit int) ([]RadioTrack, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.RadioStationNextTracks(ctx, stationID, limit)
}

// RadioPlayAsset resolves the live-radio HLS URL, key server, and FPS certificate URL.
func (m *Manager) RadioPlayAsset(ctx context.Context, selector string, playParams map[string]any) (*RadioAsset, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.RadioPlayAsset(ctx, playParams)
}

// RadioKeyWithOptions acquires a radio FairPlay AES-128-CBC key for keyURI from
// any allowlisted Apple radio/HLS license server, using the manager's key cache
// and same-region playback pool routing.
func (m *Manager) RadioKeyWithOptions(ctx context.Context, selector, keyURI, certURL string, opts RadioKeyOptions) (*fairplay.Key, error) {
	return m.radioKeyWithOptions(ctx, selector, keyURI, certURL, opts, m.keys, nil)
}

// RadioKey acquires a live-radio FairPlay AES-128-CBC key for keyURI, using the
// manager's key cache, singleflight deduplication, and same-region account
// pool load balancing when routed by region or default selector.
func (m *Manager) RadioKey(ctx context.Context, selector, keyURI, certURL, keyServerURL, event string) (*fairplay.Key, error) {
	return m.radioKey(ctx, selector, keyURI, certURL, keyServerURL, event, m.keys, nil)
}

func (m *Manager) radioKey(ctx context.Context, selector, keyURI, certURL, keyServerURL, event string, keys *KeyStore, bound *managedAccount) (*fairplay.Key, error) {
	return m.radioKeyWithOptions(ctx, selector, keyURI, certURL, RadioKeyOptions{
		KeyServerURL: keyServerURL,
		Event:        event,
	}, keys, bound)
}

func (m *Manager) radioKeyWithOptions(ctx context.Context, selector, keyURI, certURL string, opts RadioKeyOptions, keys *KeyStore, bound *managedAccount) (*fairplay.Key, error) {
	keyServerURL := strings.TrimSpace(opts.KeyServerURL)
	if keyServerURL == "" {
		keyServerURL = RadioFPSURL
	}
	if !IsAllowedRadioKeyServer(keyServerURL) {
		return nil, fmt.Errorf("amcore: unsupported radio key server %q", keyServerURL)
	}
	if u, _ := url.Parse(keyServerURL); u != nil && strings.HasSuffix(u.Path, "/v1/radio/streaming-key-delivery") {
		if !IsRadioKeyURI(keyURI) {
			return nil, fmt.Errorf("amcore: radio key URI must start with %s", RadioKeyURIPrefix)
		}
	} else if !strings.HasPrefix(keyURI, "skd://") {
		return nil, fmt.Errorf("amcore: radio key URI must start with skd://, got %q", keyURI)
	}
	if k, ok := keys.Get(keyURI); ok {
		return k, nil
	}
	optsSnapshot, err := snapshotRadioKeyOptions(opts)
	if err != nil {
		return nil, fmt.Errorf("amcore: snapshot radio key options: %w", err)
	}
	optsSnapshot.KeyServerURL = keyServerURL
	regionOnly := false
	if strings.TrimSpace(selector) == "" {
		selector, regionOnly = selectorFromContext(ctx)
	}
	var pool playbackPool
	if bound != nil {
		pool = bound.playbackPool()
	} else {
		var err error
		pool, err = m.pickPlaybackPoolWithMode(ctx, selector, regionOnly, "", false, assetHLS)
		if err != nil {
			return nil, err
		}
	}

	flightKey := pool.scope + "\x00" + keyURI
	if keys != m.keys {
		flightKey = "bound\x00" + flightKey
	}
	m.flightMu.Lock()
	if f, ok := m.flights[flightKey]; ok {
		m.flightMu.Unlock()
		select {
		case <-f.done:
			return f.key, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &keyFlight{done: make(chan struct{})}
	m.flights[flightKey] = f
	m.flightMu.Unlock()

	go func() {
		fetchCtx, cancel := detachedFlightContext(ctx, 30*time.Second)
		defer cancel()
		km, ferr := runWithPlaybackPool(fetchCtx, ctx, m, "", pool, "", func(attemptCtx context.Context, a *managedAccount) (*KeyMaterial, error) {
			certDER, cerr := a.client.RadioCertificate(attemptCtx, certURL)
			if cerr != nil {
				return nil, cerr
			}
			return a.client.FetchRadioKeyWithOptions(attemptCtx, keyURI, certDER, optsSnapshot)
		})
		if ferr == nil {
			f.key = km.Key
			keys.Put(keyURI, km.Key)
		} else {
			f.err = ferr
		}
		m.flightMu.Lock()
		delete(m.flights, flightKey)
		m.flightMu.Unlock()
		close(f.done)
	}()

	select {
	case <-f.done:
		return f.key, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func snapshotRadioKeyOptions(opts RadioKeyOptions) (RadioKeyOptions, error) {
	if len(opts.KeyServerQueryParameters) == 0 {
		opts.KeyServerQueryParameters = nil
		return opts, nil
	}
	raw, err := json.Marshal(opts.KeyServerQueryParameters)
	if err != nil {
		return RadioKeyOptions{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var cloned map[string]any
	if err := dec.Decode(&cloned); err != nil {
		return RadioKeyOptions{}, err
	}
	opts.KeyServerQueryParameters = cloned
	return opts, nil
}
