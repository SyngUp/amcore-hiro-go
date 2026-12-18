package playready

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
)

// XMR object flags.
const (
	xmrFlagMustUnderstand uint16 = 0x0001
	xmrFlagContainer      uint16 = 0x0002
)

// XMR object type identifiers.
const (
	xmrObjOuterContainer       uint16 = 0x0001
	xmrObjGlobalPolicy         uint16 = 0x0002
	xmrObjPlaybackPolicy       uint16 = 0x0004
	xmrObjKeyMaterialContainer uint16 = 0x0009
	xmrObjContentKey           uint16 = 0x000A
	xmrObjSignature            uint16 = 0x000B
	xmrObjECCDeviceKey         uint16 = 0x002A
	xmrObjAuxKey               uint16 = 0x0051
)

// XMR ContentKey key_type values.
const (
	KeyTypeAESCTR      uint16 = 0x0001
	KeyTypeRC4         uint16 = 0x0002
	KeyTypeAESECB      uint16 = 0x0003
	KeyTypeCocktail    uint16 = 0x0004
	KeyTypeAESCBC      uint16 = 0x0005
	KeyTypeKeyExchange uint16 = 0x0006
)

// XMR ContentKey cipher_type values.
const (
	CipherRSA1024            uint16 = 0x0001
	CipherChainedLicense     uint16 = 0x0002
	CipherECC256             uint16 = 0x0003
	CipherECC256WithKZ       uint16 = 0x0004
	CipherTEETransient       uint16 = 0x0005
	CipherECC256ViaSymmetric uint16 = 0x0006
)

// xmrMagicConstantZero is the protocol constant XORed with the wrapped key
// during PlayReady's ECC-256-via-symmetric content key unwrap.
var xmrMagicConstantZero = []byte{
	0x7e, 0xe9, 0xed, 0x4a, 0xf7, 0x73, 0x22, 0x4f,
	0x00, 0xb8, 0xea, 0x7e, 0xfb, 0x02, 0x7c, 0xbb,
}

// Key holds one decrypted PlayReady content key extracted from an XMR license.
type Key struct {
	KID          []byte // canonical 16-byte UUID (big-endian)
	KIDString    string // hyphenated UUID string
	Key          []byte // 16-byte content encryption key (CK)
	IntegrityKey []byte // 16-byte content integrity key (CI)
	KeyType      uint16 // e.g. KeyTypeAESCTR, KeyTypeAESCBC
	CipherType   uint16 // e.g. CipherECC256, CipherECC256ViaSymmetric
}

type xmrContentKey struct {
	kidLE      []byte
	keyType    uint16
	cipherType uint16
	encrypted  []byte
}

type xmrScan struct {
	contentKeys []xmrContentKey
	deviceKey   *ecdsa.PublicKey
	auxKey      []byte
	signature   []byte
	sigOffset   int
}

// ParseXMR parses a binary PlayReady XMR license and decrypts its ECC-P256
// ElGamal-wrapped content keys using encKey.
func ParseXMR(raw []byte, encKey *ecdsa.PrivateKey) ([]Key, error) {
	return parseXMR(raw, encKey, false)
}

func parseXMR(raw []byte, encKey *ecdsa.PrivateKey, allowPadding bool) ([]Key, error) {
	if encKey == nil {
		return nil, errors.New("playready: nil encryption private key")
	}
	if len(raw) < 24 {
		return nil, errors.New("playready: XMR license too short")
	}
	if string(raw[0:4]) != "XMR\x00" {
		return nil, fmt.Errorf("playready: invalid XMR magic %q", raw[0:4])
	}
	version := binary.BigEndian.Uint32(raw[4:8])
	if version < 1 || version > 3 {
		return nil, fmt.Errorf("playready: unsupported XMR version %d", version)
	}
	// bytes 8..24: 16-byte rights_id

	scan := &xmrScan{sigOffset: -1}
	if err := walkXMRObjects(raw[24:], 24, allowPadding, scan); err != nil {
		return nil, err
	}
	if len(scan.contentKeys) == 0 {
		return nil, errors.New("playready: XMR license contains no content keys")
	}
	if scan.deviceKey == nil {
		return nil, errors.New("playready: XMR license missing ECCDeviceKey object")
	}
	if !scan.deviceKey.Equal(&encKey.PublicKey) {
		return nil, errors.New("playready: XMR ECCDeviceKey does not match device encryption key")
	}
	if scan.signature == nil {
		return nil, errors.New("playready: XMR license missing Signature object")
	}
	if scan.sigOffset < 0 || scan.sigOffset > len(raw) {
		return nil, errors.New("playready: invalid XMR signature offset")
	}

	keys := make([]Key, 0, len(scan.contentKeys))
	for _, ck := range scan.contentKeys {
		key, err := decryptXMRContentKey(raw[:scan.sigOffset], scan, ck, encKey)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func walkXMRObjects(data []byte, base int, allowPadding bool, scan *xmrScan) error {
	for at := 0; at < len(data); {
		// Only the legacy raw transport permits whitespace after a complete
		// top-level object. The MAC itself may end in a whitespace byte.
		if allowPadding && scan.signature != nil && len(bytes.TrimSpace(data[at:])) == 0 {
			return nil
		}
		if at+8 > len(data) {
			return errors.New("playready: truncated XMR object header")
		}
		flags := binary.BigEndian.Uint16(data[at : at+2])
		objType := binary.BigEndian.Uint16(data[at+2 : at+4])
		objLen := int(binary.BigEndian.Uint32(data[at+4 : at+8]))
		if objLen < 8 || objLen > len(data)-at {
			return fmt.Errorf("playready: invalid XMR object 0x%04x length %d", objType, objLen)
		}
		payload := data[at+8 : at+objLen]
		objAbs := base + at
		at += objLen

		if flags&xmrFlagContainer != 0 || objType == xmrObjOuterContainer || objType == xmrObjKeyMaterialContainer || objType == xmrObjPlaybackPolicy {
			if err := walkXMRObjects(payload, objAbs+8, false, scan); err != nil {
				return err
			}
			continue
		}

		switch objType {
		case xmrObjECCDeviceKey:
			if len(payload) < 4 {
				return errors.New("playready: truncated XMR ECCDeviceKey object")
			}
			curveType := binary.BigEndian.Uint16(payload[0:2])
			keyLen := int(binary.BigEndian.Uint16(payload[2:4]))
			if curveType != 1 || keyLen != p256PointSize || 4+keyLen > len(payload) {
				return errors.New("playready: unsupported XMR ECCDeviceKey parameters")
			}
			devPub, err := decodeP256Point(payload[4 : 4+keyLen])
			if err != nil {
				return fmt.Errorf("playready: XMR ECCDeviceKey: %w", err)
			}
			scan.deviceKey = devPub
		case xmrObjContentKey:
			k, err := parseXMRContentKey(payload)
			if err != nil {
				return err
			}
			scan.contentKeys = append(scan.contentKeys, k)
		case xmrObjAuxKey:
			k, err := parseXMRAuxKey(payload)
			if err != nil {
				return err
			}
			if scan.auxKey == nil {
				scan.auxKey = k
			}
		case xmrObjSignature:
			if len(payload) < 4 {
				return errors.New("playready: truncated XMR Signature object")
			}
			sigLen := int(binary.BigEndian.Uint16(payload[2:4]))
			if sigLen != 16 || 4+sigLen > len(payload) {
				return errors.New("playready: invalid XMR Signature length")
			}
			if scan.signature == nil {
				scan.signature = bytes.Clone(payload[4 : 4+sigLen])
				scan.sigOffset = objAbs
			}
		}
	}
	return nil
}

func parseXMRAuxKey(payload []byte) ([]byte, error) {
	if len(payload) < 2 {
		return nil, errors.New("playready: truncated XMR AuxKey object")
	}
	count := int(binary.BigEndian.Uint16(payload[0:2]))
	at := 2
	if count <= 0 {
		return nil, errors.New("playready: XMR AuxKey object has no keys")
	}
	for i := 0; i < count; i++ {
		if at+4+16 > len(payload) {
			return nil, errors.New("playready: truncated XMR AuxKey entry")
		}
		if i == 0 {
			return bytes.Clone(payload[at+4 : at+20]), nil
		}
		at += 20
	}
	return nil, errors.New("playready: XMR AuxKey object has no keys")
}

func parseXMRContentKey(payload []byte) (xmrContentKey, error) {
	if len(payload) < 22 {
		return xmrContentKey{}, errors.New("playready: truncated XMR ContentKey object")
	}
	keyLen := int(binary.BigEndian.Uint16(payload[20:22]))
	if keyLen == 0 || 22+keyLen > len(payload) {
		return xmrContentKey{}, errors.New("playready: truncated XMR ContentKey encrypted payload")
	}
	return xmrContentKey{
		kidLE:      bytes.Clone(payload[0:16]),
		keyType:    binary.BigEndian.Uint16(payload[16:18]),
		cipherType: binary.BigEndian.Uint16(payload[18:20]),
		encrypted:  bytes.Clone(payload[22 : 22+keyLen]),
	}, nil
}

func decryptXMRContentKey(prefix []byte, scan *xmrScan, ck xmrContentKey, encKey *ecdsa.PrivateKey) (Key, error) {
	switch ck.cipherType {
	case CipherECC256, CipherECC256WithKZ, CipherECC256ViaSymmetric:
	default:
		return Key{}, fmt.Errorf("playready: unsupported XMR cipher_type 0x%04x", ck.cipherType)
	}
	if len(ck.encrypted) < 128 {
		return Key{}, errors.New("playready: truncated XMR ElGamal ciphertext")
	}
	decrypted, err := elgamalDecrypt(encKey, ck.encrypted[:128])
	if err != nil {
		return Key{}, fmt.Errorf("playready: unwrap XMR content key: %w", err)
	}
	if len(decrypted) != 32 {
		return Key{}, errors.New("playready: unexpected XMR decrypted key length")
	}
	ci := decrypted[:16]
	contentKey := decrypted[16:32]

	if scan.auxKey != nil {
		ci = deinterleaveEven(decrypted)
		contentKey = deinterleaveOdd(decrypted)
	}
	if ck.cipherType == CipherECC256ViaSymmetric {
		if scan.auxKey == nil {
			return Key{}, errors.New("playready: ECC_256_VIA_SYMMETRIC license missing AuxKey object")
		}
		if len(ck.encrypted) < 176 {
			return Key{}, errors.New("playready: truncated XMR symmetric wrapped content key")
		}
		ck0 := contentKey
		rgbKey := xorBytes(ck0, xmrMagicConstantZero)
		contentKeyPrime, err := aesECBEncrypt(ck0, rgbKey)
		if err != nil {
			return Key{}, err
		}
		uplinkXKey, err := aesECBEncrypt(contentKeyPrime, scan.auxKey)
		if err != nil {
			return Key{}, err
		}
		secondaryKey, err := aesECBEncrypt(ck0, ck.encrypted[128:144])
		if err != nil {
			return Key{}, err
		}
		leaf := ck.encrypted[144:176]
		leaf, err = aesECBEncrypt(uplinkXKey, leaf)
		if err != nil {
			return Key{}, err
		}
		leaf, err = aesECBEncrypt(secondaryKey, leaf)
		if err != nil {
			return Key{}, err
		}
		ci = leaf[:16]
		contentKey = leaf[16:32]
	}

	wantMAC, err := aesCMAC(ci, prefix)
	if err != nil {
		return Key{}, err
	}
	if !bytes.Equal(wantMAC, scan.signature) {
		return Key{}, errors.New("playready: XMR integrity signature mismatch")
	}

	kid := SwapGUIDEndian(ck.kidLE)
	return Key{
		KID:          kid,
		KIDString:    FormatUUID(kid),
		Key:          bytes.Clone(contentKey),
		IntegrityKey: bytes.Clone(ci),
		KeyType:      ck.keyType,
		CipherType:   ck.cipherType,
	}, nil
}

func deinterleaveEven(b []byte) []byte {
	out := make([]byte, 16)
	for i := range out {
		out[i] = b[2*i]
	}
	return out
}

func deinterleaveOdd(b []byte) []byte {
	out := make([]byte, 16)
	for i := range out {
		out[i] = b[2*i+1]
	}
	return out
}

func xorBytes(a, b []byte) []byte {
	out := make([]byte, len(a))
	for i := range a {
		if i < len(b) {
			out[i] = a[i] ^ b[i]
		} else {
			out[i] = a[i]
		}
	}
	return out
}
