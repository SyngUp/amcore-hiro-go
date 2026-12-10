package fairplay

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// FNV-1a 64 offset basis matching wrapper/Hiro verbatim (not standard 14695981039346656037).
	fnv1a64OffsetBasis uint64 = 1469598103934665603
	fnv1a64Prime       uint64 = 1099511628211

	// DeviceInfoPrefix is the Android Music deviceInfo prefix.
	DeviceInfoPrefix = "amp/5.0.2/Android/10/Pixel 8/7663314/en-US/en-US"
)

// DeviceIdentity holds derived or imported Android device identifiers.
type DeviceIdentity struct {
	AndroidID string `json:"android_id"`
	GUID      string `json:"guid"`
	DeviceID  string `json:"device_id"`
	Origin    string `json:"origin,omitempty"`
}

// F1Segment returns the 36-hex first segment of the GUID.
func (d DeviceIdentity) F1Segment() string {
	seg, _, _ := strings.Cut(d.GUID, ".")
	return seg
}

// DeviceInfo returns the slash-separated amp device info string.
func (d DeviceIdentity) DeviceInfo() string {
	return DeviceInfoPrefix + "/" + d.AndroidID
}

// HardwareHash returns the 20-byte hardware hash derived from AndroidID.
func (d DeviceIdentity) HardwareHash() ([]byte, error) {
	return HardwareHashFromAndroidID(d.AndroidID)
}

// AndroidIDFromUsername derives a 16-char lowercase hex android_id from username.
func AndroidIDFromUsername(username string) (string, error) {
	if username == "" {
		return "", errors.New("kotone: username must not be empty")
	}
	h := fnv1a64OffsetBasis
	for i := 0; i < len(username); i++ {
		h ^= uint64(username[i])
		h *= fnv1a64Prime
	}
	return fmt.Sprintf("%016x", h), nil
}

// StoreGUIDFromAndroidID derives the 12-char uppercase hex Android store GUID.
func StoreGUIDFromAndroidID(androidID string) string {
	sum := sha1.Sum([]byte("hiro:store-guid:v1:" + androidID))
	return strings.ToUpper(hex.EncodeToString(sum[:])[:12])
}

// DeviceIDFromAndroidID derives the 36-char UUID-shaped store device ID.
func DeviceIDFromAndroidID(androidID string) string {
	sum := sha1.Sum([]byte("hiro:device-id:v1:" + androidID))
	hx := hex.EncodeToString(sum[:])[:32]
	return hx[0:8] + "-" + hx[8:12] + "-" + hx[12:16] + "-" + hx[16:20] + "-" + hx[20:32]
}

// AndroidDeviceModel describes one realistic Android handset entry used to
// derive deterministic per-device User-Agent and AuthKit Client-Info headers.
type AndroidDeviceModel struct {
	Model     string
	OSVersion string
	Build     string
	DT        string
}

// AndroidDeviceModels is the rotating table of real Android handsets aligned
// with Hiro's identity.ANDROID_DEVICE_MODELS. All entries use Apple's AMS
// Android Music device type (dt:66, matching 0x42 in sbsync TLV #2 and SAP
// device_type=66) because non-66 tokens trigger HTTP 401 or 5113
// (MZFairplay.subtoolRefreshBagError_message) on subPlaybackDispatch.
var AndroidDeviceModels = []AndroidDeviceModel{
	{Model: "Pixel 7", OSVersion: "13", Build: "TQ3A.230805.001", DT: "66"},
	{Model: "Pixel 8", OSVersion: "14", Build: "UQ1A.240205.004", DT: "66"},
	{Model: "Pixel 8 Pro", OSVersion: "14", Build: "UQ1A.240205.004", DT: "66"},
	{Model: "SM-S918B", OSVersion: "14", Build: "UP1A.231005.007", DT: "66"},
	{Model: "SM-G991B", OSVersion: "13", Build: "TP1A.220624.014", DT: "66"},
	{Model: "22081212C", OSVersion: "13", Build: "TP1A.220624.014", DT: "66"},
	{Model: "V2134A", OSVersion: "13", Build: "TP1A.220624.014", DT: "66"},
	{Model: "SM-A536B", OSVersion: "14", Build: "UP1A.231005.007", DT: "66"},
	{Model: "moto g84 5G", OSVersion: "14", Build: "U1SMS34.102-13-6", DT: "66"},
	{Model: "CPH2451", OSVersion: "13", Build: "TP1A.220905.001", DT: "66"},
}

const androidUASalt = "hiro:ua-model:v1:"

var androidUADTRe = regexp.MustCompile(`^(Music/\S+\s+Android/.*)\(dt:(\d+)\)$`)

// NormalizeAndroidUserAgent rewrites legacy persisted Android Music UAs carrying
// a non-66 dt token back to (dt:66).
func NormalizeAndroidUserAgent(ua string) string {
	trimmed := strings.TrimSpace(ua)
	if trimmed == "" {
		return ua
	}
	m := androidUADTRe.FindStringSubmatch(trimmed)
	if len(m) != 3 || m[2] == "66" {
		return trimmed
	}
	return m[1] + "(dt:66)"
}

// AndroidDeviceModelFor deterministically selects an Android handset profile
// for androidID using the exact big-endian SHA-1 modulo used by Hiro.
func AndroidDeviceModelFor(androidID string) AndroidDeviceModel {
	sum := sha1.Sum([]byte(androidUASalt + androidID))
	mod := 0
	n := len(AndroidDeviceModels)
	for _, b := range sum {
		mod = (mod*256 + int(b)) % n
	}
	return AndroidDeviceModels[mod]
}

// AndroidUserAgent builds the per-device AMS Store User-Agent for androidID.
func AndroidUserAgent(androidID string) string {
	m := AndroidDeviceModelFor(androidID)
	return "Music/6.0 Android/" + m.OSVersion + " model/" + m.Model + " build/" + m.Build + " (dt:" + m.DT + ")"
}

// AndroidClientInfo builds the per-device AuthKit X-MMe-Client-Info string for androidID.
func AndroidClientInfo(androidID string) string {
	m := AndroidDeviceModelFor(androidID)
	return "<" + m.Model + "> <Android;" + m.OSVersion + ";" + m.Build + "> <com.apple.AuthKit/1 (com.apple.android.music/6.0)>"
}

// F2FromAndroidID derives a deterministic per-device 14-char lowercase hex F2
// GUID segment from androidID (aligned with Hiro 37e8a30).
func F2FromAndroidID(androidID string) (string, error) {
	if androidID == "" {
		return "", errors.New("kotone: android_id must not be empty")
	}
	sum := sha1.Sum([]byte("hiro:guid-f2:v1:" + androidID))
	return hex.EncodeToString(sum[:])[:14], nil
}

// GUIDF2 extracts the 14-character F2 segment from a valid 111-character GUID.
func GUIDF2(guid string) (string, bool) {
	if len(guid) != 111 || strings.Count(guid, ".") != 5 {
		return "", false
	}
	parts := strings.Split(guid, ".")
	if len(parts) != 6 || len(parts[1]) != 14 {
		return "", false
	}
	return parts[1], true
}

// HardwareHashFromAndroidID derives the 20-byte SHA-1 hardware hash.
func HardwareHashFromAndroidID(androidID string) ([]byte, error) {
	if androidID == "" {
		return nil, errors.New("kotone: android_id must not be empty")
	}
	sum := sha1.Sum([]byte("hiro:hardware:v1:" + androidID))
	return sum[:], nil
}

// BuildIdentity constructs a DeviceIdentity from a 16-char lowercase hex androidID.
func BuildIdentity(androidID, f2, origin string) (DeviceIdentity, error) {
	androidID = strings.TrimSpace(androidID)
	if len(androidID) != 16 {
		return DeviceIdentity{}, fmt.Errorf("kotone: android_id must be 16 lowercase hex chars, got %q", androidID)
	}
	for i := 0; i < 16; i++ {
		c := androidID[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return DeviceIdentity{}, fmt.Errorf("kotone: android_id must be 16 lowercase hex chars, got %q", androidID)
		}
	}
	if f2 == "" {
		f2 = DefaultF2
	}
	if origin == "" {
		origin = "derived"
	}
	guid, err := BuildGUID(androidID, f2, "")
	if err != nil {
		return DeviceIdentity{}, err
	}
	if len(guid) != 111 {
		return DeviceIdentity{}, fmt.Errorf("kotone: unexpected GUID length %d", len(guid))
	}
	return DeviceIdentity{
		AndroidID: androidID,
		GUID:      guid,
		DeviceID:  DeviceIDFromAndroidID(androidID),
		Origin:    origin,
	}, nil
}

// IdentityFromUsername derives a full DeviceIdentity from an Apple ID username,
// generating a deterministic per-device non-zero F2 segment from android_id.
func IdentityFromUsername(username string) (DeviceIdentity, error) {
	return IdentityFromUsernameWithF2(username, "")
}

// IdentityFromUsernameWithF2 derives a full DeviceIdentity from username,
// using f2 when non-empty (to preserve an existing device's F2 across
// re-provisioning) or deriving a deterministic per-device F2 otherwise.
func IdentityFromUsernameWithF2(username, f2 string) (DeviceIdentity, error) {
	aid, err := AndroidIDFromUsername(username)
	if err != nil {
		return DeviceIdentity{}, err
	}
	if f2 == "" {
		f2, err = F2FromAndroidID(aid)
		if err != nil {
			return DeviceIdentity{}, err
		}
	}
	return BuildIdentity(aid, f2, "username")
}
