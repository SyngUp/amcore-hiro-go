package fairplay

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

// CKC slab tags and policy constants (aligned with Kotone 0.2.0 / Hiro ckc.py).
const (
	CKCTagR1                    uint64 = 0xEA74C4645D5EFEE9
	CKCTagEncryptedCK           uint64 = 0x58B38165AF0E3D5A
	ckcTagExtendedCK            uint64 = 0x657F8B8DA628EF83
	ckcTagSessionKeyVersionUsed uint64 = 0x42CA089E8E9FA924
	CKCTagDurationCK            uint64 = 0x47ACF6A418CD091A
	CKCTagHDCP                  uint64 = 0x2E52F1530D8DDB4A
	ckcTagSecurityLevelRequired uint64 = 0x644CB1DAC0313250
	ckcTagOfflineKey            uint64 = 0x6375D9727060218C

	sessionKeyGeneric uint64 = 0x182B0BB9F37383D1
	sessionKeyVideo   uint64 = 0x02A69D25F4B94C7C

	hdcpNotRequired uint64 = 0xEF72894CA7895B78
	hdcpType0       uint64 = 0x40791AC78BD5C571
	hdcpType1       uint64 = 0x285A0863BBA8E1D3

	extendedCKPrimaryLen = 0x20
	extendedCKHeaderLen  = 32

	ckcHeaderLen     = 28
	ckcSlabHeaderLen = 16
)

var (
	ckcSlabNames = map[uint64]string{
		CKCTagR1:                    "R1",
		CKCTagEncryptedCK:           "EncryptedCK",
		ckcTagExtendedCK:            "ExtendedCK",
		ckcTagSessionKeyVersionUsed: "SessionKeyVersionUsed",
		CKCTagDurationCK:            "DurationCK",
		CKCTagHDCP:                  "HDCPEnforcement",
		ckcTagSecurityLevelRequired: "SecurityLevelRequired",
		ckcTagOfflineKey:            "OfflineKey",
	}

	sessionKeyNames = map[uint64]string{
		sessionKeyGeneric: "generic",
		sessionKeyVideo:   "video",
	}

	hdcpNames = map[uint64]string{
		hdcpNotRequired: "none",
		hdcpType0:       "type-0",
		hdcpType1:       "type-1",
	}

	securityLevelNames = map[uint64]string{
		securityLevelAudio:    "audio",
		securityLevelBaseline: "baseline",
		securityLevelMain:     "main",
	}
)

// CKCMessage is a parsed FairPlay Streaming CKC response container.
type CKCMessage struct {
	Version  uint32
	Reserved uint32
	IV       []byte
	Payload  []byte
}

// CKCSlab is one TLV block inside a decrypted CKC payload.
type ckcSlab struct {
	Tag   uint64
	Value []byte
	Total uint32
}

// Name returns the known symbolic slab name for s.Tag, or its hex representation.
func (s ckcSlab) Name() string {
	if name, ok := ckcSlabNames[s.Tag]; ok {
		return name
	}
	return fmt.Sprintf("0x%x", s.Tag)
}

// SessionKeyVersionInfo is a parsed SessionKeyVersionUsed (0x42ca089e8e9fa924) CKC TLV block.
type sessionKeyVersionInfo struct {
	Version  uint32
	Reserved uint32
	Value    uint64
}

// Kind returns the symbolic session key kind ("generic", "video", or hex).
func (s sessionKeyVersionInfo) Kind() string {
	if name, ok := sessionKeyNames[s.Value]; ok {
		return name
	}
	return fmt.Sprintf("0x%x", s.Value)
}

// ExtendedCKPayload is a parsed extended video content-key TLV (0x657f8b8da628ef83).
type extendedCKPayload struct {
	PrimaryLen    uint32
	ExtendedLen   uint32
	ContentIV     []byte
	WrappedKey    []byte
	HeaderVersion uint32
	HeaderMagic   uint32
	HeaderExtra   []byte
	ExtendedBlob  []byte
}

// CKCMetadata holds structured policy and key-format metadata parsed from CKC slabs.
type ckcMetadata struct {
	KeyFormatTag          uint64
	SessionKeyVersion     *sessionKeyVersionInfo
	HDCPLevel             string
	SecurityLevelRequired string
	ExtendedCK            *extendedCKPayload
}

// CKCKey holds the unwrapped AES-128 content key and IV from a CKC.
type CKCKey struct {
	Key   []byte
	IV    []byte
	R1    []byte
	Slabs []ckcSlab
}

// ParseSessionKeyVersion parses a 16-byte SessionKeyVersionUsed CKC TLV value.
func parseSessionKeyVersion(value []byte) (*sessionKeyVersionInfo, error) {
	if len(value) != 16 {
		return nil, fmt.Errorf("kotone: SessionKeyVersionUsed must be 16 bytes, got %d", len(value))
	}
	return &sessionKeyVersionInfo{
		Version:  binary.BigEndian.Uint32(value[0:4]),
		Reserved: binary.BigEndian.Uint32(value[4:8]),
		Value:    binary.BigEndian.Uint64(value[8:16]),
	}, nil
}

// ParseExtendedCK parses an extended video content-key TLV (0x657f8b8da628ef83, typically 520 bytes).
func parseExtendedCK(value []byte) (*extendedCKPayload, error) {
	minLen := 8 + extendedCKPrimaryLen + extendedCKHeaderLen
	if len(value) < minLen {
		return nil, fmt.Errorf("kotone: ExtendedCK block is truncated (%d < %d)", len(value), minLen)
	}
	primaryLen := binary.BigEndian.Uint32(value[0:4])
	extendedLen := binary.BigEndian.Uint32(value[4:8])
	if primaryLen != extendedCKPrimaryLen {
		return nil, fmt.Errorf("kotone: ExtendedCK primary block length must be 32 bytes, got %d", primaryLen)
	}
	expectedLen := 8 + int(primaryLen) + extendedCKHeaderLen + int(extendedLen)
	if len(value) != expectedLen {
		return nil, fmt.Errorf("kotone: ExtendedCK length mismatch (declared=%d actual=%d primary=%d extended=%d)", expectedLen, len(value), primaryLen, extendedLen)
	}
	return &extendedCKPayload{
		PrimaryLen:    primaryLen,
		ExtendedLen:   extendedLen,
		ContentIV:     append([]byte(nil), value[8:24]...),
		WrappedKey:    append([]byte(nil), value[24:40]...),
		HeaderVersion: binary.BigEndian.Uint32(value[40:44]),
		HeaderMagic:   binary.BigEndian.Uint32(value[44:48]),
		HeaderExtra:   append([]byte(nil), value[48:72]...),
		ExtendedBlob:  append([]byte(nil), value[72:72+int(extendedLen)]...),
	}, nil
}

// InspectCKCSlabs extracts key-format, session-key, HDCP, and security-level metadata from CKC slabs.
func inspectCKCSlabs(slabs []ckcSlab) (*ckcMetadata, error) {
	byTag := make(map[uint64]ckcSlab, len(slabs))
	for _, s := range slabs {
		byTag[s.Tag] = s
	}
	meta := &ckcMetadata{}
	if _, ok := byTag[CKCTagEncryptedCK]; ok {
		meta.KeyFormatTag = CKCTagEncryptedCK
	} else if extSlab, ok := byTag[ckcTagExtendedCK]; ok {
		meta.KeyFormatTag = ckcTagExtendedCK
		ext, err := parseExtendedCK(extSlab.Value)
		if err != nil {
			return nil, err
		}
		meta.ExtendedCK = ext
	}
	if skSlab, ok := byTag[ckcTagSessionKeyVersionUsed]; ok {
		skVer, err := parseSessionKeyVersion(skSlab.Value)
		if err != nil {
			return nil, err
		}
		meta.SessionKeyVersion = skVer
	}
	if hdcpSlab, ok := byTag[CKCTagHDCP]; ok && len(hdcpSlab.Value) == 16 {
		hdcpVal := binary.BigEndian.Uint64(hdcpSlab.Value[0:8])
		if name, ok := hdcpNames[hdcpVal]; ok {
			meta.HDCPLevel = name
		} else {
			meta.HDCPLevel = fmt.Sprintf("0x%x", hdcpVal)
		}
	}
	if secSlab, ok := byTag[ckcTagSecurityLevelRequired]; ok && len(secSlab.Value) == 16 {
		secVal := binary.BigEndian.Uint64(secSlab.Value[8:16])
		if name, ok := securityLevelNames[secVal]; ok {
			meta.SecurityLevelRequired = name
		} else {
			meta.SecurityLevelRequired = fmt.Sprintf("0x%x", secVal)
		}
	}
	return meta, nil
}

// ParseCKC parses a raw CKC binary message.
func ParseCKC(data []byte) (*CKCMessage, error) {
	if len(data) < ckcHeaderLen {
		return nil, fmt.Errorf("kotone: CKC shorter than header (%d < %d)", len(data), ckcHeaderLen)
	}
	version := binary.BigEndian.Uint32(data[0:4])
	reserved := binary.BigEndian.Uint32(data[4:8])
	iv := append([]byte(nil), data[8:24]...)
	payloadLen := binary.BigEndian.Uint32(data[24:28])
	if payloadLen%16 != 0 {
		return nil, fmt.Errorf("kotone: CKC payload length %d not 16-byte aligned", payloadLen)
	}
	if int(ckcHeaderLen+payloadLen) != len(data) {
		return nil, fmt.Errorf("kotone: CKC declared %d bytes, got %d", ckcHeaderLen+payloadLen, len(data))
	}
	return &CKCMessage{
		Version:  version,
		Reserved: reserved,
		IV:       iv,
		Payload:  append([]byte(nil), data[ckcHeaderLen:]...),
	}, nil
}

// ParseCKCSlabs parses a decrypted CKC TLV stream.
func parseCKCSlabs(buf []byte) ([]ckcSlab, error) {
	var slabs []ckcSlab
	off := 0
	for off < len(buf) {
		if len(buf)-off < ckcSlabHeaderLen {
			return nil, fmt.Errorf("kotone: truncated CKC TLV header at offset %d", off)
		}
		tag := binary.BigEndian.Uint64(buf[off : off+8])
		total := binary.BigEndian.Uint32(buf[off+8 : off+12])
		vlen := binary.BigEndian.Uint32(buf[off+12 : off+16])
		if total%16 != 0 {
			return nil, fmt.Errorf("kotone: CKC TLV 0x%016x total %d not 16-byte aligned", tag, total)
		}
		if vlen > total {
			return nil, fmt.Errorf("kotone: CKC TLV 0x%016x vlen %d > total %d", tag, vlen, total)
		}
		end := off + ckcSlabHeaderLen + int(total)
		if end > len(buf) {
			return nil, fmt.Errorf("kotone: CKC TLV 0x%016x overruns buffer at offset %d", tag, off)
		}
		slabs = append(slabs, ckcSlab{
			Tag:   tag,
			Value: append([]byte(nil), buf[off+ckcSlabHeaderLen:off+ckcSlabHeaderLen+int(vlen)]...),
			Total: total,
		})
		off = end
	}
	return slabs, nil
}

// ckcWrapKey computes AES-128-ECB(SHA1(R1)[:16], antiReplaySeed).
func ckcWrapKey(r1, antiReplaySeed []byte) ([]byte, error) {
	if len(antiReplaySeed) != 16 {
		return nil, fmt.Errorf("kotone: anti-replay seed must be 16 bytes, got %d", len(antiReplaySeed))
	}
	if len(r1) == 0 {
		return nil, errors.New("kotone: R1 is empty")
	}
	sum := sha1.Sum(r1)
	return aesECBEncrypt(sum[:16], antiReplaySeed)
}

// DecryptCKCSlabs decrypts msg's payload with the anti-replay wrap key, verifies the R1 echo, and parses its TLV slabs.
func decryptCKCSlabs(msg *CKCMessage, r1, antiReplaySeed []byte) ([]ckcSlab, error) {
	if msg == nil {
		return nil, errors.New("kotone: nil CKC message")
	}
	wrapKey, err := ckcWrapKey(r1, antiReplaySeed)
	if err != nil {
		return nil, err
	}
	plain, err := aesCBCDecrypt(wrapKey, msg.IV, msg.Payload)
	if err != nil {
		return nil, err
	}
	slabs, err := parseCKCSlabs(plain)
	if err != nil {
		return nil, err
	}
	for _, s := range slabs {
		if s.Tag == CKCTagR1 && !bytes.Equal(s.Value, r1) {
			return nil, errors.New("kotone: CKC R1 does not echo the SPC R1")
		}
	}
	return slabs, nil
}

// UnwrapCKCExtended decrypts a CKC message and parses its extended video key block (0x657f8b8da628ef83) and metadata.
func unwrapCKCExtended(msg *CKCMessage, r1, antiReplaySeed []byte) (*extendedCKPayload, *ckcMetadata, []ckcSlab, error) {
	slabs, err := decryptCKCSlabs(msg, r1, antiReplaySeed)
	if err != nil {
		return nil, nil, nil, err
	}
	meta, err := inspectCKCSlabs(slabs)
	if err != nil {
		return nil, nil, nil, err
	}
	if meta.ExtendedCK == nil {
		return nil, nil, nil, errors.New("kotone: CKC has no ExtendedCK (0x657f8b8da628ef83) block")
	}
	return meta.ExtendedCK, meta, slabs, nil
}

// UnwrapCKC decrypts a CKC message using the SPC session materials (r1, antiReplaySeed, sk).
func UnwrapCKC(msg *CKCMessage, r1, antiReplaySeed, sk []byte) (*CKCKey, error) {
	if len(sk) != 16 {
		return nil, fmt.Errorf("kotone: session key must be 16 bytes, got %d", len(sk))
	}
	slabs, err := decryptCKCSlabs(msg, r1, antiReplaySeed)
	if err != nil {
		return nil, err
	}
	byTag := make(map[uint64]ckcSlab, len(slabs))
	for _, s := range slabs {
		byTag[s.Tag] = s
	}
	encSlab, ok := byTag[CKCTagEncryptedCK]
	if !ok {
		if _, hasExt := byTag[ckcTagExtendedCK]; hasExt {
			meta, merr := inspectCKCSlabs(slabs)
			if merr == nil && meta != nil && meta.ExtendedCK != nil {
				skKind := ""
				if meta.SessionKeyVersion != nil {
					skKind = meta.SessionKeyVersion.Kind()
				}
				return nil, fmt.Errorf(
					"kotone: CKC uses extended video key format (0x%x) instead of v1 EncryptedCK (sessionKey=%s hdcp=%s securityLevel=%s primaryLen=%d extendedLen=%d headerMagic=0x%x contentIV=%s)",
					ckcTagExtendedCK, skKind, meta.HDCPLevel, meta.SecurityLevelRequired,
					meta.ExtendedCK.PrimaryLen, meta.ExtendedCK.ExtendedLen, meta.ExtendedCK.HeaderMagic,
					hex.EncodeToString(meta.ExtendedCK.ContentIV),
				)
			}
			return nil, fmt.Errorf("kotone: CKC uses extended video key format (0x%x) instead of v1 EncryptedCK", ckcTagExtendedCK)
		}
		return nil, errors.New("kotone: CKC has no EncryptedCK block")
	}
	if len(encSlab.Value) != 32 {
		return nil, fmt.Errorf("kotone: EncryptedCK must be 32 bytes, got %d", len(encSlab.Value))
	}
	contentIV := append([]byte(nil), encSlab.Value[0:16]...)
	contentKey, err := aesECBDecrypt(sk, encSlab.Value[16:32])
	if err != nil {
		return nil, err
	}
	return &CKCKey{
		Key:   contentKey,
		IV:    contentIV,
		R1:    append([]byte(nil), r1...),
		Slabs: slabs,
	}, nil
}

func decryptExtendedBlobPayload(ext *extendedCKPayload, sessionKey []byte) ([]byte, error) {
	if ext == nil {
		return nil, fmt.Errorf("%w: missing ExtendedCK block", ErrExtendedCKPayload)
	}
	if len(sessionKey) != 16 {
		return nil, fmt.Errorf("%w: session key must be 16 bytes, got %d", ErrExtendedCKPayload, len(sessionKey))
	}
	if len(ext.WrappedKey) != 16 {
		return nil, fmt.Errorf("%w: ExtendedCK wrapped key (CBC IV) must be 16 bytes, got %d", ErrExtendedCKPayload, len(ext.WrappedKey))
	}
	if len(ext.ExtendedBlob) == 0 || len(ext.ExtendedBlob)%16 != 0 {
		return nil, fmt.Errorf("%w: ExtendedCK extended blob must be 16-byte aligned, got %d", ErrExtendedCKPayload, len(ext.ExtendedBlob))
	}
	plain, err := aesCBCDecrypt(sessionKey, ext.WrappedKey, ext.ExtendedBlob)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExtendedCKPayload, err)
	}
	return plain, nil
}

// UnwrapCKCVideo decrypts a CKC message carrying an ExtendedCK block, decrypts
// its 448-byte payload with the SPC session key, and derives the 16-byte HLS
// video AES content key. It returns the derived key/IV pair together with the
// decrypted extended payload. Messages without ExtendedCK return an error
// wrapping [ErrNoExtendedCK].
func UnwrapCKCVideo(msg *CKCMessage, r1, antiReplaySeed, sk []byte) (*CKCKey, []byte, error) {
	if len(sk) != 16 {
		return nil, nil, fmt.Errorf("%w: session key must be 16 bytes, got %d", ErrExtendedCKPayload, len(sk))
	}
	slabs, err := decryptCKCSlabs(msg, r1, antiReplaySeed)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrNoExtendedCK, err)
	}
	meta, err := inspectCKCSlabs(slabs)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrNoExtendedCK, err)
	}
	if meta.ExtendedCK == nil {
		return nil, nil, ErrNoExtendedCK
	}
	payload, err := decryptExtendedBlobPayload(meta.ExtendedCK, sk)
	if err != nil {
		return nil, nil, err
	}
	key, err := deriveVideoKey(payload)
	if err != nil {
		return nil, nil, err
	}
	return &CKCKey{
		Key:   key,
		IV:    append([]byte(nil), meta.ExtendedCK.ContentIV...),
		R1:    append([]byte(nil), r1...),
		Slabs: slabs,
	}, payload, nil
}
