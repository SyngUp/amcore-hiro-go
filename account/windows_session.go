package account

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	windowsBagURL            = "https://init.itunes.apple.com/bag.xml?ix=6&os=windows"
	windowsClientApplication = "com.apple.AMPLibraryAgent"
	windowsAMDSyncURL        = "https://auth.itunes.apple.com/auth/v1/otp/1.5/sync"
	windowsUserAgent         = "AMPLibraryAgent/1.7 (Windows 10.0.26300 x64; x64) Chromium/158.0.4370.45 build/156 (dt:2)"
	windowsSAPDeviceType     = uint32(1)
	windowsSAPPlatform       = "windows"
	windowsDefaultTZ         = "28800"

	windowsVerifyAutomatic     = "automatic"
	windowsVerifyTrustedDevice = "trusted_device"
	windowsVerifySMS           = "sms"

	xcodeAppInfo   = "com.apple.gs.xcode.auth"
	xcodeUserAgent = "Xcode"
	xcodeVersion   = "27.2 (27B52)"

	defaultPlayDispatchURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/subPlaybackDispatch"
	defaultPlayFPSURL      = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/music/fps"
)

var (
	anisetteKeys = []string{
		"X-Apple-I-MD",
		"X-Apple-I-MD-M",
		"X-Apple-I-MD-LU",
		"X-Apple-I-MD-RINFO",
		"X-Mme-Device-Id",
		"X-MMe-Client-Info",
	}
	cpdKeys = append(append([]string(nil), anisetteKeys...),
		"X-Apple-I-Client-Time",
		"X-Apple-I-TimeZone",
		"X-Apple-Locale",
	)
	windowsStoreAnisetteKeys = []string{
		"X-Apple-I-MD",
		"X-Apple-I-MD-M",
		"X-Apple-I-MD-RINFO",
	}
	windowsFastAnisetteKeys = append(append([]string(nil), windowsStoreAnisetteKeys...),
		"X-Apple-I-MD-LU",
		"X-Apple-I-Client-Time",
		"X-Apple-I-TimeZone",
		"X-Apple-Locale",
	)
	windowsAuthAnisetteKeys = append(append([]string(nil), windowsFastAnisetteKeys...),
		"X-Mme-Device-Id",
		"X-MMe-Client-Info",
	)

	srpGroupPrime = func() *big.Int {
		const primeHex = "AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050A37329CBB4A099ED8193E0757767A1" +
			"3DD52312AB4B03310DCD7F48A9DA04FD50E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B" +
			"93B855F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773BCA97B43A23FB801676BD207A43" +
			"6C6481F1D2B9078717461A5B9D32E688F87748544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB37861602790" +
			"04E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB694B5C803D89F7AE435DE23" +
			"6D525F54759B65E372FCD68EF20FA7111F9E4AFF73"
		n, ok := new(big.Int).SetString(primeHex, 16)
		if !ok {
			panic("account: invalid SRP group prime")
		}
		return n
	}()
	srpGenerator = big.NewInt(2)

	hlsFormatValueRe = regexp.MustCompile(`VALUE="([^"]+)"`)
	hlsKeyURIRe      = regexp.MustCompile(`skd://[^"\s,]+`)
)

// TrustedPhoneNumber represents one SMS verification target returned by GrandSlam.
type trustedPhoneNumber struct {
	ID     int    `json:"id"`
	Number string `json:"number"`
}

// WindowsVerificationOptions controls interactive 2FA channel and SMS phone selection.
type windowsVerificationOptions struct {
	Method        string // "automatic" (default), "trusted_device", or "sms"
	PhoneNumberID int
	SelectPhone   func([]trustedPhoneNumber) (int, error)
}

// WindowsTwoFactorChallenge is returned when GrandSlam requires interactive 2FA
// and no callback was provided.
type windowsTwoFactorChallenge struct {
	Channel       string
	AlreadySent   bool
	ADSID         string
	Status        map[string]any
	Session       map[string]any
	URLs          map[string]string
	TrustedPhones []trustedPhoneNumber
}

func (e *windowsTwoFactorChallenge) Error() string {
	return fmt.Sprintf("auth: windows two-factor verification required (%s)", e.Channel)
}

// WindowsGSALoginResult holds the authenticated GrandSlam session dictionary,
// account identifiers, and Password Equivalent Token (PET).
type windowsGSALoginResult struct {
	Session map[string]any
	ADSID   string
	DSID    string
	PET     string
}

// WindowsSessionBundle holds the dual ADI profiles, Windows StoreClient,
// authenticated StoreSession, and GrandSlam login result.
type windowsSessionBundle struct {
	WindowsProfile *DeviceProfile
	StoreProfile   *DeviceProfile
	StoreClient    *StoreClient
	StoreSession   *StoreSession
	GSA            *windowsGSALoginResult
}

// ValidateWindowsProfile verifies that p is a Windows GrandSlam (208B secondary) profile.
func validateWindowsProfile(p *DeviceProfile) error {
	if p == nil {
		return errors.New("auth: Windows GrandSlam auth requires a non-nil device profile")
	}
	if p.State.Profile != profileGrandSlam {
		return fmt.Errorf("auth: Windows GrandSlam auth requires a GrandSlam device profile, got 0x%x", p.State.Profile)
	}
	if len(p.State.Secondary) != windowsSecondarySize {
		return fmt.Errorf("auth: Windows GrandSlam auth requires a %dB secondary profile, got %dB", windowsSecondarySize, len(p.State.Secondary))
	}
	return nil
}

// BuildWindowsStoreHeaders returns Windows GrandSlam Anisette headers to overlay
// on Store and Play requests.
func buildWindowsStoreHeaders(p *DeviceProfile, now time.Time, includeFullAnisette bool, tzOffset, acceptLanguage string) (map[string]string, error) {
	if err := validateWindowsProfile(p); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	full, err := p.anisetteHeaders(now.Unix())
	if err != nil {
		return nil, err
	}
	keys := windowsStoreAnisetteKeys
	if includeFullAnisette {
		keys = windowsAuthAnisetteKeys
	}
	out := make(map[string]string, len(keys)+2)
	for _, k := range keys {
		if v := full[k]; v != "" {
			out[k] = v
		}
	}
	if tzOffset != "" {
		out["X-Apple-Tz"] = tzOffset
	}
	if acceptLanguage != "" {
		out["Accept-Language"] = acceptLanguage
	}
	return out, nil
}

// LookupGSAURLs fetches Apple's GrandSlam URL bag dictionary once for shared
// provisioning and SRP authentication.
func lookupGSAURLs(ctx context.Context, hc *http.Client, extraHeaders map[string]string) (map[string]string, error) {
	hdrs := make(map[string]string, len(extraHeaders)+4)
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	if _, ok := hdrs["User-Agent"]; !ok {
		env := clientEnvironmentFor("windows")
		hdrs["User-Agent"] = env.UserAgent
		if _, ok := hdrs["X-MMe-Client-Info"]; !ok {
			hdrs["X-MMe-Client-Info"] = env.ClientInfo
		}
		if _, ok := hdrs["X-Apple-Client-App-Name"]; !ok {
			hdrs["X-Apple-Client-App-Name"] = env.AppName
		}
	}
	if _, ok := hdrs["Accept"]; !ok {
		hdrs["Accept"] = "*/*"
	}
	status, _, body, err := doHTTP(ctx, hc, http.MethodGet, GSALookupURL, hdrs, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: GrandSlam URL bag lookup: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: GrandSlam URL bag lookup failed (HTTP %d)", status)
	}
	doc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode GrandSlam URL bag: %w", err)
	}
	rawURLs, ok := doc["urls"].(map[string]any)
	if !ok || len(rawURLs) == 0 {
		return nil, errors.New("auth: GrandSlam URL bag has no urls table")
	}
	out := make(map[string]string, len(rawURLs))
	for k, v := range rawURLs {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out, nil
}

// ---- SRP-6a (RFC 5054 2048-bit) ----

func srpEncodeBigInt(v *big.Int) []byte {
	if v.Sign() == 0 {
		return []byte{0}
	}
	return v.Bytes()
}

func sha256Concat(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func srpPasswordKey(password string, salt []byte, iterations int, hexPassword bool) ([]byte, error) {
	if password == "" || len(password) > 4096 || len(salt) == 0 || len(salt) > 1024 {
		return nil, errors.New("auth: invalid SRP password derivation input")
	}
	if iterations <= 0 || iterations > 1_000_000 {
		return nil, errors.New("auth: invalid SRP password derivation iterations")
	}
	hashed := sha256.Sum256([]byte(password))
	var pwd []byte
	if hexPassword {
		pwd = []byte(hex.EncodeToString(hashed[:]))
	} else {
		pwd = hashed[:]
	}
	return pbkdf2.Key(sha256.New, string(pwd), salt, iterations, 32)
}

type srpClient struct {
	secret []byte
	a      *big.Int
	pub    *big.Int
}

func newSRPClient(secret []byte) (*srpClient, error) {
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
	}
	if len(secret) > 32 {
		return nil, errors.New("auth: SRP ephemeral must be at most 32 bytes")
	}
	a := new(big.Int).SetBytes(secret)
	if a.Sign() == 0 {
		return nil, errors.New("auth: invalid SRP ephemeral")
	}
	pub := new(big.Int).Exp(srpGenerator, a, srpGroupPrime)
	return &srpClient{
		secret: append([]byte(nil), secret...),
		a:      a,
		pub:    pub,
	}, nil
}

func (s *srpClient) publicBytes() []byte {
	return srpEncodeBigInt(s.pub)
}

func (s *srpClient) computeProof(serverPublic, salt []byte, iterations int, username, password, protocol string) (clientProof, serverProof, sessionKey []byte, err error) {
	if protocol != "s2k" && protocol != "s2k_fo" {
		return nil, nil, nil, fmt.Errorf("auth: unsupported SRP protocol %q", protocol)
	}
	B := new(big.Int).SetBytes(serverPublic)
	if new(big.Int).Mod(B, srpGroupPrime).Sign() == 0 {
		return nil, nil, nil, errors.New("auth: invalid SRP server public key")
	}
	encClient := srpEncodeBigInt(s.pub)
	encServer := srpEncodeBigInt(B)
	encMod := srpEncodeBigInt(srpGroupPrime)
	paddedGen := make([]byte, len(encMod))
	paddedGen[len(paddedGen)-1] = 2

	u := new(big.Int).SetBytes(sha256Concat(encClient, encServer))
	if u.Sign() == 0 {
		return nil, nil, nil, errors.New("auth: invalid SRP scrambling parameter")
	}
	k := new(big.Int).SetBytes(sha256Concat(encMod, paddedGen))

	derived, err := srpPasswordKey(password, salt, iterations, protocol == "s2k_fo")
	if err != nil {
		return nil, nil, nil, err
	}
	passHash := sha256Concat([]byte(":"), derived)
	x := new(big.Int).SetBytes(sha256Concat(salt, passHash))

	v := new(big.Int).Exp(srpGenerator, x, srpGroupPrime)
	kv := new(big.Int).Mul(k, v)
	base := new(big.Int).Sub(B, kv)
	base.Mod(base, srpGroupPrime)
	if base.Sign() < 0 {
		base.Add(base, srpGroupPrime)
	}
	exp := new(big.Int).Add(s.a, new(big.Int).Mul(u, x))
	premaster := new(big.Int).Exp(base, exp, srpGroupPrime)
	sessionKey = sha256Concat(srpEncodeBigInt(premaster))

	groupHash := sha256Concat(encMod)
	genHash := sha256Concat(paddedGen)
	mixed := make([]byte, len(groupHash))
	for i := range mixed {
		mixed[i] = groupHash[i] ^ genHash[i]
	}
	userHash := sha256Concat([]byte(username))
	clientProof = sha256Concat(mixed, userHash, salt, encClient, encServer, sessionKey)
	serverProof = sha256Concat(encClient, clientProof, sessionKey)
	return clientProof, serverProof, sessionKey, nil
}

func hmacSHA256Bytes(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	return m.Sum(nil)
}

func decryptGSASessionBlob(blob, sessionKey []byte) ([]byte, error) {
	if len(blob) == 0 || len(blob)%aes.BlockSize != 0 {
		return nil, errors.New("auth: invalid encrypted session blob length")
	}
	cipherKey := hmacSHA256Bytes(sessionKey, []byte("extra data key:"))
	iv := hmacSHA256Bytes(sessionKey, []byte("extra data iv:"))[:16]
	block, err := aes.NewCipher(cipherKey)
	if err != nil {
		return nil, err
	}
	padded := make([]byte, len(blob))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(padded, blob)
	pad := int(padded[len(padded)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(padded) {
		return nil, errors.New("auth: invalid session blob PKCS7 padding")
	}
	for _, b := range padded[len(padded)-pad:] {
		if int(b) != pad {
			return nil, errors.New("auth: invalid session blob PKCS7 padding")
		}
	}
	return padded[:len(padded)-pad], nil
}

func parseGSASessionPlist(clear []byte) (map[string]any, error) {
	trimmed := bytesTrimLeftSpace(clear)
	if bytes.HasPrefix(trimmed, []byte("<dict>")) {
		wrapped := make([]byte, 0, len(clear)+80)
		wrapped = append(wrapped, `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0">`...)
		wrapped = append(wrapped, clear...)
		wrapped = append(wrapped, `</plist>`...)
		return plist.UnmarshalXMLDict(wrapped)
	}
	return plist.UnmarshalXMLDict(clear)
}

// WindowsGrandSlamClient performs GrandSlam SRP-6a and 2FA authentication
// using a Windows platform=2 Anisette DeviceProfile.
type windowsGrandSlamClient struct {
	http         *http.Client
	profile      *DeviceProfile
	nowFn        func() time.Time
	mu           sync.RWMutex
	lookupFlight schedule.FlightGroup[struct{}, map[string]string]
	urls         map[string]string
}

// NewWindowsGrandSlamClient creates a WindowsGrandSlamClient bound to a 208B Windows profile.
func newWindowsGrandSlamClient(hc *http.Client, profile *DeviceProfile, urls map[string]string, nowFn func() time.Time) (*windowsGrandSlamClient, error) {
	if err := validateWindowsProfile(profile); err != nil {
		return nil, err
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &windowsGrandSlamClient{
		http:    hc,
		profile: profile,
		nowFn:   nowFn,
		urls:    cloneStringMap(urls),
	}, nil
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (c *windowsGrandSlamClient) urlFor(key string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.urls[key]
}

func (c *windowsGrandSlamClient) urlsSnapshot() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneStringMap(c.urls)
}

func (c *windowsGrandSlamClient) hasURLs() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.urls) > 0
}

// Headers returns fresh Windows GrandSlam authentication headers for the current clock instant.
func (c *windowsGrandSlamClient) Headers() (map[string]string, error) {
	now := c.nowFn().UTC()
	anisette, err := c.profile.anisetteHeaders(now.Unix())
	if err != nil {
		return nil, err
	}
	if anisette["X-Apple-Locale"] == "" {
		anisette["X-Apple-Locale"] = "en_US"
	}
	if anisette["X-Apple-I-TimeZone"] == "" {
		anisette["X-Apple-I-TimeZone"] = "UTC"
	}
	anisette["X-Apple-I-Client-Time"] = now.Format("2006-01-02T15:04:05Z")
	var missing []string
	for _, k := range anisetteKeys {
		if anisette[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("auth: missing fresh anisette headers: %s", strings.Join(missing, ", "))
	}
	anisette["Content-Type"] = "text/x-xml-plist"
	anisette["Accept"] = "*/*"
	if anisette["User-Agent"] == "" {
		anisette["User-Agent"] = clientEnvironmentFor("windows").UserAgent
	}
	return anisette, nil
}

// Lookup fetches and caches the GrandSlam URL bag dictionary, deduplicating
// concurrent lookups and returning an independent copy.
func (c *windowsGrandSlamClient) Lookup(ctx context.Context) (map[string]string, error) {
	urls, err := c.lookupFlight.Do(ctx, struct{}{}, func(shared context.Context) (map[string]string, error) {
		hdrs, err := c.Headers()
		if err != nil {
			return nil, err
		}
		fetchCtx, cancel := context.WithTimeout(shared, 30*time.Second)
		defer cancel()
		fetched, err := lookupGSAURLs(fetchCtx, c.http, hdrs)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := fetchCtx.Err(); err != nil {
			return nil, err
		}
		c.urls = cloneStringMap(fetched)
		return fetched, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneStringMap(urls), nil
}

func gsaClientData(headers map[string]string) map[string]any {
	data := map[string]any{
		"bootstrap": true,
		"icscrec":   true,
		"pbe":       false,
		"prkgen":    true,
		"svct":      "iCloud",
	}
	for _, k := range cpdKeys {
		data[k] = headers[k]
	}
	if serial := headers["X-Apple-I-SRL-NO"]; serial != "" {
		data["X-Apple-I-SRL-NO"] = serial
	}
	return data
}

func checkGSAStatus(resp map[string]any) error {
	st, ok := resp["Status"].(map[string]any)
	if !ok {
		return nil
	}
	ec := cleanCode(st["ec"])
	if ec != "" && ec != "0" {
		em := strings.TrimSpace(stringField(st, "em"))
		if em != "" {
			return fmt.Errorf("auth: GrandSlam authentication rejected (code %s: %s)", ec, em)
		}
		return fmt.Errorf("auth: GrandSlam authentication rejected (code %s)", ec)
	}
	return nil
}

func (c *windowsGrandSlamClient) postGSA(ctx context.Context, targetURL string, req map[string]any) (map[string]any, error) {
	hdrs, err := c.Headers()
	if err != nil {
		return nil, err
	}
	payload := make(map[string]any, len(req)+1)
	for k, v := range req {
		payload[k] = v
	}
	payload["cpd"] = gsaClientData(hdrs)
	body, err := plist.MarshalXML(map[string]any{
		"Header":  map[string]any{"Version": "1.0.1"},
		"Request": payload,
	})
	if err != nil {
		return nil, err
	}
	status, _, respBody, err := doHTTP(ctx, c.http, http.MethodPost, targetURL, hdrs, body)
	if err != nil {
		return nil, fmt.Errorf("auth: GrandSlam request: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: GrandSlam request failed (HTTP %d)", status)
	}
	doc, err := plist.UnmarshalXMLDict(respBody)
	if err != nil {
		return nil, fmt.Errorf("auth: decode GrandSlam response: %w", err)
	}
	parsed, ok := doc["Response"].(map[string]any)
	if !ok {
		return nil, errors.New("auth: GrandSlam response missing Response dictionary")
	}
	if err := checkGSAStatus(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func gsaIntField(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch x := m[key].(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

func trustedDeviceCodeAlreadySent(resp, session map[string]any) bool {
	status, _ := resp["Status"].(map[string]any)
	if stringField(status, "au") != "" {
		return false
	}
	sessStatus, _ := gsaIntField(session, "status-code")
	hsc, _ := gsaIntField(status, "hsc")
	return sessStatus == 409 || ((sessStatus == 0 || sessStatus == 200) && hsc == 409)
}

func gsaPETFromSession(session map[string]any) string {
	tokens, _ := session["t"].(map[string]any)
	petEntry, _ := tokens["com.apple.gs.idms.pet"].(map[string]any)
	return strings.TrimSpace(stringField(petEntry, "token"))
}

func gsaTwoFactorState(resp, session map[string]any) (string, error) {
	status, _ := resp["Status"].(map[string]any)
	mode := stringField(status, "au")
	if mode == "secondaryAuth" {
		return "sms", nil
	}
	sessStatus, _ := gsaIntField(session, "status-code")
	hsc, _ := gsaIntField(status, "hsc")
	if mode == "trustedDeviceSecondaryAuth" || sessStatus == 409 || ((sessStatus == 0 || sessStatus == 200) && hsc == 409) {
		return "two-factor", nil
	}
	if sessStatus != 0 && sessStatus != 200 {
		return "", fmt.Errorf("auth: GrandSlam session rejected (status %d)", sessStatus)
	}
	if gsaPETFromSession(session) == "" {
		return "", errors.New("auth: GrandSlam session did not return a usable PET token")
	}
	return "authenticated", nil
}

func gsaIdentityToken(session map[string]any) string {
	adsid := stringField(session, "adsid")
	tok := stringField(session, "GsIdmsToken")
	return base64.StdEncoding.EncodeToString([]byte(adsid + ":" + tok))
}

func trustedDeviceHeaders(base map[string]string, identityToken string) map[string]string {
	out := make(map[string]string, len(base)+4)
	hasXcodeVer := false
	for k, v := range base {
		out[k] = v
		if strings.EqualFold(k, "x-xcode-version") {
			hasXcodeVer = true
		}
	}
	out["X-Apple-Identity-Token"] = identityToken
	out["X-Apple-App-Info"] = xcodeAppInfo
	out["User-Agent"] = xcodeUserAgent
	if !hasXcodeVer {
		out["X-Xcode-Version"] = xcodeVersion
	}
	out["Accept"] = "text/x-xml-plist"
	return out
}

func cleanSixDigitCode(raw string) (string, error) {
	code := strings.Join(strings.Fields(raw), "")
	if len(code) != 6 {
		return "", errors.New("auth: the verification code must contain six digits")
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return "", errors.New("auth: the verification code must contain six digits")
		}
	}
	return code, nil
}

func (c *windowsGrandSlamClient) jsonHeaders(identityToken string) (map[string]string, error) {
	base, err := c.Headers()
	if err != nil {
		return nil, err
	}
	hdrs := trustedDeviceHeaders(base, identityToken)
	hdrs["Content-Type"] = "application/json"
	hdrs["Accept"] = "application/json"
	return hdrs, nil
}

func (c *windowsGrandSlamClient) trustedPhones(ctx context.Context, secondaryURL string, hdrs map[string]string, opts windowsVerificationOptions) (int, bool, []trustedPhoneNumber, error) {
	status, _, body, err := doHTTP(ctx, c.http, http.MethodGet, secondaryURL, hdrs, nil)
	if err != nil {
		return 0, false, nil, err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return 0, false, nil, fmt.Errorf("auth: cannot read SMS verification configuration (HTTP %d)", status)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0, false, nil, fmt.Errorf("auth: SMS verification configuration is not JSON: %w", err)
	}
	container, _ := doc["phoneNumberVerification"].(map[string]any)
	if container == nil {
		container = doc
	}
	rawPhones, _ := container["trustedPhoneNumbers"].([]any)
	if len(rawPhones) == 0 || len(rawPhones) > 32 {
		return 0, false, nil, errors.New("auth: no trusted SMS phone numbers are available")
	}
	choices := make([]trustedPhoneNumber, 0, len(rawPhones))
	for _, item := range rawPhones {
		pm, ok := item.(map[string]any)
		if !ok {
			return 0, false, nil, errors.New("auth: malformed trusted phone number")
		}
		id, ok := gsaIntField(pm, "id")
		if !ok || id <= 0 {
			return 0, false, nil, errors.New("auth: invalid trusted phone identifier")
		}
		choices = append(choices, trustedPhoneNumber{
			ID:     id,
			Number: stringField(pm, "numberWithDialCode"),
		})
	}
	var phoneID int
	if opts.SelectPhone != nil {
		phoneID, err = opts.SelectPhone(choices)
		if err != nil {
			return 0, false, nil, err
		}
	} else {
		if len(choices) != 1 {
			return 0, false, nil, errors.New("auth: several SMS numbers are available; choose one")
		}
		phoneID = choices[0].ID
	}
	matched := false
	for _, ch := range choices {
		if ch.ID == phoneID {
			matched = true
			break
		}
	}
	if !matched {
		return 0, false, nil, errors.New("auth: the chosen SMS number is not in the trusted list")
	}
	alreadySent := status == http.StatusCreated && phoneID == choices[0].ID
	return phoneID, alreadySent, choices, nil
}

func (c *windowsGrandSlamClient) triggerTrustedDevice(ctx context.Context, complete, session map[string]any, identityToken string) (bool, error) {
	if trustedDeviceCodeAlreadySent(complete, session) {
		return true, nil
	}
	target := c.urlFor("trustedDeviceSecondaryAuth")
	if target == "" {
		return false, errors.New("auth: URL bag has no trustedDeviceSecondaryAuth entry")
	}
	base, err := c.Headers()
	if err != nil {
		return false, err
	}
	status, _, _, err := doHTTP(ctx, c.http, http.MethodGet, target, trustedDeviceHeaders(base, identityToken), nil)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("auth: could not request trusted-device verification (HTTP %d)", status)
	}
	return false, nil
}

// SubmitTrustedDeviceCode submits a 6-digit trusted-device 2FA code to GrandSlam.
func (c *windowsGrandSlamClient) submitTrustedDeviceCode(ctx context.Context, session map[string]any, code string) error {
	target := c.urlFor("validateCode")
	if target == "" {
		return errors.New("auth: URL bag has no validateCode entry")
	}
	clean, err := cleanSixDigitCode(code)
	if err != nil {
		return err
	}
	base, err := c.Headers()
	if err != nil {
		return err
	}
	hdrs := trustedDeviceHeaders(base, gsaIdentityToken(session))
	hdrs["security-code"] = clean
	status, _, body, err := doHTTP(ctx, c.http, http.MethodGet, target, hdrs, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("auth: two-factor request failed (HTTP %d)", status)
	}
	reply, err := plist.UnmarshalXMLDict(body)
	if err != nil {
		return fmt.Errorf("auth: decode two-factor verification reply: %w", err)
	}
	st, ok := reply["Status"].(map[string]any)
	if !ok {
		st = reply
	}
	if cleanCode(st["ec"]) != "0" {
		return errors.New("auth: the verification code was not confirmed")
	}
	return nil
}

func (c *windowsGrandSlamClient) verifyTwoFactor(
	ctx context.Context,
	complete, session map[string]any,
	state string,
	twoFactorFn func() (string, error),
	opts windowsVerificationOptions,
	triggerPushWhenMissingCallback bool,
) error {
	method := opts.Method
	if method == "" {
		method = windowsVerifyAutomatic
	}
	token := gsaIdentityToken(session)
	useSMS := method == windowsVerifySMS || (method == windowsVerifyAutomatic && state == "sms")
	if state == "sms" && !useSMS {
		return errors.New("auth: the account requires SMS verification; choose the SMS method")
	}
	if useSMS {
		secURL := c.urlFor("secondaryAuth")
		if secURL == "" {
			return errors.New("auth: URL bag has no secondaryAuth entry")
		}
		phoneID := opts.PhoneNumberID
		alreadySent := false
		var choices []trustedPhoneNumber
		if phoneID <= 0 {
			hdrs, err := c.jsonHeaders(token)
			if err != nil {
				return err
			}
			phoneID, alreadySent, choices, err = c.trustedPhones(ctx, secURL, hdrs, opts)
			if err != nil {
				return err
			}
		}
		if twoFactorFn == nil {
			st, _ := complete["Status"].(map[string]any)
			return &windowsTwoFactorChallenge{
				Channel:       windowsVerifySMS,
				AlreadySent:   alreadySent,
				ADSID:         stringField(session, "adsid"),
				Status:        st,
				Session:       session,
				URLs:          c.urlsSnapshot(),
				TrustedPhones: choices,
			}
		}
		if !alreadySent {
			body, _ := json.Marshal(map[string]any{
				"phoneNumber": map[string]any{"id": phoneID},
				"mode":        "sms",
			})
			hdrs, err := c.jsonHeaders(token)
			if err != nil {
				return err
			}
			status, _, _, err := doHTTP(ctx, c.http, http.MethodPut, secURL+"/verify/phone", hdrs, body)
			if err != nil {
				return err
			}
			if status != http.StatusOK && status != http.StatusCreated {
				return fmt.Errorf("auth: cannot request SMS verification (HTTP %d)", status)
			}
		}
		rawCode, err := twoFactorFn()
		if err != nil {
			return err
		}
		code, err := cleanSixDigitCode(rawCode)
		if err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]any{
			"phoneNumber":  map[string]any{"id": phoneID},
			"mode":         "sms",
			"securityCode": map[string]any{"code": code},
		})
		hdrs, err := c.jsonHeaders(token)
		if err != nil {
			return err
		}
		status, respHdr, _, err := doHTTP(ctx, c.http, http.MethodPost, secURL+"/verify/phone/securitycode", hdrs, body)
		if err != nil {
			return err
		}
		if status != http.StatusOK || respHdr.Get("X-Apple-PE-Token") == "" {
			return fmt.Errorf("auth: the SMS code was not confirmed (HTTP %d)", status)
		}
		return nil
	}

	alreadySent := trustedDeviceCodeAlreadySent(complete, session)
	if twoFactorFn == nil {
		if triggerPushWhenMissingCallback && !alreadySent {
			if _, err := c.triggerTrustedDevice(ctx, complete, session, token); err != nil {
				return err
			}
			alreadySent = true
		}
		st, _ := complete["Status"].(map[string]any)
		return &windowsTwoFactorChallenge{
			Channel:     windowsVerifyTrustedDevice,
			AlreadySent: alreadySent,
			ADSID:       stringField(session, "adsid"),
			Status:      st,
			Session:     session,
			URLs:        c.urlsSnapshot(),
		}
	}
	if _, err := c.triggerTrustedDevice(ctx, complete, session, token); err != nil {
		return err
	}
	rawCode, err := twoFactorFn()
	if err != nil {
		return err
	}
	return c.submitTrustedDeviceCode(ctx, session, rawCode)
}

// Login executes GrandSlam SRP-6a authentication (with optional 2FA) and returns
// the decrypted session and PET token.
func (c *windowsGrandSlamClient) Login(
	ctx context.Context,
	email, password string,
	twoFactorFn func() (string, error),
	verification windowsVerificationOptions,
	triggerPushWhenMissingCallback bool,
) (*windowsGSALoginResult, error) {
	if email == "" || password == "" {
		return nil, errors.New("auth: account name and password are required")
	}
	if !c.hasURLs() {
		if _, err := c.Lookup(ctx); err != nil {
			return nil, err
		}
	}
	service := c.urlFor("gsService")
	if service == "" {
		return nil, errors.New("auth: URL bag has no gsService entry")
	}

	for attempt := 0; attempt < 2; attempt++ {
		srp, err := newSRPClient(nil)
		if err != nil {
			return nil, err
		}
		initial, err := c.postGSA(ctx, service, map[string]any{
			"A2k": srp.publicBytes(),
			"o":   "init",
			"ps":  []any{"s2k", "s2k_fo"},
			"u":   email,
		})
		if err != nil {
			return nil, err
		}
		iterations, ok := gsaIntField(initial, "i")
		if !ok || iterations <= 0 || iterations > 1_000_000 {
			return nil, errors.New("auth: missing or invalid SRP iteration count")
		}
		salt, err := extractBytesField(initial, "s")
		if err != nil {
			return nil, err
		}
		serverPub, err := extractBytesField(initial, "B")
		if err != nil {
			return nil, err
		}
		protocol, _ := initial["sp"].(string)
		challenge, _ := initial["c"].(string)
		if protocol == "" {
			return nil, errors.New("auth: missing SRP protocol name")
		}
		if challenge == "" {
			return nil, errors.New("auth: missing SRP challenge identifier")
		}
		m1, m2Expected, sessKey, err := srp.computeProof(serverPub, salt, iterations, email, password, protocol)
		if err != nil {
			return nil, err
		}
		complete, err := c.postGSA(ctx, service, map[string]any{
			"M1": m1,
			"c":  challenge,
			"o":  "complete",
			"u":  email,
		})
		if err != nil {
			return nil, err
		}
		m2Actual, err := extractBytesField(complete, "M2")
		if err != nil || subtle.ConstantTimeCompare(m2Actual, m2Expected) != 1 {
			return nil, errors.New("auth: server proof is invalid")
		}
		spd, err := extractBytesField(complete, "spd")
		if err != nil {
			return nil, err
		}
		clear, err := decryptGSASessionBlob(spd, sessKey)
		if err != nil {
			return nil, err
		}
		session, err := parseGSASessionPlist(clear)
		if err != nil {
			return nil, fmt.Errorf("auth: parse GrandSlam session plist: %w", err)
		}
		state, err := gsaTwoFactorState(complete, session)
		if err != nil {
			return nil, err
		}
		if state == "authenticated" {
			pet := gsaPETFromSession(session)
			adsid := stringField(session, "adsid")
			dsid := cleanCode(session["DsPrsId"])
			if dsid == "" {
				dsid = adsid
			}
			if pet == "" || adsid == "" || dsid == "" {
				return nil, errors.New("auth: session is missing PET token or account identifier")
			}
			return &windowsGSALoginResult{
				Session: session,
				ADSID:   adsid,
				DSID:    dsid,
				PET:     pet,
			}, nil
		}
		if attempt > 0 {
			return nil, errors.New("auth: the account requested verification again after two-factor")
		}
		if err := c.verifyTwoFactor(ctx, complete, session, state, twoFactorFn, verification, triggerPushWhenMissingCallback); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("auth: GrandSlam authentication did not complete")
}

func rewriteWindowsFastBag(bag map[string]any) map[string]any {
	out := make(map[string]any, len(bag))
	for k, v := range bag {
		out[k] = v
	}
	if sapURL, ok := out["sign-sap-setup"].(string); ok && strings.HasSuffix(sapURL, "/v1/signSapSetup") {
		out["sign-sap-setup"] = sapURL + "/legacy"
	}
	if authURL, ok := out["authenticateAccount"].(string); ok && strings.HasSuffix(authURL, "/auth/v1/native") {
		out["authenticateAccount"] = authURL + "/fast"
	}
	return out
}

// OpenWindowsSAPSession opens a desktop Windows SAP session (deviceType=1, application/x-plist).
func openWindowsSAPSession(ctx context.Context, hc *http.Client, bag map[string]any, userAgent, clientApplication string, extraHeaders map[string]string) (*SAPSession, error) {
	if strings.TrimSpace(userAgent) == "" {
		userAgent = windowsUserAgent
	}
	hdrs := map[string]string{"User-Agent": userAgent}
	if clientApplication != "" {
		hdrs["X-Apple-Client-Application"] = clientApplication
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	return openSAPSessionWithDeviceType(ctx, hc, bag, hdrs, windowsSAPPlatform, windowsSAPDeviceType)
}

// WindowsPETLoginOptions configures LoginWindowsStoreWithPET.
type windowsPETLoginOptions struct {
	StoreProfile      *DeviceProfile
	WindowsProfile    *DeviceProfile
	Email             string
	DSID              string
	PET               string
	SAP               *SAPSession
	Bag               map[string]any
	NowFn             func() time.Time
	GUID              string
	UserAgent         string
	BagURL            string
	TZOffset          string
	FastNative        *bool // nil defaults to true
	ClientApplication string
	ExtraPayload      map[string]any
	ExtraHeaders      map[string]string
}

// LoginWindowsStoreWithPET exchanges a GrandSlam PET for a Windows StoreSession
// carrying dual AMD + I-MD ADI headers.
func loginWindowsStoreWithPET(ctx context.Context, hc *http.Client, opts windowsPETLoginOptions) (*StoreClient, *StoreSession, error) {
	if opts.Email == "" || opts.DSID == "" || opts.PET == "" {
		return nil, nil, errors.New("auth: Windows store PET login requires email, dsid, and pet")
	}
	if opts.StoreProfile == nil || opts.StoreProfile.State.Profile != ProfileStore {
		return nil, nil, errors.New("auth: Windows store PET login requires a store device profile")
	}
	if err := validateWindowsProfile(opts.WindowsProfile); err != nil {
		return nil, nil, err
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = windowsUserAgent
	}
	bagURL := opts.BagURL
	if bagURL == "" {
		bagURL = windowsBagURL
	}
	tzOffset := opts.TZOffset
	if tzOffset == "" {
		tzOffset = windowsDefaultTZ
	}
	fastNative := true
	if opts.FastNative != nil {
		fastNative = *opts.FastNative
	}
	clientApp := opts.ClientApplication
	if clientApp == "" && fastNative {
		clientApp = windowsClientApplication
	}
	effectiveGUID := opts.GUID
	if effectiveGUID == "" {
		effectiveGUID = opts.WindowsProfile.GUID
	}
	if effectiveGUID == "" {
		var err error
		effectiveGUID, err = opts.StoreProfile.StoreID()
		if err != nil {
			return nil, nil, err
		}
	}

	client, err := newStoreClientWithOptions(hc, opts.StoreProfile, storeClientOptions{
		UserAgent: ua,
		BagURL:    bagURL,
		SAP:       opts.SAP,
		NowFn:     nowFn,
		Protocol:  "windows",
	})
	if err != nil {
		return nil, nil, err
	}

	var resolvedBag map[string]any
	if opts.Bag != nil {
		if ub, ok := opts.Bag["urlBag"].(map[string]any); ok {
			resolvedBag = ub
		} else {
			resolvedBag = opts.Bag
		}
		client.mu.Lock()
		client.bag = resolvedBag
		if sf := storefrontFromBag(resolvedBag); sf != "" {
			client.storefront = sf
		}
		client.mu.Unlock()
	} else {
		bagHdrs, err := buildWindowsStoreHeaders(opts.WindowsProfile, nowFn(), false, tzOffset, "")
		if err != nil {
			return nil, nil, err
		}
		resolvedBag, err = client.loadBagWithHeaders(ctx, bagHdrs)
		if err != nil {
			return nil, nil, err
		}
	}

	effectiveBag := resolvedBag
	if fastNative {
		effectiveBag = rewriteWindowsFastBag(resolvedBag)
	}
	authURL, _ := effectiveBag["authenticateAccount"].(string)
	if !strings.HasPrefix(authURL, "https://") {
		return nil, nil, errors.New("auth: Windows bag has no usable authenticateAccount URL")
	}

	client.mu.Lock()
	sap := client.sap
	client.mu.Unlock()
	if sap == nil {
		sapApp := ""
		if fastNative {
			sapApp = clientApp
		}
		sap, err = openWindowsSAPSession(ctx, hc, effectiveBag, ua, sapApp, nil)
		if err != nil {
			return nil, nil, err
		}
		client.SetSAP(sap)
	}

	var payload map[string]any
	if fastNative {
		payload = map[string]any{
			"appleId":                opts.Email,
			"createSession":          true,
			"credentialSource":       int64(5),
			"deviceOffersCheck":      "true",
			"guid":                   effectiveGUID,
			"isSilentAuthentication": false,
			"password":               opts.PET,
			"passwordSettings":       map[string]any{"free": "always", "paid": "always"},
			"rmp":                    "0",
		}
	} else {
		payload = map[string]any{
			"attempt":                "1",
			"createSession":          "true",
			"credentialSource":       int64(5),
			"guid":                   effectiveGUID,
			"isSilentAuthentication": false,
			"password":               opts.PET,
			"passwordSettings":       map[string]any{"free": "always", "paid": "always"},
			"rmp":                    "0",
			"appleId":                opts.Email,
			"why":                    "signIn",
		}
	}
	for k, v := range opts.ExtraPayload {
		payload[k] = v
	}
	body, err := plist.MarshalXML(payload)
	if err != nil {
		return nil, nil, err
	}

	jar := &CookieJar{}
	redirects := 0
	for {
		hdrs, err := client.BaseHeaders()
		if err != nil {
			return nil, nil, err
		}
		if fastNative {
			delete(hdrs, "X-Apple-Store-Front")
			fullAnisette, err := opts.WindowsProfile.anisetteHeaders(nowFn().Unix())
			if err != nil {
				return nil, nil, err
			}
			for _, k := range windowsFastAnisetteKeys {
				if v := fullAnisette[k]; v != "" {
					hdrs[k] = v
				}
			}
			if tzOffset != "" {
				hdrs["X-Apple-Tz"] = tzOffset
			}
			if clientApp != "" {
				hdrs["X-Apple-Client-Application"] = clientApp
			}
		} else {
			winHdrs, err := buildWindowsStoreHeaders(opts.WindowsProfile, nowFn(), true, tzOffset, "")
			if err != nil {
				return nil, nil, err
			}
			for k, v := range winHdrs {
				hdrs[k] = v
			}
		}
		hdrs["X-DSID"] = opts.DSID
		hdrs["Accept"] = "*/*"
		for k, v := range opts.ExtraHeaders {
			hdrs[k] = v
		}
		if ch := jar.HeaderFor(authURL); ch != "" {
			hdrs["Cookie"] = ch
		}
		sig, err := sap.Base64Sign(body)
		if err != nil {
			return nil, nil, err
		}
		hdrs["X-Apple-ActionSignature"] = sig

		status, respHdr, respBody, err := doHTTP(ctx, client.noRedirect, http.MethodPost, authURL, hdrs, body)
		if err != nil {
			return nil, nil, fmt.Errorf("auth: Windows store PET login request: %w", err)
		}
		client.SyncClockFromResponse(authURL, respHdr)
		jar.UpdateFromHeaders(authURL, respHdr)

		if status == http.StatusFound || status == http.StatusTemporaryRedirect {
			loc := respHdr.Get("Location")
			redirects++
			if loc == "" || redirects > 3 {
				return nil, nil, errors.New("auth: invalid Windows store authentication redirect")
			}
			if strings.HasPrefix(loc, "/") {
				u, _ := url.Parse(authURL)
				loc = u.Scheme + "://" + u.Host + loc
			}
			authURL = loc
			continue
		}
		if status != http.StatusOK {
			return nil, nil, fmt.Errorf("auth: Windows store authentication HTTP %d", status)
		}
		res, err := decodePlistOrJSON(respBody)
		if err != nil {
			return nil, nil, fmt.Errorf("auth: decode Windows store login reply: %w", err)
		}
		rawStatus := res["status"]
		_, isBoolStatus := rawStatus.(bool)
		statusOK := !isBoolStatus && cleanCode(rawStatus) == "0"
		action, _ := res["action"].(map[string]any)
		mAllowed, _ := res["m-allowed"].(bool)
		nativeOK := mAllowed && (stringField(action, "kind") == "SetUserAndReset" || len(action) == 0)
		resDSID := stringField(res, "dsPersonId")
		pwTok := stringField(res, "passwordToken")
		if (statusOK || nativeOK) && resDSID == opts.DSID && pwTok != "" {
			jar.MergeBodyCookies(authURL, res["cookies"])
			sf := firstNonEmpty(
				respHdr.Get("X-Set-Apple-Store-Front"),
				respHdr.Get("X-Apple-Store-Front"),
				client.storefront,
			)
			return client, &StoreSession{
				GUID:          effectiveGUID,
				UserAgent:     client.userAgent,
				MachineID:     client.profile.MachineIDHeader(),
				Storefront:    sf,
				DSID:          resDSID,
				PasswordToken: pwTok,
				Cookies:       jar,
				Account:       res,
			}, nil
		}
		return nil, nil, errors.New(formatStoreRejection(res, "auth: Windows store authentication rejected"))
	}
}

// EstablishWindowsSessionOptions configures EstablishWindowsSession.
type establishWindowsSessionOptions struct {
	StoreProfile                   *DeviceProfile
	WindowsProfile                 *DeviceProfile // provisioned automatically when nil
	Email                          string
	Password                       string
	TwoFactorFn                    func() (string, error)
	Verification                   windowsVerificationOptions
	NowFn                          func() time.Time
	GUID                           string
	UserAgent                      string
	BagURL                         string
	TZOffset                       string
	TriggerPushWhenMissingCallback *bool
}

// EstablishWindowsSession provisions a Windows ADI profile (if nil), runs
// GrandSlam SRP-6a authentication, and exchanges the PET for a Windows StoreSession.
func establishWindowsSession(ctx context.Context, hc *http.Client, opts establishWindowsSessionOptions) (*windowsSessionBundle, error) {
	if opts.StoreProfile == nil || opts.StoreProfile.State.Profile != ProfileStore {
		return nil, errors.New("auth: EstablishWindowsSession requires a store device profile")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	var sharedURLs map[string]string
	winProf := opts.WindowsProfile
	if winProf == nil {
		var err error
		sharedURLs, err = lookupGSAURLs(ctx, hc, nil)
		if err != nil {
			return nil, err
		}
		winProf, err = provisionWindowsDevice(ctx, hc, windowsProvisionOptions{
			Now:       nowFn(),
			StartURL:  sharedURLs["midStartProvisioning"],
			FinishURL: sharedURLs["midFinishProvisioning"],
		})
		if err != nil {
			return nil, err
		}
	} else if err := validateWindowsProfile(winProf); err != nil {
		return nil, err
	}
	gsaClient, err := newWindowsGrandSlamClient(hc, winProf, sharedURLs, nowFn)
	if err != nil {
		return nil, err
	}
	triggerPush := true
	if opts.TriggerPushWhenMissingCallback != nil {
		triggerPush = *opts.TriggerPushWhenMissingCallback
	}
	gsaRes, err := gsaClient.Login(ctx, opts.Email, opts.Password, opts.TwoFactorFn, opts.Verification, triggerPush)
	if err != nil {
		return nil, err
	}
	storeClient, storeSess, err := loginWindowsStoreWithPET(ctx, hc, windowsPETLoginOptions{
		StoreProfile:   opts.StoreProfile,
		WindowsProfile: winProf,
		Email:          opts.Email,
		DSID:           gsaRes.DSID,
		PET:            gsaRes.PET,
		NowFn:          nowFn,
		GUID:           opts.GUID,
		UserAgent:      opts.UserAgent,
		BagURL:         opts.BagURL,
		TZOffset:       opts.TZOffset,
	})
	if err != nil {
		return nil, err
	}
	return &windowsSessionBundle{
		WindowsProfile: winProf,
		StoreProfile:   opts.StoreProfile,
		StoreClient:    storeClient,
		StoreSession:   storeSess,
		GSA:            gsaRes,
	}, nil
}

// RequestWindowsStore sends an authenticated Windows Store/Play request carrying
// dual AMD (Store) and I-MD (Windows GrandSlam) headers.
func requestWindowsStore(
	ctx context.Context,
	storeClient *StoreClient,
	session *StoreSession,
	windowsProfile *DeviceProfile,
	method, rawURL string,
	body []byte,
	extraHeaders map[string]string,
	sign bool,
	tzOffset, acceptLanguage string,
	now time.Time,
) (int, http.Header, []byte, error) {
	if tzOffset == "" {
		tzOffset = windowsDefaultTZ
	}
	if acceptLanguage == "" {
		acceptLanguage = "zh-cn"
	}
	merged, err := buildWindowsStoreHeaders(windowsProfile, now, false, tzOffset, acceptLanguage)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range extraHeaders {
		merged[k] = v
	}
	return storeClient.RequestWithOptions(ctx, session, method, rawURL, merged, body, RequestOptions{NoSign: !sign})
}

// BuildWindowsDispatchBody constructs an AMPLibraryAgent XML plist payload for subPlaybackDispatch.
func buildWindowsDispatchBody(guid, adamID, action, sbsyncB64 string, kbsync []byte, spc string) ([]byte, error) {
	rawID := strings.TrimSpace(adamID)
	if rawID == "" {
		return nil, errors.New("auth: adamID must be non-empty")
	}
	doc := map[string]any{
		"guid": guid,
	}
	if n, err := strconv.ParseInt(rawID, 10, 64); err == nil {
		doc["salableAdamId"] = n
	} else {
		doc["salableAdamId"] = rawID
	}
	if a := strings.TrimSpace(action); a != "" {
		doc["action"] = a
	}
	if sbsyncB64 != "" {
		doc["sbsync"] = sbsyncB64
	}
	if len(kbsync) > 0 {
		doc["kbsync"] = kbsync
	}
	if spc != "" {
		doc["spc"] = spc
	}
	return plist.MarshalXML(doc)
}

// WindowsPlaybackLease is the lease state parsed from a Windows lease-start
// subPlaybackDispatch response.
type windowsPlaybackLease struct {
	GUID                 string
	Active               bool
	StartedAt            time.Time
	RenewedAt            time.Time
	DurationSeconds      int
	ExpiresAt            time.Time
	OfflineSlotAvailable *bool
	RenewCount           int
	SubKeyBag            []byte
	LastDocument         map[string]any
}

// WindowsPlaybackContext holds the resolved Windows playback pre-context
// (HLS playlist URL, key server/cert URLs, playlist hints, and raw dispatch docs).
type windowsPlaybackContext struct {
	GUID              string
	AdamID            string
	Lease             *windowsPlaybackLease
	HLSPlaylistURL    string
	KeyServerURL      string
	KeyCertURL        string
	PlaylistText      string
	HLSFormat         string
	KeyURIs           []string
	PlaybackSessionID string
	LeaseDocument     map[string]any
	DispatchDocument  map[string]any
}

// WindowsPlaybackOptions customizes EstablishWindowsPlaybackContext.
type windowsPlaybackOptions struct {
	GUID                 string
	SPC                  string
	LeaseFormat          string // defaults to "json"
	DispatchURL          string
	TZOffset             string
	AcceptLanguage       string
	CUID                 string
	Now                  time.Time
	NoSign               bool
	SkipFetchPlaylist    bool
	DisableTrackFallback bool
}

func decodeWindowsPlaybackResponse(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var doc map[string]any
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return nil, err
		}
		if doc == nil {
			return nil, errors.New("auth: subPlaybackDispatch returned a null document")
		}
		return doc, nil
	}
	return decodePlistOrJSON(raw)
}

// EstablishWindowsPlaybackContext establishes a Windows playback pre-context:
// lease-start subPlaybackDispatch (with optional track-dispatch fallback) -> HLS
// playlist and key hints.
func establishWindowsPlaybackContext(
	ctx context.Context,
	storeClient *StoreClient,
	session *StoreSession,
	windowsProfile, storeProfile *DeviceProfile,
	adamID string,
	opts windowsPlaybackOptions,
) (*windowsPlaybackContext, error) {
	if storeProfile == nil || storeProfile.State.Profile != ProfileStore {
		return nil, errors.New("auth: Windows playback context requires a store device profile")
	}
	if err := validateWindowsProfile(windowsProfile); err != nil {
		return nil, err
	}
	if session == nil {
		return nil, errors.New("auth: Windows playback context requires a store session")
	}
	effectiveGUID := firstNonEmpty(opts.GUID, storeProfile.GUID, session.GUID)
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	leaseFormat := strings.TrimSpace(opts.LeaseFormat)
	if leaseFormat == "" {
		leaseFormat = "json"
	}
	doc, err := requestWindowsSubPlaybackDispatch(ctx, storeClient, session, windowsProfile, storeProfile,
		adamID, "lease-start", fairplay.SyncTypeLease, effectiveGUID, opts.SPC, leaseFormat,
		!opts.NoSign, opts.DispatchURL, opts.TZOffset, opts.AcceptLanguage, opts.CUID, now)
	if err != nil {
		return nil, err
	}
	out := &windowsPlaybackContext{
		GUID:          effectiveGUID,
		AdamID:        strings.TrimSpace(adamID),
		LeaseDocument: doc,
	}
	var durationSeconds int
	switch v := doc["leaseDurationInSeconds"].(type) {
	case float64:
		durationSeconds = int(v)
	case int:
		durationSeconds = v
	case int64:
		durationSeconds = int(v)
	}
	if durationSeconds > 0 {
		lease := &windowsPlaybackLease{
			GUID:            effectiveGUID,
			Active:          true,
			StartedAt:       now,
			RenewedAt:       now,
			DurationSeconds: durationSeconds,
			ExpiresAt:       now.Add(time.Duration(durationSeconds) * time.Second),
			LastDocument:    doc,
		}
		if off, ok := doc["offlineSlotAvailable"].(bool); ok {
			v := off
			lease.OfflineSlotAvailable = &v
		}
		lease.SubKeyBag = fairplay.DispatchSubKeyBag(doc)
		out.Lease = lease
	}
	playlistURL, urlErr := fairplay.DispatchPlaylistURL(doc)
	activeDoc := doc
	if (urlErr != nil || playlistURL == "") && !opts.DisableTrackFallback {
		dsid, derr := strconv.ParseUint(strings.TrimSpace(session.DSID), 10, 64)
		if derr != nil {
			return nil, fmt.Errorf("auth: invalid session dsid %q: %w", session.DSID, derr)
		}
		mid18, merr := fairplay.MachineID18FromGUID(effectiveGUID)
		if merr != nil {
			return nil, merr
		}
		pkt, perr := fairplay.GenerateSBSync(dsid, fairplay.SyncTypeTrack, storeProfile.State.ProfileData, mid18, nil)
		if perr != nil {
			return nil, perr
		}
		body, berr := fairplay.BuildDispatchBody(effectiveGUID, adamID, pkt, nil)
		if berr != nil {
			return nil, berr
		}
		trackHdrs := map[string]string{
			"Content-Type":  "application/x-apple-plist",
			"Cache-Control": "no-cache",
			"Accept":        "*/*",
		}
		if opts.CUID != "" {
			trackHdrs["X-Apple-Cuid"] = opts.CUID
		}
		dispatchURL := opts.DispatchURL
		if dispatchURL == "" {
			dispatchURL = defaultPlayDispatchURL
		}
		status, respHdr, respBody, rerr := requestWindowsStore(ctx, storeClient, session, windowsProfile, http.MethodPost, dispatchURL, body, trackHdrs, !opts.NoSign, opts.TZOffset, opts.AcceptLanguage, now)
		if rerr != nil {
			return nil, rerr
		}
		if status != http.StatusOK {
			return nil, windowsHTTPStatusError("Windows subPlaybackDispatch track fallback", status, respHdr, respBody)
		}
		trackDoc, derr := decodeWindowsPlaybackResponse(respBody)
		if derr != nil {
			return nil, derr
		}
		if cerr := classifyWindowsDispatchDoc("Windows subPlaybackDispatch track fallback", status, trackDoc); cerr != nil {
			return nil, cerr
		}
		activeDoc = trackDoc
		trackURL, terr := fairplay.DispatchPlaylistURL(trackDoc)
		if terr != nil {
			return nil, fmt.Errorf("auth: Windows subPlaybackDispatch track fallback: %s", fairplay.FormatDispatchFailure(trackDoc, terr.Error()))
		}
		playlistURL = trackURL
	}
	out.DispatchDocument = activeDoc
	out.HLSPlaylistURL = playlistURL
	if list, ok := activeDoc["songList"].([]any); ok && len(list) > 0 {
		if song0, ok := list[0].(map[string]any); ok {
			out.KeyServerURL = firstNonEmpty(stringField(song0, "hls-key-server-url"), stringField(song0, "mp-hls-key-server-url"))
			out.KeyCertURL = firstNonEmpty(stringField(song0, "hls-key-cert-url"), stringField(song0, "mp-hls-key-cert-url"))
		}
	}
	if !opts.SkipFetchPlaylist && playlistURL != "" {
		text, sid, ferr := fetchWindowsHLSPlaylist(ctx, storeClient, session, playlistURL, "")
		if ferr != nil {
			return nil, ferr
		}
		out.PlaylistText = text
		out.PlaybackSessionID = sid
		out.HLSFormat, out.KeyURIs = parseWindowsPlaylistHints(text)
	}
	return out, nil
}

// FetchWindowsHLSPlaylist fetches an HLS master playlist URL with AMPLibraryAgent
// headers and session cookies.
func fetchWindowsHLSPlaylist(ctx context.Context, storeClient *StoreClient, session *StoreSession, playlistURL, playbackSessionID string) (string, string, error) {
	sid := strings.TrimSpace(playbackSessionID)
	if sid == "" {
		var err error
		sid, err = randomUUIDv4Upper()
		if err != nil {
			return "", "", err
		}
	}
	ua := session.UserAgent
	if ua == "" {
		ua = windowsUserAgent
	}
	hdrs := map[string]string{
		"User-Agent":            ua,
		"X-Dsid":                session.DSID,
		"X-Playback-Session-Id": sid,
		"Accept":                "*/*",
		"Cache-Control":         "no-cache",
	}
	if session.Cookies != nil {
		if ch := session.Cookies.HeaderFor(playlistURL); ch != "" {
			hdrs["Cookie"] = ch
		}
	}
	status, respHdr, body, err := doHTTP(ctx, storeClient.http, http.MethodGet, playlistURL, hdrs, nil)
	if err != nil {
		return "", "", err
	}
	if session.Cookies != nil {
		session.Cookies.UpdateFromHeaders(playlistURL, respHdr)
	}
	if status != http.StatusOK {
		return "", "", windowsHTTPStatusError("Windows HLS playlist", status, respHdr, body)
	}
	return string(body), sid, nil
}

// ParseWindowsPlaylistHints extracts the com.apple.hls.format value and unique
// skd:// key URIs from an HLS master playlist text.
func parseWindowsPlaylistHints(text string) (hlsFormat string, keyURIs []string) {
	seen := make(map[string]struct{})
	for _, line := range strings.Split(text, "\n") {
		if hlsFormat == "" && strings.Contains(line, "com.apple.hls.format") {
			if m := hlsFormatValueRe.FindStringSubmatch(line); len(m) == 2 {
				hlsFormat = m[1]
			}
		}
		for _, uri := range hlsKeyURIRe.FindAllString(line, -1) {
			if _, ok := seen[uri]; !ok {
				seen[uri] = struct{}{}
				keyURIs = append(keyURIs, uri)
			}
		}
	}
	return hlsFormat, keyURIs
}

// RequestWindowsSubPlaybackDispatch sends a Windows-header subPlaybackDispatch
// request (plist or JSON) using a freshly generated 708-byte sbsync packet.
func requestWindowsSubPlaybackDispatch(
	ctx context.Context,
	storeClient *StoreClient,
	session *StoreSession,
	windowsProfile, storeProfile *DeviceProfile,
	adamID, action string,
	syncType uint32,
	guid, spc, payloadFormat string,
	sign bool,
	dispatchURL, tzOffset, acceptLanguage, cuid string,
	now time.Time,
) (map[string]any, error) {
	if storeProfile == nil || storeProfile.State.Profile != ProfileStore {
		return nil, errors.New("auth: Windows dispatch requires a store device profile")
	}
	if err := validateWindowsProfile(windowsProfile); err != nil {
		return nil, err
	}
	if syncType == 0 {
		if action != "" {
			syncType = fairplay.SyncTypeLease
		} else {
			syncType = fairplay.SyncTypeTrack
		}
	}
	effectiveGUID := firstNonEmpty(guid, storeProfile.GUID, session.GUID)
	dsid, err := strconv.ParseUint(strings.TrimSpace(session.DSID), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("auth: invalid session dsid %q: %w", session.DSID, err)
	}
	mid18, err := fairplay.MachineID18FromGUID(effectiveGUID)
	if err != nil {
		return nil, err
	}
	pkt, err := fairplay.GenerateSBSync(dsid, syncType, storeProfile.State.ProfileData, mid18, nil)
	if err != nil {
		return nil, err
	}
	sbsyncB64 := base64.StdEncoding.EncodeToString(pkt)

	var body []byte
	var contentType string
	if strings.EqualFold(payloadFormat, "json") {
		act := action
		if act == "" {
			act = "lease-start"
		}
		payload := map[string]any{
			"guid":   effectiveGUID,
			"action": act,
			"sbsync": sbsyncB64,
		}
		if trimmed := strings.TrimSpace(adamID); trimmed != "" {
			if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				payload["salableAdamId"] = n
			} else {
				payload["salableAdamId"] = trimmed
			}
		}
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		contentType = "application/json"
	} else {
		body, err = buildWindowsDispatchBody(effectiveGUID, adamID, action, sbsyncB64, nil, spc)
		if err != nil {
			return nil, err
		}
		contentType = "application/x-apple-plist"
	}
	extra := map[string]string{
		"Content-Type":  contentType,
		"Cache-Control": "no-cache",
		"Accept":        "*/*",
	}
	if cuid != "" {
		extra["X-Apple-Cuid"] = cuid
	}
	if dispatchURL == "" {
		dispatchURL = defaultPlayDispatchURL
	}
	status, respHdr, respBody, err := requestWindowsStore(ctx, storeClient, session, windowsProfile, http.MethodPost, dispatchURL, body, extra, sign, tzOffset, acceptLanguage, now)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, windowsHTTPStatusError("Windows subPlaybackDispatch", status, respHdr, respBody)
	}
	doc, err := decodePlistOrJSON(respBody)
	if err != nil {
		return nil, err
	}
	if cerr := classifyWindowsDispatchDoc("Windows subPlaybackDispatch", status, doc); cerr != nil {
		return nil, cerr
	}
	return doc, nil
}

func classifyWindowsDispatchDoc(op string, status int, doc map[string]any) error {
	if doc == nil {
		return nil
	}
	if sf := ClassifySessionFailure(status, doc); sf != nil {
		return fmt.Errorf("%w: %s %s", ErrSessionExpired, op, fairplay.FormatDispatchFailure(doc, sf.Reason))
	}
	if IsDeviceLimitDoc(doc) {
		return fmt.Errorf("auth: %s device limit reached: %s", op, fairplay.FormatDispatchFailure(doc, "3058"))
	}
	if fairplay.DiagnoseDispatchDocument(doc) != nil {
		if urlStr, err := fairplay.DispatchPlaylistURL(doc); err != nil || urlStr == "" {
			return fmt.Errorf("auth: %s rejected: %s", op, fairplay.FormatDispatchFailure(doc, "rejected"))
		}
	}
	return nil
}

type windowsStatusError struct {
	op         string
	status     int
	retryAfter time.Duration
	sessionErr error
}

func windowsHTTPStatusError(op string, status int, hdr http.Header, body []byte) error {
	var doc map[string]any
	if len(body) > 0 {
		doc, _ = decodeWindowsPlaybackResponse(body)
	}
	e := &windowsStatusError{op: op, status: status}
	if status == http.StatusTooManyRequests || (hdr != nil && hdr.Get("Retry-After") != "") {
		e.retryAfter = ampapi.DefaultRetryDelay(hdr)
	}
	if sf := ClassifySessionFailure(status, doc); sf != nil {
		e.sessionErr = fmt.Errorf("%w: %s %s", ErrSessionExpired, op, sf.Reason)
	}
	return e
}

func (e *windowsStatusError) Error() string {
	if e.sessionErr != nil {
		return e.sessionErr.Error()
	}
	return fmt.Sprintf("auth: %s HTTP %d", e.op, e.status)
}

func (e *windowsStatusError) Unwrap() []error {
	var errs []error
	if e.sessionErr != nil {
		errs = append(errs, e.sessionErr)
	}
	errs = append(errs, ampapi.RequestError{StatusCode: e.status, RetryAfter: e.retryAfter})
	return errs
}

// RequestWindowsFPSLicense sends a FairPlay /fps license request over a Windows
// Store session carrying dual AMD + I-MD headers.
func requestWindowsFPSLicense(
	ctx context.Context,
	storeClient *StoreClient,
	session *StoreSession,
	windowsProfile *DeviceProfile,
	spcBytes []byte,
	keyURI, adamID, guid string,
	offline any,
	fpsURL, tzOffset, acceptLanguage, cuid string,
	sign bool,
	now time.Time,
) (int, map[string]any, http.Header, error) {
	if offline == nil {
		offline = "true"
	}
	if guid == "" {
		guid = session.GUID
	}
	if fpsURL == "" {
		fpsURL = defaultPlayFPSURL
	}
	body, err := json.Marshal(map[string]any{
		"guid":    guid,
		"offline": offline,
		"adamId":  adamID,
		"spc":     base64.StdEncoding.EncodeToString(spcBytes),
		"keyUri":  keyURI,
	})
	if err != nil {
		return 0, nil, nil, err
	}
	extra := map[string]string{
		"Content-Type":  "application/json; charset=utf-8",
		"Cache-Control": "no-cache",
	}
	if cuid != "" {
		extra["X-Apple-Cuid"] = cuid
	}
	status, hdr, respBody, err := requestWindowsStore(ctx, storeClient, session, windowsProfile, http.MethodPost, fpsURL, body, extra, sign, tzOffset, acceptLanguage, now)
	if err != nil {
		return 0, nil, nil, err
	}
	var reply map[string]any
	if err := json.Unmarshal(respBody, &reply); err != nil || reply == nil {
		reply = map[string]any{"raw_len": len(respBody)}
	}
	return status, reply, hdr, nil
}
