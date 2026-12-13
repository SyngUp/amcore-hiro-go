package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// SFAPITokenBaseURL is Apple's Storefront API token service base endpoint.
	SFAPITokenBaseURL = "https://sf-api-token-service.itunes.apple.com/apiToken"
	// AMPTokenURL is the fallback endpoint for exchanging an API token for a Media-User-Token.
	AMPTokenURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/createMusicToken"

	// DefaultClientID is the Android Apple Music clientId for /apiToken.
	DefaultClientID = "musicAndroid"
	// DefaultBundleID is the Android Apple Music requesting bundle ID for createMusicToken.
	DefaultBundleID = "com.apple.android.music"
	// DefaultTokenExpirySkew is the safety window before a JWT exp claim is treated as stale.
	DefaultTokenExpirySkew = 300 * time.Second
)

// defaultAPITokenSignedHeaders is the fallback signed-actions header list for /apiToken
// when the Store bag does not provide a signed-actions.apiToken specification.
var defaultAPITokenSignedHeaders = []string{
	"x-apple-store-front",
	"x-apple-client-application",
	"x-request-timestamp",
	"x-apple-amd-m",
	"x-dsid",
}

// defaultAPITokenSignedFields is the fallback signed-actions query field list for /apiToken.
var defaultAPITokenSignedFields = []string{"clientId"}

// AMPTokens holds the exchanged Android API developer JWT and Media-User-Token.
type AMPTokens struct {
	APIToken          string
	MediaUserToken    string
	APITokenExpiresAt float64
	AcquiredAt        float64
}

// ParseJWTExp extracts the numeric JWT exp claim (Unix seconds) without logging
// or verifying token contents.
func ParseJWTExp(token string) (float64, bool) {
	if strings.Count(token, ".") != 2 {
		return 0, false
	}
	parts := strings.Split(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return 0, false
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return 0, false
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return 0, false
	}
	return exp, true
}

// IsAPITokenFresh reports whether token is non-empty and not expired within skew of now.
func IsAPITokenFresh(token string, expiresAt float64, now time.Time, skew time.Duration) bool {
	if strings.TrimSpace(token) == "" {
		return false
	}
	exp := expiresAt
	if parsed, ok := ParseJWTExp(token); ok {
		if exp <= 0 || parsed < exp {
			exp = parsed
		}
	} else if exp <= 0 {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	if skew < 0 {
		skew = 0
	}
	return exp > float64(now.UnixNano())/1e9+skew.Seconds()
}

func signedActionsSpec(bag map[string]any, rawURL, section string) ([]string, []string) {
	if section == "" {
		section = "apiToken"
	}
	lastComponent := section
	if u, err := url.Parse(rawURL); err == nil {
		trimmed := strings.TrimRight(u.Path, "/")
		if trimmed != "" {
			if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
				lastComponent = trimmed[idx+1:]
			} else {
				lastComponent = trimmed
			}
		}
	}
	if bag != nil {
		if sa, ok := bag["signed-actions"].(map[string]any); ok {
			if sec, ok := sa[section].(map[string]any); ok {
				if entry, ok := sec[lastComponent].(map[string]any); ok {
					return toStringSlice(entry["headers"]), toStringSlice(entry["fields"])
				}
			}
		}
	}
	return defaultAPITokenSignedHeaders, defaultAPITokenSignedFields
}

func toStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return nil
	}
}

// BuildSignedActionsPayload builds the SAP/Mescal signed-actions payload for
// endpoints such as /apiToken by concatenating trimmed request header values
// and query field values in bag-specified order without separators.
func BuildSignedActionsPayload(bag map[string]any, rawURL string, headers map[string]string, section string) []byte {
	specHeaders, specFields := signedActionsSpec(bag, rawURL, section)
	lowerHeaders := make(map[string]string, len(headers))
	for k, v := range headers {
		lowerHeaders[strings.ToLower(k)] = v
	}
	var query url.Values
	if u, err := url.Parse(rawURL); err == nil {
		query = u.Query()
	}

	var b strings.Builder
	for _, h := range specHeaders {
		if val, ok := lowerHeaders[strings.ToLower(h)]; ok {
			b.WriteString(strings.TrimSpace(val))
		}
	}
	for _, f := range specFields {
		if vals, ok := query[f]; ok && len(vals) > 0 {
			b.WriteString(vals[0])
		}
	}
	return []byte(b.String())
}

// ExchangeAPIToken fetches an Android Apple Music API developer JWT via
// sf-api-token-service signed with SAP/Mescal signed-actions.
func (c *StoreClient) ExchangeAPIToken(ctx context.Context, session *StoreSession, clientID string, version int) (string, error) {
	if session == nil {
		return "", errors.New("auth: nil store session")
	}
	if clientID == "" {
		clientID = DefaultClientID
	}
	if version <= 0 {
		version = 1
	}
	bag, _ := c.LoadBag(ctx)
	baseURL := SFAPITokenBaseURL
	if bag != nil {
		if u, ok := bag["sf-api-token-service-url"].(string); ok && (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) {
			baseURL = u
		}
	}
	targetURL := fmt.Sprintf("%s?clientId=%s&version=%d", baseURL, url.QueryEscape(clientID), version)

	signHeaders := map[string]string{}
	c.mu.Lock()
	clientSF := c.storefront
	c.mu.Unlock()
	if sf := firstNonEmpty(session.Storefront, clientSF); sf != "" {
		signHeaders["X-Apple-Store-Front"] = sf
	}
	if prof := c.Profile(); prof != nil {
		if mid := prof.MachineIDHeader(); mid != "" {
			signHeaders["X-Apple-AMD-M"] = mid
		}
	}
	if session.DSID != "" {
		signHeaders["X-Dsid"] = session.DSID
	}
	signData := BuildSignedActionsPayload(bag, targetURL, signHeaders, "apiToken")

	status, _, respBody, err := c.RequestWithOptions(
		ctx,
		session,
		http.MethodGet,
		targetURL,
		map[string]string{"Accept": "*/*"},
		nil,
		RequestOptions{SignData: signData, HasSignData: true},
	)
	if err != nil {
		return "", fmt.Errorf("auth: apiToken request: %w", err)
	}
	if status != http.StatusOK {
		if sf := ClassifySessionFailure(status, nil); sf != nil {
			return "", fmt.Errorf("%w: apiToken %s", ErrSessionExpired, sf.Reason)
		}
		return "", fmt.Errorf("auth: apiToken HTTP %d", status)
	}
	var doc map[string]any
	if err := json.Unmarshal(respBody, &doc); err != nil {
		return "", fmt.Errorf("auth: decode apiToken reply: %w", err)
	}
	tok, _ := doc["token"].(string)
	if tok == "" {
		return "", errors.New("auth: apiToken returned no token")
	}
	return tok, nil
}

// ExchangeMediaUserToken exchanges an API token assertion for a Media-User-Token
// via createMusicToken (without X-Apple-ActionSignature).
func (c *StoreClient) ExchangeMediaUserToken(ctx context.Context, session *StoreSession, assertion string, now time.Time, bundleID, bundleVersion string) (string, error) {
	if session == nil {
		return "", errors.New("auth: nil store session")
	}
	if strings.TrimSpace(assertion) == "" {
		return "", errors.New("auth: empty assertion token")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if bundleID == "" {
		bundleID = DefaultBundleID
	}
	if bundleVersion == "" {
		bundleVersion = DefaultAgent
	}
	bag, _ := c.LoadBag(ctx)
	targetURL := AMPTokenURL
	if bag != nil {
		if u, ok := bag["createMusicToken"].(string); ok && (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) {
			targetURL = u
		}
	}
	profGUID := ""
	if prof := c.Profile(); prof != nil {
		profGUID = prof.GUID
	}
	guid := firstNonEmpty(session.GUID, profGUID)
	body, err := json.Marshal(map[string]string{
		"guid":                guid,
		"assertion":           assertion,
		"tcc-acceptance-date": strconv.FormatInt(now.UnixMilli(), 10),
	})
	if err != nil {
		return "", err
	}
	headers := map[string]string{
		"Content-Type":                      "application/json; charset=UTF-8",
		"X-Apple-Requesting-Bundle-Id":      bundleID,
		"X-Apple-Requesting-Bundle-Version": bundleVersion,
		"Accept":                            "application/json",
	}
	status, _, respBody, err := c.RequestWithOptions(
		ctx,
		session,
		http.MethodPost,
		targetURL,
		headers,
		body,
		RequestOptions{NoSign: true},
	)
	if err != nil {
		return "", fmt.Errorf("auth: createMusicToken request: %w", err)
	}
	if status != http.StatusOK {
		if sf := ClassifySessionFailure(status, nil); sf != nil {
			return "", fmt.Errorf("%w: createMusicToken %s", ErrSessionExpired, sf.Reason)
		}
		return "", fmt.Errorf("auth: createMusicToken HTTP %d", status)
	}
	doc, err := decodePlistOrJSON(respBody)
	if err != nil {
		return "", fmt.Errorf("auth: decode createMusicToken reply: %w", err)
	}
	return extractMediaToken(status, doc)
}

func extractMediaToken(status int, doc map[string]any) (string, error) {
	if tok, ok := doc["token"].(string); ok && tok != "" {
		return tok, nil
	}
	for k, v := range doc {
		if strings.HasSuffix(k, "_token") {
			if tok, ok := v.(string); ok && tok != "" {
				return tok, nil
			}
		}
	}
	if sf := ClassifySessionFailure(status, doc); sf != nil {
		return "", fmt.Errorf("%w: createMusicToken %s", ErrSessionExpired, sf.Reason)
	}
	custMsg := stringField(doc, "customerMessage")
	failure := stringField(doc, "failureType")
	if custMsg != "" || failure != "" {
		return "", fmt.Errorf("auth: createMusicToken refused (failure=%s, message=%s)",
			firstNonEmpty(failure, "-"), firstNonEmpty(custMsg, "-"))
	}
	return "", errors.New("auth: createMusicToken returned no token")
}

// AcquireAMPTokens runs the full Android step-6/step-7 AMP token chain:
// EnsureSAP -> ExchangeAPIToken (signed-actions) -> ExchangeMediaUserToken (unsigned POST).
func (c *StoreClient) AcquireAMPTokens(ctx context.Context, session *StoreSession) (AMPTokens, error) {
	if _, err := c.EnsureSAP(ctx); err != nil {
		return AMPTokens{}, fmt.Errorf("auth: open SAP for AMP tokens: %w", err)
	}
	now := time.Now()
	apiTok, err := c.ExchangeAPIToken(ctx, session, DefaultClientID, 1)
	if err != nil {
		return AMPTokens{}, err
	}
	mut, err := c.ExchangeMediaUserToken(ctx, session, apiTok, c.ServerNow(), DefaultBundleID, DefaultAgent)
	if err != nil {
		return AMPTokens{}, err
	}
	exp, _ := ParseJWTExp(apiTok)
	return AMPTokens{
		APIToken:          apiTok,
		MediaUserToken:    mut,
		APITokenExpiresAt: exp,
		AcquiredAt:        float64(now.UnixNano()) / 1e9,
	}, nil
}
