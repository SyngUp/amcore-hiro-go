package playready

import (
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Microsoft PlayReady public root issuer (X || Y), independently of the
// server encryption key. See pyplayready 0.8.5 MSPlayReadyRootIssuerPubKey.
var rootIssuer = func() *ecdsa.PublicKey {
	b, err := hex.DecodeString("864d61cff2256e422c568b3c28001cfb3e1527658584ba0521b79b1828d936de" +
		"1d826a8fc3e6e7fa7a90d5ca2946f1f64a2efb9f5dcffe7e434eb44293fac5ab")
	if err != nil {
		panic(err)
	}
	k, err := decodeP256Point(b)
	if err != nil {
		panic(err)
	}
	return k
}()

// VerifyBCertChain parses a CHAI blob and checks all signatures, issuer
// relationships, expiration and the Microsoft root. Callers must also check
// the leaf's type and key usage for their operation. No revocation lookup.
func VerifyBCertChain(raw []byte) (*BCertChain, error) {
	return parseBCertChain(raw, rootIssuer)
}

// VerifyCertificateChain authenticates the original device chain. ParsePRD
// alone only checks its structure and local key pairing.
func (d *Device) VerifyCertificateChain() error {
	if d == nil {
		return errors.New("playready: nil device")
	}
	chain, err := VerifyBCertChain(d.rawCertChain)
	if err != nil {
		return err
	}
	leaf := chain.Leaf()
	if leaf.CertType != CertTypeDevice {
		return errors.New("playready: expected device certificate")
	}
	var sign, encrypt bool
	for _, key := range leaf.Keys {
		if key.PublicKey == nil {
			continue
		}
		sign = sign || key.HasUsage(KeyUsageSign) && key.PublicKey.Equal(&d.signingKey.PublicKey)
		encrypt = encrypt || key.HasUsage(KeyUsageEncryptKey) && key.PublicKey.Equal(&d.encryptionKey.PublicKey)
	}
	if !sign || !encrypt {
		return errors.New("playready: device key binding incomplete")
	}
	return nil
}

func verifyIssuers(certs []BCert, root *ecdsa.PublicKey) error {
	now := time.Now().Unix()
	for i, c := range certs {
		if int64(c.ExpirationDate) <= now {
			return fmt.Errorf("playready: BCERT[%d] expired", i)
		}
		if i+1 == len(certs) {
			if !c.IssuerKey.Equal(root) {
				return errors.New("playready: untrusted BCERT root issuer")
			}
			break
		}
		parent := certs[i+1]
		if parent.CertType != CertTypeIssuer || parent.SecurityLevel < c.SecurityLevel {
			return fmt.Errorf("playready: invalid issuer for BCERT[%d]", i)
		}
		matched := false
		for _, key := range parent.Keys {
			if key.PublicKey != nil && key.PublicKey.Equal(c.IssuerKey) && mayIssue(key, c.CertType) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("playready: no authorized issuer key for BCERT[%d]", i)
		}
	}
	return nil
}

func mayIssue(k BCertKey, child uint32) bool {
	if k.HasUsage(KeyUsageIssuerAll) {
		return true
	}
	switch child {
	case CertTypeIssuer:
		return k.HasUsage(KeyUsageIssuerLink)
	case CertTypeDevice:
		return k.HasUsage(KeyUsageIssuerDevice)
	case CertTypeServer:
		return k.HasUsage(KeyUsageIssuerServer)
	case CertTypeLicenseSigner:
		return k.HasUsage(KeyUsageIssuerLicenseSigner)
	default:
		return false
	}
}

// An optional hardware ID record is authenticated separately with a key
// inside the issuer-signed prefix. Only accept the single-record layout.
func verifyExtension(key, data []byte) bool {
	be := binary.BigEndian
	if len(key) != 72 || be.Uint16(key) != 1 || be.Uint16(key[2:]) != 512 || len(data) < 12+76 {
		return false
	}
	pub, err := decodeP256Point(key[8:])
	if err != nil {
		return false
	}
	n := len(data) - 76
	record, sig := data[:n], data[n:]
	size := int(be.Uint32(record[8:]))
	if be.Uint16(record[2:]) != 14 || int(be.Uint32(record[4:])) != n || size < 0 || size > n-12 || pad4(size) != n-12 {
		return false
	}
	if be.Uint16(sig[2:]) != 13 || be.Uint32(sig[4:]) != 76 || be.Uint16(sig[8:]) != 1 || be.Uint16(sig[10:]) != 64 {
		return false
	}
	return verifyECDSARaw(pub, record, sig[12:])
}
