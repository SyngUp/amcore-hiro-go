package fairplay

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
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

// IdentityFromUsername derives a full DeviceIdentity from an Apple ID username.
func IdentityFromUsername(username string) (DeviceIdentity, error) {
	aid, err := AndroidIDFromUsername(username)
	if err != nil {
		return DeviceIdentity{}, err
	}
	return BuildIdentity(aid, DefaultF2, "username")
}
