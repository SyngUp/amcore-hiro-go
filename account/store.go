package account

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	// AMDDataHeader carries the base64-encoded SPIM blob on AMD-Action::SP replies.
	AMDDataHeader = "X-Apple-AMD-Data"
	// AMDActionHeader carries the AMD action directive (e.g. "SP") on store replies.
	AMDActionHeader = "X-Apple-AMD-Action"
)

// LoginProvisioner handles a login-triggered AMD-Action::SP provisioning challenge.
// It receives the decoded SPIM bytes, decoded reply dict, and HTTP response headers,
// provisions a fresh Store DeviceProfile, and returns it for StoreClient to adopt.
type LoginProvisioner func(ctx context.Context, spim []byte, result map[string]any, respHdr http.Header) (*DeviceProfile, error)

var (
	// ErrTwoFactorRequired is returned by StoreClient.Login when Apple challenges
	// with errorCode=-22947 and no two-factor callback/code was supplied.
	ErrTwoFactorRequired = errors.New("auth: two-factor verification code required (-22947)")
	// ErrTwoFactorCodeRejected is returned by StoreClient.Login when a supplied
	// 6-digit verification code is rejected by Apple (attempt=2, errorCode=-22947).
	ErrTwoFactorCodeRejected = errors.New("auth: store login verification code rejected (attempt=2, errorCode=-22947)")
)

// Cookie represents one persisted HTTP cookie in a StoreSession.
type Cookie struct {
	Name    string   `json:"name"`
	Value   string   `json:"value"`
	Domain  string   `json:"domain"`
	Path    string   `json:"path"`
	Expires *float64 `json:"expires"`
}

func (c Cookie) matches(host, path string, now float64) bool {
	if c.Expires != nil && *c.Expires <= now {
		return false
	}
	dom := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
	h := strings.ToLower(host)
	if h != dom && !strings.HasSuffix(h, "."+dom) {
		return false
	}
	p := c.Path
	if p == "" {
		p = "/"
	}
	return strings.HasPrefix(path, p)
}

// CookieJar stores cookies across StoreClient requests.
type CookieJar struct {
	mu      sync.RWMutex
	cookies []Cookie
}

// UpdateFromHeaders ingests Set-Cookie headers from an HTTP response.
func (j *CookieJar) UpdateFromHeaders(rawURL string, hdr http.Header) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}
	host := u.Hostname()
	path := u.Path
	if path == "" {
		path = "/"
	}
	setCookies := hdr.Values("Set-Cookie")
	if len(setCookies) == 0 {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, sc := range setCookies {
		parts := strings.Split(sc, ";")
		if len(parts) == 0 {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		c := Cookie{
			Name:   strings.TrimSpace(k),
			Value:  strings.TrimSpace(v),
			Domain: host,
			Path:   path,
		}
		for _, attr := range parts[1:] {
			a := strings.TrimSpace(attr)
			low := strings.ToLower(a)
			switch {
			case strings.HasPrefix(low, "domain="):
				c.Domain = strings.TrimSpace(a[7:])
			case strings.HasPrefix(low, "path="):
				c.Path = strings.TrimSpace(a[5:])
			case strings.HasPrefix(low, "expires="):
				if exp := parseCookieTime(strings.TrimSpace(a[8:])); exp != nil {
					c.Expires = exp
				}
			case strings.HasPrefix(low, "max-age="):
				if secs, err := strconv.Atoi(strings.TrimSpace(a[8:])); err == nil {
					f := float64(time.Now().Unix() + int64(secs))
					c.Expires = &f
				}
			}
		}
		filtered := j.cookies[:0]
		for _, existing := range j.cookies {
			if existing.Name != c.Name || existing.Domain != c.Domain {
				filtered = append(filtered, existing)
			}
		}
		j.cookies = append(filtered, c)
	}
}

// HeaderFor formats the Cookie header for rawURL.
func (j *CookieJar) HeaderFor(rawURL string) string {
	if j == nil {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	path := u.Path
	if path == "" {
		path = "/"
	}
	now := float64(time.Now().Unix())
	j.mu.RLock()
	var matched []Cookie
	for _, c := range j.cookies {
		if c.matches(host, path, now) {
			matched = append(matched, c)
		}
	}
	j.mu.RUnlock()
	sort.SliceStable(matched, func(i, k int) bool {
		return len(matched[i].Path) > len(matched[k].Path)
	})
	pairs := make([]string, len(matched))
	for i, c := range matched {
		pairs[i] = c.Name + "=" + c.Value
	}
	return strings.Join(pairs, "; ")
}

// MergeBodyCookies merges cookies returned inside an Apple Store login plist/JSON
// response body (`cookies: { name: { value, domain, path, expires } }`) into j.
func (j *CookieJar) MergeBodyCookies(rawURL string, bodyCookies any) {
	if j == nil {
		return
	}
	dict, ok := bodyCookies.(map[string]any)
	if !ok || len(dict) == 0 {
		return
	}
	fallbackHost := ""
	if u, err := url.Parse(rawURL); err == nil {
		fallbackHost = u.Hostname()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for cname, rawEntry := range dict {
		if cname == "" {
			continue
		}
		cdata, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		cvalue, ok := cdata["value"].(string)
		if !ok || cvalue == "" {
			continue
		}
		cdomain := strings.TrimSpace(stringField(cdata, "domain"))
		if cdomain == "" {
			cdomain = fallbackHost
		}
		cpath := strings.TrimSpace(stringField(cdata, "path"))
		if cpath == "" {
			cpath = "/"
		}
		expires := parseCookieTime(cdata["expires"])
		filtered := j.cookies[:0]
		for _, existing := range j.cookies {
			if existing.Name != cname || existing.Domain != cdomain {
				filtered = append(filtered, existing)
			}
		}
		j.cookies = append(filtered, Cookie{
			Name:    cname,
			Value:   cvalue,
			Domain:  cdomain,
			Path:    cpath,
			Expires: expires,
		})
	}
}

func parseCookieTime(raw any) *float64 {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return nil
		}
		f := float64(v.Unix())
		return &f
	case float64:
		f := v
		return &f
	case int64:
		f := float64(v)
		return &f
	case int:
		f := float64(v)
		return &f
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		if ts, err := http.ParseTime(s); err == nil {
			f := float64(ts.Unix())
			return &f
		}
		for _, layout := range []string{
			time.RFC1123Z,
			time.RFC3339,
			"Mon, 02-Jan-2006 15:04:05 MST",
			"Mon, 02-Jan-2006 15:04:05 -0700",
			"Monday, 02-Jan-06 15:04:05 MST",
		} {
			if ts, err := time.Parse(layout, s); err == nil {
				f := float64(ts.Unix())
				return &f
			}
		}
		return nil
	default:
		return nil
	}
}

// All returns a snapshot copy of all stored cookies.
func (j *CookieJar) All() []Cookie {
	if j == nil {
		return nil
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	out := make([]Cookie, len(j.cookies))
	copy(out, j.cookies)
	return out
}

// CDNHeader returns all stored cookies joined as name=value.
//
// Deprecated: this includes credentials without domain or path filtering.
// Never attach this value to a playlist or media request.
func (j *CookieJar) CDNHeader() string {
	all := j.All()
	if len(all) == 0 {
		return ""
	}
	parts := make([]string, len(all))
	for i, c := range all {
		parts[i] = c.Name + "=" + c.Value
	}
	return strings.Join(parts, "; ")
}

// StoreSession holds authenticated Apple Store session credentials compatible
// with both Hiro's flat session.json and nested store.json formats.
type StoreSession struct {
	GUID                     string
	UserAgent                string
	MachineID                string
	Storefront               string
	storefrontDefaulted      bool
	DSID                     string
	PasswordToken            string
	Cookies                  *CookieJar
	Account                  map[string]any
	MediaUserToken           string
	APIToken                 string
	APITokenExpiresAt        float64
	MediaUserTokenAcquiredAt float64
}

// LoadStoreSession loads either Hiro's flat session.json or nested store.json.
func LoadStoreSession(path string) (*StoreSession, error) {
	return LoadStoreSessionWithCodec(path, nil)
}

// UnmarshalStoreSession parses flat session.json or nested store.json.
func UnmarshalStoreSession(raw []byte) (*StoreSession, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	s := &StoreSession{
		Cookies: &CookieJar{},
		Account: map[string]any{},
	}
	if acct, ok := doc["account"].(map[string]any); ok {
		s.Account = acct
	}
	if sub, ok := doc["subscriptionStatus"].(map[string]any); ok {
		if _, exists := s.Account["subscriptionStatus"]; !exists {
			s.Account["subscriptionStatus"] = sub
		}
	}
	if flags, ok := doc["accountFlags"].(map[string]any); ok {
		if _, exists := s.Account["accountFlags"]; !exists {
			s.Account["accountFlags"] = flags
		}
	}
	s.GUID = stringField(doc, "guid")
	s.UserAgent = fairplay.NormalizeAndroidUserAgent(firstNonEmpty(stringField(doc, "user_agent"), stringField(doc, "userAgent"), DefaultAgent))
	s.MachineID = firstNonEmpty(stringField(doc, "machine_id"), stringField(doc, "machineId"))
	sf := strings.TrimSpace(stringField(doc, "storefront"))
	s.storefrontDefaulted = sf == ""
	s.Storefront = firstNonEmpty(sf, "143441")
	s.DSID = firstNonEmpty(stringField(doc, "dsid"), stringField(s.Account, "dsPersonId"))
	s.PasswordToken = firstNonEmpty(
		stringField(doc, "passwordToken"),
		stringField(doc, "password_token"),
		stringField(s.Account, "passwordToken"),
	)
	s.Cookies.cookies = parseCookiesAny(doc["cookies"])
	s.MediaUserToken = strings.TrimSpace(firstNonEmpty(
		stringField(doc, "mediaUserToken"),
		stringField(doc, "media_user_token"),
	))
	s.APIToken = strings.TrimSpace(firstNonEmpty(
		stringField(doc, "apiToken"),
		stringField(doc, "api_token"),
	))
	s.APITokenExpiresAt = positiveFloatField(doc, "apiTokenExpiresAt", "api_token_expires_at")
	s.MediaUserTokenAcquiredAt = positiveFloatField(doc, "mediaUserTokenAcquiredAt", "media_user_token_acquired_at")
	if s.DSID == "" || s.PasswordToken == "" {
		return nil, errors.New("auth: store session missing dsid or passwordToken")
	}
	return s, nil
}

// RecordedStorefront returns a routing hint only when the login or device
// contains one. Protocol defaults for old files must not select an account.
func (s *StoreSession) RecordedStorefront(profile *DeviceProfile) string {
	if !(s.storefrontDefaulted && s.Storefront == "143441") && RegionFromStorefront(s.Storefront) != "" {
		return s.Storefront
	}
	if profile != nil && !(profile.storefrontDefaulted && profile.Storefront == DefaultStorefront) && RegionFromStorefront(profile.Storefront) != "" {
		return profile.Storefront
	}
	return ""
}

// Serialize the read/modify/write with login replacements in this process.
var sessionWrites sync.Mutex

// MarshalRunSession encodes s as flat Hiro-compatible session.json bytes.
func MarshalRunSession(s *StoreSession) ([]byte, error) {
	if s == nil {
		return nil, errors.New("auth: nil store session")
	}
	payload := map[string]any{
		"dsid":          s.DSID,
		"passwordToken": s.PasswordToken,
		"storefront":    firstNonEmpty(s.Storefront, "143441"),
		"cookies":       s.Cookies.All(),
		"userAgent":     firstNonEmpty(s.UserAgent, DefaultAgent),
	}
	if s.storefrontDefaulted && s.Storefront == "143441" {
		delete(payload, "storefront")
	}
	if s.GUID != "" {
		payload["guid"] = s.GUID
	}
	if s.MachineID != "" {
		payload["machine_id"] = s.MachineID
	}
	if s.Account != nil {
		if sub := sanitizeSubscriptionStatus(s.Account["subscriptionStatus"]); len(sub) > 0 {
			payload["subscriptionStatus"] = sub
		}
		if flags := sanitizeAccountFlags(s.Account["accountFlags"]); len(flags) > 0 {
			payload["accountFlags"] = flags
		}
	}
	if tok := strings.TrimSpace(s.MediaUserToken); tok != "" {
		payload["mediaUserToken"] = tok
	}
	if tok := strings.TrimSpace(s.APIToken); tok != "" {
		payload["apiToken"] = tok
	}
	if s.APITokenExpiresAt > 0 {
		payload["apiTokenExpiresAt"] = s.APITokenExpiresAt
	}
	if s.MediaUserTokenAcquiredAt > 0 {
		payload["mediaUserTokenAcquiredAt"] = s.MediaUserTokenAcquiredAt
	}
	return json.MarshalIndent(payload, "", "  ")
}

// SaveRunSession writes a flat Hiro-compatible session.json file atomically.
func SaveRunSession(path string, s *StoreSession) error {
	return SaveRunSessionWithCodec(path, s, nil)
}

// UpdateSessionAMPTokens atomically caches AMP token fields into an existing
// session JSON file while preserving all other fields. Returns nil without
// creating a file if path does not exist.
func UpdateSessionAMPTokens(path string, tokens AMPTokens) error {
	return UpdateSessionAMPTokensWithCodec(path, tokens, nil)
}

// PersistAMPTokens updates only this login, returning os.ErrClosed when it
// has been replaced. An empty token set removes this session's rejected MUT.
func (s *StoreSession) PersistAMPTokens(path string, tokens AMPTokens) error {
	return s.PersistAMPTokensWithCodec(path, tokens, nil)
}

func editSessionTokensWithCodec(path string, login *StoreSession, tokens AMPTokens, codec StorageCodec) error {
	if path == "" {
		return nil
	}
	sessionWrites.Lock()
	defer sessionWrites.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if login != nil {
				return os.ErrClosed
			}
			return nil
		}
		return err
	}
	plain, err := openCredentialPayload(PurposeSession, raw, codec)
	if err != nil {
		return err
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.UseNumber() // Preserve large account identifiers when rewriting legacy files.
	if err := dec.Decode(&doc); err != nil {
		return err
	}
	if doc == nil || !json.Valid(plain) {
		return errors.New("auth: invalid session document")
	}
	if login != nil {
		saved, err := UnmarshalStoreSession(plain)
		if err != nil {
			return err
		}
		if saved.DSID != login.DSID || saved.PasswordToken != login.PasswordToken {
			return os.ErrClosed
		}
	}
	if tokens == (AMPTokens{}) {
		if login != nil {
			current := firstNonEmpty(stringField(doc, "mediaUserToken"), stringField(doc, "media_user_token"))
			if strings.TrimSpace(current) != strings.TrimSpace(login.MediaUserToken) {
				return nil
			}
		}
		for _, key := range []string{"mediaUserToken", "media_user_token", "mediaUserTokenAcquiredAt", "media_user_token_acquired_at"} {
			delete(doc, key)
		}
	}
	if mut := strings.TrimSpace(tokens.MediaUserToken); mut != "" {
		doc["mediaUserToken"] = mut
	}
	if apiTok := strings.TrimSpace(tokens.APIToken); apiTok != "" {
		doc["apiToken"] = apiTok
	}
	if tokens.APITokenExpiresAt > 0 {
		doc["apiTokenExpiresAt"] = tokens.APITokenExpiresAt
	}
	if tokens.AcquiredAt > 0 {
		doc["mediaUserTokenAcquiredAt"] = tokens.AcquiredAt
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	sealed, err := sealCredentialPayload(PurposeSession, out, codec)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, sealed, 0o600)
}

func positiveFloatField(m map[string]any, keys ...string) float64 {
	for _, key := range keys {
		switch v := m[key].(type) {
		case float64:
			if v > 0 {
				return v
			}
		case int64:
			if v > 0 {
				return float64(v)
			}
		case int:
			if v > 0 {
				return float64(v)
			}
		}
	}
	return 0
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case int:
		return strconv.Itoa(v)
	default:
		return ""
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseCookiesAny(raw any) []Cookie {
	if raw == nil {
		return nil
	}
	if m, ok := raw.(map[string]any); ok {
		if list, ok := m["list"]; ok {
			raw = list
		} else {
			var out []Cookie
			for k, v := range m {
				if k != "" {
					out = append(out, Cookie{
						Name:   k,
						Value:  fmt.Sprint(v),
						Domain: ".apple.com",
						Path:   "/",
					})
				}
			}
			return out
		}
	}
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]Cookie, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := stringField(m, "name")
		if name == "" {
			continue
		}
		c := Cookie{
			Name:   name,
			Value:  stringField(m, "value"),
			Domain: firstNonEmpty(stringField(m, "domain"), ".apple.com"),
			Path:   firstNonEmpty(stringField(m, "path"), "/"),
		}
		if f, ok := m["expires"].(float64); ok {
			c.Expires = &f
		}
		out = append(out, c)
	}
	return out
}

// StoreClient performs authenticated Apple Store / Music API requests using a
// provisioned Store DeviceProfile (or first-boot DeviceIdentity prior to SP
// provisioning) and optional SAPSession.
type StoreClient struct {
	http       *http.Client
	noRedirect *http.Client
	bagURL     string
	protocol   string

	mu          sync.Mutex
	profile     *DeviceProfile
	guid        string
	userAgent   string
	provisioner LoginProvisioner
	bag         map[string]any
	bagFlight   schedule.FlightGroup[struct{}, map[string]any]
	storefront  string
	sap         *SAPSession
	sapFlight   schedule.FlightGroup[struct{}, *SAPSession]
	clockOffset time.Duration
	nowFn       func() time.Time
}

// StoreClientOptions customizes StoreClient creation (e.g. for Windows Store flows).
type storeClientOptions struct {
	UserAgent string
	BagURL    string
	SAP       *SAPSession
	NowFn     func() time.Time
	Protocol  string
}

// NewStoreClient creates a StoreClient bound to a provisioned Store DeviceProfile.
func NewStoreClient(hc *http.Client, profile *DeviceProfile) (*StoreClient, error) {
	return newStoreClientWithOptions(hc, profile, storeClientOptions{})
}

// NewStoreClientWithOptions creates a StoreClient with custom UserAgent, BagURL, SAP, or clock.
func newStoreClientWithOptions(hc *http.Client, profile *DeviceProfile, opts storeClientOptions) (*StoreClient, error) {
	if profile == nil {
		return nil, errors.New("auth: nil device profile")
	}
	if profile.State.Profile != ProfileStore {
		return nil, errors.New("auth: StoreClient requires a store device profile")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	noRedir := *hc
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	sf := profile.Storefront
	if sf == "" {
		sf = "143441"
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = profile.UserAgent()
	}
	bagURL := strings.TrimSpace(opts.BagURL)
	if bagURL == "" {
		bagURL = StoreBagURL
	}
	return &StoreClient{
		http:       hc,
		noRedirect: &noRedir,
		profile:    profile,
		guid:       profile.GUID,
		userAgent:  ua,
		bagURL:     bagURL,
		protocol:   opts.Protocol,
		storefront: sf,
		sap:        opts.SAP,
		nowFn:      opts.NowFn,
	}, nil
}

// NewFirstBootStoreClient creates a StoreClient with no provisioned ADI profile
// yet, intended for first-boot native login that bootstraps its Store profile
// from an Apple AMD-Action::SP challenge (Hiro 9bc4b00).
func NewFirstBootStoreClient(hc *http.Client, id fairplay.DeviceIdentity, storefront string) (*StoreClient, error) {
	if strings.TrimSpace(id.GUID) == "" && strings.TrimSpace(id.AndroidID) == "" {
		return nil, errors.New("auth: first-boot StoreClient requires a device identity")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	noRedir := *hc
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	sf := storefront
	if sf == "" {
		sf = "143441"
	}
	ua := DefaultAgent
	if id.AndroidID != "" {
		ua = fairplay.AndroidUserAgent(id.AndroidID)
	}
	return &StoreClient{
		http:       hc,
		noRedirect: &noRedir,
		guid:       id.GUID,
		userAgent:  ua,
		bagURL:     StoreBagURL,
		storefront: sf,
	}, nil
}

// Profile returns the underlying DeviceProfile (may be nil before first-boot SP provisioning).
func (c *StoreClient) Profile() *DeviceProfile {
	c.mu.Lock()
	p := c.profile
	c.mu.Unlock()
	return p
}

// UserAgent returns the active User-Agent sent by StoreClient.
func (c *StoreClient) UserAgent() string {
	c.mu.Lock()
	ua := c.userAgent
	c.mu.Unlock()
	return ua
}

// Storefront returns the active storefront tracked by StoreClient.
func (c *StoreClient) Storefront() string {
	c.mu.Lock()
	sf := c.storefront
	c.mu.Unlock()
	return sf
}

// SetProvisioner installs a callback invoked when Login receives an AMD-Action::SP challenge.
func (c *StoreClient) SetProvisioner(fn LoginProvisioner) {
	c.mu.Lock()
	c.provisioner = fn
	c.mu.Unlock()
}

// AdoptProfile rebinds AMD proofs, GUID, and User-Agent from a freshly
// provisioned Store DeviceProfile.
func (c *StoreClient) AdoptProfile(profile *DeviceProfile) error {
	if profile == nil {
		return errors.New("auth: nil device profile")
	}
	if profile.State.Profile != ProfileStore {
		return errors.New("auth: StoreClient requires a store device profile")
	}
	c.mu.Lock()
	c.profile = profile
	if profile.GUID != "" {
		c.guid = profile.GUID
	}
	if ua := profile.UserAgent(); ua != "" {
		c.userAgent = ua
	}
	c.mu.Unlock()
	return nil
}

// SetSAP attaches a pre-established SAPSession.
func (c *StoreClient) SetSAP(sap *SAPSession) {
	c.mu.Lock()
	c.sap = sap
	c.mu.Unlock()
}

func (c *StoreClient) localNow() time.Time {
	c.mu.Lock()
	fn := c.nowFn
	c.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// ServerNow returns the current time adjusted by the latest authoritative
// Apple store/auth server clock offset.
func (c *StoreClient) ServerNow() time.Time {
	c.mu.Lock()
	offset := c.clockOffset
	fn := c.nowFn
	c.mu.Unlock()
	if fn != nil {
		return fn().Add(offset)
	}
	return time.Now().Add(offset)
}

// ClockOffset returns the currently tracked authoritative server clock offset.
func (c *StoreClient) ClockOffset() time.Duration {
	c.mu.Lock()
	offset := c.clockOffset
	c.mu.Unlock()
	return offset
}

// SyncClockFromResponse updates the client's OTP clock offset from hdr's Date
// header only when rawURL and hdr represent an authoritative non-cached Apple
// store/auth response. Returns true if the clock offset was updated.
func (c *StoreClient) SyncClockFromResponse(rawURL string, hdr http.Header) bool {
	if !IsClockAuthoritativeResponse(rawURL, hdr) || hdr == nil {
		return false
	}
	dateVal := strings.TrimSpace(hdr.Get("Date"))
	if dateVal == "" {
		return false
	}
	serverTime, err := http.ParseTime(dateVal)
	if err != nil {
		return false
	}
	offset := serverTime.Sub(c.localNow())
	c.mu.Lock()
	c.clockOffset = offset
	c.mu.Unlock()
	return true
}

// LoadBag fetches and caches Apple's Store URL bag, deduplicating concurrent
// cold-start requests via singleflight.
func (c *StoreClient) LoadBag(ctx context.Context) (map[string]any, error) {
	return c.loadBagWithHeaders(ctx, nil)
}

// LoadBagWithHeaders fetches and caches Apple's Store URL bag, attaching optional
// extraHeaders on the bag GET request when the cache is cold, and deduplicating
// concurrent cold-start requests via singleflight.
func (c *StoreClient) loadBagWithHeaders(ctx context.Context, extraHeaders map[string]string) (map[string]any, error) {
	c.mu.Lock()
	if c.bag != nil {
		b := c.bag
		c.mu.Unlock()
		return b, nil
	}
	c.mu.Unlock()
	var hdrCopy map[string]string
	if len(extraHeaders) > 0 {
		hdrCopy = make(map[string]string, len(extraHeaders))
		for k, v := range extraHeaders {
			hdrCopy[k] = v
		}
	}
	return c.bagFlight.Do(ctx, struct{}{}, func(shared context.Context) (map[string]any, error) {
		c.mu.Lock()
		cached := c.bag
		c.mu.Unlock()
		if cached != nil {
			return cached, nil
		}
		fetchCtx, cancel := context.WithTimeout(shared, 30*time.Second)
		defer cancel()
		doc, err := c.fetchBagWithHeaders(fetchCtx, hdrCopy)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := fetchCtx.Err(); err != nil {
			return nil, err
		}
		c.bag = doc
		if sf := storefrontFromBag(doc); sf != "" {
			c.storefront = sf
		}
		return doc, nil
	})
}

// BagRequestURL returns the Store URL bag endpoint augmented with the JSON and
// storefront locale query parameters sent by native Android clients (Hiro 17d59d3).
func (c *StoreClient) BagRequestURL() string {
	if strings.EqualFold(c.protocol, "windows") || strings.Contains(c.bagURL, "format=json") {
		return c.bagURL
	}
	c.mu.Lock()
	sf := c.storefront
	if c.profile != nil && c.profile.Storefront != "" {
		sf = c.profile.Storefront
	}
	c.mu.Unlock()
	locale, _ := StorefrontRegion(sf)
	sep := "?"
	if strings.Contains(c.bagURL, "?") {
		sep = "&"
	}
	return c.bagURL + sep + "format=json&locale=" + strings.ReplaceAll(locale, "_", "-")
}

func (c *StoreClient) fetchBag(ctx context.Context) (map[string]any, error) {
	return c.fetchBagWithHeaders(ctx, nil)
}

func (c *StoreClient) fetchBagWithHeaders(ctx context.Context, extraHeaders map[string]string) (map[string]any, error) {
	bagURL := c.BagRequestURL()
	hdrs := map[string]string{
		"User-Agent": c.UserAgent(),
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	status, respHdr, body, err := doHTTP(ctx, c.http, http.MethodGet, bagURL, hdrs, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: load bag: %w", err)
	}
	c.SyncClockFromResponse(bagURL, respHdr)
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: load bag HTTP %d", status)
	}
	doc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode bag: %w", err)
	}
	if ub, ok := doc["urlBag"].(map[string]any); ok {
		doc = ub
	}
	return doc, nil
}

func storefrontFromBag(bag map[string]any) string {
	id := stringField(bag, "storeFrontId")
	if id == "" {
		return ""
	}
	return id + stringField(bag, "storefront-header-suffix")
}

// BaseHeaders returns the standard Store request headers with storefront-matched
// Accept-Language and fresh AMD OTP proofs (omitted on unprovisioned first-boot
// clients so Apple issues an AMD-Action::SP challenge).
func (c *StoreClient) BaseHeaders() (map[string]string, error) {
	c.mu.Lock()
	sf := c.storefront
	ua := c.userAgent
	prof := c.profile
	c.mu.Unlock()

	locale := "en_US"
	if !strings.EqualFold(c.protocol, "windows") {
		locale, _ = StorefrontRegion(sf)
	}
	hdrs := map[string]string{
		"User-Agent":          ua,
		"Content-Type":        "application/x-apple-plist",
		"Accept-Language":     strings.ReplaceAll(locale, "_", "-"),
		"X-Apple-Store-Front": sf,
	}
	if prof != nil {
		if mid := prof.MachineIDHeader(); mid != "" {
			hdrs["X-Apple-AMD-M"] = mid
		}
		otp, err := prof.OTPHeader(c.ServerNow().Unix())
		if err != nil {
			return nil, err
		}
		if otp != "" {
			hdrs["X-Apple-AMD"] = otp
		}
	}
	return hdrs, nil
}

// EnsureSAP opens and caches a SAPSession if not already established,
// deduplicating concurrent cold-start handshakes via singleflight.
func (c *StoreClient) EnsureSAP(ctx context.Context) (*SAPSession, error) {
	c.mu.Lock()
	if c.sap != nil && c.sap.Ready() {
		s := c.sap
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()
	return c.sapFlight.Do(ctx, struct{}{}, func(shared context.Context) (*SAPSession, error) {
		c.mu.Lock()
		cached := c.sap
		c.mu.Unlock()
		if cached != nil && cached.Ready() {
			return cached, nil
		}
		fetchCtx, cancel := context.WithTimeout(shared, 30*time.Second)
		defer cancel()
		sap, err := c.openSAP(fetchCtx)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := fetchCtx.Err(); err != nil {
			return nil, err
		}
		c.sap = sap
		return sap, nil
	})
}

// WaitSAP blocks until any in-flight SAP or URL-bag handshake goroutine has exited.
func (c *StoreClient) WaitSAP() {
	c.sapFlight.Wait()
	c.bagFlight.Wait()
}

func (c *StoreClient) openSAP(ctx context.Context) (*SAPSession, error) {
	bag, err := c.LoadBag(ctx)
	if err != nil {
		return nil, err
	}
	base, err := c.BaseHeaders()
	if err != nil {
		return nil, err
	}
	delete(base, "X-Apple-AMD")
	delete(base, "X-Apple-AMD-M")
	delete(base, "X-Apple-Store-Front")

	return openSAPSession(ctx, c.http, bag, base, "android")
}

// Login performs Android native direct password login against authenticateAccount.
// If twoFactorCode is non-empty, it is submitted immediately as attempt=2 (for
// two-stage non-interactive flows). Otherwise, if Apple responds with -22947,
// twoFactorFn (if non-nil) is called to obtain the 6-digit code; if nil,
// ErrTwoFactorRequired is returned.
func (c *StoreClient) Login(ctx context.Context, email, password, twoFactorCode string, twoFactorFn func() (string, error)) (*StoreSession, error) {
	if email == "" || password == "" {
		return nil, errors.New("auth: email and password are required")
	}
	bag, err := c.LoadBag(ctx)
	if err != nil {
		return nil, err
	}
	authURL, _ := bag["authenticateAccount"].(string)
	if !strings.HasPrefix(authURL, "https://") {
		return nil, errors.New("auth: bag missing authenticateAccount URL")
	}
	sap, err := c.EnsureSAP(ctx)
	if err != nil {
		return nil, err
	}

	resolveGUID := func() (string, error) {
		c.mu.Lock()
		prof := c.profile
		g := c.guid
		c.mu.Unlock()
		if prof != nil {
			if prof.GUID != "" {
				return prof.GUID, nil
			}
			return prof.StoreID()
		}
		if g != "" {
			return g, nil
		}
		return "", errors.New("auth: login requires a device GUID")
	}

	jar := &CookieJar{}
	code := ""
	if strings.TrimSpace(twoFactorCode) != "" {
		clean, err := cleanTwoFactorCode(twoFactorCode)
		if err != nil {
			return nil, err
		}
		code = clean
	}
	retried := false
	storefrontSwitched := false
	redirects := 0
	// A client that already carries a valid ADI must never bootstrap via SP:
	// re-provisioning would overwrite a working device.json and can mint an
	// identity the account was never authorized for (Hiro 5b25dbe).
	c.mu.Lock()
	provisioned := c.profile != nil && len(c.profile.State.ProfileData) > 0
	c.mu.Unlock()

	for {
		guid, err := resolveGUID()
		if err != nil {
			return nil, err
		}
		attempt := "1"
		if code != "" || retried {
			attempt = "2"
		}
		body, err := plist.MarshalXML(map[string]any{
			"attempt":       attempt,
			"appleId":       email,
			"password":      password + code,
			"rmp":           "0",
			"createSession": "true",
			"why":           "signIn",
			"guid":          guid,
		})
		if err != nil {
			return nil, err
		}
		hdrs, err := c.BaseHeaders()
		if err != nil {
			return nil, err
		}
		if cookieHdr := jar.HeaderFor(authURL); cookieHdr != "" {
			hdrs["Cookie"] = cookieHdr
		}
		sig, err := sap.Base64Sign(body)
		if err != nil {
			return nil, err
		}
		hdrs["X-Apple-ActionSignature"] = sig

		status, respHdr, respBody, err := doHTTP(ctx, c.noRedirect, http.MethodPost, authURL, hdrs, body)
		if err != nil {
			return nil, fmt.Errorf("auth: store login request: %w", err)
		}
		c.SyncClockFromResponse(authURL, respHdr)
		jar.UpdateFromHeaders(authURL, respHdr)

		if status == http.StatusFound || status == http.StatusTemporaryRedirect {
			loc := respHdr.Get("Location")
			redirects++
			if loc == "" || redirects > 3 {
				return nil, errors.New("auth: invalid store authentication redirect")
			}
			if strings.HasPrefix(loc, "/") {
				u, _ := url.Parse(authURL)
				loc = u.Scheme + "://" + u.Host + loc
			}
			authURL = loc
			continue
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("auth: store authentication HTTP %d", status)
		}
		res, err := decodePlistOrJSON(respBody)
		if err != nil {
			return nil, fmt.Errorf("auth: decode store login reply: %w", err)
		}

		c.mu.Lock()
		prov := c.provisioner
		c.mu.Unlock()
		if !provisioned && prov != nil && isSPChallenge(res, respHdr) {
			blob := strings.TrimSpace(respHdr.Get(AMDDataHeader))
			if blob == "" {
				return nil, errors.New("auth: AMD provisioning challenge carried no amd-data header")
			}
			if rem := len(blob) % 4; rem != 0 {
				blob += strings.Repeat("=", 4-rem)
			}
			spimBytes, err := base64.StdEncoding.DecodeString(blob)
			if err != nil {
				return nil, fmt.Errorf("auth: decode AMD SPIM header: %w", err)
			}
			newProfile, err := prov(ctx, spimBytes, res, respHdr)
			if err != nil {
				return nil, err
			}
			if err := c.AdoptProfile(newProfile); err != nil {
				return nil, err
			}
			provisioned = true
			continue
		}

		action, _ := res["action"].(map[string]any)
		actionKind := stringField(action, "kind")
		mAllowed, _ := res["m-allowed"].(bool)
		dsid := stringField(res, "dsPersonId")
		pwTok := stringField(res, "passwordToken")
		// Native endpoints may confirm a session directly (m-allowed +
		// dsPersonId/passwordToken) without a SetUserAndReset action (Hiro d2c8a1a).
		accepted := mAllowed && (actionKind == "SetUserAndReset" || len(action) == 0)
		if accepted && dsid != "" && pwTok != "" {
			jar.MergeBodyCookies(authURL, res["cookies"])
			c.mu.Lock()
			clientSF := c.storefront
			clientUA := c.userAgent
			prof := c.profile
			c.mu.Unlock()
			sf := firstNonEmpty(
				respHdr.Get("X-Set-Apple-Store-Front"),
				respHdr.Get("X-Apple-Store-Front"),
				clientSF,
			)
			mid := ""
			if prof != nil {
				mid = prof.MachineIDHeader()
			}
			return &StoreSession{
				GUID:          guid,
				UserAgent:     clientUA,
				MachineID:     mid,
				Storefront:    sf,
				DSID:          dsid,
				PasswordToken: pwTok,
				Cookies:       jar,
				Account:       res,
			}, nil
		}

		errCode := stringField(res, "errorCode")
		failure := stringField(res, "failureType")
		custMsg := stringField(res, "customerMessage")
		nextSF := strings.TrimSpace(respHdr.Get("X-Set-Apple-Store-Front"))
		if !storefrontSwitched && actionKind == "SetUserAndReset" && failure == "" && errCode == "" && nextSF != "" {
			c.mu.Lock()
			changed := nextSF != c.storefront
			if changed {
				c.storefront = nextSF
			}
			c.mu.Unlock()
			if changed {
				storefrontSwitched = true
				// Clear any already-consumed 2FA code before retrying on the new
				// storefront so Apple can either accept the cookies or issue a fresh challenge.
				code = ""
				continue
			}
		}
		if errCode == "-22947" || (failure == "" && custMsg == "MZFinance.BadLogin.Configurator_message") {
			if code != "" {
				if hint := ServiceErrorHint("-22947"); hint != "" {
					return nil, fmt.Errorf("%w — %s", ErrTwoFactorCodeRejected, hint)
				}
				return nil, ErrTwoFactorCodeRejected
			}
			if twoFactorFn == nil {
				return nil, ErrTwoFactorRequired
			}
			rawCode, err := twoFactorFn()
			if err != nil {
				return nil, err
			}
			clean, err := cleanTwoFactorCode(rawCode)
			if err != nil {
				return nil, err
			}
			code = clean
			continue
		}
		if failure == "-5000" && !retried && code == "" {
			retried = true
			continue
		}
		return nil, errors.New(formatStoreRejection(res, "auth: store authentication rejected"))
	}
}

func isSPChallenge(res map[string]any, hdr http.Header) bool {
	if strings.HasPrefix(stringField(res, "customerMessage"), "AMD-Action::SP") {
		return true
	}
	if hdr != nil && strings.EqualFold(strings.TrimSpace(hdr.Get(AMDActionHeader)), "SP") {
		return true
	}
	return false
}

func cleanTwoFactorCode(raw string) (string, error) {
	clean := strings.Join(strings.Fields(raw), "")
	if len(clean) != 6 {
		return "", errors.New("auth: verification code must be 6 digits")
	}
	for i := 0; i < len(clean); i++ {
		if clean[i] < '0' || clean[i] > '9' {
			return "", errors.New("auth: verification code must be 6 digits")
		}
	}
	return clean, nil
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func formatStoreRejection(res map[string]any, prefix string) string {
	if prefix == "" {
		prefix = "auth: store authentication rejected"
	}
	action, _ := res["action"].(map[string]any)
	failure := cleanCode(res["failureType"])
	errCode := cleanCode(res["errorCode"])
	statusStr := cleanCode(res["status"])
	custMsg := strings.TrimSpace(stringField(res, "customerMessage"))
	actionKind := strings.TrimSpace(stringField(action, "kind"))

	parts := []string{"failure " + firstNonEmpty(failure, "unknown")}
	if errCode != "" {
		parts = append(parts, "errorCode "+errCode)
	}
	parts = append(parts, "customer "+firstNonEmpty(custMsg, "-"))
	parts = append(parts, "action "+firstNonEmpty(actionKind, "-"))
	if rawAllowed, hasAllowed := res["m-allowed"].(bool); hasAllowed && !rawAllowed {
		parts = append(parts, "m-allowed false")
	} else if actionKind == "SetUserAndReset" {
		var missing []string
		if allowed, _ := res["m-allowed"].(bool); !allowed {
			missing = append(missing, "m-allowed")
		}
		if stringField(res, "dsPersonId") == "" {
			missing = append(missing, "dsPersonId")
		}
		if stringField(res, "passwordToken") == "" {
			missing = append(missing, "passwordToken")
		}
		if len(missing) > 0 {
			parts = append(parts, "missing "+strings.Join(missing, "/"))
		}
	}
	if statusStr != "" && statusStr != "0" {
		parts = append(parts, "status "+statusStr)
	}

	// Surface dialog-style soft rejections (terms, account unlock, risk
	// verification) that arrive as HTTP 200 with no failureType (Hiro a9bf05a).
	switch dlg := res["dialog"].(type) {
	case map[string]any:
		kind := strings.TrimSpace(firstNonEmpty(stringField(dlg, "kind"), stringField(dlg, "type")))
		if kind != "" {
			parts = append(parts, "dialog "+kind)
		}
		for _, key := range []string{"message", "explanation", "title"} {
			if txt, ok := dlg[key].(string); ok {
				if trimmed := strings.TrimSpace(txt); trimmed != "" {
					parts = append(parts, fmt.Sprintf("%s %q", key, truncateRunes(trimmed, 200)))
					break
				}
			}
		}
	case string:
		if trimmed := strings.TrimSpace(dlg); trimmed != "" {
			parts = append(parts, fmt.Sprintf("dialog %q", truncateRunes(trimmed, 200)))
		}
	}

	msg := fmt.Sprintf("%s (%s)", prefix, strings.Join(parts, ", "))
	if hint := ServiceErrorHint(errCode, failure, statusStr, custMsg); hint != "" {
		msg += " — " + hint
	}
	return msg
}

// RequestOptions customizes SAP action-signature behavior for StoreClient.RequestWithOptions.
type RequestOptions struct {
	// SignData, when HasSignData is true, overrides body as the payload signed
	// by SAP for X-Apple-ActionSignature (used by signed-actions endpoints like /apiToken).
	SignData    []byte
	HasSignData bool
	// NoSign omits X-Apple-ActionSignature even when a SAPSession is attached
	// (required by endpoints like createMusicToken).
	NoSign bool
}

// Request performs an authenticated Store request with X-Dsid, X-Token,
// X-Apple-AMD/M, CookieJar, and optional SAP X-Apple-ActionSignature.
func (c *StoreClient) Request(ctx context.Context, session *StoreSession, method, rawURL string, extraHeaders map[string]string, body []byte) (int, http.Header, []byte, error) {
	return c.RequestWithOptions(ctx, session, method, rawURL, extraHeaders, body, RequestOptions{})
}

// RequestWithOptions performs an authenticated Store request with customizable
// SAP signing behavior.
func (c *StoreClient) RequestWithOptions(ctx context.Context, session *StoreSession, method, rawURL string, extraHeaders map[string]string, body []byte, opts RequestOptions) (int, http.Header, []byte, error) {
	if !strings.Contains(rawURL, "://") {
		bag, err := c.LoadBag(ctx)
		if err != nil {
			return 0, nil, nil, err
		}
		target, _ := bag[rawURL].(string)
		if target == "" {
			return 0, nil, nil, fmt.Errorf("auth: unknown bag endpoint %q", rawURL)
		}
		rawURL = target
	}
	hdrs, err := c.BaseHeaders()
	if err != nil {
		return 0, nil, nil, err
	}
	hasExplicitCT := false
	for k := range extraHeaders {
		if strings.EqualFold(k, "content-type") {
			hasExplicitCT = true
			break
		}
	}
	if strings.EqualFold(method, http.MethodGet) && !hasExplicitCT {
		delete(hdrs, "Content-Type")
	}
	for k, v := range extraHeaders {
		low := strings.ToLower(k)
		switch low {
		case "x-token", "x-dsid", "cookie", "x-apple-actionsignature", "x-apple-amd", "x-apple-amd-m":
			continue
		}
		for existing := range hdrs {
			if strings.EqualFold(existing, k) {
				delete(hdrs, existing)
			}
		}
		hdrs[k] = v
	}
	hdrs["X-Dsid"] = session.DSID
	hdrs["X-Token"] = session.PasswordToken
	if session.Storefront != "" {
		hdrs["X-Apple-Store-Front"] = session.Storefront
	}
	if session.Cookies != nil {
		if ch := session.Cookies.HeaderFor(rawURL); ch != "" {
			hdrs["Cookie"] = ch
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	sap := c.sap
	c.mu.Unlock()
	maxAttempts := 1
	if strings.EqualFold(method, http.MethodGet) && len(body) == 0 {
		maxAttempts = 2
	}
	var (
		status       int
		respHdr      http.Header
		respBody     []byte
		wireAttempts int32
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if !opts.NoSign && sap != nil && sap.Ready() {
			signInput := body
			if opts.HasSignData {
				signInput = opts.SignData
			}
			sig, serr := sap.Base64Sign(signInput)
			if serr != nil {
				return 0, nil, nil, serr
			}
			hdrs["X-Apple-ActionSignature"] = sig
		}
		status, respHdr, respBody, wireAttempts, err = doHTTPOnce(ctx, c.http, method, rawURL, hdrs, body)
		if err != nil && attempt+1 < maxAttempts && wireAttempts < 2 && ctx.Err() == nil && isTransientTransportEOF(err) {
			if c.http != nil {
				c.http.CloseIdleConnections()
			}
			if ctx.Err() != nil {
				break
			}
			continue
		}
		break
	}
	if err == nil {
		c.SyncClockFromResponse(rawURL, respHdr)
		if session.Cookies != nil {
			session.Cookies.UpdateFromHeaders(rawURL, respHdr)
		}
	}
	return status, respHdr, respBody, err
}
