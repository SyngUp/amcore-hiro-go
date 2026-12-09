package account

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

const (
	GSALookupURL      = "https://gsa.apple.com/grandslam/GsService2/lookup"
	StoreBagURL       = "https://init.itunes.apple.com/bag.xml?ix=6"
	DefaultAgent      = "Music/6.0 Android/14 model/Pixel 8 build/1447 (dt:66)"
	DefaultStorefront = "143441-1,29"
	controlAgent      = "akd/1.0"
	macClientInfo     = "<MacBookPro18,3> <macOS;13.1;22C65> <com.apple.AuthKit/1 (com.apple.akd/1.0)>"
)

// DeviceProfile represents a provisioned Apple device profile (Hiro device.json compatible).
type DeviceProfile struct {
	AndroidID     string
	GUID          string
	State         StateBody
	Storefront    string
	StoreGUID     string
	DeviceID      string
	LocalUserHash string
	RoutingInfo   string
	PlatformName  string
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

// DeviceKey extracts the 16-byte AES device key from a Store DeviceProfile.
func (p *DeviceProfile) DeviceKey() ([]byte, error) {
	if p.State.Profile != ProfileStore {
		return nil, fmt.Errorf("auth: unsupported ADI profile 0x%x (store profile required)", p.State.Profile)
	}
	dec, err := decodeStoreSecondary(p.State.Secondary)
	if err != nil {
		return nil, err
	}
	return decodeStoreDeviceKey(dec)
}

// MachineIDHeader returns the base64-encoded 60-byte profile_data (X-Apple-AMD-M).
func (p *DeviceProfile) MachineIDHeader() string {
	return machineIDHeader(p.State.ProfileData)
}

// OTPHeader computes the X-Apple-AMD header at unixSeconds for a Store DeviceProfile.
func (p *DeviceProfile) OTPHeader(unixSeconds int64) (string, error) {
	if p.State.Profile != ProfileStore {
		return "", fmt.Errorf("auth: unsupported ADI profile 0x%x (store profile required)", p.State.Profile)
	}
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
	payload, err := generateStoreOTP(seed, cnt, dk)
	if err != nil {
		return "", err
	}
	return storeOTPHeader(payload), nil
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
		State:         p.State.ToJSON(),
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
	sf := j.Storefront
	if sf == "" {
		sf = DefaultStorefront
	}
	pn := j.PlatformName
	if pn == "" {
		pn = "store"
	}
	return &DeviceProfile{
		AndroidID:     j.AndroidID,
		GUID:          j.GUID,
		State:         st,
		Storefront:    sf,
		StoreGUID:     j.StoreGUID,
		DeviceID:      j.DeviceID,
		LocalUserHash: j.LocalUserHash,
		RoutingInfo:   j.RoutingInfo,
		PlatformName:  pn,
	}, nil
}

// LoadProfile reads a Hiro-compatible device.json file from disk.
func LoadProfile(path string) (*DeviceProfile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return UnmarshalDeviceProfile(raw)
}

// SaveProfile atomically writes a Hiro-compatible device.json file to disk.
func SaveProfile(path string, p *DeviceProfile) error {
	raw, err := p.MarshalJSON()
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw, 0o600)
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
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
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

func doHTTP(ctx context.Context, hc *http.Client, method, rawURL string, headers map[string]string, body []byte) (int, http.Header, []byte, error) {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	var r io.Reader
	if len(body) > 0 {
		r = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, r)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, resp.Header, data, err
}

// ProvisionStore performs live Apple Store ADI provisioning (StartProvisioning ->
// EndProvisioning) and returns a ready-to-use Store DeviceProfile.
func ProvisionStore(ctx context.Context, hc *http.Client, id fairplay.DeviceIdentity, storefront string) (*DeviceProfile, error) {
	if storefront == "" {
		storefront = DefaultStorefront
	}
	hwHash, err := id.HardwareHash()
	if err != nil {
		return nil, err
	}
	storeGUID := fairplay.StoreGUIDFromAndroidID(id.AndroidID)
	deviceID := id.DeviceID
	if deviceID == "" {
		deviceID = fairplay.DeviceIDFromAndroidID(id.AndroidID)
	}
	now := time.Now().UTC()

	adiHeaders := map[string]string{
		"User-Agent":      DefaultAgent,
		"Content-Type":    "application/x-apple-plist",
		"Accept-Language": "en-US",
	}
	controlHeaders := map[string]string{
		"User-Agent":              controlAgent,
		"Content-Type":            "application/x-www-form-urlencoded",
		"X-Mme-Device-Id":         deviceID,
		"X-Apple-I-MD-LU":         base64.StdEncoding.EncodeToString([]byte(deviceID)),
		"X-Apple-Client-App-Name": "akd",
		"X-Apple-I-Client-Time":   now.Format("2006-01-02T15:04:05Z"),
		"X-Apple-I-TimeZone":      "UTC",
		"X-Apple-Locale":          "en_US",
		"X-MMe-Client-Info":       macClientInfo,
	}

	status, _, body, err := doHTTP(ctx, hc, http.MethodGet, StoreBagURL, adiHeaders, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: bag request: %w", err)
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

	gsaHC, cleanupGSA := httpClientForGSA(hc)
	defer cleanupGSA()

	status, _, body, err = doHTTP(ctx, gsaHC, http.MethodGet, GSALookupURL, controlHeaders, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: GSA lookup: %w", annotateGSATLSError(err))
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: GSA lookup failed (HTTP %d)", status)
	}
	lookup, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode GSA lookup: %w", err)
	}
	urls, _ := lookup["urls"].(map[string]any)
	startURL, _ := urls["midStartProvisioning"].(string)
	if startURL == "" {
		return nil, errors.New("auth: GSA lookup missing midStartProvisioning")
	}
	parsedStartURL, err := url.Parse(startURL)
	if err != nil || !strings.EqualFold(parsedStartURL.Scheme, "https") || !isAppleHost(parsedStartURL.Hostname()) {
		return nil, fmt.Errorf("auth: unexpected midStartProvisioning URL %q", startURL)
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
	status, _, body, err = doHTTP(ctx, startHC, http.MethodPost, startURL, controlHeaders, emptyReq)
	if err != nil {
		if useGSARoots {
			err = annotateGSATLSError(err)
		}
		return nil, fmt.Errorf("auth: start provisioning: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: start provisioning failed (HTTP %d)", status)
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
	sess, err := newStoreProvisioningSession(spim, selRand[:], hwHash, bodyEntropy{
		SessionRandom: sessRand[:],
		FirstNonce:    n1[:],
		SecondNonce:   n2[:],
		Padding:       pad[:],
	}, nonce[:], uint32(now.Unix()))
	if err != nil {
		return nil, err
	}

	finishReq, err := plist.MarshalXML(map[string]any{
		"clientData": base64.StdEncoding.EncodeToString(sess.Request()),
		"guid":       storeGUID,
	})
	if err != nil {
		return nil, err
	}
	status, _, body, err = doHTTP(ctx, hc, http.MethodPost, finishURL, adiHeaders, finishReq)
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
		AndroidID:    id.AndroidID,
		GUID:         id.GUID,
		State:        state,
		Storefront:   storefront,
		StoreGUID:    storeGUID,
		DeviceID:     deviceID,
		PlatformName: "store",
	}, nil
}
