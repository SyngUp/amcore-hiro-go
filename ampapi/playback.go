package ampapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	playUserHeader = "X-Apple-Music-User-Token"
	// DefaultLyricsScript is the standard Latin transliteration script parameter.
	DefaultLyricsScript = "en-Latn"

	// KeySystemFairPlay identifies Apple FairPlay Streaming on acquireWebPlaybackLicense.
	KeySystemFairPlay = "com.apple.fps"
	// KeySystemPlayReady identifies Microsoft PlayReady on acquireWebPlaybackLicense.
	KeySystemPlayReady = "com.microsoft.playready"
	// KeySystemWidevine identifies Google Widevine on acquireWebPlaybackLicense.
	KeySystemWidevine = "com.widevine.alpha"
)

// LicenseError reports an explicit rejection returned by Apple's
// acquireWebPlaybackLicense endpoint (non-zero status or errorCode).
type LicenseError struct {
	KeySystem       string
	Status          int
	ErrorCode       string
	CustomerMessage string
}

func (e LicenseError) Error() string {
	sys := e.KeySystem
	if sys == "" {
		sys = "drm"
	}
	if e.CustomerMessage != "" {
		if e.ErrorCode != "" {
			return fmt.Sprintf("ampapi: acquireWebPlaybackLicense (%s) rejected (status=%d errorCode=%s: %s)", sys, e.Status, e.ErrorCode, e.CustomerMessage)
		}
		return fmt.Sprintf("ampapi: acquireWebPlaybackLicense (%s) rejected (status=%d: %s)", sys, e.Status, e.CustomerMessage)
	}
	if e.ErrorCode != "" {
		return fmt.Sprintf("ampapi: acquireWebPlaybackLicense (%s) rejected (status=%d errorCode=%s)", sys, e.Status, e.ErrorCode)
	}
	return fmt.Sprintf("ampapi: acquireWebPlaybackLicense (%s) rejected (status=%d)", sys, e.Status)
}

// NonRetryable reports true: retrying the exact same device/key-system rejection
// yields the same server verdict.
func (LicenseError) NonRetryable() bool { return true }

// WebPlaybackVideo describes the HLS master playlist and key metadata returned
// by Apple's webPlayback endpoint for a catalog music video.
type WebPlaybackVideo struct {
	HLSPlaylistURL string
	KeyCertURL     string
	KeyServerURL   string
}

var (
	// ErrNoLyrics indicates Apple returned a lyrics response with no TTML or text payload.
	ErrNoLyrics error = NonRetryableError("Apple Music returned no lyrics")
	// ErrNoEnhancedHLS indicates the catalog song carries no enhancedHls master playlist.
	ErrNoEnhancedHLS error = NonRetryableError("no enhanced hls manifest")
)

// PlaybackError represents a play.* HTTP 200 JSON response carrying a
// failureType instead of a playback asset or license.
//
// FailureType "2002" indicates a missing, invalid, or expired media-user-token
// (UserTokenRejected() == true). FailureTypes "3076" and "3077" indicate a
// track is unavailable or withdrawn in the account's region
// (UnavailableInRegion() == true, UserTokenRejected() == false).
type PlaybackError struct {
	Endpoint        string
	FailureType     string
	CustomerMessage string
}

func (e PlaybackError) Error() string {
	ep := e.Endpoint
	if ep == "" {
		ep = "webPlayback"
	}
	switch e.FailureType {
	case "2002":
		if e.CustomerMessage != "" {
			return fmt.Sprintf("Apple Music %s refused the media-user-token (failureType 2002: %s)", ep, e.CustomerMessage)
		}
		return fmt.Sprintf("Apple Music %s refused the media-user-token (failureType 2002)", ep)
	case "3076", "3077":
		if e.CustomerMessage != "" {
			return fmt.Sprintf("Apple Music %s track unavailable in region (failureType %s: %s)", ep, e.FailureType, e.CustomerMessage)
		}
		return fmt.Sprintf("Apple Music %s track unavailable in region (failureType %s)", ep, e.FailureType)
	default:
		if e.CustomerMessage != "" {
			return fmt.Sprintf("Apple Music %s rejected request (failureType %s: %s)", ep, e.FailureType, e.CustomerMessage)
		}
		return fmt.Sprintf("Apple Music %s rejected request (failureType %s)", ep, e.FailureType)
	}
}

// NonRetryable reports true: retrying the same request with the same token/song yields the same failure.
func (PlaybackError) NonRetryable() bool { return true }

// UserTokenRejected reports true ONLY when failureType is "2002" (invalid/expired token).
func (e PlaybackError) UserTokenRejected() bool { return e.FailureType == "2002" }

// UnavailableInRegion reports true when failureType is "3076" or "3077" (regional restriction / withdrawn).
func (e PlaybackError) UnavailableInRegion() bool {
	return e.FailureType == "3076" || e.FailureType == "3077"
}

// CheckPlaybackError inspects a webPlayback / license response's failureType
// (which Apple may serialize as a JSON string, number, json.RawMessage, or null)
// and returns a structured PlaybackError when non-empty.
func CheckPlaybackError(rawFailureType any, customerMessage string) error {
	ft := normalizeFailureType(rawFailureType)
	if ft == "" {
		return nil
	}
	return PlaybackError{
		Endpoint:        "webPlayback",
		FailureType:     ft,
		CustomerMessage: strings.TrimSpace(customerMessage),
	}
}

func normalizeFailureType(raw any) string {
	switch v := raw.(type) {
	case nil:
		return ""
	case json.RawMessage:
		return parseFailureType(v)
	case []byte:
		return parseFailureType(json.RawMessage(v))
	case string:
		s := strings.Trim(strings.TrimSpace(v), `"`)
		if s == "" || s == "null" {
			return ""
		}
		return s
	case json.Number:
		return strings.TrimSpace(v.String())
	case int:
		if v == 0 {
			return ""
		}
		return strconv.Itoa(v)
	case int64:
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(v, 10)
	case uint64:
		if v == 0 {
			return ""
		}
		return strconv.FormatUint(v, 10)
	case float64:
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(int64(v), 10)
	default:
		s := strings.Trim(strings.TrimSpace(fmt.Sprint(v)), `"`)
		if s == "" || s == "null" || s == "<nil>" {
			return ""
		}
		return s
	}
}

// PostWebPlayback sends an authenticated JSON POST to Apple's webPlayback or
// Widevine license endpoint using X-Apple-Music-User-Token, reusing the
// client's RequestGate, 429 retry with body rewind, redirect/host security,
// and 401 developer token refresh. If endpoint is empty, Client's configured
// WebPlaybackURL is used.
func (c *Client) PostWebPlayback(ctx context.Context, endpoint, mediaUserToken string, payload, out any) error {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = c.webPlaybackURL
	}
	return c.DoJSON(ctx, RequestOptions{
		Method:          http.MethodPost,
		ReadOnlyPost:    true,
		PathOrURL:       endpoint,
		Body:            payload,
		MediaUserToken:  mediaUserToken,
		UserTokenHeader: playUserHeader,
	}, out)
}

// UploadAsset requests the unencrypted M4A asset URL of an uploaded library
// song by its universalLibraryId. Apple answers a presigned blobstore URL,
// normally valid for a day; matched DRM-protected M4P assets are ignored.
func (c *Client) UploadAsset(ctx context.Context, mediaUserToken, libraryID string) (string, error) {
	var out struct {
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
		SongList        []struct {
			Assets []struct {
				URL      string `json:"URL"`
				Metadata struct {
					FileExtension string `json:"fileExtension"`
				} `json:"metadata"`
			} `json:"assets"`
		} `json:"songList"`
	}
	payload := map[string]any{
		"universalLibraryId": libraryID,
		"isLibrary":          true,
	}
	if c.language != "" {
		payload["language"] = c.language
	}
	if err := c.PostWebPlayback(ctx, c.webPlaybackURL, mediaUserToken, payload, &out); err != nil {
		return "", fmt.Errorf("webPlayback upload: %w", err)
	}
	if err := CheckPlaybackError(out.FailureType, out.CustomerMessage); err != nil {
		return "", err
	}
	for _, song := range out.SongList {
		for _, asset := range song.Assets {
			if asset.Metadata.FileExtension != "m4a" || asset.URL == "" {
				continue
			}
			if u, err := url.Parse(asset.URL); err == nil && u.Scheme == "https" && (strings.HasSuffix(u.Hostname(), ".blobstore.apple.com") || strings.HasSuffix(u.Hostname(), "-blobstore.apple.com")) {
				return asset.URL, nil
			}
		}
	}
	return "", NonRetryableError("Apple Music webPlayback returned no unencrypted upload asset")
}

// WebPlaybackAudioAsset describes one FairPlay HLS audio asset returned by
// Apple's webPlayback endpoint for tracks that lack Enhanced HLS master
// playlists (such as legacy AAC-only releases offering 30:cbcp256 / 34:cbcp64).
type WebPlaybackAudioAsset struct {
	Flavor       string // e.g. "30:cbcp256", "34:cbcp64"
	URL          string // HLS media playlist URL (.m3u8)
	BitRate      int    // Nominal bitrate in kbps (e.g. 256, 192, 64, 56)
	SampleRate   int    // Sample rate in Hz (e.g. 44100)
	KeyCertURL   string // hls-key-cert-url
	KeyServerURL string // hls-key-server-url
}

func isWebPlaybackHLSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	return strings.HasSuffix(p, ".m3u8") || strings.HasSuffix(p, ".m3u")
}

// WebPlaybackFairPlayAssets requests Apple's webPlayback endpoint for catalog
// song adamID and returns its FairPlay CBCS/CBC2 HLS audio assets (flavors
// carrying ":cbcp", such as 30:cbcp256 and 34:cbcp64).
func (c *Client) WebPlaybackFairPlayAssets(ctx context.Context, mediaUserToken, adamID string) ([]WebPlaybackAudioAsset, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, NonRetryableError("empty adamID")
	}
	var out struct {
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
		SongList        *[]struct {
			KeyCertURL   string `json:"hls-key-cert-url"`
			KeyServerURL string `json:"hls-key-server-url"`
			Assets       []struct {
				Flavor   string `json:"flavor"`
				URL      string `json:"URL"`
				Metadata struct {
					BitRate    int `json:"bitRate"`
					SampleRate int `json:"sampleRate"`
				} `json:"metadata"`
			} `json:"assets"`
		} `json:"songList"`
	}
	payload := map[string]any{
		"salableAdamId": adamID,
	}
	if err := c.PostWebPlayback(ctx, c.webPlaybackURL, mediaUserToken, payload, &out); err != nil {
		return nil, fmt.Errorf("webPlayback assets: %w", err)
	}
	if err := CheckPlaybackError(out.FailureType, out.CustomerMessage); err != nil {
		return nil, err
	}
	if out.SongList == nil || len(*out.SongList) == 0 {
		return nil, errors.New("webPlayback assets: empty songList response")
	}
	var assets []WebPlaybackAudioAsset
	for _, song := range *out.SongList {
		for _, a := range song.Assets {
			flavor := strings.TrimSpace(a.Flavor)
			rawURL := strings.TrimSpace(a.URL)
			if rawURL == "" || !strings.Contains(strings.ToLower(flavor), ":cbcp") || !isWebPlaybackHLSURL(rawURL) {
				continue
			}
			assets = append(assets, WebPlaybackAudioAsset{
				Flavor:       flavor,
				URL:          rawURL,
				BitRate:      a.Metadata.BitRate,
				SampleRate:   a.Metadata.SampleRate,
				KeyCertURL:   strings.TrimSpace(song.KeyCertURL),
				KeyServerURL: strings.TrimSpace(song.KeyServerURL),
			})
		}
	}
	return assets, nil
}

// WebPlaybackMusicVideo requests Apple's webPlayback endpoint for catalog music
// video adamID and returns its HLS master playlist URL.
func (c *Client) WebPlaybackMusicVideo(ctx context.Context, mediaUserToken, adamID string) (WebPlaybackVideo, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return WebPlaybackVideo{}, NonRetryableError("empty adamID")
	}
	var out struct {
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
		Data            []struct {
			Attributes struct {
				HLS    string `json:"hls"`
				Assets []struct {
					Flavor string `json:"flavor"`
					URL    string `json:"URL"`
				} `json:"assets"`
			} `json:"attributes"`
		} `json:"data"`
		SongList *[]struct {
			HLSPlaylistURL   string `json:"hls-playlist-url"`
			MPHLSPlaylistURL string `json:"mp-hls-playlist-url"`
			KeyCertURL       string `json:"hls-key-cert-url"`
			KeyServerURL     string `json:"hls-key-server-url"`
			Assets           []struct {
				URL string `json:"URL"`
			} `json:"assets"`
		} `json:"songList"`
	}
	payload := map[string]any{
		"salableAdamId": adamID,
	}
	if err := c.PostWebPlayback(ctx, c.webPlaybackURL, mediaUserToken, payload, &out); err != nil {
		return WebPlaybackVideo{}, fmt.Errorf("webPlayback music video: %w", err)
	}
	if err := CheckPlaybackError(out.FailureType, out.CustomerMessage); err != nil {
		return WebPlaybackVideo{}, err
	}
	for _, item := range out.Data {
		if hlsURL := strings.TrimSpace(item.Attributes.HLS); hlsURL != "" {
			return WebPlaybackVideo{HLSPlaylistURL: hlsURL}, nil
		}
		for _, asset := range item.Attributes.Assets {
			if strings.TrimSpace(asset.Flavor) == "28:ctrp256" {
				if u := strings.TrimSpace(asset.URL); u != "" {
					return WebPlaybackVideo{HLSPlaylistURL: u}, nil
				}
			}
		}
	}
	if out.SongList != nil {
		for _, song := range *out.SongList {
			master := strings.TrimSpace(song.HLSPlaylistURL)
			if master == "" {
				master = strings.TrimSpace(song.MPHLSPlaylistURL)
			}
			if master == "" {
				for _, a := range song.Assets {
					if u := strings.TrimSpace(a.URL); u != "" && isWebPlaybackHLSURL(u) {
						master = u
						break
					}
				}
			}
			if master != "" {
				return WebPlaybackVideo{
					HLSPlaylistURL: master,
					KeyCertURL:     strings.TrimSpace(song.KeyCertURL),
					KeyServerURL:   strings.TrimSpace(song.KeyServerURL),
				}, nil
			}
		}
	}
	if len(out.Data) == 0 && (out.SongList == nil || len(*out.SongList) == 0) {
		return WebPlaybackVideo{}, errors.New("webPlayback music video: empty songList response")
	}
	return WebPlaybackVideo{}, NonRetryableError("Apple Music webPlayback returned no HLS playlist for music video")
}

// AcquireWebPlaybackLicense exchanges a FairPlay, PlayReady, or Widevine
// challenge against Apple's acquireWebPlaybackLicense endpoint.
func (c *Client) AcquireWebPlaybackLicense(ctx context.Context, mediaUserToken, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	adamID = strings.TrimSpace(adamID)
	keySystem = strings.TrimSpace(keySystem)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keySystem == "" || keyURI == "" || len(challenge) == 0 {
		return nil, NonRetryableError("acquireWebPlaybackLicense requires adamID, keySystem, keyURI, and challenge")
	}
	payload := map[string]any{
		"adamId":         adamID,
		"challenge":      base64.StdEncoding.EncodeToString(challenge),
		"isLibrary":      false,
		"key-system":     keySystem,
		"uri":            keyURI,
		"user-initiated": true,
	}
	var out struct {
		Status          int             `json:"status"`
		ErrorCode       any             `json:"errorCode"`
		License         string          `json:"license"`
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
	}
	if err := c.PostWebPlayback(ctx, c.webPlaybackLicenseURL, mediaUserToken, payload, &out); err != nil {
		return nil, fmt.Errorf("acquireWebPlaybackLicense: %w", err)
	}
	if err := CheckPlaybackError(out.FailureType, out.CustomerMessage); err != nil {
		var pe PlaybackError
		if errors.As(err, &pe) {
			pe.Endpoint = "acquireWebPlaybackLicense"
			return nil, pe
		}
		return nil, err
	}
	errCode := normalizeFailureType(out.ErrorCode)
	if errCode == "0" {
		errCode = ""
	}
	msg := strings.TrimSpace(out.CustomerMessage)
	classifyLicenseRejection := func(status int, code string) error {
		switch {
		case status == 2002:
			return PlaybackError{
				Endpoint:        "acquireWebPlaybackLicense",
				FailureType:     "2002",
				CustomerMessage: msg,
			}
		case status == 3076 || status == 3077:
			return PlaybackError{
				Endpoint:        "acquireWebPlaybackLicense",
				FailureType:     strconv.Itoa(status),
				CustomerMessage: msg,
			}
		case code == "2002" || code == "3076" || code == "3077":
			return PlaybackError{
				Endpoint:        "acquireWebPlaybackLicense",
				FailureType:     code,
				CustomerMessage: msg,
			}
		default:
			return LicenseError{
				KeySystem:       keySystem,
				Status:          status,
				ErrorCode:       code,
				CustomerMessage: msg,
			}
		}
	}
	if out.Status != 0 {
		return nil, classifyLicenseRejection(out.Status, errCode)
	}
	lic := strings.TrimSpace(out.License)
	if lic == "" {
		if errCode != "" {
			return nil, classifyLicenseRejection(out.Status, errCode)
		}
		return nil, errors.New("ampapi: Apple Music acquireWebPlaybackLicense returned no license")
	}
	raw, err := base64.StdEncoding.DecodeString(lic)
	if err != nil {
		return nil, fmt.Errorf("decode acquireWebPlaybackLicense payload: %w", err)
	}
	return raw, nil
}

// AcquireWebPlaybackFairPlayLicense exchanges a FairPlay SPC for a CKC license
// against Apple's acquireWebPlaybackLicense endpoint using key-system
// "com.apple.fps" and mediaUserToken.
func (c *Client) AcquireWebPlaybackFairPlayLicense(ctx context.Context, mediaUserToken, adamID, keyURI string, spc []byte) ([]byte, error) {
	return c.AcquireWebPlaybackLicense(ctx, mediaUserToken, adamID, KeySystemFairPlay, keyURI, spc)
}

func parseFailureType(raw json.RawMessage) string {
	v := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if v == "" || v == "null" {
		return ""
	}
	return v
}

// LyricsOptions controls language, transliteration script, and endpoint hint
// parameters for SongLyrics and SongLyricsWithHint.
type LyricsOptions struct {
	// Language sets l[lyrics]. When empty, the cached storefront
	// DefaultLanguageTag (from AccountStorefront/Storefront) is preferred
	// before falling back to "en" (omitted with Config.OmitDefaultLanguage).
	Language string
	// Script sets l[script] (e.g. "en-Latn", "ja-Latn"). When empty, l[script] is omitted.
	Script string
	// PlainOnly skips the guaranteed 404 on /syllable-lyrics and queries /lyrics
	// directly when the caller already knows hasLyrics=true && hasTimeSyncedLyrics=false.
	PlainOnly bool
}

// SongLyrics fetches a catalog song's TTML (or plain-text) lyrics directly from
// amp-api using the account's storefront and mediaUserToken. Unless opts.PlainOnly
// is set, it tries /syllable-lyrics first and automatically falls back to /lyrics
// on HTTP 404 or an empty payload.
func (c *Client) SongLyrics(ctx context.Context, mediaUserToken, storefront, id string, opts LyricsOptions) (string, error) {
	return c.SongLyricsWithHint(ctx, storefront, id, mediaUserToken, opts)
}

// SongLyricsWithHint fetches a catalog song's lyrics using opts (including
// PlainOnly to skip /syllable-lyrics 404s and storefront-cached DefaultLanguageTag
// when opts.Language is empty).
func (c *Client) SongLyricsWithHint(ctx context.Context, storefront, songID, mediaUserToken string, opts LyricsOptions) (string, error) {
	lang := strings.TrimSpace(opts.Language)
	if lang == "" {
		lang = c.cachedAccountLanguage(mediaUserToken)
	}
	if lang == "" {
		lang = c.cachedStorefrontLanguage(storefront)
	}
	if lang == "" && !c.omitDefaultLanguage {
		lang = "en"
	}
	params := url.Values{"extend": {"ttmlLocalizations"}}
	if lang != "" {
		params.Set("l[lyrics]", lang)
	}
	if script := strings.TrimSpace(opts.Script); script != "" {
		params.Set("l[script]", script)
	}

	if opts.PlainOnly {
		return c.fetchSongLyricsEndpoint(ctx, mediaUserToken, storefront, songID, "lyrics", params)
	}

	doc, err := c.fetchSongLyricsEndpoint(ctx, mediaUserToken, storefront, songID, "syllable-lyrics", params)
	if err == nil {
		return doc, nil
	}
	if IsNotFound(err) || errors.Is(err, ErrNoLyrics) {
		fallback, fbErr := c.fetchSongLyricsEndpoint(ctx, mediaUserToken, storefront, songID, "lyrics", params)
		if fbErr == nil {
			return fallback, nil
		}
		if !IsNotFound(fbErr) && !errors.Is(fbErr, ErrNoLyrics) {
			return "", fbErr
		}
	}
	return "", err
}

func (c *Client) fetchSongLyricsEndpoint(ctx context.Context, mediaUserToken, storefront, id, subPath string, params url.Values) (string, error) {
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs/%s/%s", c.apiBase, storefront, id, subPath)
	var out struct {
		Data []struct {
			Attributes struct {
				TTMLLocalizations string `json:"ttmlLocalizations"`
				TTML              string `json:"ttml"`
				Text              string `json:"text"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getWithUserToken(ctx, endpoint, params, mediaUserToken, &out); err != nil {
		return "", err
	}
	if len(out.Data) > 0 {
		a := out.Data[0].Attributes
		if doc := firstNonEmpty(a.TTMLLocalizations, a.TTML, a.Text); doc != "" {
			return doc, nil
		}
	}
	return "", ErrNoLyrics
}

// AccountStorefrontInfo holds the two-letter storefront code and default BCP-47
// language tag returned by /v1/me/storefront for a media-user-token.
type AccountStorefrontInfo struct {
	ID                 string
	DefaultLanguageTag string
}

func (c *Client) cachedAccountLanguage(mediaUserToken string) string {
	if mediaUserToken == "" {
		return ""
	}
	key := sha256.Sum256([]byte(mediaUserToken))
	c.accountMu.RLock()
	lang := c.accountStorefronts[key].DefaultLanguageTag
	c.accountMu.RUnlock()
	return lang
}

func (c *Client) cachedStorefrontLanguage(storefront string) string {
	sf := strings.ToLower(strings.TrimSpace(storefront))
	if sf == "" {
		return ""
	}
	c.accountMu.RLock()
	lang := c.storefrontLangs[sf]
	c.accountMu.RUnlock()
	return lang
}

// AccountStorefrontInfo returns the storefront ID and defaultLanguageTag of the
// account associated with mediaUserToken, coalescing concurrent misses with a
// waiter-isolated FlightGroup and caching results per SHA-256(mediaUserToken).
func (c *Client) AccountStorefrontInfo(ctx context.Context, mediaUserToken string) (AccountStorefrontInfo, error) {
	// Share only the read. A refresh hook belongs to its own waiter and
	// login. The first waiter can leave without cancelling the others, and
	// a replacement credential must publish under its own cache key.
	var renew refreshFunc
	if hook, ok := ctx.Value(userRefreshKey{}).(userRefresh); ok {
		mediaUserToken, renew = hook(mediaUserToken)
		ctx = context.WithValue(ctx, userRefreshKey{}, struct{}{})
	}
	info, err := c.readAccountStorefront(ctx, mediaUserToken)
	if renew == nil || !IsUserTokenRejected(err) {
		return info, err
	}
	if ctx.Err() != nil {
		return AccountStorefrontInfo{}, ctx.Err()
	}
	next, renewErr := renew(ctx, mediaUserToken)
	if renewErr != nil {
		return AccountStorefrontInfo{}, renewErr
	}
	if next == "" || next == mediaUserToken {
		return info, err
	}
	return c.readAccountStorefront(ctx, next)
}

func (c *Client) readAccountStorefront(ctx context.Context, mediaUserToken string) (AccountStorefrontInfo, error) {
	key := sha256.Sum256([]byte(mediaUserToken))
	c.accountMu.RLock()
	entry, ok := c.accountStorefronts[key]
	flight := c.accountFlight
	c.accountMu.RUnlock()
	if ok && entry.ID != "" {
		return entry, nil
	}
	if flight == nil {
		c.accountMu.Lock()
		if c.accountFlight == nil {
			c.accountFlight = NewFlightGroup[[sha256.Size]byte, AccountStorefrontInfo]()
		}
		flight = c.accountFlight
		c.accountMu.Unlock()
	}

	return flight.Do(ctx, key, func(fetchCtx context.Context) (AccountStorefrontInfo, error) {
		c.accountMu.RLock()
		cached, ok := c.accountStorefronts[key]
		c.accountMu.RUnlock()
		if ok && cached.ID != "" {
			return cached, nil
		}
		var out struct {
			Data []struct {
				ID         string `json:"id"`
				Attributes struct {
					DefaultLanguageTag string `json:"defaultLanguageTag"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := c.getWithUserToken(fetchCtx, c.apiBase+"/v1/me/storefront", nil, mediaUserToken, &out); err != nil {
			return AccountStorefrontInfo{}, fmt.Errorf("read account storefront: %w", err)
		}
		if len(out.Data) == 0 || strings.TrimSpace(out.Data[0].ID) == "" {
			return AccountStorefrontInfo{}, errors.New("read account storefront: Apple returned none")
		}
		info := AccountStorefrontInfo{
			ID:                 strings.ToLower(strings.TrimSpace(out.Data[0].ID)),
			DefaultLanguageTag: strings.TrimSpace(out.Data[0].Attributes.DefaultLanguageTag),
		}
		c.accountMu.Lock()
		if c.accountStorefronts == nil {
			c.accountStorefronts = make(map[[sha256.Size]byte]AccountStorefrontInfo)
		}
		c.accountStorefronts[key] = info
		if info.DefaultLanguageTag != "" {
			if c.storefrontLangs == nil {
				c.storefrontLangs = make(map[string]string)
			}
			c.storefrontLangs[info.ID] = info.DefaultLanguageTag
		}
		c.accountMu.Unlock()
		return info, nil
	})
}

// AccountStorefront returns the two-letter storefront code of the account
// associated with mediaUserToken, caching results per SHA-256(mediaUserToken)
// so multi-account workloads never thrash a single slot.
func (c *Client) AccountStorefront(ctx context.Context, mediaUserToken string) (string, error) {
	info, err := c.AccountStorefrontInfo(ctx, mediaUserToken)
	if err != nil {
		return "", err
	}
	return info.ID, nil
}
