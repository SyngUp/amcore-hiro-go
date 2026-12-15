package mp4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const (
	// macEpochUnixOffset is the number of seconds between the ISO BMFF / QuickTime
	// epoch (1904-01-01T00:00:00Z) and the Unix epoch (1970-01-01T00:00:00Z).
	macEpochUnixOffset = 2082844800

	// maxPackageInfoMoovBytes caps how much of a file ReadPackageInfo allocates
	// for a moov box so malformed inputs cannot trigger unbounded reads.
	maxPackageInfoMoovBytes = 64 << 20
)

// PackageInfo holds source container packaging metadata extracted from an MP4
// moov box: the mvhd creation timestamp (PackagedAt) and the udta/swre packager
// software string (Packager).
type PackageInfo struct {
	PackagedAt time.Time
	Packager   string
}

// ExtractPackageInfo parses mvhd creation time and udta/swre packager software
// from a raw moov box (including its 8-byte header). Missing or malformed
// optional fields are left at their zero values.
func ExtractPackageInfo(moovBytes []byte) PackageInfo {
	if len(moovBytes) < 8 || string(moovBytes[4:8]) != "moov" {
		return PackageInfo{}
	}
	_, moovEnd, moovHdr, err := nextMP4Box(moovBytes, 0, len(moovBytes))
	if err != nil || moovEnd > len(moovBytes) {
		return PackageInfo{}
	}
	var info PackageInfo
	for off := moovHdr; off < moovEnd; {
		typ, end, hdr, err := nextMP4Box(moovBytes, off, moovEnd)
		if err != nil {
			break
		}
		payload := moovBytes[off+hdr : end]
		switch typ {
		case "mvhd":
			if info.PackagedAt.IsZero() {
				info.PackagedAt = parseMvhdCreationTime(payload)
			}
		case "udta":
			if info.Packager == "" {
				info.Packager = extractSWREFromUdta(payload)
			}
		}
		off = end
	}
	return info
}

// ReadPackageInfo reads mvhd creation time and udta/swre from an MP4 reader
// using bounded top-level box scans without touching mdat.
func ReadPackageInfo(r io.ReaderAt, size int64) (PackageInfo, error) {
	moov, _, err := topLevelBoxes(r, size)
	if err != nil {
		return PackageInfo{}, err
	}
	moovLen := moov.end - moov.start
	if moovLen < 8 || moovLen > maxPackageInfoMoovBytes {
		return PackageInfo{}, fmt.Errorf("mp4: moov box size %d out of bounds", moovLen)
	}
	moovBytes := make([]byte, moovLen)
	if _, err := r.ReadAt(moovBytes, moov.start); err != nil {
		return PackageInfo{}, fmt.Errorf("mp4: read moov box: %w", err)
	}
	return ExtractPackageInfo(moovBytes), nil
}

func extractPackageInfoFromMP4(song []byte) PackageInfo {
	for off := 0; off+8 <= len(song); {
		typ, end, _, err := nextMP4Box(song, off, len(song))
		if err != nil {
			break
		}
		if typ == "moov" {
			return ExtractPackageInfo(song[off:end])
		}
		off = end
	}
	return PackageInfo{}
}

func extractPackageInfoFromMoov(moov *mp4ff.MoovBox) PackageInfo {
	if moov == nil {
		return PackageInfo{}
	}
	var info PackageInfo
	if moov.Mvhd != nil {
		info.PackagedAt = macTimestampToTime(moov.Mvhd.CreationTime)
	}
	for _, child := range moov.Children {
		if child.Type() != "udta" {
			continue
		}
		udta, ok := child.(*mp4ff.UdtaBox)
		if !ok {
			continue
		}
		for _, sub := range udta.Children {
			if sub.Type() != "swre" {
				continue
			}
			var buf bytes.Buffer
			if err := sub.Encode(&buf); err != nil {
				continue
			}
			raw := buf.Bytes()
			if _, end, hdr, err := nextMP4Box(raw, 0, len(raw)); err == nil && end <= len(raw) {
				if sw := decodeSWREPayload(raw[hdr:end]); sw != "" {
					info.Packager = sw
					break
				}
			}
		}
		if info.Packager != "" {
			break
		}
	}
	return info
}

func parseMvhdCreationTime(payload []byte) time.Time {
	if len(payload) < 8 {
		return time.Time{}
	}
	switch payload[0] {
	case 0:
		return macTimestampToTime(uint64(binary.BigEndian.Uint32(payload[4:8])))
	case 1:
		if len(payload) < 12 {
			return time.Time{}
		}
		return macTimestampToTime(binary.BigEndian.Uint64(payload[4:12]))
	default:
		return time.Time{}
	}
}

func macTimestampToTime(secs uint64) time.Time {
	if secs == 0 || secs > math.MaxInt64 {
		return time.Time{}
	}
	return time.Unix(int64(secs)-macEpochUnixOffset, 0).UTC()
}

func extractSWREFromUdta(udtaPayload []byte) string {
	for off := 0; off+8 <= len(udtaPayload); {
		typ, end, hdr, err := nextMP4Box(udtaPayload, off, len(udtaPayload))
		if err != nil {
			break
		}
		if typ == "swre" {
			if sw := decodeSWREPayload(udtaPayload[off+hdr : end]); sw != "" {
				return sw
			}
		}
		off = end
	}
	return ""
}

// decodeSWREPayload decodes Apple's udta/swre packager box payload:
// FullBox header (4 zero bytes) + 2-byte ISO-639-2 language + NUL-terminated UTF-8 text.
// It also accepts compact fixtures that omit the 4-byte FullBox header and begin
// directly with a 2-byte packed ISO-639-2 language code such as 0x55c4 ("und").
func decodeSWREPayload(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	text := payload
	switch {
	case len(payload) >= 6 && payload[0] == 0 && payload[1] == 0 && payload[2] == 0 && payload[3] == 0:
		text = payload[6:]
	case len(payload) >= 2 && isNonASCIIPackedISO639(payload[0], payload[1]):
		text = payload[2:]
	}
	if nul := bytes.IndexByte(text, 0); nul >= 0 {
		text = text[:nul]
	}
	if !utf8.Valid(text) {
		return ""
	}
	return strings.TrimSpace(string(text))
}

func isNonASCIIPackedISO639(b0, b1 byte) bool {
	if b0 >= 0x20 && b0 <= 0x7E && b1 >= 0x20 && b1 <= 0x7E {
		return false
	}
	v := uint16(b0)<<8 | uint16(b1)
	if v&0x8000 != 0 {
		return false
	}
	c1 := (v >> 10) & 0x1F
	c2 := (v >> 5) & 0x1F
	c3 := v & 0x1F
	return c1 >= 1 && c1 <= 26 && c2 >= 1 && c2 <= 26 && c3 >= 1 && c3 <= 26
}
