package account

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

const (
	GSALookupURL      = "https://gsa.apple.com/grandslam/GsService2/lookup"
	StoreBagURL       = "https://init.itunes.apple.com/bag.xml?ix=6"
	DefaultAgent      = "Music/6.0 Android/14 model/Pixel 8 build/1447 (dt:66)"
	DefaultStorefront = "143441-1,29"
	androidControlUA  = "AppleMusic/6.0"
	controlAgent      = "akd/1.0"
	macClientInfo     = "<MacBookPro18,3> <macOS;13.1;22C65> <com.apple.AuthKit/1 (com.apple.akd/1.0)>"
)

// ClientEnvironment holds the matched (UserAgent, ClientInfo, AppName) tuple
// for a given Apple platform name.
type clientEnvironment struct {
	UserAgent  string
	ClientInfo string
	AppName    string
}

// ClientEnvironmentFor returns the GrandSlam client environment matched to platformName.
func clientEnvironmentFor(platformName string) clientEnvironment {
	switch strings.ToLower(strings.TrimSpace(platformName)) {
	case "iphone":
		return clientEnvironment{
			UserAgent:  "akd/1.0",
			ClientInfo: "<iPhone15,2> <iPhone OS;17.4;21E219> <com.apple.AuthKit/1 (com.apple.akd/1.0)>",
			AppName:    "akd",
		}
	case "windows":
		return clientEnvironment{
			UserAgent:  "iCloud/7.4",
			ClientInfo: "<PC> <Windows;6.2(0,0);9200> <com.apple.AuthKitWin/1 (com.apple.iCloud/1)>",
			AppName:    "Setup",
		}
	case "android":
		return clientEnvironment{
			UserAgent:  "AppleMusic/4.9.6",
			ClientInfo: "<Pixel 8> <Android;14;UQ1A.240205.004> <com.apple.AuthKit/1 (com.apple.android.music/4.9.6)>",
			AppName:    "Music",
		}
	default:
		return clientEnvironment{
			UserAgent:  controlAgent,
			ClientInfo: macClientInfo,
			AppName:    "akd",
		}
	}
}

// ClientEnvironment returns the platform-matched GrandSlam client environment for p.
func (p *DeviceProfile) clientEnvironment() clientEnvironment {
	return clientEnvironmentFor(p.PlatformName)
}

// DeviceProfile represents a provisioned Apple device profile (Hiro device.json compatible).
type DeviceProfile struct {
	AndroidID           string
	GUID                string
	State               StateBody
	Storefront          string
	storefrontDefaulted bool
	StoreGUID           string
	DeviceID            string
	LocalUserHash       string
	RoutingInfo         string
	PlatformName        string
	Agent               string
}

// UserAgent returns this profile's User-Agent, deriving a deterministic
// per-device Android User-Agent when Agent is unset (Hiro 17d59d3).
func (p *DeviceProfile) UserAgent() string {
	if p == nil {
		return DefaultAgent
	}
	platform := strings.TrimSpace(p.PlatformName)
	isAndroid := platform == "" || strings.EqualFold(platform, "store") || strings.EqualFold(platform, "android")
	if strings.TrimSpace(p.Agent) != "" {
		if isAndroid {
			return fairplay.NormalizeAndroidUserAgent(p.Agent)
		}
		return p.Agent
	}
	if isAndroid {
		return fairplay.AndroidUserAgent(p.AndroidID)
	}
	return p.clientEnvironment().UserAgent
}

type deviceProfileJSON struct {
	AndroidID     string        `json:"android_id"`
	DeviceID      string        `json:"device_id"`
	StoreGUID     string        `json:"store_guid"`
	GUID          string        `json:"guid"`
	Storefront    string        `json:"storefront"`
	LocalUserHash string        `json:"local_user_hash"`
	RoutingInfo   string        `json:"routing_info"`
	PlatformName  string        `json:"platform_name"`
	UserAgent     string        `json:"user_agent"`
	State         stateBodyJSON `json:"state"`
}

// StoreID returns the 12-char uppercase hex Android store GUID.
func (p *DeviceProfile) StoreID() (string, error) {
	val := p.StoreGUID
	if val == "" && len(p.GUID) == 12 {
		val = p.GUID
	}
	if len(val) == 12 {
		return strings.ToUpper(val), nil
	}
	if p.AndroidID == "" {
		return "", errors.New("auth: store requests need a 12-character store GUID")
	}
	return fairplay.StoreGUIDFromAndroidID(p.AndroidID), nil
}

// StoreDeviceID returns the 36-char UUID-shaped device identifier.
func (p *DeviceProfile) StoreDeviceID() (string, error) {
	if len(p.DeviceID) == 36 {
		return p.DeviceID, nil
	}
	if p.AndroidID == "" {
		return "", errors.New("auth: store requests need a 36-character device id")
	}
	return fairplay.DeviceIDFromAndroidID(p.AndroidID), nil
}

// DeviceKey extracts the 16-byte AES device key from a Store or GrandSlam DeviceProfile.
func (p *DeviceProfile) DeviceKey() ([]byte, error) {
	if p.State.Profile == ProfileStore {
		dec, err := decodeStoreSecondary(p.State.Secondary)
		if err != nil {
			return nil, err
		}
		return decodeStoreDeviceKey(dec)
	}
	switch len(p.State.Secondary) {
	case 384:
		return decodeAndroidDeviceKey(p.State.Secondary)
	case 400:
		return decodeMacDeviceKey(p.State.Secondary)
	case 208:
		return decodeWindowsDeviceKey(p.State.Secondary)
	default:
		return nil, fmt.Errorf("auth: device key decoding is not implemented for a %d-byte GSA profile", len(p.State.Secondary))
	}
}

// MachineIDHeader returns the base64-encoded 60-byte profile_data (X-Apple-AMD-M / X-Apple-I-MD-M).
func (p *DeviceProfile) MachineIDHeader() string {
	return machineIDHeader(p.State.ProfileData)
}

// OTPHeader computes the X-Apple-AMD (Store) or X-Apple-I-MD (GrandSlam) header at unixSeconds.
func (p *DeviceProfile) OTPHeader(unixSeconds int64) (string, error) {
	seed, err := p.State.Seed()
	if err != nil {
		return "", err
	}
	cnt, err := timeCounter(unixSeconds)
	if err != nil {
		return "", err
	}
	dk, err := p.DeviceKey()
	if err != nil {
		return "", err
	}
	if p.State.Profile == ProfileStore {
		payload, err := generateStoreOTP(seed, cnt, dk)
		if err != nil {
			return "", err
		}
		return encodeOTPHeader(payload, false, 1), nil
	}
	switch len(p.State.Secondary) {
	case 400:
		payload, err := generateMacOTP(seed, cnt, dk)
		if err != nil {
			return "", err
		}
		return encodeOTPHeader(payload, true, 1), nil
	case 208:
		payload, err := generateWindowsOTP(seed, cnt, dk)
		if err != nil {
			return "", err
		}
		return encodeOTPHeader(payload, true, byte(platformWindows)), nil
	default:
		payload, err := generateAndroidOTP(seed, cnt, dk)
		if err != nil {
			return "", err
		}
		grandslam := p.State.Profile != ProfileStore
		var platform byte = 1
		if len(p.State.Secondary) == 384 {
			platform = byte(platformAndroid)
		}
		return encodeOTPHeader(payload, grandslam, platform), nil
	}
}

// AnisetteHeaders builds the GrandSlam anisette header bundle (X-Apple-I-MD*) for a GrandSlam DeviceProfile.
func (p *DeviceProfile) anisetteHeaders(unixSeconds int64) (map[string]string, error) {
	if p.State.Profile != profileGrandSlam {
		return nil, errors.New("auth: AnisetteHeaders requires a GrandSlam ADI profile")
	}
	otp, err := p.OTPHeader(unixSeconds)
	if err != nil {
		return nil, err
	}
	env := p.clientEnvironment()
	headers := map[string]string{
		"X-Apple-I-MD":            otp,
		"X-Apple-I-MD-M":          p.MachineIDHeader(),
		"X-Apple-I-Client-Time":   time.Unix(unixSeconds, 0).UTC().Format("2006-01-02T15:04:05Z"),
		"X-Apple-I-TimeZone":      "UTC",
		"X-Apple-Locale":          "en_US",
		"X-MMe-Client-Info":       env.ClientInfo,
		"X-Apple-Client-App-Name": env.AppName,
		"User-Agent":              env.UserAgent,
	}
	if p.RoutingInfo != "" {
		headers["X-Apple-I-MD-RINFO"] = p.RoutingInfo
	}
	if p.DeviceID != "" {
		headers["X-Mme-Device-Id"] = p.DeviceID
	}
	if p.LocalUserHash != "" {
		headers["X-Apple-I-MD-LU"] = p.LocalUserHash
	}
	return headers, nil
}

// MarshalJSON encodes DeviceProfile in Hiro device.json format.
func (p DeviceProfile) MarshalJSON() ([]byte, error) {
	j := deviceProfileJSON{
		AndroidID:     p.AndroidID,
		DeviceID:      p.DeviceID,
		StoreGUID:     p.StoreGUID,
		GUID:          p.GUID,
		Storefront:    p.Storefront,
		LocalUserHash: p.LocalUserHash,
		RoutingInfo:   p.RoutingInfo,
		PlatformName:  p.PlatformName,
		UserAgent:     p.Agent,
		State:         p.State.ToJSON(),
	}
	if p.storefrontDefaulted && p.Storefront == DefaultStorefront {
		j.Storefront = ""
	}
	return json.MarshalIndent(j, "", "  ")
}

// UnmarshalDeviceProfile parses a Hiro-compatible device.json payload.
func UnmarshalDeviceProfile(raw []byte) (*DeviceProfile, error) {
	var j deviceProfileJSON
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, err
	}
	st, err := stateBodyFromJSON(j.State)
	if err != nil {
		return nil, err
	}
	sf := strings.TrimSpace(j.Storefront)
	if sf == "" {
		sf = DefaultStorefront
	}
	pn := strings.TrimSpace(j.PlatformName)
	if pn == "" {
		pn = "store"
	}
	return &DeviceProfile{
		AndroidID:           j.AndroidID,
		GUID:                j.GUID,
		State:               st,
		Storefront:          sf,
		storefrontDefaulted: strings.TrimSpace(j.Storefront) == "",
		StoreGUID:           j.StoreGUID,
		DeviceID:            j.DeviceID,
		LocalUserHash:       j.LocalUserHash,
		RoutingInfo:         j.RoutingInfo,
		PlatformName:        pn,
		Agent:               j.UserAgent,
	}, nil
}

// LoadProfile reads a Hiro-compatible device.json file from disk.
func LoadProfile(path string) (*DeviceProfile, error) {
	return LoadProfileWithCodec(path, nil)
}

// SaveProfile atomically writes a Hiro-compatible device.json file to disk.
func SaveProfile(path string, p *DeviceProfile) error {
	return SaveProfileWithCodec(path, p, nil)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func decodePlistOrJSON(body []byte) (map[string]any, error) {
	trimmed := bytesTrimLeftSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("auth: empty response body")
	}
	if trimmed[0] == '{' {
		var m map[string]any
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, err
		}
		return m, nil
	}
	return plist.UnmarshalXMLDict(trimmed)
}

func bytesTrimLeftSpace(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return b[i:]
}

func extractBytesField(doc map[string]any, key string) ([]byte, error) {
	val, ok := doc[key]
	if !ok {
		return nil, fmt.Errorf("auth: missing binary field %q", key)
	}
	switch v := val.(type) {
	case []byte:
		return v, nil
	case string:
		s := strings.TrimSpace(v)
		if rem := len(s) % 4; rem != 0 {
			s += strings.Repeat("=", 4-rem)
		}
		return base64.StdEncoding.DecodeString(s)
	default:
		return nil, fmt.Errorf("auth: field %q has unexpected type %T", key, val)
	}
}

func isTransientTransportEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// nonReplayableEmptyBody marks an empty GET request as non-replayable to
// net/http.Transport (Request.isReplayable requires Body == nil, NoBody, or
// GetBody != nil). On HTTP/1.1, transferWriter.probeRequestBody reads (0, EOF)
// immediately and omits both Content-Length and Transfer-Encoding so wire
// headers stay identical to a nil-body GET, while preventing Transport from
// silently replaying a stale X-Apple-ActionSignature SAP nonce on reused
// keep-alive EOF before outer doSessionHTTP can mint a fresh signature.
type nonReplayableEmptyBody struct{}

func (nonReplayableEmptyBody) Read([]byte) (int, error) { return 0, io.EOF }
func (nonReplayableEmptyBody) Close() error             { return nil }

func doHTTPOnce(ctx context.Context, hc *http.Client, method, rawURL string, headers map[string]string, body []byte) (int, http.Header, []byte, int32, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, 0, err
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	var wireAttempts atomic.Int32
	reqCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			wireAttempts.Add(1)
		},
	})
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, rawURL, r)
	if err != nil {
		return 0, nil, nil, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if len(body) == 0 && strings.EqualFold(method, http.MethodGet) && req.Header.Get("X-Apple-ActionSignature") != "" {
		req.Body = nonReplayableEmptyBody{}
		req.GetBody = nil
		req.ContentLength = 0
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, nil, wireAttempts.Load(), err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, resp.Header, data, wireAttempts.Load(), err
}

func doHTTP(ctx context.Context, hc *http.Client, method, rawURL string, headers map[string]string, body []byte) (int, http.Header, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	maxAttempts := 1
	if strings.EqualFold(method, http.MethodGet) && len(body) == 0 {
		maxAttempts = 2
	}
	var (
		status       int
		respHdr      http.Header
		data         []byte
		wireAttempts int32
		err          error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		status, respHdr, data, wireAttempts, err = doHTTPOnce(ctx, hc, method, rawURL, headers, body)
		if err != nil && attempt+1 < maxAttempts && wireAttempts < 2 && ctx.Err() == nil && isTransientTransportEOF(err) {
			hc.CloseIdleConnections()
			if ctx.Err() != nil {
				break
			}
			continue
		}
		break
	}
	return status, respHdr, data, err
}

// ProvisionStoreOptions configures explicit GSA/GSD Store device provisioning.
type ProvisionStoreOptions struct {
	Storefront   string
	StartURL     string
	StartHeaders map[string]string
	Now          time.Time
}

// ProvisionChallengeOptions configures login-triggered AMD-Action::SP provisioning.
type ProvisionChallengeOptions struct {
	Storefront string
	FinishURL  string
	UserAgent  string
	Locale     string
	Now        time.Time
}

// ProvisionStore performs explicit Apple Store ADI provisioning (Bag -> GSA/GSD
// StartProvisioning -> amd-finish-provisioning) and returns a ready-to-use Store
// DeviceProfile aligned with Hiro's per-device Android headers (37e8a30).
func ProvisionStore(ctx context.Context, hc *http.Client, id fairplay.DeviceIdentity, storefront string) (*DeviceProfile, error) {
	return ProvisionStoreWithOptions(ctx, hc, id, ProvisionStoreOptions{Storefront: storefront})
}

// ProvisionStoreWithOptions performs explicit Apple Store ADI provisioning with
// optional StartURL and StartHeaders overrides (aligned with Hiro provision_store).
func ProvisionStoreWithOptions(ctx context.Context, hc *http.Client, id fairplay.DeviceIdentity, opts ProvisionStoreOptions) (*DeviceProfile, error) {
	storefront := opts.Storefront
	if storefront == "" {
		storefront = DefaultStorefront
	}
	hwHash, storeGUID, deviceID, err := resolveStoreProvisionIdentity(id)
	if err != nil {
		return nil, err
	}
	fixedNow := !opts.Now.IsZero()
	var clockOffset time.Duration
	currentNow := func() time.Time {
		if fixedNow {
			return opts.Now.UTC()
		}
		return time.Now().UTC().Add(clockOffset)
	}

	storeAgent := fairplay.AndroidUserAgent(id.AndroidID)
	locale, tzName := StorefrontRegion(storefront)
	luSum := sha256.Sum256([]byte(deviceID))
	localUserHash := hex.EncodeToString(luSum[:])

	adiHeaders := map[string]string{
		"User-Agent":      storeAgent,
		"Content-Type":    "application/x-apple-plist",
		"Accept-Language": strings.ReplaceAll(locale, "_", "-"),
	}
	controlHeaders := map[string]string{
		"User-Agent":              androidControlUA,
		"Content-Type":            "application/x-www-form-urlencoded",
		"X-Mme-Device-Id":         deviceID,
		"X-Apple-I-MD-LU":         localUserHash,
		"X-Apple-Client-App-Name": "Music",
		"X-Apple-I-Client-Time":   currentNow().Format("2006-01-02T15:04:05Z"),
		"X-Apple-I-TimeZone":      tzName,
		"X-Apple-Locale":          locale,
		"X-MMe-Client-Info":       fairplay.AndroidClientInfo(id.AndroidID),
	}

	status, bagHdr, body, err := doHTTP(ctx, hc, http.MethodGet, StoreBagURL, adiHeaders, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: bag request: %w", err)
	}
	if !fixedNow && updateClockOffsetFromResponse(StoreBagURL, bagHdr, &clockOffset) {
		controlHeaders["X-Apple-I-Client-Time"] = currentNow().Format("2006-01-02T15:04:05Z")
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: bag request failed (HTTP %d)", status)
	}
	bag, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode bag: %w", err)
	}
	if ub, ok := bag["urlBag"].(map[string]any); ok {
		bag = ub
	}
	finishURL, _ := bag["amd-finish-provisioning"].(string)
	if finishURL == "" {
		return nil, errors.New("auth: bag missing amd-finish-provisioning")
	}
	if err := validateAppleHTTPSURL(finishURL, "amd-finish-provisioning"); err != nil {
		return nil, err
	}

	gsaHC, cleanupGSA := httpClientForGSA(hc)
	defer cleanupGSA()

	startURL := strings.TrimSpace(opts.StartURL)
	if startURL == "" {
		var lookupHdr http.Header
		status, lookupHdr, body, err = doHTTP(ctx, gsaHC, http.MethodGet, GSALookupURL, controlHeaders, nil)
		if err != nil {
			return nil, fmt.Errorf("auth: GSA lookup: %w", annotateGSATLSError(err))
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("auth: GSA lookup failed (HTTP %d)", status)
		}
		if !fixedNow && updateClockOffsetFromResponse(GSALookupURL, lookupHdr, &clockOffset) {
			controlHeaders["X-Apple-I-Client-Time"] = currentNow().Format("2006-01-02T15:04:05Z")
		}
		lookup, err := decodePlistOrJSON(body)
		if err != nil {
			return nil, fmt.Errorf("auth: decode GSA lookup: %w", err)
		}
		urls, _ := lookup["urls"].(map[string]any)
		startURL, _ = urls["midStartProvisioning"].(string)
		if startURL == "" {
			return nil, errors.New("auth: GSA lookup missing midStartProvisioning")
		}
	}
	parsedStartURL, err := url.Parse(startURL)
	if err != nil || !strings.EqualFold(parsedStartURL.Scheme, "https") || !isAppleHost(parsedStartURL.Hostname()) {
		return nil, fmt.Errorf("auth: unexpected midStartProvisioning URL %q", startURL)
	}

	for k, v := range opts.StartHeaders {
		for existing := range controlHeaders {
			if strings.EqualFold(existing, k) {
				delete(controlHeaders, existing)
			}
		}
		controlHeaders[k] = v
	}
	effectiveLU := localUserHash
	for k, v := range controlHeaders {
		if strings.EqualFold(k, "x-apple-i-md-lu") {
			effectiveLU = v
			break
		}
	}

	emptyReq, err := plist.MarshalXML(map[string]any{
		"Header":  map[string]any{},
		"Request": map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	startHC := hc
	useGSARoots := IsAppleGSAHost(parsedStartURL.Hostname())
	if useGSARoots {
		startHC = gsaHC
	}
	var startHdr http.Header
	status, startHdr, body, err = doHTTP(ctx, startHC, http.MethodPost, startURL, controlHeaders, emptyReq)
	if err != nil {
		if useGSARoots {
			err = annotateGSATLSError(err)
		}
		return nil, fmt.Errorf("auth: start provisioning: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: start provisioning failed (HTTP %d)", status)
	}
	if !fixedNow {
		updateClockOffsetFromResponse(startURL, startHdr, &clockOffset)
	}
	startDoc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode start provisioning: %w", err)
	}
	started, _ := startDoc["Response"].(map[string]any)
	if started == nil {
		return nil, errors.New("auth: start provisioning missing Response")
	}
	if st, ok := started["Status"].(map[string]any); ok {
		if ec, ok := st["ec"].(int64); ok && ec != 0 {
			return nil, fmt.Errorf("auth: start provisioning rejected (ec=%d)", ec)
		}
	}
	spim, err := extractBytesField(started, "spim")
	if err != nil {
		return nil, err
	}

	sess, err := startStoreProvisioningSession(spim, hwHash, currentNow())
	if err != nil {
		return nil, err
	}
	return finishStoreSession(ctx, hc, sess, finishURL, adiHeaders, storeGUID, id, storefront, deviceID, effectiveLU, storeAgent)
}

// ProvisionStoreFromChallenge provisions a Store DeviceProfile directly from an
// AMD-Action::SP challenge (`X-Apple-AMD-Data` SPIM) received during native
// Android Store login, using Android ADI headers only (aligned with Hiro 9bc4b00).
func ProvisionStoreFromChallenge(ctx context.Context, hc *http.Client, id fairplay.DeviceIdentity, spim []byte, opts ProvisionChallengeOptions) (*DeviceProfile, error) {
	if len(spim) == 0 {
		return nil, errors.New("auth: empty SPIM challenge")
	}
	storefront := opts.Storefront
	if storefront == "" {
		storefront = DefaultStorefront
	}
	hwHash, storeGUID, deviceID, err := resolveStoreProvisionIdentity(id)
	if err != nil {
		return nil, err
	}
	fixedNow := !opts.Now.IsZero()
	var clockOffset time.Duration
	currentNow := func() time.Time {
		if fixedNow {
			return opts.Now.UTC()
		}
		return time.Now().UTC().Add(clockOffset)
	}

	agent := strings.TrimSpace(opts.UserAgent)
	if agent == "" {
		if id.AndroidID != "" {
			agent = fairplay.AndroidUserAgent(id.AndroidID)
		} else {
			agent = DefaultAgent
		}
	}
	lang := strings.TrimSpace(opts.Locale)
	if lang == "" {
		loc, _ := StorefrontRegion(storefront)
		lang = strings.ReplaceAll(loc, "_", "-")
	} else {
		lang = strings.ReplaceAll(lang, "_", "-")
	}
	adiHeaders := map[string]string{
		"User-Agent":      agent,
		"Content-Type":    "application/x-apple-plist",
		"Accept-Language": lang,
	}

	finishURL := strings.TrimSpace(opts.FinishURL)
	if finishURL == "" {
		status, bagHdr, body, err := doHTTP(ctx, hc, http.MethodGet, StoreBagURL, adiHeaders, nil)
		if err != nil {
			return nil, fmt.Errorf("auth: bag request: %w", err)
		}
		if !fixedNow {
			updateClockOffsetFromResponse(StoreBagURL, bagHdr, &clockOffset)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("auth: bag request failed (HTTP %d)", status)
		}
		bag, err := decodePlistOrJSON(body)
		if err != nil {
			return nil, fmt.Errorf("auth: decode bag: %w", err)
		}
		if ub, ok := bag["urlBag"].(map[string]any); ok {
			bag = ub
		}
		finishURL, _ = bag["amd-finish-provisioning"].(string)
	}
	if finishURL == "" {
		return nil, errors.New("auth: store provisioning endpoint is missing")
	}
	if err := validateAppleHTTPSURL(finishURL, "amd-finish-provisioning"); err != nil {
		return nil, err
	}

	sess, err := startStoreProvisioningSession(spim, hwHash, currentNow())
	if err != nil {
		return nil, err
	}
	return finishStoreSession(ctx, hc, sess, finishURL, adiHeaders, storeGUID, id, storefront, deviceID, "", agent)
}

func updateClockOffsetFromResponse(rawURL string, hdr http.Header, offset *time.Duration) bool {
	if hdr == nil || !IsClockAuthoritativeResponse(rawURL, hdr) {
		return false
	}
	rawDate := strings.TrimSpace(hdr.Get("Date"))
	if rawDate == "" {
		return false
	}
	serverTime, err := http.ParseTime(rawDate)
	if err != nil {
		return false
	}
	*offset = serverTime.UTC().Sub(time.Now().UTC())
	return true
}

func validateAppleHTTPSURL(rawURL, label string) error {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || !isAppleHost(u.Hostname()) {
		return fmt.Errorf("auth: unexpected %s URL %q", label, rawURL)
	}
	return nil
}

func resolveStoreProvisionIdentity(id fairplay.DeviceIdentity) (hwHash []byte, storeGUID, deviceID string, err error) {
	if id.AndroidID != "" {
		hwHash, err = id.HardwareHash()
		if err != nil {
			return nil, "", "", err
		}
		storeGUID = fairplay.StoreGUIDFromAndroidID(id.AndroidID)
		deviceID = id.DeviceID
		if deviceID == "" {
			deviceID = fairplay.DeviceIDFromAndroidID(id.AndroidID)
		}
		return hwHash, storeGUID, deviceID, nil
	}
	seed := firstNonEmpty(id.DeviceID, id.GUID)
	if seed == "" {
		return nil, "", "", errors.New("auth: store provisioning needs a device id or android id")
	}
	hwSum := sha1.Sum([]byte("hiro:hardware:v1:" + seed))
	hwHash = hwSum[:]
	if len(id.GUID) == 12 {
		storeGUID = strings.ToUpper(id.GUID)
	} else {
		sgSum := sha1.Sum([]byte("hiro:store-guid:v1:" + seed))
		storeGUID = strings.ToUpper(hex.EncodeToString(sgSum[:])[:12])
	}
	deviceID = id.DeviceID
	if deviceID == "" {
		return nil, "", "", errors.New("auth: store provisioning needs a device id or android id")
	}
	return hwHash, storeGUID, deviceID, nil
}

func startStoreProvisioningSession(spim, hwHash []byte, now time.Time) (*storeProvisioningSession, error) {
	var selRand [64]byte
	var sessRand [32]byte
	var n1, n2 [20]byte
	var pad [12]byte
	var nonce [16]byte
	for _, b := range [][]byte{selRand[:], sessRand[:], n1[:], n2[:], pad[:], nonce[:]} {
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
	}
	return newStoreProvisioningSession(spim, selRand[:], hwHash, bodyEntropy{
		SessionRandom: sessRand[:],
		FirstNonce:    n1[:],
		SecondNonce:   n2[:],
		Padding:       pad[:],
	}, nonce[:], uint32(now.Unix()))
}

func finishStoreSession(
	ctx context.Context,
	hc *http.Client,
	sess *storeProvisioningSession,
	finishURL string,
	adiHeaders map[string]string,
	storeGUID string,
	id fairplay.DeviceIdentity,
	storefront string,
	deviceID string,
	localUserHash string,
	agent string,
) (*DeviceProfile, error) {
	finishReq, err := plist.MarshalXML(map[string]any{
		"clientData": base64.StdEncoding.EncodeToString(sess.Request()),
		"guid":       storeGUID,
	})
	if err != nil {
		return nil, err
	}
	status, _, body, err := doHTTP(ctx, hc, http.MethodPost, finishURL, adiHeaders, finishReq)
	if err != nil {
		return nil, fmt.Errorf("auth: finish provisioning: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: finish provisioning failed (HTTP %d)", status)
	}
	finished, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode finish provisioning: %w", err)
	}
	trustKey, err := extractBytesField(finished, "transportKey")
	if err != nil {
		return nil, err
	}
	settingInfo, err := extractBytesField(finished, "settingInfo")
	if err != nil {
		return nil, err
	}
	state, err := sess.Finish(settingInfo, trustKey)
	if err != nil {
		return nil, err
	}
	return &DeviceProfile{
		AndroidID:     id.AndroidID,
		GUID:          id.GUID,
		State:         state,
		Storefront:    storefront,
		StoreGUID:     storeGUID,
		DeviceID:      deviceID,
		LocalUserHash: localUserHash,
		PlatformName:  "store",
		Agent:         agent,
	}, nil
}

// WindowsProvisionOptions customizes ProvisionWindowsDevice. All fields are optional.
type windowsProvisionOptions struct {
	DeviceID      string
	LocalUserHash string
	Hardware      []byte
	MachineGUID   string
	Storefront    string
	Now           time.Time
	StartURL      string
	FinishURL     string
	StartHeaders  map[string]string
}

func randomUUIDv4Upper() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])), nil
}

// ProvisionWindowsDevice provisions a fresh Windows GrandSlam ADI device profile
// (platform=2, 208-byte secondary).
func provisionWindowsDevice(ctx context.Context, hc *http.Client, opts windowsProvisionOptions) (*DeviceProfile, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	storefront := opts.Storefront
	if storefront == "" {
		storefront = DefaultStorefront
	}
	deviceID := strings.ToUpper(strings.TrimSpace(opts.DeviceID))
	if deviceID == "" {
		var err error
		deviceID, err = randomUUIDv4Upper()
		if err != nil {
			return nil, err
		}
	}
	luHash := strings.ToUpper(strings.TrimSpace(opts.LocalUserHash))
	if luHash == "" {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, err
		}
		luHash = strings.ToUpper(hex.EncodeToString(raw[:]))
	}
	hw := opts.Hardware
	if len(hw) == 0 {
		sum := sha1.Sum([]byte("hiro:win-hardware:v1:" + deviceID))
		hw = sum[:]
	}
	if len(hw) != 20 {
		return nil, fmt.Errorf("auth: windows hardware hash must be 20 bytes, got %d", len(hw))
	}
	machineGUID := strings.TrimSpace(opts.MachineGUID)
	if machineGUID == "" {
		var err error
		machineGUID, err = windowsMachineGUID(hw)
		if err != nil {
			return nil, err
		}
	}

	env := clientEnvironmentFor("windows")
	control := map[string]string{
		"User-Agent":              env.UserAgent,
		"Content-Type":            "application/x-www-form-urlencoded",
		"X-Mme-Device-Id":         deviceID,
		"X-Apple-I-MD-LU":         luHash,
		"X-MMe-Client-Info":       env.ClientInfo,
		"X-Apple-Client-App-Name": env.AppName,
		"X-Apple-I-Client-Time":   now.Format("2006-01-02T15:04:05Z"),
		"X-Apple-I-TimeZone":      "UTC",
		"X-Apple-Locale":          "en_US",
	}
	for k, v := range opts.StartHeaders {
		control[k] = v
	}

	startURL := strings.TrimSpace(opts.StartURL)
	finishURL := strings.TrimSpace(opts.FinishURL)
	if startURL == "" || finishURL == "" {
		status, _, body, err := doHTTP(ctx, hc, http.MethodGet, GSALookupURL, control, nil)
		if err != nil {
			return nil, fmt.Errorf("auth: windows GSA lookup: %w", err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("auth: windows GSA lookup failed (HTTP %d)", status)
		}
		lookup, err := decodePlistOrJSON(body)
		if err != nil {
			return nil, fmt.Errorf("auth: decode windows GSA lookup: %w", err)
		}
		urls, _ := lookup["urls"].(map[string]any)
		if startURL == "" {
			startURL, _ = urls["midStartProvisioning"].(string)
		}
		if finishURL == "" {
			finishURL, _ = urls["midFinishProvisioning"].(string)
		}
	}
	if startURL == "" || finishURL == "" {
		return nil, errors.New("auth: windows provisioning endpoints are missing")
	}

	emptyReq, err := plist.MarshalXML(map[string]any{
		"Header":  map[string]any{},
		"Request": map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	status, _, body, err := doHTTP(ctx, hc, http.MethodPost, startURL, control, emptyReq)
	if err != nil {
		return nil, fmt.Errorf("auth: windows start provisioning: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: windows start provisioning failed (HTTP %d)", status)
	}
	startDoc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode windows start provisioning: %w", err)
	}
	started, _ := startDoc["Response"].(map[string]any)
	if started == nil {
		return nil, errors.New("auth: windows start provisioning missing Response")
	}
	if st, ok := started["Status"].(map[string]any); ok {
		if ec := cleanCode(st["ec"]); ec != "" && ec != "0" {
			return nil, fmt.Errorf("auth: windows start provisioning rejected (ec=%s)", ec)
		}
	}
	spim, err := extractBytesField(started, "spim")
	if err != nil {
		return nil, err
	}

	var selRand [64]byte
	var sessRand [32]byte
	var n1, n2 [20]byte
	var pad [12]byte
	var nonce [16]byte
	for _, b := range [][]byte{selRand[:], sessRand[:], n1[:], n2[:], pad[:], nonce[:]} {
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
	}
	sess, err := newGrandSlamProvisioningSession(spim, selRand[:], hw, bodyEntropy{
		SessionRandom: sessRand[:],
		FirstNonce:    n1[:],
		SecondNonce:   n2[:],
		Padding:       pad[:],
	}, nonce[:], uint32(now.Unix()), platformWindows)
	if err != nil {
		return nil, err
	}

	finishReq, err := plist.MarshalXML(map[string]any{
		"Header": map[string]any{},
		"Request": map[string]any{
			"cpim": base64.StdEncoding.EncodeToString(sess.Request()),
		},
	})
	if err != nil {
		return nil, err
	}
	status, _, body, err = doHTTP(ctx, hc, http.MethodPost, finishURL, control, finishReq)
	if err != nil {
		return nil, fmt.Errorf("auth: windows finish provisioning: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: windows finish provisioning failed (HTTP %d)", status)
	}
	finishDoc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode windows finish provisioning: %w", err)
	}
	finished, _ := finishDoc["Response"].(map[string]any)
	if finished == nil {
		return nil, errors.New("auth: windows finish provisioning missing Response")
	}
	if st, ok := finished["Status"].(map[string]any); ok {
		if ec := cleanCode(st["ec"]); ec != "" && ec != "0" {
			return nil, fmt.Errorf("auth: windows finish provisioning rejected (ec=%s)", ec)
		}
	}
	trustKey, err := extractBytesField(finished, "tk")
	if err != nil {
		return nil, err
	}
	ptm, err := extractBytesField(finished, "ptm")
	if err != nil {
		return nil, err
	}
	if len(trustKey) != 16 {
		return nil, errors.New("auth: trust key must be 16 bytes")
	}
	routingInfo := strings.TrimSpace(stringField(finished, "X-Apple-I-MD-RINFO"))
	if routingInfo == "" {
		return nil, errors.New("auth: windows finish provisioning missing X-Apple-I-MD-RINFO")
	}
	state, err := sess.Finish(ptm, trustKey)
	if err != nil {
		return nil, err
	}
	return &DeviceProfile{
		AndroidID:     "",
		GUID:          machineGUID,
		State:         state,
		Storefront:    storefront,
		StoreGUID:     "",
		DeviceID:      deviceID,
		LocalUserHash: luHash,
		RoutingInfo:   routingInfo,
		PlatformName:  "windows",
	}, nil
}
