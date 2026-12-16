package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// SPC v3 container and Kotone 0.2.0 TLLV client profile constants.
const (
	SPCv3Version         uint32 = 3
	SPCv3Reserved        uint32 = 0
	SPCv3HeaderLen              = 328
	SPCv3IntegrityTagLen        = 16
	SPCv3MinLen                 = SPCv3HeaderLen + SPCv3IntegrityTagLen
	SPCv3WrappedKeyLen          = 256
	SPCv3CertHashLen            = 32

	ExtDeviceAuthVersion            uint32 = 2
	ExtDeviceAuthBodyLen                   = 80
	ExtDeviceAuthTotalLen                  = 88
	ExtDeviceAuthNonceLen                  = 16
	ExtDeviceAuthCertSHA1Len               = 20
	ExtDeviceAuthSessionMaterialLen        = 32
	ExtDeviceAuthFlags              uint32 = 0x14080100
	ExtDeviceAuthType               uint32 = 4
	ExtDeviceAuthTypeMacOS          uint32 = 2

	MacOSDeviceIdentityLen = 36
	MacOSPlatformExtLen    = 8
	AppleSiliconChipIDLen  = 28
	SKR1V3MaxLen           = 256
	SKR1V3StdLen           = 96
	R2V3MaxLen             = 64
	R2V3StdLen             = 21

	SecurityLevelAudio    uint64 = 0x17D99D574EED567D
	SecurityLevelBaseline uint64 = 0x32F0004966A5C4F8
	SecurityLevelMain     uint64 = 0x4E7FD92421D588B4

	CapabilitiesBaseline uint64 = 0x5F
	CapabilitiesMain     uint64 = 0x7F

	DeviceTypeAndroid uint64 = 0x61F568A4799CEF9B
	DeviceTypeMac     uint64 = 0x358C41B1EC78F599
	DeviceTypeIOS     uint64 = 0x8551FD5E31F479B3
	DeviceTypeTV      uint64 = 0xC1500767C86C1FAE
	DeviceTypeWindows uint64 = 0xFFFFFFFFF1832AC9

	KeyFormatV1EncryptedCK        uint64 = 0x58B38165AF0E3D5A
	KeyFormatExtendedAlt          uint64 = 0xC548FE97476B5220
	KeyFormatVideoExtended        uint64 = 0x657F8B8DA628EF83
	KeyFormatV1EncryptedCKWindows uint64 = 0xFFFFFFFFAF0E3D5A
	KeyFormatExtendedAltWindows   uint64 = 0x00000000476B5220
	KeyFormatVideoExtendedWindows uint64 = 0xFFFFFFFFA628EF83

	StreamingIndicatorDefault   uint64 = 0xABB0256A31843974
	StreamingIndicatorAlt       uint64 = 0xB25E8ADBEE01F4D5
	StreamingIndicatorAirPlay   uint64 = StreamingIndicatorDefault
	StreamingIndicatorAVAdapter uint64 = StreamingIndicatorAlt

	WindowsExtContextMagic uint32 = 0x87E5AC08
)

var (
	SPCv3ProtocolVersionUUID = [16]byte{0x66, 0x44, 0xff, 0x2b, 0xa8, 0x7c, 0x99, 0xb6, 0xff, 0x96, 0x55, 0x27, 0x0c, 0xd0, 0x68, 0xa6}
	SPCv3EncryptionKeySeed   = [16]byte{0x70, 0xd1, 0xe6, 0xc3, 0x4f, 0x07, 0xe8, 0x49, 0xb3, 0xa6, 0x24, 0x34, 0x0f, 0x4f, 0x17, 0x6d}
	SPCv3IntegrityKeySeed    = [16]byte{0x96, 0xd3, 0x43, 0x5f, 0x6e, 0xf0, 0x8d, 0x7d, 0x12, 0x1f, 0xa8, 0x6b, 0x25, 0x3e, 0x4a, 0xc9}
	SPCv3EncryptionIVSeed    = [16]byte{0xc1, 0x1b, 0x3e, 0xd1, 0xa3, 0x80, 0x3f, 0x4e, 0x13, 0x22, 0xa0, 0x88, 0x03, 0x14, 0x5a, 0xc6}
	SKR1V3VersionUUID        = [16]byte{0x6d, 0xe8, 0x4b, 0x4d, 0xcb, 0xe4, 0x28, 0xb1, 0xc3, 0xd5, 0xa6, 0xcc, 0x0d, 0xcf, 0xaa, 0x34}

	DefaultSupportedKeyFormats = []uint64{
		KeyFormatV1EncryptedCK,
		KeyFormatExtendedAlt,
		KeyFormatVideoExtended,
	}
	WindowsSupportedKeyFormats = []uint64{
		KeyFormatV1EncryptedCKWindows,
		KeyFormatExtendedAltWindows,
		KeyFormatVideoExtendedWindows,
	}
	MacOSProtocolVersionsSupported   = []uint32{1, 2, 4}
	WindowsProtocolVersionsSupported = []uint32{1, 2, 4}
)

// ---- SPC v3 key derivation, AES-128-CMAC (RFC 4493), and container ----

// DeriveSPCV3Keys derives (encryptionKey, encryptionIV, integrityKey) from a 16-byte SPC v3 master key.
func DeriveSPCV3Keys(masterKey []byte) (encKey, encIV, intKey []byte, err error) {
	if len(masterKey) != 16 {
		return nil, nil, nil, fmt.Errorf("kotone: masterKey must be 16 bytes, got %d", len(masterKey))
	}
	blk, err := aes.NewCipher(masterKey)
	if err != nil {
		return nil, nil, nil, err
	}
	encKey = make([]byte, 16)
	encIV = make([]byte, 16)
	intKey = make([]byte, 16)
	blk.Encrypt(encKey, SPCv3EncryptionKeySeed[:])
	blk.Encrypt(encIV, SPCv3EncryptionIVSeed[:])
	blk.Encrypt(intKey, SPCv3IntegrityKeySeed[:])
	return encKey, encIV, intKey, nil
}

func cmacLeftShiftOne(in [16]byte) (out [16]byte) {
	var carry byte
	for i := 15; i >= 0; i-- {
		out[i] = (in[i] << 1) | carry
		carry = in[i] >> 7
	}
	return out
}

// ComputeSPCV3CMAC computes the RFC 4493 16-byte AES-128-CMAC tag over data.
func ComputeSPCV3CMAC(integrityKey, data []byte) ([]byte, error) {
	if len(integrityKey) != 16 {
		return nil, fmt.Errorf("kotone: integrityKey must be 16 bytes, got %d", len(integrityKey))
	}
	blk, err := aes.NewCipher(integrityKey)
	if err != nil {
		return nil, err
	}
	var zero, l [16]byte
	blk.Encrypt(l[:], zero[:])
	k1 := cmacLeftShiftOne(l)
	if l[0]&0x80 != 0 {
		k1[15] ^= 0x87
	}
	k2 := cmacLeftShiftOne(k1)
	if k1[0]&0x80 != 0 {
		k2[15] ^= 0x87
	}

	n := (len(data) + 15) / 16
	complete := len(data) > 0 && len(data)%16 == 0
	if n == 0 {
		n = 1
		complete = false
	}

	var last [16]byte
	if complete {
		copy(last[:], data[(n-1)*16:])
		for i := 0; i < 16; i++ {
			last[i] ^= k1[i]
		}
	} else {
		rem := data[(n-1)*16:]
		copy(last[:], rem)
		last[len(rem)] = 0x80
		for i := 0; i < 16; i++ {
			last[i] ^= k2[i]
		}
	}

	var x, y [16]byte
	for i := 0; i < n-1; i++ {
		chunk := data[i*16 : (i+1)*16]
		for j := 0; j < 16; j++ {
			y[j] = x[j] ^ chunk[j]
		}
		blk.Encrypt(x[:], y[:])
	}
	for j := 0; j < 16; j++ {
		y[j] = x[j] ^ last[j]
	}
	out := make([]byte, 16)
	blk.Encrypt(out, y[:])
	return out, nil
}

// BuildSPCV3Container wraps a 16-byte-aligned TLLV stream into an SPC v3 container.
func BuildSPCV3Container(plaintextTLLV, certDER, masterKey, protocolVersionUUID []byte) (spcBytes, mk, encIV []byte, err error) {
	if len(plaintextTLLV) == 0 || len(plaintextTLLV)%16 != 0 {
		return nil, nil, nil, fmt.Errorf("kotone: SPC v3 plaintext TLLV must be non-empty and 16-byte aligned, got %d", len(plaintextTLLV))
	}
	uuidBytes := SPCv3ProtocolVersionUUID[:]
	if len(protocolVersionUUID) > 0 {
		if len(protocolVersionUUID) != 16 {
			return nil, nil, nil, fmt.Errorf("kotone: protocolVersionUUID must be 16 bytes, got %d", len(protocolVersionUUID))
		}
		uuidBytes = protocolVersionUUID
	}
	if len(masterKey) == 0 {
		mk, err = fillRandom(rand.Reader, 16)
		if err != nil {
			return nil, nil, nil, err
		}
	} else {
		if len(masterKey) != 16 {
			return nil, nil, nil, fmt.Errorf("kotone: masterKey must be 16 bytes, got %d", len(masterKey))
		}
		mk = append([]byte(nil), masterKey...)
	}
	leaf, err := SelectLeafCert(certDER)
	if err != nil {
		return nil, nil, nil, err
	}
	wrapped, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, leaf.PublicKey, mk, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(wrapped) != SPCv3WrappedKeyLen {
		return nil, nil, nil, fmt.Errorf("kotone: wrapped master key must be 256 bytes, got %d", len(wrapped))
	}
	certHash256 := sha256.Sum256(leaf.DER)
	encKey, encIV, intKey, err := DeriveSPCV3Keys(mk)
	if err != nil {
		return nil, nil, nil, err
	}
	encPayload, err := aesCBCEncrypt(encKey, encIV, plaintextTLLV)
	if err != nil {
		return nil, nil, nil, err
	}
	var lenField [16]byte
	binary.BigEndian.PutUint32(lenField[12:16], uint32(len(encPayload)))

	cmacIn := make([]byte, 0, SPCv3WrappedKeyLen+SPCv3CertHashLen+16+len(encPayload))
	cmacIn = append(cmacIn, wrapped...)
	cmacIn = append(cmacIn, certHash256[:]...)
	cmacIn = append(cmacIn, lenField[:]...)
	cmacIn = append(cmacIn, encPayload...)
	tag, err := ComputeSPCV3CMAC(intKey, cmacIn)
	if err != nil {
		return nil, nil, nil, err
	}

	raw := make([]byte, 0, 8+16+len(cmacIn)+SPCv3IntegrityTagLen)
	var hdr8 [8]byte
	binary.BigEndian.PutUint32(hdr8[0:4], SPCv3Version)
	binary.BigEndian.PutUint32(hdr8[4:8], SPCv3Reserved)
	raw = append(raw, hdr8[:]...)
	raw = append(raw, uuidBytes...)
	raw = append(raw, cmacIn...)
	raw = append(raw, tag...)
	return raw, mk, encIV, nil
}

// ParsedSPCV3 holds the decoded fields and verification status of an SPC v3 message.
type ParsedSPCV3 struct {
	Valid               bool
	Version             uint32
	Reserved            uint32
	ProtocolVersionUUID []byte
	WrappedKey          []byte
	CertHash256         []byte
	PayloadLength       uint32
	IntegrityTag        []byte
	MasterKey           []byte
	EncryptionKey       []byte
	DataIV              []byte
	IntegrityKey        []byte
	PlaintextTLLV       []byte
	Checks              map[string]bool
}

// ParseSPCV3Container parses and validates an SPC v3 container, optionally verifying
// CMAC and decrypting its plaintext TLLV payload when masterKey or privKey is supplied.
func ParseSPCV3Container(spcBytes, expectedCertDER, masterKey []byte, privKey *rsa.PrivateKey) (*ParsedSPCV3, error) {
	checks := make(map[string]bool)
	if len(spcBytes) < SPCv3MinLen {
		checks["min_length"] = false
		return &ParsedSPCV3{Valid: false, Checks: checks}, nil
	}
	checks["min_length"] = true

	ver := binary.BigEndian.Uint32(spcBytes[0:4])
	res := binary.BigEndian.Uint32(spcBytes[4:8])
	protoUUID := append([]byte(nil), spcBytes[8:24]...)
	wrapped := append([]byte(nil), spcBytes[24:280]...)
	certHash256 := append([]byte(nil), spcBytes[280:312]...)
	resPad := spcBytes[312:324]
	payloadLen := binary.BigEndian.Uint32(spcBytes[324:328])
	expectedTotal := SPCv3HeaderLen + int(payloadLen) + SPCv3IntegrityTagLen

	checks["version_is_3"] = ver == SPCv3Version
	checks["reserved_zero"] = res == SPCv3Reserved
	checks["protocol_version_uuid"] = bytes.Equal(protoUUID, SPCv3ProtocolVersionUUID[:])
	checks["reserved_pad_zero"] = bytes.Equal(resPad, make([]byte, 12))
	checks["payload_aligned_16"] = payloadLen > 0 && payloadLen%16 == 0
	checks["length_matches"] = len(spcBytes) == expectedTotal

	if len(expectedCertDER) > 0 {
		leaf, err := SelectLeafCert(expectedCertDER)
		if err != nil {
			return nil, err
		}
		wantHash := sha256.Sum256(leaf.DER)
		checks["cert_hash_matches"] = subtle.ConstantTimeCompare(certHash256, wantHash[:]) == 1
	}

	var encPayload, tag []byte
	if checks["length_matches"] {
		encPayload = spcBytes[SPCv3HeaderLen : SPCv3HeaderLen+int(payloadLen)]
		tag = append([]byte(nil), spcBytes[SPCv3HeaderLen+int(payloadLen):]...)
	}

	var mkResolved []byte
	if len(masterKey) > 0 {
		if len(masterKey) != 16 {
			return nil, fmt.Errorf("kotone: masterKey must be 16 bytes, got %d", len(masterKey))
		}
		mkResolved = append([]byte(nil), masterKey...)
	} else if privKey != nil && checks["length_matches"] {
		dec, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, privKey, wrapped, nil)
		if err == nil && len(dec) >= 16 {
			mkResolved = append([]byte(nil), dec[:16]...)
			checks["rsa_decrypt_ok"] = true
		} else {
			checks["rsa_decrypt_ok"] = false
		}
	}

	var encKey, encIV, intKey, plain []byte
	if len(mkResolved) == 16 && checks["length_matches"] && checks["payload_aligned_16"] {
		var err error
		encKey, encIV, intKey, err = DeriveSPCV3Keys(mkResolved)
		if err != nil {
			return nil, err
		}
		calcCMAC, err := ComputeSPCV3CMAC(intKey, spcBytes[24:SPCv3HeaderLen+int(payloadLen)])
		if err != nil {
			return nil, err
		}
		checks["cmac_valid"] = subtle.ConstantTimeCompare(calcCMAC, tag) == 1
		if checks["cmac_valid"] {
			plain, err = aesCBCDecrypt(encKey, encIV, encPayload)
			if err != nil {
				return nil, err
			}
		}
	}

	valid := true
	for _, ok := range checks {
		if !ok {
			valid = false
			break
		}
	}
	return &ParsedSPCV3{
		Valid:               valid,
		Version:             ver,
		Reserved:            res,
		ProtocolVersionUUID: protoUUID,
		WrappedKey:          wrapped,
		CertHash256:         certHash256,
		PayloadLength:       payloadLen,
		IntegrityTag:        tag,
		MasterKey:           mkResolved,
		EncryptionKey:       encKey,
		DataIV:              encIV,
		IntegrityKey:        intKey,
		PlaintextTLLV:       plain,
		Checks:              checks,
	}, nil
}

// ---- ExtDeviceAuthBlock and macOS DeviceIdentity codecs ----

// EncodeExtDeviceAuthValue encodes an 8-byte header (version, len(body)) + body.
func EncodeExtDeviceAuthValue(body []byte, version uint32) ([]byte, error) {
	if len(body) == 0 {
		return nil, errors.New("kotone: ext_device_auth body must not be empty")
	}
	if version == 0 {
		version = ExtDeviceAuthVersion
	}
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], version)
	binary.BigEndian.PutUint32(out[4:8], uint32(len(body)))
	copy(out[8:], body)
	return out, nil
}

// ExtDeviceAuthOptions configures EncodeExtDeviceAuthPlaintext / EncodeExtDeviceAuthBlock.
type ExtDeviceAuthOptions struct {
	CertSHA1        []byte
	CertDER         []byte
	Nonce           []byte
	SessionMaterial []byte
	PlaintextBody   []byte
	Flags           uint32 // 0 -> ExtDeviceAuthFlags
	AuthType        uint32 // 0 -> ExtDeviceAuthType
	Version         uint32 // 0 -> ExtDeviceAuthVersion
}

// DecodedExtDeviceAuth holds the decrypted fields of an 88-byte ExtDeviceAuthBlock.
type DecodedExtDeviceAuth struct {
	Version            uint32
	BodyLen            uint32
	Nonce              []byte
	Flags              uint32
	AuthType           uint32
	CertSHA1           []byte
	SessionMaterialLen uint32
	SessionMaterial    []byte
	PlaintextBody      []byte
}

// EncodeExtDeviceAuthPlaintext builds the 80-byte plaintext body of an ExtDeviceAuthBlock.
func EncodeExtDeviceAuthPlaintext(opts ExtDeviceAuthOptions) ([]byte, error) {
	nonce := opts.Nonce
	if len(nonce) == 0 {
		var err error
		nonce, err = fillRandom(rand.Reader, ExtDeviceAuthNonceLen)
		if err != nil {
			return nil, err
		}
	}
	if len(nonce) != ExtDeviceAuthNonceLen {
		return nil, fmt.Errorf("kotone: nonce must be %d bytes, got %d", ExtDeviceAuthNonceLen, len(nonce))
	}

	var digest []byte
	if len(opts.CertSHA1) > 0 {
		if len(opts.CertSHA1) != ExtDeviceAuthCertSHA1Len {
			return nil, fmt.Errorf("kotone: cert_sha1 must be %d bytes, got %d", ExtDeviceAuthCertSHA1Len, len(opts.CertSHA1))
		}
		digest = opts.CertSHA1
	} else if len(opts.CertDER) > 0 {
		if leaf, err := SelectLeafCert(opts.CertDER); err == nil {
			digest = leaf.SHA1[:]
		} else {
			certs, _, derr := splitDERCerts(opts.CertDER)
			if derr != nil || len(certs) == 0 {
				return nil, err
			}
			sum := sha1.Sum(certs[0])
			digest = sum[:]
		}
	} else {
		return nil, errors.New("kotone: either CertSHA1 or CertDER is required for ExtDeviceAuthBlock")
	}

	mat := opts.SessionMaterial
	if len(mat) == 0 {
		var err error
		mat, err = fillRandom(rand.Reader, ExtDeviceAuthSessionMaterialLen)
		if err != nil {
			return nil, err
		}
	}
	if len(mat) != ExtDeviceAuthSessionMaterialLen {
		return nil, fmt.Errorf("kotone: session_material must be %d bytes, got %d", ExtDeviceAuthSessionMaterialLen, len(mat))
	}

	flags := opts.Flags
	if flags == 0 {
		flags = ExtDeviceAuthFlags
	}
	authType := opts.AuthType
	if authType == 0 {
		authType = ExtDeviceAuthType
	}

	out := make([]byte, ExtDeviceAuthBodyLen)
	copy(out[0:16], nonce)
	binary.BigEndian.PutUint32(out[16:20], flags)
	binary.BigEndian.PutUint32(out[20:24], authType)
	copy(out[24:44], digest)
	binary.BigEndian.PutUint32(out[44:48], uint32(len(mat)))
	copy(out[48:80], mat)
	return out, nil
}

// EncodeExtDeviceAuthBlock encodes an 88-byte ExtDeviceAuthBlock (header + AES-128-CBC body).
func EncodeExtDeviceAuthBlock(opts ExtDeviceAuthOptions) ([]byte, error) {
	var bodyPlain []byte
	var err error
	if len(opts.PlaintextBody) > 0 {
		if len(opts.PlaintextBody) != ExtDeviceAuthBodyLen {
			return nil, fmt.Errorf("kotone: plaintext_body must be %d bytes, got %d", ExtDeviceAuthBodyLen, len(opts.PlaintextBody))
		}
		bodyPlain = opts.PlaintextBody
	} else {
		bodyPlain, err = EncodeExtDeviceAuthPlaintext(opts)
		if err != nil {
			return nil, err
		}
	}
	enc, err := aesCBCEncrypt(extAuthKey[:], extAuthIV[:], bodyPlain)
	if err != nil {
		return nil, err
	}
	return EncodeExtDeviceAuthValue(enc, opts.Version)
}

// DecodeExtDeviceAuthBlock decrypts and parses an 88-byte ExtDeviceAuthBlock.
func DecodeExtDeviceAuthBlock(raw []byte) (*DecodedExtDeviceAuth, error) {
	if len(raw) != ExtDeviceAuthTotalLen {
		return nil, fmt.Errorf("kotone: ExtDeviceAuthBlock must be 88 bytes, got %d", len(raw))
	}
	ver := binary.BigEndian.Uint32(raw[0:4])
	bodyLen := binary.BigEndian.Uint32(raw[4:8])
	if bodyLen != ExtDeviceAuthBodyLen {
		return nil, fmt.Errorf("kotone: ExtDeviceAuthBlock body length must be 80 bytes, got %d", bodyLen)
	}
	plain, err := aesCBCDecrypt(extAuthKey[:], extAuthIV[:], raw[8:])
	if err != nil {
		return nil, err
	}
	return &DecodedExtDeviceAuth{
		Version:            ver,
		BodyLen:            bodyLen,
		Nonce:              append([]byte(nil), plain[0:16]...),
		Flags:              binary.BigEndian.Uint32(plain[16:20]),
		AuthType:           binary.BigEndian.Uint32(plain[20:24]),
		CertSHA1:           append([]byte(nil), plain[24:44]...),
		SessionMaterialLen: binary.BigEndian.Uint32(plain[44:48]),
		SessionMaterial:    append([]byte(nil), plain[48:80]...),
		PlaintextBody:      plain,
	}, nil
}

// DecodedMacOSDeviceIdentity holds the fields of a 36-byte compact macOS DeviceIdentity TLLV.
type DecodedMacOSDeviceIdentity struct {
	Version         uint32
	Flags           uint32
	PlatformUUID    []byte
	PlatformUUIDStr string
	Reserved        [2]uint32
	OSVersion       uint32
}

// EncodeMacOSDeviceIdentityValue encodes the 36-byte compact macOS DeviceIdentity TLLV value.
func EncodeMacOSDeviceIdentityValue(platformUUID []byte, version, flags, osVersion uint32) ([]byte, error) {
	if len(platformUUID) != 16 {
		return nil, fmt.Errorf("kotone: platform_uuid must be 16 bytes, got %d", len(platformUUID))
	}
	if version == 0 {
		version = 1
	}
	out := make([]byte, MacOSDeviceIdentityLen)
	binary.BigEndian.PutUint32(out[0:4], version)
	binary.BigEndian.PutUint32(out[4:8], flags)
	copy(out[8:24], platformUUID)
	binary.BigEndian.PutUint32(out[32:36], osVersion)
	return out, nil
}

// EncodeMacOSDeviceIdentityFromUUID parses a canonical IOPlatformUUID string and encodes it.
func EncodeMacOSDeviceIdentityFromUUID(ioPlatformUUID string, version, flags, osVersion uint32) ([]byte, error) {
	clean := strings.ReplaceAll(strings.TrimSpace(ioPlatformUUID), "-", "")
	if len(clean) != 32 {
		return nil, errors.New("kotone: io_platform_uuid must be a valid UUID string")
	}
	raw, err := hex.DecodeString(clean)
	if err != nil || len(raw) != 16 {
		return nil, errors.New("kotone: io_platform_uuid must be a valid UUID string")
	}
	return EncodeMacOSDeviceIdentityValue(raw, version, flags, osVersion)
}

// DecodeMacOSDeviceIdentityValue decodes a 36-byte compact macOS DeviceIdentity TLLV value.
func DecodeMacOSDeviceIdentityValue(raw []byte) (*DecodedMacOSDeviceIdentity, error) {
	if len(raw) != MacOSDeviceIdentityLen {
		return nil, fmt.Errorf("kotone: device_identity must be 36 bytes, got %d", len(raw))
	}
	u := raw[8:24]
	uuidStr := strings.ToUpper(fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16]))
	return &DecodedMacOSDeviceIdentity{
		Version:         binary.BigEndian.Uint32(raw[0:4]),
		Flags:           binary.BigEndian.Uint32(raw[4:8]),
		PlatformUUID:    append([]byte(nil), u...),
		PlatformUUIDStr: uuidStr,
		Reserved:        [2]uint32{binary.BigEndian.Uint32(raw[24:28]), binary.BigEndian.Uint32(raw[28:32])},
		OSVersion:       binary.BigEndian.Uint32(raw[32:36]),
	}, nil
}

// EncodeWindowsExtContextValue encodes a Windows extension context (0xc7c67fdbaf10fb7e) TLLV value.
func EncodeWindowsExtContextValue(valueU64 uint64, magic, reserved uint32, trailing []byte) []byte {
	if magic == 0 {
		magic = WindowsExtContextMagic
	}
	out := make([]byte, 20+len(trailing))
	binary.BigEndian.PutUint32(out[0:4], magic)
	binary.BigEndian.PutUint32(out[4:8], reserved)
	binary.BigEndian.PutUint64(out[8:16], valueU64)
	binary.BigEndian.PutUint32(out[16:20], uint32(len(trailing)))
	copy(out[20:], trailing)
	return out
}

// ---- Configurable SPC TLLV Options ----

// SPCTLLVOptions configures SPC TLLV field alignment matching Kotone 0.2.0 client profiles.
type SPCTLLVOptions struct {
	SecurityLevel             uint64
	SecurityLevelKDL          uint32
	CapabilitiesLow           uint64
	CapabilitiesHigh          uint64
	ProtocolVersionUsed       uint32
	ProtocolVersionsSupported []uint32
	SupportedKeyFormats       []uint64
	DeviceType                *uint64
	DeviceOSVersion           uint32
	DeviceClass               uint32
	KextDenyListVersion       *uint32
	StreamingIndicator        *uint64
	WindowsExtFlags           *uint32
	WindowsExtContext         []byte
	ExtDeviceAuth             []byte
	DeviceIdentity            []byte
	R2V3                      []byte
	SKR1V3                    []byte
	MacOSPlatformExt          []byte
	AppleSiliconAttestation   []byte
	AppleSiliconChipID        []byte
}

func u64Ptr(v uint64) *uint64 { return &v }
func u32Ptr(v uint32) *uint32 { return &v }

// ReferenceClientTLLVOptions returns options aligned with the reference macOS/Main client profile.
func ReferenceClientTLLVOptions() SPCTLLVOptions {
	return SPCTLLVOptions{
		SecurityLevel:             SecurityLevelMain,
		CapabilitiesLow:           CapabilitiesMain,
		ProtocolVersionUsed:       1,
		ProtocolVersionsSupported: []uint32{1, 2},
		SupportedKeyFormats:       append([]uint64(nil), DefaultSupportedKeyFormats...),
		DeviceType:                u64Ptr(DeviceTypeMac),
		DeviceOSVersion:           0x000F0000,
		DeviceClass:               1,
	}
}

// WindowsClientTLLVOptions returns options aligned with the Windows desktop client SPC profile.
func WindowsClientTLLVOptions() SPCTLLVOptions {
	return SPCTLLVOptions{
		SecurityLevel:             SecurityLevelMain,
		CapabilitiesLow:           CapabilitiesMain,
		ProtocolVersionUsed:       1,
		ProtocolVersionsSupported: append([]uint32(nil), WindowsProtocolVersionsSupported...),
		SupportedKeyFormats:       append([]uint64(nil), WindowsSupportedKeyFormats...),
		DeviceType:                u64Ptr(DeviceTypeWindows),
		DeviceOSVersion:           0,
		DeviceClass:               1,
		WindowsExtFlags:           u32Ptr(0),
	}
}

// WindowsV3VideoTLLVOptions returns Windows Main/4K options for SPC v3 video requests.
func WindowsV3VideoTLLVOptions(protocolVersionUsed uint32, extDeviceAuth, deviceIdentity, r2V3, skR1V3, windowsExtContext []byte) SPCTLLVOptions {
	if protocolVersionUsed == 0 {
		protocolVersionUsed = 2
	}
	opts := WindowsClientTLLVOptions()
	opts.ProtocolVersionUsed = protocolVersionUsed
	opts.ExtDeviceAuth = extDeviceAuth
	opts.DeviceIdentity = deviceIdentity
	opts.R2V3 = r2V3
	opts.SKR1V3 = skR1V3
	opts.WindowsExtContext = windowsExtContext
	return opts
}

// MacOSClientTLLVOptions returns options aligned with the macOS desktop client SPC profile.
func MacOSClientTLLVOptions(mainProfile bool) SPCTLLVOptions {
	sec := SecurityLevelBaseline
	capLow := CapabilitiesBaseline
	if mainProfile {
		sec = SecurityLevelMain
		capLow = CapabilitiesMain
	}
	return SPCTLLVOptions{
		SecurityLevel:             sec,
		CapabilitiesLow:           capLow,
		ProtocolVersionUsed:       1,
		ProtocolVersionsSupported: append([]uint32(nil), MacOSProtocolVersionsSupported...),
		SupportedKeyFormats:       append([]uint64(nil), DefaultSupportedKeyFormats...),
		DeviceType:                u64Ptr(DeviceTypeMac),
		DeviceOSVersion:           0x001A0703,
		DeviceClass:               1,
		KextDenyListVersion:       u32Ptr(0),
	}
}

// BaselineTLLVOptions returns Baseline options matching legacy SPC v2 defaults.
func BaselineTLLVOptions() SPCTLLVOptions {
	return SPCTLLVOptions{
		SecurityLevel:             SecurityLevelBaseline,
		CapabilitiesLow:           CapabilitiesBaseline,
		ProtocolVersionUsed:       1,
		ProtocolVersionsSupported: []uint32{1},
	}
}

type tllvPair struct {
	tag uint64
	val []byte
}

func (o SPCTLLVOptions) toOverridesAndInsertions() (map[uint64][]byte, map[uint64][]tllvPair, []uint64, error) {
	if o.ProtocolVersionUsed == 0 {
		return nil, nil, nil, errors.New("kotone: protocol_version_used must be positive")
	}
	if len(o.ProtocolVersionsSupported) == 0 {
		return nil, nil, nil, errors.New("kotone: protocol_versions_supported must not be empty")
	}

	secBuf := make([]byte, 20)
	binary.BigEndian.PutUint32(secBuf[0:4], 1)
	binary.BigEndian.PutUint64(secBuf[8:16], o.SecurityLevel)
	binary.BigEndian.PutUint32(secBuf[16:20], o.SecurityLevelKDL)

	capBuf := make([]byte, 16)
	binary.BigEndian.PutUint64(capBuf[0:8], o.CapabilitiesHigh)
	binary.BigEndian.PutUint64(capBuf[8:16], o.CapabilitiesLow)

	pvuBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(pvuBuf, o.ProtocolVersionUsed)

	pvsBuf := make([]byte, 4*len(o.ProtocolVersionsSupported))
	for i, v := range o.ProtocolVersionsSupported {
		binary.BigEndian.PutUint32(pvsBuf[i*4:(i+1)*4], v)
	}

	overrides := map[uint64][]byte{
		TagSecurityLevelReport:       secBuf,
		TagClientCapabilities:        capBuf,
		TagProtocolVersionUsed:       pvuBuf,
		TagProtocolVersionsSupported: pvsBuf,
	}
	overrideOrder := []uint64{
		TagSecurityLevelReport,
		TagClientCapabilities,
		TagProtocolVersionUsed,
		TagProtocolVersionsSupported,
	}
	if o.DeviceType != nil {
		devBuf := make([]byte, 16)
		binary.BigEndian.PutUint64(devBuf[0:8], *o.DeviceType)
		binary.BigEndian.PutUint32(devBuf[8:12], o.DeviceOSVersion)
		binary.BigEndian.PutUint32(devBuf[12:16], o.DeviceClass)
		overrides[TagDeviceInfo] = devBuf
		overrideOrder = append(overrideOrder, TagDeviceInfo)
	}
	if o.StreamingIndicator != nil {
		siBuf := make([]byte, 8)
		binary.BigEndian.PutUint64(siBuf, *o.StreamingIndicator)
		overrides[TagStreamingIndicator] = siBuf
		overrideOrder = append(overrideOrder, TagStreamingIndicator)
	}
	if o.ExtDeviceAuth != nil {
		if len(o.ExtDeviceAuth) == 0 {
			return nil, nil, nil, errors.New("kotone: ext_device_auth must not be empty when configured")
		}
		overrides[TagExtDeviceAuthBlock] = append([]byte(nil), o.ExtDeviceAuth...)
		overrideOrder = append(overrideOrder, TagExtDeviceAuthBlock)
	}

	insertions := make(map[uint64][]tllvPair)
	if len(o.SupportedKeyFormats) > 0 {
		skf := make([]byte, 12+8*len(o.SupportedKeyFormats))
		binary.BigEndian.PutUint32(skf[0:4], 1)
		binary.BigEndian.PutUint32(skf[8:12], uint32(len(o.SupportedKeyFormats)))
		for i, tag := range o.SupportedKeyFormats {
			binary.BigEndian.PutUint64(skf[12+i*8:20+i*8], tag)
		}
		insertions[TagSecurityLevelReport] = append(insertions[TagSecurityLevelReport], tllvPair{TagSupportedKeyFormats, skf})
	}
	if o.WindowsExtContext != nil {
		if len(o.WindowsExtContext) == 0 {
			return nil, nil, nil, errors.New("kotone: windows_ext_context must not be empty when configured")
		}
		insertions[TagOfflineSync] = append(insertions[TagOfflineSync], tllvPair{TagWindowsExtContext, o.WindowsExtContext})
	}
	if o.DeviceIdentity != nil {
		if len(o.DeviceIdentity) == 0 {
			return nil, nil, nil, errors.New("kotone: device_identity must not be empty when configured")
		}
		insertions[TagDeviceInfo] = append(insertions[TagDeviceInfo], tllvPair{TagDeviceIdentity, o.DeviceIdentity})
	}
	if o.KextDenyListVersion != nil {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, *o.KextDenyListVersion)
		insertions[TagDeviceInfo] = append(insertions[TagDeviceInfo], tllvPair{TagKextDenyList, b})
	}
	if o.WindowsExtFlags != nil {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, *o.WindowsExtFlags)
		insertions[TagDeviceInfo] = append(insertions[TagDeviceInfo], tllvPair{TagWindowsExtFlags, b})
	}
	if o.MacOSPlatformExt != nil {
		if len(o.MacOSPlatformExt) != MacOSPlatformExtLen {
			return nil, nil, nil, fmt.Errorf("kotone: macos_platform_ext must be %d bytes", MacOSPlatformExtLen)
		}
		insertions[TagDeviceInfo] = append(insertions[TagDeviceInfo], tllvPair{TagMacOSPlatformExt, o.MacOSPlatformExt})
	}
	if o.AppleSiliconAttestation != nil {
		if len(o.AppleSiliconAttestation) == 0 {
			return nil, nil, nil, errors.New("kotone: apple_silicon_attestation must not be empty when configured")
		}
		insertions[TagDeviceInfo] = append(insertions[TagDeviceInfo], tllvPair{TagAppleSiliconAttestation, o.AppleSiliconAttestation})
	}
	if o.AppleSiliconChipID != nil {
		if len(o.AppleSiliconChipID) != AppleSiliconChipIDLen {
			return nil, nil, nil, fmt.Errorf("kotone: apple_silicon_chip_id must be %d bytes", AppleSiliconChipIDLen)
		}
		insertions[TagDeviceInfo] = append(insertions[TagDeviceInfo], tllvPair{TagAppleSiliconChipID, o.AppleSiliconChipID})
	}
	if o.R2V3 != nil {
		if len(o.R2V3) == 0 || len(o.R2V3) > R2V3MaxLen {
			return nil, nil, nil, fmt.Errorf("kotone: r2_v3 length must be 1..%d bytes", R2V3MaxLen)
		}
		insertions[TagR2] = append(insertions[TagR2], tllvPair{TagR2V3, o.R2V3})
	}
	if o.SKR1V3 != nil {
		if len(o.SKR1V3) == 0 || len(o.SKR1V3) > SKR1V3MaxLen {
			return nil, nil, nil, fmt.Errorf("kotone: sk_r1_v3 length must be 1..%d bytes", SKR1V3MaxLen)
		}
		insertions[TagR2] = append(insertions[TagR2], tllvPair{TagSKR1V3, o.SKR1V3})
	}
	return overrides, insertions, overrideOrder, nil
}

// TransformTLLVStream rewrites a plaintext TLLV stream by applying opts overrides and insertions.
func TransformTLLVStream(plaintextTLLV []byte, opts SPCTLLVOptions, rng io.Reader) ([]byte, error) {
	if rng == nil {
		rng = rand.Reader
	}
	blocks, err := parseTLLVStream(plaintextTLLV)
	if err != nil {
		return nil, err
	}
	overrides, insertions, overrideOrder, err := opts.toOverridesAndInsertions()
	if err != nil {
		return nil, err
	}

	packWithMin := func(tag uint64, val []byte, minTotal int) ([]byte, error) {
		total := align16Min(len(val))
		if minTotal > total {
			total = minTotal
		}
		if total%16 != 0 {
			total = align16Min(total)
		}
		return packTLLV(tag, val, total, rng)
	}

	var out []byte
	seen := make(map[uint64]bool, len(blocks)+len(overrides))
	for _, b := range blocks {
		seen[b.Tag] = true
		if ov, ok := overrides[b.Tag]; ok {
			blk, err := packWithMin(b.Tag, ov, b.Total)
			if err != nil {
				return nil, err
			}
			out = append(out, blk...)
		} else {
			hdr := make([]byte, 16)
			binary.BigEndian.PutUint64(hdr[0:8], b.Tag)
			binary.BigEndian.PutUint32(hdr[8:12], uint32(b.Total))
			binary.BigEndian.PutUint32(hdr[12:16], uint32(b.VLen))
			out = append(out, hdr...)
			out = append(out, b.Value...)
			out = append(out, b.Pad...)
		}
		for _, ins := range insertions[b.Tag] {
			if !seen[ins.tag] {
				blk, err := packWithMin(ins.tag, ins.val, 0)
				if err != nil {
					return nil, err
				}
				out = append(out, blk...)
				seen[ins.tag] = true
			}
		}
	}
	for _, tag := range overrideOrder {
		if !seen[tag] {
			blk, err := packWithMin(tag, overrides[tag], 0)
			if err != nil {
				return nil, err
			}
			out = append(out, blk...)
			seen[tag] = true
		}
	}
	for _, anchor := range []uint64{TagSecurityLevelReport, TagOfflineSync, TagDeviceInfo, TagR2} {
		for _, ins := range insertions[anchor] {
			if !seen[ins.tag] {
				blk, err := packWithMin(ins.tag, ins.val, 0)
				if err != nil {
					return nil, err
				}
				out = append(out, blk...)
				seen[ins.tag] = true
			}
		}
	}
	return out, nil
}

// BuildSPCV3Video builds an SPC v3 video container message aligned with Windows Main/4K client options.
func BuildSPCV3Video(req SPCRequest) (*SPCArtifact, error) {
	if req.TLLVOptions == nil {
		opts := WindowsV3VideoTLLVOptions(2, nil, nil, nil, nil, nil)
		req.TLLVOptions = &opts
	}
	req.ContainerVersion = SPCv3Version
	return BuildSPC(req)
}

// InspectedTLLV describes one parsed TLLV entry returned by InspectSPC.
type InspectedTLLV struct {
	Index      int    `json:"index"`
	Offset     int    `json:"offset"`
	Tag        uint64 `json:"tag"`
	TagHex     string `json:"tag_hex"`
	Name       string `json:"name"`
	IsSemantic bool   `json:"is_semantic"`
	Total      int    `json:"total"`
	VLen       int    `json:"vlen"`
	Value      []byte `json:"-"`
	ValueHex   string `json:"value_hex"`
}

// SPCInspection summarizes an inspected SPC v2 or v3 container and its optional decrypted TLLV blocks.
type SPCInspection struct {
	Valid      bool            `json:"valid"`
	Version    uint32          `json:"version"`
	TotalLen   int             `json:"total_len"`
	PayloadLen int             `json:"payload_len"`
	Decrypted  bool            `json:"decrypted"`
	DataIV     []byte          `json:"-"`
	CertHash   []byte          `json:"-"`
	Blocks     []InspectedTLLV `json:"blocks,omitempty"`
}

// InspectSPC parses an SPC v2 or v3 message and optionally decrypts its TLLV blocks
// when spck/masterKey or privKey is supplied.
func InspectSPC(spcBytes, expectedCertDER, spck []byte, privKey *rsa.PrivateKey) (*SPCInspection, error) {
	if len(spcBytes) < 4 {
		return nil, errors.New("kotone: SPC buffer too short")
	}
	ver := binary.BigEndian.Uint32(spcBytes[0:4])
	var (
		valid      bool
		payloadLen int
		dataIV     []byte
		certHash   []byte
		plain      []byte
	)
	if ver == SPCv3Version {
		p, err := ParseSPCV3Container(spcBytes, expectedCertDER, spck, privKey)
		if err != nil {
			return nil, err
		}
		valid = p.Valid
		payloadLen = int(p.PayloadLength)
		dataIV = p.DataIV
		certHash = p.CertHash256
		plain = p.PlaintextTLLV
	} else {
		p, err := parseSPCContainer(spcBytes, expectedCertDER, spck, privKey)
		if err != nil {
			return nil, err
		}
		valid = true
		payloadLen = int(p.PayloadLen)
		dataIV = p.DataIV
		certHash = p.CertHash
		plain = p.PlaintextTLLV
	}
	out := &SPCInspection{
		Valid:      valid,
		Version:    ver,
		TotalLen:   len(spcBytes),
		PayloadLen: payloadLen,
		Decrypted:  len(plain) > 0,
		DataIV:     dataIV,
		CertHash:   certHash,
	}
	if len(plain) > 0 {
		blocks, err := parseTLLVStream(plain)
		if err != nil {
			return nil, err
		}
		out.Blocks = make([]InspectedTLLV, len(blocks))
		for i, b := range blocks {
			out.Blocks[i] = InspectedTLLV{
				Index:      b.Index,
				Offset:     b.Offset,
				Tag:        b.Tag,
				TagHex:     fmt.Sprintf("0x%016x", b.Tag),
				Name:       b.Name,
				IsSemantic: b.IsSemantic,
				Total:      b.Total,
				VLen:       b.VLen,
				Value:      b.Value,
				ValueHex:   hex.EncodeToString(b.Value),
			}
		}
	}
	return out, nil
}
