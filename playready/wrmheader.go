package playready

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
)

// Common PlayReady WRMHEADER content encryption algorithm identifiers.
const (
	AlgAESCTR = "AESCTR"
	AlgAESCBC = "AESCBC"
)

// WRMKey represents one key entry extracted from a PlayReady WRMHEADER.
type WRMKey struct {
	KID       []byte // canonical 16-byte UUID (big-endian)
	KIDString string // hyphenated UUID string
	AlgID     string // e.g. "AESCTR" or "AESCBC"
	Checksum  string // optional base64 checksum attribute
}

// WRMHeader holds parsed fields from a PlayReady Rights Management Header.
type WRMHeader struct {
	Version string
	LAURL   string
	LUIURL  string
	Keys    []WRMKey
	RawXML  string
}

// SwapGUIDEndian converts between Microsoft mixed-endian GUID byte order
// (used in PlayReady WRMHEADER and XMR) and standard big-endian UUID byte
// order (used in ISO BMFF / CENC).
func SwapGUIDEndian(b []byte) []byte {
	if len(b) != 16 {
		return bytes.Clone(b)
	}
	out := bytes.Clone(b)
	out[0], out[1], out[2], out[3] = b[3], b[2], b[1], b[0]
	out[4], out[5] = b[5], b[4]
	out[6], out[7] = b[7], b[6]
	return out
}

// FormatUUID formats a 16-byte UUID in canonical lowercase hyphenated form.
func FormatUUID(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// BuildPSSHBox encodes a WRMHEADER XML string as a UTF-16LE PlayReady Object
// (PRO) wrapped in a version-0 ISO BMFF "pssh" box with PlayReady's [SystemID].
func BuildPSSHBox(wrmXML string) []byte {
	utf16Words := utf16.Encode([]rune(wrmXML))
	recVal := make([]byte, len(utf16Words)*2)
	for i, w := range utf16Words {
		binary.LittleEndian.PutUint16(recVal[i*2:], w)
	}
	// PlayReady Object (PRO): uint32le length + uint16le recordCount(1)
	// + record(uint16le type=1, uint16le len, value).
	proLen := 4 + 2 + 4 + len(recVal)
	pro := make([]byte, proLen)
	binary.LittleEndian.PutUint32(pro[0:4], uint32(proLen))
	binary.LittleEndian.PutUint16(pro[4:6], 1)
	binary.LittleEndian.PutUint16(pro[6:8], 1) // Rights Management Header
	binary.LittleEndian.PutUint16(pro[8:10], uint16(len(recVal)))
	copy(pro[10:], recVal)

	box := make([]byte, 32+len(pro))
	binary.BigEndian.PutUint32(box[0:4], uint32(len(box)))
	copy(box[4:8], "pssh")
	copy(box[12:28], SystemID[:])
	binary.BigEndian.PutUint32(box[28:32], uint32(len(pro)))
	copy(box[32:], pro)
	return box
}

// ParseWRMHeader extracts and parses a PlayReady WRMHEADER from input.
//
// input may be:
//   - a single ISO BMFF "pssh" box or concatenated multi-DRM "pssh" boxes
//     containing PlayReady's [SystemID],
//   - a raw binary PlayReady Object (PRO),
//   - a UTF-16LE encoded <WRMHEADER> XML payload (with or without BOM), or
//   - a UTF-8 encoded <WRMHEADER> XML string.
func ParseWRMHeader(input []byte) (*WRMHeader, error) {
	if len(input) == 0 {
		return nil, errors.New("playready: empty WRMHEADER input")
	}

	rawXML, err := extractWRMXML(input)
	if err != nil {
		return nil, err
	}
	return parseWRMXML(rawXML)
}

func extractWRMXML(input []byte) (string, error) {
	// Case 1: ISO BMFF pssh box(es).
	if len(input) >= 8 && string(input[4:8]) == "pssh" {
		pro, err := extractPlayReadyPSSHPayload(input)
		if err != nil {
			return "", err
		}
		return extractWRMFromPRO(pro)
	}
	// Case 2: Raw UTF-8 XML.
	trimmed := bytes.TrimSpace(input)
	if bytes.HasPrefix(trimmed, []byte("<WRMHEADER")) || bytes.HasPrefix(trimmed, []byte("<?xml")) {
		return string(trimmed), nil
	}
	// Case 3: Raw UTF-16LE XML (with BOM or starting with '<\x00W\x00').
	if bytes.HasPrefix(input, []byte{0xff, 0xfe}) {
		s, err := decodeUTF16LE(input[2:])
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(s), nil
	}
	if len(input) >= 4 && input[0] == '<' && input[1] == 0x00 && input[2] == 'W' && input[3] == 0x00 {
		s, err := decodeUTF16LE(input)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(s), nil
	}
	// Case 4: Raw PlayReady Object (PRO).
	return extractWRMFromPRO(input)
}

func extractPlayReadyPSSHPayload(data []byte) ([]byte, error) {
	at := 0
	var lastNonPR []byte
	for at < len(data) {
		if len(data)-at < 8 {
			return nil, errors.New("playready: truncated PSSH box header")
		}
		if string(data[at+4:at+8]) != "pssh" {
			return nil, fmt.Errorf("playready: unexpected box type %q", data[at+4:at+8])
		}
		size := int(binary.BigEndian.Uint32(data[at : at+4]))
		if size == 0 {
			size = len(data) - at
		}
		if size < 32 || at+size > len(data) {
			return nil, fmt.Errorf("playready: invalid PSSH box size %d", size)
		}
		box := data[at : at+size]
		at += size
		if !bytes.Equal(box[12:28], SystemID[:]) {
			lastNonPR = box[12:28]
			continue
		}
		version := box[8]
		pos := 28
		if version == 1 {
			if pos+4 > len(box) {
				return nil, errors.New("playready: truncated v1 PSSH KID count")
			}
			kidCount := int(binary.BigEndian.Uint32(box[pos : pos+4]))
			pos += 4 + kidCount*16
		} else if version != 0 {
			return nil, fmt.Errorf("playready: unsupported PSSH version %d", version)
		}
		if pos+4 > len(box) {
			return nil, errors.New("playready: truncated PSSH data length")
		}
		dataLen := int(binary.BigEndian.Uint32(box[pos : pos+4]))
		pos += 4
		if dataLen == 0 || pos+dataLen > len(box) {
			return nil, errors.New("playready: invalid PSSH PlayReady payload")
		}
		return box[pos : pos+dataLen], nil
	}
	if len(lastNonPR) > 0 {
		return nil, fmt.Errorf("playready: PSSH system ID %x is not PlayReady", lastNonPR)
	}
	return nil, errors.New("playready: no PlayReady PSSH box found")
}

func extractWRMFromPRO(pro []byte) (string, error) {
	if len(pro) < 10 {
		return "", errors.New("playready: PlayReady Object too short")
	}
	totalLen := int(binary.LittleEndian.Uint32(pro[0:4]))
	if totalLen < 10 || totalLen > len(pro) {
		return "", fmt.Errorf("playready: invalid PlayReady Object length %d (have %d)", totalLen, len(pro))
	}
	recCount := int(binary.LittleEndian.Uint16(pro[4:6]))
	at := 6
	for i := 0; i < recCount; i++ {
		if at+4 > totalLen {
			return "", errors.New("playready: truncated PRO record header")
		}
		recType := binary.LittleEndian.Uint16(pro[at : at+2])
		recLen := int(binary.LittleEndian.Uint16(pro[at+2 : at+4]))
		at += 4
		if at+recLen > totalLen {
			return "", errors.New("playready: truncated PRO record value")
		}
		val := pro[at : at+recLen]
		at += recLen
		if recType == 1 {
			s, err := decodeUTF16LE(val)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(strings.TrimRight(s, "\x00")), nil
		}
	}
	return "", errors.New("playready: PlayReady Object contains no WRMHEADER record")
}

func decodeUTF16LE(b []byte) (string, error) {
	if len(b)%2 != 0 {
		return "", errors.New("playready: odd byte length in UTF-16LE WRMHEADER")
	}
	words := make([]uint16, len(b)/2)
	for i := range words {
		words[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return string(utf16.Decode(words)), nil
}

type xmlWRMHeader struct {
	XMLName xml.Name   `xml:"WRMHEADER"`
	Version string     `xml:"version,attr"`
	Data    xmlWRMData `xml:"DATA"`
}

type xmlWRMData struct {
	ProtectInfo xmlProtectInfo `xml:"PROTECTINFO"`
	KID         string         `xml:"KID"`
	Checksum    string         `xml:"CHECKSUM"`
	LAURL       string         `xml:"LA_URL"`
	LUIURL      string         `xml:"LUI_URL"`
}

type xmlProtectInfo struct {
	KeyLen string       `xml:"KEYLEN"`
	AlgID  string       `xml:"ALGID"`
	KID    *xmlKIDAttr  `xml:"KID"`
	KIDs   []xmlKIDAttr `xml:"KIDS>KID"`
}

type xmlKIDAttr struct {
	Value    string `xml:"VALUE,attr"`
	AlgID    string `xml:"ALGID,attr"`
	Checksum string `xml:"CHECKSUM,attr"`
}

func parseWRMXML(rawXML string) (*WRMHeader, error) {
	var doc xmlWRMHeader
	if err := xml.Unmarshal([]byte(rawXML), &doc); err != nil {
		return nil, fmt.Errorf("playready: parse WRMHEADER XML: %w", err)
	}
	if doc.XMLName.Local != "WRMHEADER" {
		return nil, errors.New("playready: root XML element is not WRMHEADER")
	}
	hdr := &WRMHeader{
		Version: strings.TrimSpace(doc.Version),
		LAURL:   strings.TrimSpace(doc.Data.LAURL),
		LUIURL:  strings.TrimSpace(doc.Data.LUIURL),
		RawXML:  rawXML,
	}

	defaultAlg := strings.ToUpper(strings.TrimSpace(doc.Data.ProtectInfo.AlgID))

	addKey := func(b64KID, alg, checksum string) error {
		b64KID = strings.TrimSpace(b64KID)
		if b64KID == "" {
			return nil
		}
		rawKID, err := base64.StdEncoding.DecodeString(b64KID)
		if err != nil {
			return fmt.Errorf("playready: decode WRMHEADER KID: %w", err)
		}
		if len(rawKID) != 16 {
			return fmt.Errorf("playready: invalid KID length %d", len(rawKID))
		}
		uuid := SwapGUIDEndian(rawKID)
		alg = strings.ToUpper(strings.TrimSpace(alg))
		if alg == "" {
			alg = defaultAlg
		}
		hdr.Keys = append(hdr.Keys, WRMKey{
			KID:       uuid,
			KIDString: FormatUUID(uuid),
			AlgID:     alg,
			Checksum:  strings.TrimSpace(checksum),
		})
		return nil
	}

	// v4.0: <DATA><KID>...</KID><PROTECTINFO><ALGID>...</ALGID></PROTECTINFO>
	if strings.TrimSpace(doc.Data.KID) != "" {
		if err := addKey(doc.Data.KID, defaultAlg, doc.Data.Checksum); err != nil {
			return nil, err
		}
	}
	// v4.1: <DATA><PROTECTINFO><KID VALUE="..." ALGID="..."/></PROTECTINFO>
	if doc.Data.ProtectInfo.KID != nil {
		if err := addKey(doc.Data.ProtectInfo.KID.Value, doc.Data.ProtectInfo.KID.AlgID, doc.Data.ProtectInfo.KID.Checksum); err != nil {
			return nil, err
		}
	}
	// v4.2 / v4.3: <DATA><PROTECTINFO><KIDS><KID VALUE="..." ALGID="..."/></KIDS></PROTECTINFO>
	for _, k := range doc.Data.ProtectInfo.KIDs {
		if err := addKey(k.Value, k.AlgID, k.Checksum); err != nil {
			return nil, err
		}
	}

	if len(hdr.Keys) == 0 {
		return nil, errors.New("playready: WRMHEADER contains no KIDs")
	}
	return hdr, nil
}
