package widevine

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// Public PKCS#1 verification key from the Widevine ROOT DrmCertificate
// (pywidevine 1.9.0, Cdm.root_cert.public_key). Never trust a signer from the wire.
const rootPublicKey = "MIIBigKCAYEAtP45w2WQA9s8EZcJ6GjN8sNem/LnTSOxENuHZd/c+581oFcDU0z2bTV9pnjbszbSP5xAqZUmcn+4vmbfxSGYeBUWaF0vRg5Dy4qEOav7sDWAIr40I4urU1ty7Eu1SGlTPkdf/Qn9p3YTjw+S1kzfrnaputkiEKmdcUXW1+EZJYWcU5qX64TXzKiIgiBwJiD9fkBQJ+Ilk2+8PnKg+sG9KbRNglzBtMuccn6w6YoXPhlj/P2CSCu3sjO5fexLuokfJ7ibiEiEqhiSDmX1yGwR/2s25HQ0yowzsfm4jrTmEuACmHlSXkUz/xHc68NTunxgGhE9APvSt6ow+k9eSHdbF9x172/SGW3cvn+weI/cgmBMv+QpBl5pjDkTrRQl7Rmy8p8Bgg1WRIjINewfEbMk4FkNN+RHPOpLf5cxHIF8lIpMfWgVhP+lCP0Y5+cr5EcnEhG4I+xYkzysEtKIbUE9xf4c3Ln41FE+B+UDb6cS6BL3tc6mllU/eLRkglDSM1+RAgMBAAE="

type serviceCertificate struct {
	provider string
	serial   []byte
	key      *rsa.PublicKey
	expires  int64
}

// ServiceCertificateChallenge returns a SERVICE_CERTIFICATE_REQUEST to send
// to the license service before creating a privacy-mode session.
func ServiceCertificateChallenge() []byte { return encode(field{1, 4}) }

// WithServiceCertificate returns a copy that encrypts ClientIdentification
// for every session. raw must be a root-signed RSA SignedDrmCertificate or
// SERVICE_CERTIFICATE SignedMessage. expectedProvider must come from trusted
// configuration. An invalid or expired certificate never enables fallback.
func (d *Device) WithServiceCertificate(raw []byte, expectedProvider string) (*Device, error) {
	der, err := base64.StdEncoding.DecodeString(rootPublicKey)
	if err != nil {
		return nil, err
	}
	root, err := x509.ParsePKCS1PublicKey(der)
	if err != nil {
		return nil, err
	}
	return d.withServiceCertificate(raw, expectedProvider, root)
}

func (d *Device) withServiceCertificate(raw []byte, provider string, root *rsa.PublicKey) (*Device, error) {
	if d == nil || d.key == nil {
		return nil, errors.New("widevine: nil device")
	}
	cert, err := verifyServiceCertificate(raw, provider, root)
	if err != nil {
		return nil, fmt.Errorf("widevine: service certificate: %w", err)
	}
	copyDevice := *d
	copyDevice.SerialNumber = bytes.Clone(d.SerialNumber)
	copyDevice.service = cert
	return &copyDevice, nil
}

func verifyServiceCertificate(raw []byte, provider string, root *rsa.PublicKey) (*serviceCertificate, error) {
	if len(raw) > 64<<10 {
		return nil, errors.New("message too large")
	}
	signed, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if typ, ok := signed.numberOf(1); ok {
		body, ok := signed.bytesOf(2)
		if typ != 5 || !ok || len(signed[1]) != 1 || len(signed[2]) != 1 {
			return nil, errors.New("invalid SignedMessage")
		}
		signed, err = decode(body)
		if err != nil {
			return nil, err
		}
	}
	data, _ := signed.bytesOf(1)
	signature, _ := signed.bytesOf(2)
	hash, hasHash := signed.numberOf(4)
	if len(signed[1]) != 1 || len(signed[2]) != 1 || len(data) == 0 || len(signed[3]) != 0 ||
		(len(signed[4]) != 0 && (!hasHash || len(signed[4]) != 1 || hash > 1)) {
		return nil, errors.New("expected direct RSA-PSS-SHA1 root signature")
	}
	digest := sha1.Sum(data)
	if err := rsa.VerifyPSS(root, crypto.SHA1, digest[:], signature, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}); err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	cert, err := decode(data)
	if err != nil {
		return nil, err
	}
	for _, n := range []int{1, 2, 3, 4, 7, 9, 12} {
		if len(cert[n]) > 1 {
			return nil, fmt.Errorf("duplicate certificate field %d", n)
		}
	}
	typ, _ := cert.numberOf(1)
	serial, _ := cert.bytesOf(2)
	id, _ := cert.bytesOf(7)
	if typ != 3 || len(serial) != 16 || provider == "" || !utf8.Valid(id) || string(id) != provider {
		return nil, errors.New("invalid service identity or provider mismatch")
	}
	if alg, _ := cert.numberOf(9); (len(cert[9]) != 0 && alg != 1) || len(cert[11]) != 0 {
		return nil, errors.New("expected single RSA key")
	}
	if len(cert[8]) > 0 {
		allowed := false
		for _, usage := range cert[8] {
			// Repeated enums may mix scalar and packed records. Validate
			// the entire field even after finding a permitted service.
			if usage.fixed {
				return nil, errors.New("invalid wire type for service types")
			}
			if usage.isNum {
				allowed = allowed || usage.num == 1 || usage.num == 2
				continue
			}
			for packed := usage.bytes; len(packed) > 0; {
				v, n := binary.Uvarint(packed)
				if n <= 0 {
					return nil, errors.New("invalid packed service types")
				}
				allowed = allowed || v == 1 || v == 2
				packed = packed[n:]
			}
		}
		if !allowed {
			return nil, errors.New("certificate does not allow license service")
		}
	}
	now := time.Now().Unix()
	created, ok := cert.numberOf(3)
	expires, hasExpiry := cert.numberOf(12)
	if !ok || created > uint64(now) || (len(cert[12]) != 0 && !hasExpiry) || expires > 1<<32-1 || (expires != 0 && int64(expires) <= now) {
		return nil, errors.New("invalid validity period")
	}
	der, _ := cert.bytesOf(4)
	key, err := parseRSAPublicKey(der)
	if err != nil || key.N.BitLen() < 2048 || key.N.BitLen() > 8192 {
		return nil, errors.New("invalid RSA encryption key")
	}
	return &serviceCertificate{provider, bytes.Clone(serial), key, int64(expires)}, nil
}

func (c *serviceCertificate) encrypt(clientID []byte, now time.Time) ([]byte, error) {
	if c.expires != 0 && now.Unix() >= c.expires {
		return nil, errors.New("expired service certificate")
	}
	var key, iv [aes.BlockSize]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(iv[:]); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(clientID)%aes.BlockSize
	encrypted := append(bytes.Clone(clientID), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(encrypted, encrypted)
	wrapped, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, c.key, key[:], nil)
	if err != nil {
		return nil, err
	}
	return encode(field{1, c.provider}, field{2, c.serial}, field{3, encrypted}, field{4, iv[:]}, field{5, wrapped}), nil
}
