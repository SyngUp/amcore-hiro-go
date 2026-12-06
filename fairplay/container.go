package fairplay

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	SPCv2Version   uint32 = 2
	SPCv2Reserved  uint32 = 0
	SPCv2HeaderLen        = 304

	lenDataIV     = 16
	lenSPCK       = 16
	lenWrappedKey = 256
	lenCertHash   = 20
)

// LeafCertInfo holds the selected RSA-2048 leaf certificate from an FPS bundle.
type LeafCertInfo struct {
	Index     int
	Offset    int
	DER       []byte
	SHA1      [20]byte
	Cert      *x509.Certificate
	PublicKey *rsa.PublicKey
}

// splitDERCerts splits one or more concatenated X.509 DER certificates.
func splitDERCerts(bundle []byte) ([][]byte, []int, error) {
	if len(bundle) == 0 {
		return nil, nil, errors.New("kotone: empty certificate buffer")
	}
	var certs [][]byte
	var offsets []int
	off := 0
	total := len(bundle)
	for off < total {
		if off+2 > total || bundle[off] != 0x30 {
			return nil, nil, fmt.Errorf("kotone: expected ASN.1 SEQUENCE (0x30) at offset %d", off)
		}
		lenByte := bundle[off+1]
		var elemLen int
		if lenByte&0x80 != 0 {
			numOctets := int(lenByte & 0x7F)
			if numOctets == 0 || numOctets > 4 || off+2+numOctets > total {
				return nil, nil, fmt.Errorf("kotone: invalid DER length at offset %d", off)
			}
			bodyLen := 0
			for i := 0; i < numOctets; i++ {
				bodyLen = (bodyLen << 8) | int(bundle[off+2+i])
			}
			elemLen = 2 + numOctets + bodyLen
		} else {
			elemLen = 2 + int(lenByte)
		}
		if elemLen <= 2 || off+elemLen > total {
			return nil, nil, fmt.Errorf("kotone: DER certificate at offset %d extends beyond buffer", off)
		}
		certs = append(certs, bundle[off:off+elemLen])
		offsets = append(offsets, off)
		off += elemLen
	}
	return certs, offsets, nil
}

// SelectLeafCert selects the RSA-2048 leaf certificate from a single DER or concatenated bundle.
func SelectLeafCert(bundle []byte) (*LeafCertInfo, error) {
	raws, offsets, err := splitDERCerts(bundle)
	if err != nil {
		return nil, err
	}
	var chosen *LeafCertInfo
	for i, raw := range raws {
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			return nil, fmt.Errorf("kotone: parse X.509 cert[%d]: %w", i, err)
		}
		pub, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok || pub.N.BitLen() != 2048 {
			continue
		}
		chosen = &LeafCertInfo{
			Index:     i,
			Offset:    offsets[i],
			DER:       append([]byte(nil), raw...),
			SHA1:      sha1.Sum(raw),
			Cert:      cert,
			PublicKey: pub,
		}
	}
	if chosen == nil {
		return nil, errors.New("kotone: no RSA-2048 leaf certificate found in bundle")
	}
	return chosen, nil
}

// buildSPCContainer wraps a 16-byte-aligned plaintext TLLV stream into an SPC v2 message.
func buildSPCContainer(tllvBytes, certDER, spck, dataIV []byte) ([]byte, error) {
	if len(tllvBytes) == 0 || len(tllvBytes)%16 != 0 {
		return nil, fmt.Errorf("kotone: tllv length %d must be positive multiple of 16", len(tllvBytes))
	}
	var err error
	if spck == nil {
		spck, err = fillRandom(rand.Reader, lenSPCK)
		if err != nil {
			return nil, err
		}
	}
	if dataIV == nil {
		dataIV, err = fillRandom(rand.Reader, lenDataIV)
		if err != nil {
			return nil, err
		}
	}
	if len(spck) != lenSPCK || len(dataIV) != lenDataIV {
		return nil, errors.New("kotone: spck and dataIV must be 16 bytes each")
	}
	leaf, err := SelectLeafCert(certDER)
	if err != nil {
		return nil, err
	}
	wrappedKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, leaf.PublicKey, spck, nil)
	if err != nil {
		return nil, fmt.Errorf("kotone: RSA-OAEP wrap SPCK: %w", err)
	}
	if len(wrappedKey) != lenWrappedKey {
		return nil, fmt.Errorf("kotone: unexpected wrappedKey length %d", len(wrappedKey))
	}
	payload, err := aesCBCEncrypt(spck, dataIV, tllvBytes)
	if err != nil {
		return nil, err
	}
	out := make([]byte, SPCv2HeaderLen+len(payload))
	binary.BigEndian.PutUint32(out[0x00:0x04], SPCv2Version)
	binary.BigEndian.PutUint32(out[0x04:0x08], SPCv2Reserved)
	copy(out[0x08:0x18], dataIV)
	copy(out[0x18:0x118], wrappedKey)
	copy(out[0x118:0x12C], leaf.SHA1[:])
	binary.BigEndian.PutUint32(out[0x12C:0x130], uint32(len(payload)))
	copy(out[0x130:], payload)
	return out, nil
}

// parsedSPCContainer holds the validated fields of a parsed SPC v2 message.
type parsedSPCContainer struct {
	Version       uint32
	Reserved      uint32
	DataIV        []byte
	WrappedKey    []byte
	CertHash      []byte
	PayloadLen    uint32
	Payload       []byte
	UnwrappedSPCK []byte
	PlaintextTLLV []byte
}

// parseSPCContainer parses and validates an SPC v2 container.
func parseSPCContainer(data, expectedCertDER, spck []byte, privKey *rsa.PrivateKey) (*parsedSPCContainer, error) {
	if len(data) < SPCv2HeaderLen {
		return nil, fmt.Errorf("kotone: SPC buffer too short (%d < %d)", len(data), SPCv2HeaderLen)
	}
	version := binary.BigEndian.Uint32(data[0x00:0x04])
	reserved := binary.BigEndian.Uint32(data[0x04:0x08])
	dataIV := append([]byte(nil), data[0x08:0x18]...)
	wrappedKey := append([]byte(nil), data[0x18:0x118]...)
	certHash := append([]byte(nil), data[0x118:0x12C]...)
	payloadLen := binary.BigEndian.Uint32(data[0x12C:0x130])
	payload := append([]byte(nil), data[0x130:]...)

	if version != SPCv2Version {
		return nil, fmt.Errorf("kotone: unsupported SPC version %d", version)
	}
	if reserved != SPCv2Reserved {
		return nil, fmt.Errorf("kotone: non-zero SPC reserved field %d", reserved)
	}
	if payloadLen == 0 || payloadLen%16 != 0 {
		return nil, fmt.Errorf("kotone: invalid SPC payload length %d", payloadLen)
	}
	if int(payloadLen) != len(payload) {
		return nil, fmt.Errorf("kotone: SPC payload length mismatch (%d != %d)", payloadLen, len(payload))
	}
	if len(expectedCertDER) > 0 {
		leaf, err := SelectLeafCert(expectedCertDER)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(certHash, leaf.SHA1[:]) {
			return nil, errors.New("kotone: SPC certHash does not match leaf certificate")
		}
	}

	var unwrapped []byte
	if privKey != nil {
		var err error
		unwrapped, err = rsa.DecryptOAEP(sha256.New(), rand.Reader, privKey, wrappedKey, nil)
		if err != nil {
			return nil, fmt.Errorf("kotone: RSA-OAEP unwrap SPCK: %w", err)
		}
		if len(unwrapped) != lenSPCK {
			return nil, fmt.Errorf("kotone: unwrapped SPCK length %d != 16", len(unwrapped))
		}
		if len(spck) > 0 && !bytes.Equal(unwrapped, spck) {
			return nil, errors.New("kotone: unwrapped SPCK mismatch")
		}
	}

	decryptKey := unwrapped
	if decryptKey == nil {
		decryptKey = spck
	}
	var plain []byte
	if len(decryptKey) > 0 {
		var err error
		plain, err = aesCBCDecrypt(decryptKey, dataIV, payload)
		if err != nil {
			return nil, err
		}
	}

	return &parsedSPCContainer{
		Version:       version,
		Reserved:      reserved,
		DataIV:        dataIV,
		WrappedKey:    wrappedKey,
		CertHash:      certHash,
		PayloadLen:    payloadLen,
		Payload:       payload,
		UnwrappedSPCK: unwrapped,
		PlaintextTLLV: plain,
	}, nil
}
