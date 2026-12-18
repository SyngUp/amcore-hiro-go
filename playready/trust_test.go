package playready

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"testing"
)

func testChain(parts ...[]byte) []byte {
	out := bytes.Clone(parts[0][:20])
	for _, p := range parts {
		out = append(out, p[20:]...)
	}
	binary.BigEndian.PutUint32(out[8:], uint32(len(out)))
	binary.BigEndian.PutUint32(out[16:], uint32(len(parts)))
	return out
}

func testCertificate(t *testing.T, typ uint32, key, issuer *ecdsa.PrivateKey, usages ...uint32) []byte {
	t.Helper()
	return buildTestBCertChain(t, 3000, typ, ManufacturerInfo{}, []testCertKeySpec{{&key.PublicKey, usages}}, issuer)
}

func TestBCertChainTrust(t *testing.T) {
	root, issuer, group, device := genP256(t), genP256(t), genP256(t), genP256(t)
	top := testCertificate(t, CertTypeIssuer, issuer, root, KeyUsageIssuerLink, KeyUsageIssuerDevice)
	parent := testCertificate(t, CertTypeIssuer, group, issuer, KeyUsageIssuerDevice)
	leaf := testCertificate(t, CertTypeDevice, device, group, KeyUsageSign)
	chain := testChain(leaf, parent, top)
	if c, err := parseBCertChain(chain, &root.PublicKey); err != nil || len(c.Certificates) != 3 {
		t.Fatalf("verify chain: %v", err)
	}
	if _, err := VerifyBCertChain(chain); err == nil {
		t.Fatal("accepted unknown root")
	}
	for name, raw := range map[string][]byte{
		"wrong order":       testChain(leaf, top, parent),
		"cut short":         testChain(leaf, parent),
		"too deep":          testChain(leaf, parent, top, top, top, top, top),
		"unexpected parent": testChain(leaf, testCertificate(t, CertTypeDevice, group, issuer, KeyUsageIssuerDevice), top),
		"wrong issuer":      testChain(leaf, testCertificate(t, CertTypeIssuer, genP256(t), issuer, KeyUsageIssuerDevice), top),
		"wrong usage":       testChain(leaf, testCertificate(t, CertTypeIssuer, group, issuer, KeyUsageSign), top),
		"trailing":          append(bytes.Clone(chain), 0),
		"self signed":       testCertificate(t, CertTypeDevice, device, device, KeyUsageSign),
	} {
		if _, err := parseBCertChain(raw, &root.PublicKey); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, offset := range []int{19, 35, 44, len(leaf) - 135, len(leaf) - 120, len(leaf) + 24, len(chain) - 120} {
		mutated := bytes.Clone(chain)
		mutated[offset] ^= 1
		if _, err := parseBCertChain(mutated, &root.PublicKey); err == nil {
			t.Errorf("accepted mutation at %d", offset)
		}
	}
	expired := bytes.Clone(leaf)
	binary.BigEndian.PutUint32(expired[20+16+8+60:], 1)
	end := len(expired) - 144
	sig, err := signECDSARaw(group, expired[20:end])
	if err != nil {
		t.Fatal(err)
	}
	copy(expired[end+12:], sig)
	if _, err := parseBCertChain(testChain(expired, parent, top), &root.PublicKey); err == nil {
		t.Fatal("accepted expired certificate")
	}
}

func TestBCertExtension(t *testing.T) {
	key := genP256(t)
	pub := append([]byte{0, 1, 2, 0, 0, 0, 0, 0}, encodeP256Point(&key.PublicKey)...)
	record := appendBCertObj(nil, 1, 14, []byte{0, 0, 0, 3, 1, 2, 3, 0})
	sig, err := signECDSARaw(key, record)
	if err != nil {
		t.Fatal(err)
	}
	data := appendBCertObj(record, 1, 13, append([]byte{0, 1, 0, 64}, sig...))
	if !verifyExtension(pub, data) {
		t.Fatal("rejected signed hardware ID")
	}
	data[12] ^= 1
	if verifyExtension(pub, data) {
		t.Fatal("accepted modified hardware ID")
	}
}
