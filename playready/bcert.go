package playready

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// PlayReady Security Level values carried in BCERT BasicInfo objects.
const (
	SecurityLevel150  uint32 = 150
	SecurityLevel2000 uint32 = 2000
	SecurityLevel3000 uint32 = 3000
)

// BCERT certificate types.
const (
	CertTypePC            uint32 = 1
	CertTypeDevice        uint32 = 2
	CertTypeDomain        uint32 = 3
	CertTypeIssuer        uint32 = 4
	CertTypeCRLSigner     uint32 = 5
	CertTypeService       uint32 = 6
	CertTypeSilverLight   uint32 = 7
	CertTypeApplication   uint32 = 8
	CertTypeMetering      uint32 = 9
	CertTypeKeyFileSigner uint32 = 10
	CertTypeServer        uint32 = 11
	CertTypeLicenseSigner uint32 = 12
)

// BCERT object type tags.
const (
	bcertObjBasic        uint16 = 0x0001
	bcertObjKey          uint16 = 0x0006
	bcertObjManufacturer uint16 = 0x0007
	bcertObjSignature    uint16 = 0x0008
)

// BCERT key usage flags.
const (
	KeyUsageSign         uint32 = 1
	KeyUsageEncryptKey   uint32 = 2
	KeyUsageSignCRL      uint32 = 3
	KeyUsageIssuerAll    uint32 = 4
	KeyUsageIssuerIndiv  uint32 = 5
	KeyUsageIssuerDevice uint32 = 6
	KeyUsageIssuerLink   uint32 = 7
)

// BCertKey holds one ECC-P256 public key entry inside a BCERT Key object.
type BCertKey struct {
	KeyType   uint16
	Flags     uint32
	PublicKey *ecdsa.PublicKey
	Usages    []uint32
}

// HasUsage reports whether k declares the given usage code.
func (k BCertKey) HasUsage(usage uint32) bool {
	for _, u := range k.Usages {
		if u == usage {
			return true
		}
	}
	return false
}

// ManufacturerInfo holds vendor metadata extracted from a BCERT Manufacturer
// object.
type ManufacturerInfo struct {
	Manufacturer string
	ModelName    string
	ModelNumber  string
}

// BCert represents a single PlayReady Binary Certificate within a chain.
type BCert struct {
	Version        uint32
	CertID         []byte
	SecurityLevel  uint32
	CertType       uint32
	ExpirationDate uint32
	ClientID       []byte
	Manufacturer   ManufacturerInfo
	Keys           []BCertKey
	Signature      []byte
	IssuerKey      *ecdsa.PublicKey
}

// BCertChain represents a parsed PlayReady Binary Certificate Chain ("CHAI").
type BCertChain struct {
	Version      uint32
	Flags        uint32
	Certificates []BCert
}

// Leaf returns the leaf certificate (index 0) of the chain, or nil if empty.
func (c *BCertChain) Leaf() *BCert {
	if c == nil || len(c.Certificates) == 0 {
		return nil
	}
	return &c.Certificates[0]
}

// ParseBCertChain parses a binary PlayReady certificate chain ("CHAI" header
// followed by one or more "CERT" binary certificates).
func ParseBCertChain(raw []byte) (*BCertChain, error) {
	if len(raw) < 20 {
		return nil, errors.New("playready: BCERT chain too short")
	}
	if string(raw[0:4]) != "CHAI" {
		return nil, fmt.Errorf("playready: invalid BCERT chain magic %q", raw[0:4])
	}
	version := binary.BigEndian.Uint32(raw[4:8])
	totalLen := int(binary.BigEndian.Uint32(raw[8:12]))
	flags := binary.BigEndian.Uint32(raw[12:16])
	certCount := int(binary.BigEndian.Uint32(raw[16:20]))
	if totalLen < 20 || totalLen > len(raw) {
		return nil, fmt.Errorf("playready: invalid BCERT chain length %d (have %d)", totalLen, len(raw))
	}
	if certCount <= 0 {
		return nil, errors.New("playready: BCERT chain has zero certificates")
	}

	at := 20
	certs := make([]BCert, 0, certCount)
	for i := 0; i < certCount; i++ {
		if at+16 > totalLen {
			return nil, fmt.Errorf("playready: truncated BCERT header at index %d", i)
		}
		if string(raw[at:at+4]) != "CERT" {
			return nil, fmt.Errorf("playready: invalid BCERT magic %q at index %d", raw[at:at+4], i)
		}
		certTotalLen := int(binary.BigEndian.Uint32(raw[at+8 : at+12]))
		if certTotalLen < 16 || at+certTotalLen > totalLen {
			return nil, fmt.Errorf("playready: invalid BCERT length %d at index %d", certTotalLen, i)
		}
		cert, err := parseBCert(raw[at : at+certTotalLen])
		if err != nil {
			return nil, fmt.Errorf("playready: BCERT[%d]: %w", i, err)
		}
		certs = append(certs, cert)
		at += certTotalLen
	}
	return &BCertChain{
		Version:      version,
		Flags:        flags,
		Certificates: certs,
	}, nil
}

func parseBCert(raw []byte) (BCert, error) {
	version := binary.BigEndian.Uint32(raw[4:8])
	signedLen := int(binary.BigEndian.Uint32(raw[12:16]))
	if signedLen < 16 || signedLen > len(raw) {
		return BCert{}, fmt.Errorf("invalid signed_length %d", signedLen)
	}
	cert := BCert{Version: version}
	hasBasic := false
	for at := 16; at < len(raw); {
		if at+8 > len(raw) {
			return BCert{}, errors.New("truncated BCERT object header")
		}
		objType := binary.BigEndian.Uint16(raw[at+2 : at+4])
		objLen := int(binary.BigEndian.Uint32(raw[at+4 : at+8]))
		if objLen < 8 || at+objLen > len(raw) {
			return BCert{}, fmt.Errorf("invalid BCERT object 0x%04x length %d", objType, objLen)
		}
		payload := raw[at+8 : at+objLen]
		at += objLen

		switch objType {
		case bcertObjBasic:
			if len(payload) < 80 {
				return BCert{}, errors.New("truncated BasicInfo object")
			}
			cert.CertID = bytes.Clone(payload[0:16])
			cert.SecurityLevel = binary.BigEndian.Uint32(payload[16:20])
			// payload[20:24] flags
			cert.CertType = binary.BigEndian.Uint32(payload[24:28])
			// payload[28:60] digest value (32 bytes)
			cert.ExpirationDate = binary.BigEndian.Uint32(payload[60:64])
			cert.ClientID = bytes.Clone(payload[64:80])
			hasBasic = true
		case bcertObjKey:
			keys, err := parseBCertKeys(payload)
			if err != nil {
				return BCert{}, err
			}
			cert.Keys = append(cert.Keys, keys...)
		case bcertObjManufacturer:
			mfg, err := parseBCertManufacturer(payload)
			if err != nil {
				return BCert{}, err
			}
			cert.Manufacturer = mfg
		case bcertObjSignature:
			sig, issuerKey, err := parseBCertSignature(payload)
			if err != nil {
				return BCert{}, err
			}
			cert.Signature = sig
			cert.IssuerKey = issuerKey
		}
	}
	if !hasBasic {
		return BCert{}, errors.New("missing BasicInfo object")
	}
	return cert, nil
}

func parseBCertKeys(payload []byte) ([]BCertKey, error) {
	if len(payload) < 4 {
		return nil, errors.New("truncated Key object")
	}
	count := int(binary.BigEndian.Uint32(payload[0:4]))
	at := 4
	keys := make([]BCertKey, 0, count)
	for i := 0; i < count; i++ {
		if at+8 > len(payload) {
			return nil, errors.New("truncated BCERT key entry header")
		}
		keyType := binary.BigEndian.Uint16(payload[at : at+2])
		keyLenBits := int(binary.BigEndian.Uint16(payload[at+2 : at+4]))
		flags := binary.BigEndian.Uint32(payload[at+4 : at+8])
		at += 8

		// Microsoft PlayReady BCERT encodes ECC-256 public key length as 512 bits
		// (64 bytes for X||Y), while some generators write 256 bits.
		keyBytes := keyLenBits / 8
		if keyType == 1 && keyLenBits == 256 {
			keyBytes = p256PointSize
		}
		if keyBytes <= 0 || at+keyBytes+4 > len(payload) {
			return nil, fmt.Errorf("invalid BCERT key length %d bits", keyLenBits)
		}
		keyRaw := payload[at : at+keyBytes]
		at += pad4(keyBytes)
		if at+4 > len(payload) {
			return nil, errors.New("truncated BCERT key usage count")
		}
		usageCount := int(binary.BigEndian.Uint32(payload[at : at+4]))
		at += 4
		if usageCount < 0 || at+usageCount*4 > len(payload) {
			return nil, errors.New("truncated BCERT key usages")
		}
		usages := make([]uint32, usageCount)
		for j := 0; j < usageCount; j++ {
			usages[j] = binary.BigEndian.Uint32(payload[at : at+4])
			at += 4
		}

		var pub *ecdsa.PublicKey
		if keyType == 1 {
			var err error
			pub, err = decodeP256Point(keyRaw)
			if err != nil {
				return nil, fmt.Errorf("BCERT key[%d]: %w", i, err)
			}
		}
		keys = append(keys, BCertKey{
			KeyType:   keyType,
			Flags:     flags,
			PublicKey: pub,
			Usages:    usages,
		})
	}
	return keys, nil
}

func parseBCertManufacturer(payload []byte) (ManufacturerInfo, error) {
	if len(payload) < 4 {
		return ManufacturerInfo{}, errors.New("truncated Manufacturer object")
	}
	at := 4 // skip flags
	readPaddedStr := func() (string, error) {
		if at+4 > len(payload) {
			return "", errors.New("truncated Manufacturer string length")
		}
		n := int(binary.BigEndian.Uint32(payload[at : at+4]))
		at += 4
		padded := pad4(n)
		if n < 0 || at+padded > len(payload) {
			return "", errors.New("truncated Manufacturer string data")
		}
		s := strings.TrimRight(string(payload[at:at+n]), "\x00")
		at += padded
		return s, nil
	}
	mfg, err := readPaddedStr()
	if err != nil {
		return ManufacturerInfo{}, err
	}
	model, err := readPaddedStr()
	if err != nil {
		return ManufacturerInfo{}, err
	}
	num, err := readPaddedStr()
	if err != nil {
		return ManufacturerInfo{}, err
	}
	return ManufacturerInfo{
		Manufacturer: mfg,
		ModelName:    model,
		ModelNumber:  num,
	}, nil
}

func parseBCertSignature(payload []byte) ([]byte, *ecdsa.PublicKey, error) {
	if len(payload) < 4 {
		return nil, nil, errors.New("truncated Signature object")
	}
	sigLen := int(binary.BigEndian.Uint16(payload[2:4]))
	at := 4
	if sigLen == 0 || at+pad4(sigLen)+4 > len(payload) {
		return nil, nil, errors.New("truncated Signature bytes")
	}
	sig := bytes.Clone(payload[at : at+sigLen])
	at += pad4(sigLen)
	keyLenBits := int(binary.BigEndian.Uint32(payload[at : at+4]))
	at += 4
	keyBytes := keyLenBits / 8
	if keyLenBits == 256 {
		keyBytes = p256PointSize
	}
	if keyBytes != p256PointSize || at+keyBytes > len(payload) {
		return nil, nil, errors.New("invalid Signature issuer key")
	}
	issuerKey, err := decodeP256Point(payload[at : at+keyBytes])
	if err != nil {
		return nil, nil, err
	}
	return sig, issuerKey, nil
}

func pad4(n int) int {
	if r := n % 4; r != 0 {
		return n + (4 - r)
	}
	return n
}
