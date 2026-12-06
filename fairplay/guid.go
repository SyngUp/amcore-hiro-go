package fairplay

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// DefaultF2 is the F2 segment used by BuildGUID when not overridden.
	DefaultF2 = "00000000000000"
	// ObservedF2 is the F2 value observed on the verified device/library.
	ObservedF2 = "97cccc9966e22c"

	zeroSeg14 = "00000000000000"
)

var segmentLengths = [6]int{36, 14, 14, 14, 14, 14}

// normalizeAndroidID validates that androidID is exactly 16 hex characters
// (case is preserved because it is hashed verbatim).
func normalizeAndroidID(androidID string) (string, error) {
	if len(androidID) != 16 {
		return "", fmt.Errorf("kotone: android_id must be exactly 16 hex characters, got %q", androidID)
	}
	for i := 0; i < 16; i++ {
		c := androidID[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", fmt.Errorf("kotone: android_id must be exactly 16 hex characters, got %q", androidID)
		}
	}
	return androidID, nil
}

// f4 returns segment f4 = sha1(androidID ASCII)[-14:] as 14 lowercase hex chars.
func f4(androidID string) (string, error) {
	if _, err := normalizeAndroidID(androidID); err != nil {
		return "", err
	}
	sum := sha1.Sum([]byte(androidID))
	hx := hex.EncodeToString(sum[:])
	return hx[len(hx)-14:], nil
}

func checkSegment14(val, name string) (string, error) {
	if len(val) != 14 {
		return "", fmt.Errorf("kotone: %s must be exactly 14 printable ASCII characters other than '.', got %q", name, val)
	}
	for i := 0; i < 14; i++ {
		c := val[i]
		if c < 0x21 || c > 0x7e || c == '.' {
			return "", fmt.Errorf("kotone: %s must be exactly 14 printable ASCII characters other than '.', got %q", name, val)
		}
	}
	return val, nil
}

// BuildGUID builds the full 111-character GUID for androidID.
// When f2 or conf2 is empty, all-zero 14-char segments are used.
func BuildGUID(androidID, f2, conf2 string) (string, error) {
	aid, err := normalizeAndroidID(androidID)
	if err != nil {
		return "", err
	}
	if f2 == "" {
		f2 = DefaultF2
	}
	f2Norm, err := checkSegment14(f2, "f2")
	if err != nil {
		return "", err
	}
	if conf2 == "" {
		conf2 = zeroSeg14
	}
	f3, err := checkSegment14(conf2, "conf2")
	if err != nil {
		return "", err
	}
	f1Bytes, err := f1(aid)
	if err != nil {
		return "", err
	}
	f4Str, err := f4(aid)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{hex.EncodeToString(f1Bytes), f2Norm, f3, f4Str, zeroSeg14, zeroSeg14}, "."), nil
}

// GUIDSegments holds the 6 dot-separated segments of a 111-character GUID.
type GUIDSegments struct {
	f1, F2, F3, f4, F5, F6 string
}

// ParseGUID splits a 111-character GUID into its six segments and validates lengths.
func ParseGUID(guid string) (GUIDSegments, error) {
	parts := strings.Split(guid, ".")
	if len(parts) != 6 {
		return GUIDSegments{}, fmt.Errorf("kotone: a GUID has 6 dot-separated segments, got %d", len(parts))
	}
	for i, p := range parts {
		if len(p) != segmentLengths[i] {
			return GUIDSegments{}, fmt.Errorf("kotone: GUID segment %d has length %d, want %d", i+1, len(p), segmentLengths[i])
		}
	}
	return GUIDSegments{
		f1: parts[0],
		F2: parts[1],
		F3: parts[2],
		f4: parts[3],
		F5: parts[4],
		F6: parts[5],
	}, nil
}

// VerifyGUID checks that guid's f1 and f4 match androidID.
func VerifyGUID(guid, androidID string) (bool, error) {
	aid, err := normalizeAndroidID(androidID)
	if err != nil {
		return false, err
	}
	seg, err := ParseGUID(guid)
	if err != nil {
		return false, err
	}
	expF1, err := f1(aid)
	if err != nil {
		return false, err
	}
	expF4, err := f4(aid)
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(seg.f1, hex.EncodeToString(expF1)) {
		return false, errors.New("kotone: GUID f1 mismatch")
	}
	if !strings.EqualFold(seg.f4, expF4) {
		return false, errors.New("kotone: GUID f4 mismatch")
	}
	return true, nil
}
