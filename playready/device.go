package playready

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// SystemID is the 16-byte PlayReady DRM system UUID
// (9a04f079-9840-4286-ab92-e65be0885f95).
var SystemID = [16]byte{
	0x9a, 0x04, 0xf0, 0x79, 0x98, 0x40, 0x42, 0x86,
	0xab, 0x92, 0xe6, 0x5b, 0xe0, 0x88, 0x5f, 0x95,
}

// SystemIDString is the hyphenated string form of [SystemID].
const SystemIDString = "9a04f079-9840-4286-ab92-e65be0885f95"

// Device holds a parsed PlayReady Device (.prd v2 or v3): its
// BCERT certificate chain, security level, manufacturer metadata, and ECC-P256
// private keys. A Device is immutable and safe for concurrent use.
type Device struct {
	Version       uint8
	SecurityLevel uint32
	Manufacturer  string
	ModelName     string
	ModelNumber   string
	CertChain     *BCertChain

	rawCertChain  []byte
	groupKey      *ecdsa.PrivateKey
	encryptionKey *ecdsa.PrivateKey
	signingKey    *ecdsa.PrivateKey
}

// EncryptionPublicKey returns the device's ECC-P256 encryption public key.
func (d *Device) EncryptionPublicKey() *ecdsa.PublicKey {
	if d == nil || d.encryptionKey == nil {
		return nil
	}
	return &d.encryptionKey.PublicKey
}

// SigningPublicKey returns the device's ECC-P256 signing public key.
func (d *Device) SigningPublicKey() *ecdsa.PublicKey {
	if d == nil || d.signingKey == nil {
		return nil
	}
	return &d.signingKey.PublicKey
}

// ParsePRDBase64 decodes a base64-encoded PlayReady Device (.prd v2/v3) blob.
func ParsePRDBase64(b64 string) (*Device, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("playready: decode base64 device: %w", err)
	}
	return ParsePRD(raw)
}

// ParsePRD parses and validates a binary PlayReady Device (.prd) v2 or v3 blob:
//
// Version 2:
//
//	bytes 0..2: "PRD" magic
//	byte  3:    version (2)
//	next 4:     uint32be group_certificate_length, followed by BCERT chain
//	next 96:    encryption_key (ECC-P256 private scalar slot)
//	next 96:    signing_key (ECC-P256 private scalar slot)
//
// Version 3:
//
//	bytes 0..2: "PRD" magic
//	byte  3:    version (3)
//	next 96:    group_key (ECC-P256 private scalar slot)
//	next 96:    encryption_key (ECC-P256 private scalar slot)
//	next 96:    signing_key (ECC-P256 private scalar slot)
//	next 4:     uint32be group_certificate_length, followed by BCERT chain
//
// ParsePRD parses the embedded BCERT chain, validates the security level
// (SL150/SL2000/SL3000), and verifies that the ECC-P256 private key(s) match
// the leaf certificate's public key(s). Call [Device.VerifyCertificateChain]
// to authenticate the chain before use.
func ParsePRD(raw []byte) (*Device, error) {
	if len(raw) < 8 || raw[0] != 'P' || raw[1] != 'R' || raw[2] != 'D' {
		return nil, errors.New("playready: invalid PRD header")
	}
	version := raw[3]

	var (
		groupKey      *ecdsa.PrivateKey
		encryptionKey *ecdsa.PrivateKey
		signingKey    *ecdsa.PrivateKey
		certRaw       []byte
		err           error
	)

	switch version {
	case 2:
		certLen := int(binary.BigEndian.Uint32(raw[4:8]))
		if certLen <= 0 || 8+certLen+2*prdScalarSize != len(raw) {
			return nil, errors.New("playready: invalid PRD v2 length")
		}
		certRaw = bytes.Clone(raw[8 : 8+certLen])
		at := 8 + certLen
		if encryptionKey, err = parseECCScalar96(raw[at : at+prdScalarSize]); err != nil {
			return nil, fmt.Errorf("playready: parse v2 encryption_key: %w", err)
		}
		at += prdScalarSize
		if signingKey, err = parseECCScalar96(raw[at : at+prdScalarSize]); err != nil {
			return nil, fmt.Errorf("playready: parse v2 signing_key: %w", err)
		}
	case 3:
		const hdr = 4 + 3*prdScalarSize + 4
		if len(raw) < hdr {
			return nil, errors.New("playready: truncated PRD v3 device")
		}
		at := 4
		if groupKey, err = parseECCScalar96(raw[at : at+prdScalarSize]); err != nil {
			return nil, fmt.Errorf("playready: parse v3 group_key: %w", err)
		}
		at += prdScalarSize
		if encryptionKey, err = parseECCScalar96(raw[at : at+prdScalarSize]); err != nil {
			return nil, fmt.Errorf("playready: parse v3 encryption_key: %w", err)
		}
		at += prdScalarSize
		if signingKey, err = parseECCScalar96(raw[at : at+prdScalarSize]); err != nil {
			return nil, fmt.Errorf("playready: parse v3 signing_key: %w", err)
		}
		at += prdScalarSize
		certLen := int(binary.BigEndian.Uint32(raw[at : at+4]))
		at += 4
		if certLen <= 0 || at+certLen != len(raw) {
			return nil, errors.New("playready: invalid PRD v3 certificate length")
		}
		certRaw = bytes.Clone(raw[at : at+certLen])
	default:
		return nil, fmt.Errorf("playready: unsupported PRD version %d", version)
	}

	chain, err := ParseBCertChain(certRaw)
	if err != nil {
		return nil, err
	}
	leaf := chain.Leaf()
	if leaf == nil {
		return nil, errors.New("playready: empty BCERT chain")
	}
	switch leaf.SecurityLevel {
	case SecurityLevel150, SecurityLevel2000, SecurityLevel3000:
	default:
		return nil, fmt.Errorf("playready: unsupported security level SL%d", leaf.SecurityLevel)
	}
	if err := verifyLeafCertKeys(leaf, groupKey, encryptionKey, signingKey); err != nil {
		return nil, err
	}

	return &Device{
		Version:       version,
		SecurityLevel: leaf.SecurityLevel,
		Manufacturer:  leaf.Manufacturer.Manufacturer,
		ModelName:     leaf.Manufacturer.ModelName,
		ModelNumber:   leaf.Manufacturer.ModelNumber,
		CertChain:     chain,
		rawCertChain:  certRaw,
		groupKey:      groupKey,
		encryptionKey: encryptionKey,
		signingKey:    signingKey,
	}, nil
}

func verifyLeafCertKeys(leaf *BCert, groupKey, encryptionKey, signingKey *ecdsa.PrivateKey) error {
	if len(leaf.Keys) == 0 {
		return errors.New("playready: leaf BCERT contains no public keys")
	}
	matched := 0
	for _, k := range leaf.Keys {
		if k.PublicKey == nil {
			continue
		}
		if k.HasUsage(KeyUsageEncryptKey) {
			if !k.PublicKey.Equal(&encryptionKey.PublicKey) {
				return errors.New("playready: leaf BCERT encryption public key does not match device encryption_key")
			}
			matched++
			continue
		}
		if k.HasUsage(KeyUsageSign) {
			if k.PublicKey.Equal(&signingKey.PublicKey) {
				matched++
				continue
			}
			// Group/issuer leaf certs in PRD v3 may bind their signing key to group_key.
			if groupKey != nil && k.PublicKey.Equal(&groupKey.PublicKey) {
				matched++
				continue
			}
			return errors.New("playready: leaf BCERT signing public key does not match device signing_key")
		}
		if groupKey != nil && k.PublicKey.Equal(&groupKey.PublicKey) {
			matched++
		}
	}
	if matched == 0 {
		return errors.New("playready: no device private key matches leaf BCERT public keys")
	}
	return nil
}
