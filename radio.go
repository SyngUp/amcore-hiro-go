package amcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

const (
	// RadioKeyURIPrefix is the FairPlay key URI prefix used by Apple Music live radio streams.
	RadioKeyURIPrefix = "skd://linear/"
	// RadioFPSURL is Apple's live radio FairPlay key delivery endpoint.
	RadioFPSURL = "https://linear.tv.apple.com/v1/radio/streaming-key-delivery"
	// RadioPlayAssetsURL resolves live radio CMAF HLS URLs, key servers, and FPS certificates.
	RadioPlayAssetsURL = "https://amp-api.music.apple.com/v1/play/assets"
	// RadioStationURLTemplate fetches station metadata and playParams from the AMP catalog API.
	RadioStationURLTemplate = "https://amp-api.music.apple.com/v1/catalog/%s/stations/%s"

	RadioKeySystem     = "com.apple.fps"
	RadioDefaultEvent  = "beats1"
	RadioPlayKeyFormat = "web"

	maxRadioResponseBytes = 4 << 20
	maxRadioCertBytes     = 1 << 20
)

// RadioStationInfo holds normalized AMP catalog metadata and playParams for a live radio station.
type RadioStationInfo struct {
	StationID     string         `json:"station_id"`
	Name          string         `json:"name"`
	Storefront    string         `json:"storefront"`
	IsLive        bool           `json:"is_live"`
	Kind          string         `json:"kind"`
	PlayParams    map[string]any `json:"play_params"`
	URL           string         `json:"url,omitempty"`
	ProviderName  string         `json:"provider_name,omitempty"`
	ArtworkURL    string         `json:"artwork_url,omitempty"`
	SupportedDRMs []string       `json:"supported_drms,omitempty"`
}

// RadioAsset holds the resolved live-radio CMAF HLS URL, validated key server URL,
// and FairPlay certificate URL returned by /v1/play/assets.
type RadioAsset struct {
	HLSURL       string         `json:"hls_url"`
	KeyServerURL string         `json:"key_server_url"`
	CertURL      string         `json:"cert_url"`
	Raw          map[string]any `json:"-"`
}

// IsRadioKeyURI reports whether keyURI uses the live-radio skd://linear/ scheme.
func IsRadioKeyURI(keyURI string) bool {
	return strings.HasPrefix(keyURI, RadioKeyURIPrefix)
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

func (c *Client) doAndroidAMPGet(ctx context.Context, rawURL string) ([]byte, error) {
	ua := c.session.UserAgent
	if strings.TrimSpace(ua) == "" {
		ua = account.DefaultAgent
	}
	for attempt := 0; attempt < 2; attempt++ {
		apiTok, mut, err := c.androidAMPTokens(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiTok))
		req.Header.Set("Media-User-Token", strings.TrimSpace(mut))
		req.Header.Set("User-Agent", strings.TrimSpace(ua))
		req.Header.Set("Accept", "application/json")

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
			return nil, fmt.Errorf("amcore: radio AMP HTTP %d", resp.StatusCode)
		}
		return body, nil
	}
	return nil, errors.New("amcore: radio AMP authentication failed")
}

// RadioStation fetches live-radio station metadata and playParams from the AMP
// catalog API using Android-native headers (no browser Origin/Referer).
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

	targetURL := fmt.Sprintf(RadioStationURLTemplate, url.PathEscape(sf), url.PathEscape(normID))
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
	paramsCopy := make(map[string]any, len(playParams))
	for k, v := range playParams {
		paramsCopy[k] = v
	}
	return &RadioStationInfo{
		StationID:     idStr,
		Name:          anyString(attrs["name"]),
		Storefront:    sf,
		IsLive:        isLive,
		Kind:          anyString(attrs["kind"]),
		PlayParams:    paramsCopy,
		URL:           anyString(attrs["url"]),
		ProviderName:  anyString(attrs["stationProviderName"]),
		ArtworkURL:    artURL,
		SupportedDRMs: drms,
	}, nil
}

// RadioPlayAsset resolves a live-radio station's CMAF HLS URL, validated
// FairPlay key server URL, and FairPlay certificate URL from /v1/play/assets.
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
	if !strings.HasPrefix(hlsURL, "https://") {
		return nil, errors.New("amcore: radio play/assets returned no valid HLS URL")
	}
	if keyServerURL != RadioFPSURL {
		return nil, fmt.Errorf("amcore: unsupported radio key server %q", keyServerURL)
	}
	if !strings.HasPrefix(certURL, "https://") {
		return nil, errors.New("amcore: radio play/assets returned no valid FPS certificate URL")
	}
	rawCopy := make(map[string]any, len(asset))
	for k, v := range asset {
		rawCopy[k] = v
	}
	return &RadioAsset{
		HLSURL:       hlsURL,
		KeyServerURL: keyServerURL,
		CertURL:      certURL,
		Raw:          rawCopy,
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
			if trimmed := strings.TrimSpace(s); strings.HasPrefix(trimmed, "https://") {
				return trimmed
			}
		}
	}
	return ""
}

// RadioCertificate downloads (and caches in memory by URL) a DER-encoded live-radio
// FairPlay Streaming certificate, deduplicating concurrent fetches via singleflight.
func (c *Client) RadioCertificate(ctx context.Context, certURL string) ([]byte, error) {
	certURL = strings.TrimSpace(certURL)
	if !strings.HasPrefix(certURL, "https://") {
		return nil, errors.New("amcore: radio FPS certificate URL must be https")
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
		return nil, fmt.Errorf("amcore: fetch radio FPS cert HTTP %d", resp.StatusCode)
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

// FetchRadioKey builds an SPC v2 for a live-radio skd://linear/ key URI, posts an
// unsigned Android-native Store request to linear.tv.apple.com/v1/radio/streaming-key-delivery,
// and unwraps the returned CKC directly into a hardware-accelerated *fairplay.Key.
func (c *Client) FetchRadioKey(ctx context.Context, keyURI string, certDER []byte, keyServerURL, event string) (*KeyMaterial, error) {
	if !IsRadioKeyURI(keyURI) {
		return nil, fmt.Errorf("amcore: radio key URI must start with %s", RadioKeyURIPrefix)
	}
	if strings.TrimSpace(keyServerURL) == "" {
		keyServerURL = RadioFPSURL
	}
	if keyServerURL != RadioFPSURL {
		return nil, fmt.Errorf("amcore: unsupported radio key server %q", keyServerURL)
	}
	if strings.TrimSpace(event) == "" {
		event = RadioDefaultEvent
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
	body, err := json.Marshal(map[string]string{
		"challenge":  base64.StdEncoding.EncodeToString(art.Data),
		"uri":        keyURI,
		"key-system": RadioKeySystem,
		"event":      event,
	})
	if err != nil {
		return nil, err
	}
	status, _, respBody, err := c.doStoreRequest(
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
		return nil, &storeStatusError{op: "radio streaming-key-delivery", status: status}
	}
	var rawDoc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(respBody), &rawDoc); err != nil {
		return nil, fmt.Errorf("amcore: decode radio streaming-key-delivery reply: %w", err)
	}
	if st, ok := rawDoc["status"]; ok && st != nil {
		if f, ok := st.(float64); ok && int(f) != 0 {
			if sf := account.ClassifySessionFailure(status, rawDoc); sf != nil {
				return nil, fmt.Errorf("%w: radio streaming-key-delivery %s", ErrSessionExpired, sf.Reason)
			}
			return nil, fmt.Errorf("amcore: radio streaming-key-delivery rejected SPC (status=%d errorCode=%v)", int(f), rawDoc["errorCode"])
		}
	}
	encoded := strings.TrimSpace(anyString(rawDoc["license"]))
	if encoded == "" {
		encoded = strings.TrimSpace(anyString(rawDoc["ckc"]))
	}
	if encoded == "" {
		return nil, errors.New("amcore: radio streaming-key-delivery returned no license CKC")
	}
	ckcBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("amcore: decode radio CKC base64: %w", err)
	}
	msg, err := fairplay.ParseCKC(ckcBytes)
	if err != nil {
		return nil, err
	}
	ck, err := fairplay.UnwrapCKC(msg, art.Materials.R1, art.Materials.AntiReplaySeed, art.Materials.SK)
	if err != nil {
		return nil, err
	}
	fpKey, err := fairplay.NewKey(ck.Key, ck.IV)
	if err != nil {
		return nil, err
	}
	return &KeyMaterial{
		Key:    fpKey,
		KeyURI: keyURI,
		CKC:    ckcBytes,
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

// RadioPlayAsset resolves the live-radio HLS URL, key server, and FPS certificate URL.
func (m *Manager) RadioPlayAsset(ctx context.Context, selector string, playParams map[string]any) (*RadioAsset, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.RadioPlayAsset(ctx, playParams)
}

// RadioKey acquires a live-radio FairPlay AES-128-CBC key for keyURI, using the
// manager's key cache, singleflight deduplication, and same-region account
// pool load balancing when routed by region or default selector.
func (m *Manager) RadioKey(ctx context.Context, selector, keyURI, certURL, keyServerURL, event string) (*fairplay.Key, error) {
	return m.radioKey(ctx, selector, keyURI, certURL, keyServerURL, event, m.keys, nil)
}

func (m *Manager) radioKey(ctx context.Context, selector, keyURI, certURL, keyServerURL, event string, keys *KeyStore, bound *managedAccount) (*fairplay.Key, error) {
	if !IsRadioKeyURI(keyURI) {
		return nil, fmt.Errorf("amcore: radio key URI must start with %s", RadioKeyURIPrefix)
	}
	if k, ok := keys.Get(keyURI); ok {
		return k, nil
	}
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
			return a.client.FetchRadioKey(attemptCtx, keyURI, certDER, keyServerURL, event)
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
