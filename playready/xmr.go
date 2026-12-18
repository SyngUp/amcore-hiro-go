package playready

import (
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
	xmrObjKeyMaterialContainer uint16 = 0x0009
	xmrObjContentKey           uint16 = 0x000A
	xmrObjSignature            uint16 = 0x000B
	xmrObjECCDeviceKey         uint16 = 0x002A
)

// XMR ContentKey key_type values.
const (
	KeyTypeAESCTR   uint16 = 0x0001
	KeyTypeRC4      uint16 = 0x0002
	KeyTypeAESECB   uint16 = 0x0003
	KeyTypeCocktail uint16 = 0x0005
	KeyTypeAESCBC   uint16 = 0x0006
)

// XMR ContentKey cipher_type values.
const (
	CipherECC256             uint16 = 0x0001
	CipherECC256ViaSymmetric uint16 = 0x0002
	CipherECC256WithKZ       uint16 = 0x0003
	CipherChainedLicense     uint16 = 0x0004
)

// Key holds one decrypted PlayReady content key extracted from an XMR license.
type Key struct {
	KID          []byte // canonical 16-byte UUID (big-endian)
	KIDString    string // hyphenated UUID string
	Key          []byte // 16-byte content encryption key (CK)
	IntegrityKey []byte // 16-byte content integrity key (CI)
	KeyType      uint16 // e.g. KeyTypeAESCTR, KeyTypeAESCBC
	CipherType   uint16 // e.g. CipherECC256
}

// ParseXMR parses a binary PlayReady XMR license and decrypts its ECC-P256
// ElGamal-wrapped content keys using encKey.
func ParseXMR(raw []byte, encKey *ecdsa.PrivateKey) ([]Key, error) {
	if encKey == nil {
		return nil, errors.New("playready: nil encryption private key")
	}
	if len(raw) < 24 {
		return nil, errors.New("playready: XMR license too short")
	}
	if string(raw[0:4]) != "XMR " {
		return nil, fmt.Errorf("playready: invalid XMR magic %q", raw[0:4])
	}
	version := binary.BigEndian.Uint32(raw[4:8])
	if version < 1 || version > 3 {
		return nil, fmt.Errorf("playready: unsupported XMR version %d", version)
	}
	// bytes 8..24: 16-byte rights_id

	var keys []Key
	if err := walkXMRObjects(raw[24:], encKey, &keys); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("playready: XMR license contains no content keys")
	}
	return keys, nil
}

func walkXMRObjects(data []byte, encKey *ecdsa.PrivateKey, keys *[]Key) error {
	for at := 0; at < len(data); {
		if at+8 > len(data) {
			return errors.New("playready: truncated XMR object header")
		}
		flags := binary.BigEndian.Uint16(data[at : at+2])
		objType := binary.BigEndian.Uint16(data[at+2 : at+4])
		objLen := int(binary.BigEndian.Uint32(data[at+4 : at+8]))
		if objLen < 8 || at+objLen > len(data) {
			return fmt.Errorf("playready: invalid XMR object 0x%04x length %d", objType, objLen)
		}
		payload := data[at+8 : at+objLen]
		at += objLen

		if flags&xmrFlagContainer != 0 || objType == xmrObjOuterContainer || objType == xmrObjKeyMaterialContainer {
			if err := walkXMRObjects(payload, encKey, keys); err != nil {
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
			if !devPub.Equal(&encKey.PublicKey) {
				return errors.New("playready: XMR ECCDeviceKey does not match device encryption key")
			}
		case xmrObjContentKey:
			k, err := parseXMRContentKey(payload, encKey)
			if err != nil {
				return err
			}
			*keys = append(*keys, k)
		}
	}
	return nil
}

func parseXMRContentKey(payload []byte, encKey *ecdsa.PrivateKey) (Key, error) {
	if len(payload) < 22 {
		return Key{}, errors.New("playready: truncated XMR ContentKey object")
	}
	kidUUID := SwapGUIDEndian(payload[0:16])
	keyType := binary.BigEndian.Uint16(payload[16:18])
	cipherType := binary.BigEndian.Uint16(payload[18:20])
	keyLen := int(binary.BigEndian.Uint16(payload[20:22]))
	if 22+keyLen > len(payload) {
		return Key{}, errors.New("playready: truncated XMR ContentKey encrypted payload")
	}
	encPayload := payload[22 : 22+keyLen]

	if cipherType != CipherECC256 {
		return Key{}, fmt.Errorf("playready: unsupported XMR cipher_type 0x%04x", cipherType)
	}
	plain, err := elgamalDecrypt(encKey, encPayload)
	if err != nil {
		return Key{}, fmt.Errorf("playready: unwrap XMR content key: %w", err)
	}
	return Key{
		KID:          kidUUID,
		KIDString:    FormatUUID(kidUUID),
		IntegrityKey: append([]byte(nil), plain[:16]...),
		Key:          append([]byte(nil), plain[16:32]...),
		KeyType:      keyType,
		CipherType:   cipherType,
	}, nil
}
