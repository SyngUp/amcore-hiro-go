package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"unicode/utf16"
)

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func genP256(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	return k
}

func encodeECCSlot96(priv *ecdsa.PrivateKey, includePub bool) []byte {
	slot := make([]byte, prdScalarSize)
	priv.D.FillBytes(slot[:32])
	if includePub {
		copy(slot[32:], encodeP256Point(&priv.PublicKey))
	}
	return slot
}

func appendBCertObj(dst []byte, flags, objType uint16, payload []byte) []byte {
	dst = binary.BigEndian.AppendUint16(dst, flags)
	dst = binary.BigEndian.AppendUint16(dst, objType)
	dst = binary.BigEndian.AppendUint32(dst, uint32(8+len(payload)))
	return append(dst, payload...)
}

func appendPaddedBCertStr(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	dst = append(dst, s...)
	for len(dst)%4 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

type testCertKeySpec struct {
	pub    *ecdsa.PublicKey
	usages []uint32
}

func buildTestBCertChain(t *testing.T, secLevel, certType uint32, mfg ManufacturerInfo, keys []testCertKeySpec, issuer *ecdsa.PrivateKey) []byte {
	t.Helper()
	if issuer == nil {
		issuer = genP256(t)
	}

	// BasicInfo (80 bytes payload).
	basic := make([]byte, 80)
	copy(basic[0:16], randBytes(t, 16))
	binary.BigEndian.PutUint32(basic[16:20], secLevel)
	binary.BigEndian.PutUint32(basic[24:28], certType)
	if len(keys) > 0 && keys[0].pub != nil {
		dig := sha256.Sum256(encodeP256Point(keys[0].pub))
		copy(basic[28:60], dig[:])
	}
	binary.BigEndian.PutUint32(basic[60:64], 0xffffffff)
	copy(basic[64:80], randBytes(t, 16))

	// Key object payload.
	keyPayload := binary.BigEndian.AppendUint32(nil, uint32(len(keys)))
	for _, k := range keys {
		keyPayload = binary.BigEndian.AppendUint16(keyPayload, 1)   // ECC-256
		keyPayload = binary.BigEndian.AppendUint16(keyPayload, 512) // 64 bytes = 512 bits
		keyPayload = binary.BigEndian.AppendUint32(keyPayload, 0)
		keyPayload = append(keyPayload, encodeP256Point(k.pub)...)
		keyPayload = binary.BigEndian.AppendUint32(keyPayload, uint32(len(k.usages)))
		for _, u := range k.usages {
			keyPayload = binary.BigEndian.AppendUint32(keyPayload, u)
		}
	}

	// Manufacturer object payload.
	mfgPayload := binary.BigEndian.AppendUint32(nil, 0)
	mfgPayload = appendPaddedBCertStr(mfgPayload, mfg.Manufacturer)
	mfgPayload = appendPaddedBCertStr(mfgPayload, mfg.ModelName)
	mfgPayload = appendPaddedBCertStr(mfgPayload, mfg.ModelNumber)

	var body []byte
	body = appendBCertObj(body, 1, bcertObjBasic, basic)
	body = appendBCertObj(body, 1, bcertObjKey, keyPayload)
	body = appendBCertObj(body, 0, bcertObjManufacturer, mfgPayload)

	signedLen := 16 + len(body)

	// Signature object payload.
	sigInput := make([]byte, 0, signedLen)
	sigInput = append(sigInput, 'C', 'E', 'R', 'T')
	sigInput = binary.BigEndian.AppendUint32(sigInput, 1)
	sigInput = binary.BigEndian.AppendUint32(sigInput, 0) // patched below
	sigInput = binary.BigEndian.AppendUint32(sigInput, uint32(signedLen))
	sigInput = append(sigInput, body...)

	sigRaw, err := signECDSARaw(issuer, sigInput)
	if err != nil {
		t.Fatal(err)
	}
	sigPayload := binary.BigEndian.AppendUint16(nil, 1) // P256
	sigPayload = binary.BigEndian.AppendUint16(sigPayload, uint16(len(sigRaw)))
	sigPayload = append(sigPayload, sigRaw...)
	sigPayload = binary.BigEndian.AppendUint32(sigPayload, 512)
	sigPayload = append(sigPayload, encodeP256Point(&issuer.PublicKey)...)

	cert := append(sigInput, appendBCertObj(nil, 1, bcertObjSignature, sigPayload)...)
	binary.BigEndian.PutUint32(cert[8:12], uint32(len(cert)))

	// Wrap in CHAI header.
	totalChainLen := 20 + len(cert)
	chain := make([]byte, 0, totalChainLen)
	chain = append(chain, 'C', 'H', 'A', 'I')
	chain = binary.BigEndian.AppendUint32(chain, 1)
	chain = binary.BigEndian.AppendUint32(chain, uint32(totalChainLen))
	chain = binary.BigEndian.AppendUint32(chain, 0)
	chain = binary.BigEndian.AppendUint32(chain, 1)
	chain = append(chain, cert...)
	return chain
}

type testPRDOpts struct {
	version       uint8
	securityLevel uint32
	certType      uint32
	mfg           ManufacturerInfo
	groupKey      *ecdsa.PrivateKey
	encKey        *ecdsa.PrivateKey
	signKey       *ecdsa.PrivateKey
	certKeys      []testCertKeySpec
	includePub    bool
}

func buildTestPRD(t *testing.T, opts testPRDOpts) ([]byte, *ecdsa.PrivateKey, *ecdsa.PrivateKey) {
	t.Helper()
	if opts.version == 0 {
		opts.version = 3
	}
	if opts.securityLevel == 0 {
		opts.securityLevel = SecurityLevel3000
	}
	if opts.certType == 0 {
		opts.certType = CertTypeDevice
	}
	if opts.groupKey == nil {
		opts.groupKey = genP256(t)
	}
	if opts.encKey == nil {
		opts.encKey = genP256(t)
	}
	if opts.signKey == nil {
		opts.signKey = genP256(t)
	}
	if opts.mfg.Manufacturer == "" {
		opts.mfg = ManufacturerInfo{
			Manufacturer: "SyntheticOEM",
			ModelName:    "PlayReadyBox",
			ModelNumber:  "PR-9000",
		}
	}
	certKeys := opts.certKeys
	if certKeys == nil {
		certKeys = []testCertKeySpec{
			{pub: &opts.signKey.PublicKey, usages: []uint32{KeyUsageSign}},
			{pub: &opts.encKey.PublicKey, usages: []uint32{KeyUsageEncryptKey}},
		}
	}
	chain := buildTestBCertChain(t, opts.securityLevel, opts.certType, opts.mfg, certKeys, nil)

	out := []byte{'P', 'R', 'D', opts.version}
	switch opts.version {
	case 2:
		out = binary.BigEndian.AppendUint32(out, uint32(len(chain)))
		out = append(out, chain...)
		out = append(out, encodeECCSlot96(opts.encKey, opts.includePub)...)
		out = append(out, encodeECCSlot96(opts.signKey, opts.includePub)...)
	case 3:
		out = append(out, encodeECCSlot96(opts.groupKey, opts.includePub)...)
		out = append(out, encodeECCSlot96(opts.encKey, opts.includePub)...)
		out = append(out, encodeECCSlot96(opts.signKey, opts.includePub)...)
		out = binary.BigEndian.AppendUint32(out, uint32(len(chain)))
		out = append(out, chain...)
	default:
		t.Fatalf("unsupported test PRD version %d", opts.version)
	}
	return out, opts.encKey, opts.signKey
}

func appendXMRObj(dst []byte, flags, objType uint16, payload []byte) []byte {
	dst = binary.BigEndian.AppendUint16(dst, flags)
	dst = binary.BigEndian.AppendUint16(dst, objType)
	dst = binary.BigEndian.AppendUint32(dst, uint32(8+len(payload)))
	return append(dst, payload...)
}

// buildTestXMR constructs a binary XMR v3 license encrypting each entry's
// 16-byte content key under recipientPub via ECC-P256 ElGamal, with an
// AES-CMAC integrity signature over the license prefix.
func buildTestXMR(t *testing.T, recipientPub *ecdsa.PublicKey, includeDeviceKey bool, entries []Key) []byte {
	t.Helper()
	var kmPayload []byte
	var signedCI []byte
	for _, e := range entries {
		cipherKey, actualCI, err := elgamalEncryptWithIntegrity(recipientPub, e.IntegrityKey, e.Key)
		if err != nil {
			t.Fatalf("elgamalEncryptWithIntegrity: %v", err)
		}
		if signedCI == nil {
			signedCI = actualCI
		}
		keyType := e.KeyType
		if keyType == 0 {
			keyType = KeyTypeAESCTR
		}
		cipherType := e.CipherType
		if cipherType == 0 {
			cipherType = CipherECC256
		}
		var ckPayload []byte
		ckPayload = append(ckPayload, SwapGUIDEndian(e.KID)...)
		ckPayload = binary.BigEndian.AppendUint16(ckPayload, keyType)
		ckPayload = binary.BigEndian.AppendUint16(ckPayload, cipherType)
		ckPayload = binary.BigEndian.AppendUint16(ckPayload, uint16(len(cipherKey)))
		ckPayload = append(ckPayload, cipherKey...)
		kmPayload = appendXMRObj(kmPayload, xmrFlagMustUnderstand, xmrObjContentKey, ckPayload)
	}

	var body []byte
	if includeDeviceKey {
		var dkPayload []byte
		dkPayload = binary.BigEndian.AppendUint16(dkPayload, 1) // P-256
		dkPayload = binary.BigEndian.AppendUint16(dkPayload, p256PointSize)
		dkPayload = append(dkPayload, encodeP256Point(recipientPub)...)
		body = appendXMRObj(body, xmrFlagMustUnderstand, xmrObjECCDeviceKey, dkPayload)
	}
	body = appendXMRObj(body, xmrFlagMustUnderstand|xmrFlagContainer, xmrObjKeyMaterialContainer, kmPayload)

	xmr := make([]byte, 0, 24+len(body)+28)
	xmr = append(xmr, 'X', 'M', 'R', 0)
	xmr = binary.BigEndian.AppendUint32(xmr, 3)
	xmr = append(xmr, randBytes(t, 16)...) // rights_id
	xmr = append(xmr, body...)

	if signedCI != nil {
		xmr = appendXMRSignature(t, xmr, signedCI)
	}
	return xmr
}

func appendXMRSignature(t *testing.T, xmr, integrityKey []byte) []byte {
	t.Helper()
	mac, err := aesCMAC(integrityKey, xmr)
	if err != nil {
		t.Fatalf("aesCMAC: %v", err)
	}
	var sigPayload []byte
	sigPayload = binary.BigEndian.AppendUint16(sigPayload, 1) // P256
	sigPayload = binary.BigEndian.AppendUint16(sigPayload, uint16(len(mac)))
	sigPayload = append(sigPayload, mac...)
	return appendXMRObj(xmr, xmrFlagMustUnderstand, xmrObjSignature, sigPayload)
}

// buildTestSymmetricXMR constructs an XMR license using PlayReady's
// ECC-256-via-symmetric scalable content key wrapping path (cipher type 6,
// AuxKey object, even/odd deinterleave, and double AES-ECB unwrap).
func buildTestSymmetricXMR(t *testing.T, recipientPub *ecdsa.PublicKey, kid, wantCI, wantCK []byte) []byte {
	t.Helper()
	msgKey := genP256(t)
	var d [32]byte
	msgKey.PublicKey.X.FillBytes(d[:])
	ci0 := deinterleaveEven(d[:])
	ck0 := deinterleaveOdd(d[:])
	_ = ci0

	auxKey := randBytes(t, 16)
	rootExtra := randBytes(t, 16)
	rgb := xorBytes(ck0, xmrMagicConstantZero)
	contentKeyPrime, err := aesECBEncrypt(ck0, rgb)
	if err != nil {
		t.Fatal(err)
	}
	uplinkXKey, err := aesECBEncrypt(contentKeyPrime, auxKey)
	if err != nil {
		t.Fatal(err)
	}
	secondaryKey, err := aesECBEncrypt(ck0, rootExtra)
	if err != nil {
		t.Fatal(err)
	}
	leafPlain := append(bytes.Clone(wantCI), wantCK...)
	leafTmp, err := aesECBDecrypt(secondaryKey, leafPlain)
	if err != nil {
		t.Fatal(err)
	}
	encLeaf, err := aesECBDecrypt(uplinkXKey, leafTmp)
	if err != nil {
		t.Fatal(err)
	}
	elgamal, err := elgamalEncryptPoint(recipientPub, &msgKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	encryptedKey := make([]byte, 0, 176)
	encryptedKey = append(encryptedKey, elgamal...)
	encryptedKey = append(encryptedKey, rootExtra...)
	encryptedKey = append(encryptedKey, encLeaf...)

	var ckPayload []byte
	ckPayload = append(ckPayload, SwapGUIDEndian(kid)...)
	ckPayload = binary.BigEndian.AppendUint16(ckPayload, KeyTypeAESCBC)
	ckPayload = binary.BigEndian.AppendUint16(ckPayload, CipherECC256ViaSymmetric)
	ckPayload = binary.BigEndian.AppendUint16(ckPayload, uint16(len(encryptedKey)))
	ckPayload = append(ckPayload, encryptedKey...)
	kmPayload := appendXMRObj(nil, xmrFlagMustUnderstand, xmrObjContentKey, ckPayload)

	var dkPayload []byte
	dkPayload = binary.BigEndian.AppendUint16(dkPayload, 1)
	dkPayload = binary.BigEndian.AppendUint16(dkPayload, p256PointSize)
	dkPayload = append(dkPayload, encodeP256Point(recipientPub)...)

	var auxPayload []byte
	auxPayload = binary.BigEndian.AppendUint16(auxPayload, 1)
	auxPayload = binary.BigEndian.AppendUint32(auxPayload, 1)
	auxPayload = append(auxPayload, auxKey...)

	var body []byte
	body = appendXMRObj(body, xmrFlagMustUnderstand, xmrObjECCDeviceKey, dkPayload)
	body = appendXMRObj(body, xmrFlagMustUnderstand|xmrFlagContainer, xmrObjKeyMaterialContainer, kmPayload)
	body = appendXMRObj(body, xmrFlagMustUnderstand, xmrObjAuxKey, auxPayload)

	xmr := make([]byte, 0, 24+len(body)+28)
	xmr = append(xmr, 'X', 'M', 'R', 0)
	xmr = binary.BigEndian.AppendUint32(xmr, 3)
	xmr = append(xmr, randBytes(t, 16)...)
	xmr = append(xmr, body...)
	return appendXMRSignature(t, xmr, wantCI)
}

func TestParsePRD(t *testing.T) {
	t.Run("v2 SL2000 with pub point in slots", func(t *testing.T) {
		raw, encKey, signKey := buildTestPRD(t, testPRDOpts{
			version:       2,
			securityLevel: SecurityLevel2000,
			mfg: ManufacturerInfo{
				Manufacturer: "Acme",
				ModelName:    "StreamStick",
				ModelNumber:  "SS-200",
			},
			includePub: true,
		})
		dev, err := ParsePRDBase64(base64.StdEncoding.EncodeToString(raw))
		if err != nil {
			t.Fatalf("ParsePRDBase64: %v", err)
		}
		if dev.Version != 2 || dev.SecurityLevel != SecurityLevel2000 {
			t.Fatalf("got version=%d SL=%d, want 2/2000", dev.Version, dev.SecurityLevel)
		}
		if dev.Manufacturer != "Acme" || dev.ModelName != "StreamStick" || dev.ModelNumber != "SS-200" {
			t.Fatalf("mfg mismatch: %+v", dev)
		}
		if !dev.EncryptionPublicKey().Equal(&encKey.PublicKey) || !dev.SigningPublicKey().Equal(&signKey.PublicKey) {
			t.Fatal("public key accessor mismatch")
		}
	})

	t.Run("v3 SL3000 zero-padded scalar slots", func(t *testing.T) {
		raw, _, _ := buildTestPRD(t, testPRDOpts{
			version:       3,
			securityLevel: SecurityLevel3000,
			includePub:    false,
		})
		dev, err := ParsePRD(raw)
		if err != nil {
			t.Fatalf("ParsePRD v3: %v", err)
		}
		if dev.Version != 3 || dev.SecurityLevel != SecurityLevel3000 {
			t.Fatalf("got version=%d SL=%d", dev.Version, dev.SecurityLevel)
		}
	})

	t.Run("v3 SL150 group cert matched by group_key", func(t *testing.T) {
		groupKey := genP256(t)
		raw, _, _ := buildTestPRD(t, testPRDOpts{
			version:       3,
			securityLevel: SecurityLevel150,
			certType:      CertTypeIssuer,
			groupKey:      groupKey,
			certKeys: []testCertKeySpec{
				{pub: &groupKey.PublicKey, usages: []uint32{KeyUsageSign, KeyUsageIssuerDevice}},
			},
		})
		dev, err := ParsePRD(raw)
		if err != nil {
			t.Fatalf("ParsePRD v3 group cert: %v", err)
		}
		if dev.SecurityLevel != SecurityLevel150 {
			t.Fatalf("SL=%d, want 150", dev.SecurityLevel)
		}
	})

	// Rejection cases.
	otherKey := genP256(t)
	validV3, _, _ := buildTestPRD(t, testPRDOpts{version: 3, includePub: true})
	mismatchedEnc, _, _ := buildTestPRD(t, testPRDOpts{
		version: 2,
		certKeys: []testCertKeySpec{
			{pub: &otherKey.PublicKey, usages: []uint32{KeyUsageEncryptKey}},
		},
	})
	mismatchedSign, _, _ := buildTestPRD(t, testPRDOpts{
		version: 3,
		certKeys: []testCertKeySpec{
			{pub: &otherKey.PublicKey, usages: []uint32{KeyUsageSign}},
		},
	})
	badSL, _, _ := buildTestPRD(t, testPRDOpts{
		version:       3,
		securityLevel: 999,
	})
	corruptSlot := bytes.Clone(validV3)
	corruptSlot[4+40] ^= 0xff // corrupt public point inside group_key 96-byte slot

	errCases := []struct {
		name string
		raw  []byte
	}{
		{"nil", nil},
		{"bad magic", []byte("BAD\x0300000000")},
		{"unsupported version v1", []byte("PRD\x0100000000")},
		{"unsupported security level", badSL},
		{"mismatched encryption key", mismatchedEnc},
		{"mismatched signing key", mismatchedSign},
		{"corrupted public point in key slot", corruptSlot},
		{"trailing bytes", append(bytes.Clone(validV3), 0x00)},
		{"truncated", validV3[:len(validV3)-12]},
	}
	for _, tc := range errCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := ParsePRD(tc.raw); err == nil {
				t.Fatalf("ParsePRD(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestParseWRMHeader(t *testing.T) {
	kid1 := randBytes(t, 16)
	kid2 := randBytes(t, 16)
	kid1B64 := base64.StdEncoding.EncodeToString(SwapGUIDEndian(kid1))
	kid2B64 := base64.StdEncoding.EncodeToString(SwapGUIDEndian(kid2))

	v40XML := fmt.Sprintf(
		`<WRMHEADER xmlns="http://schemas.microsoft.com/DRM/2007/03/PlayReadyHeader" version="4.0.0.0">`+
			`<DATA><PROTECTINFO><KEYLEN>16</KEYLEN><ALGID>AESCTR</ALGID></PROTECTINFO>`+
			`<KID>%s</KID><LA_URL>https://la.example.test/v40</LA_URL></DATA></WRMHEADER>`,
		kid1B64,
	)
	v41XML := fmt.Sprintf(
		`<WRMHEADER xmlns="http://schemas.microsoft.com/DRM/2007/03/PlayReadyHeader" version="4.1.0.0">`+
			`<DATA><PROTECTINFO><KID VALUE="%s" ALGID="AESCTR"/></PROTECTINFO>`+
			`<LA_URL>https://la.example.test/v41</LA_URL></DATA></WRMHEADER>`,
		kid1B64,
	)
	v43XML := fmt.Sprintf(
		`<WRMHEADER xmlns="http://schemas.microsoft.com/DRM/2007/03/PlayReadyHeader" version="4.3.0.0">`+
			`<DATA><PROTECTINFO><KIDS>`+
			`<KID VALUE="%s" ALGID="AESCBC"/>`+
			`<KID VALUE="%s" ALGID="AESCTR"/>`+
			`</KIDS></PROTECTINFO><LA_URL>https://la.example.test/v43</LA_URL></DATA></WRMHEADER>`,
		kid1B64, kid2B64,
	)

	// Encode v41XML as UTF-16LE with BOM.
	words := utf16.Encode([]rune(v41XML))
	utf16BOM := []byte{0xff, 0xfe}
	for _, w := range words {
		utf16BOM = binary.LittleEndian.AppendUint16(utf16BOM, w)
	}

	psshV43 := BuildPSSHBox(v43XML)
	otherPSSH := make([]byte, 32)
	binary.BigEndian.PutUint32(otherPSSH[0:4], 32)
	copy(otherPSSH[4:8], "pssh")
	copy(otherPSSH[12:28], bytes.Repeat([]byte{0xed}, 16))
	multiPSSH := append(bytes.Clone(otherPSSH), psshV43...)

	cases := []struct {
		name      string
		input     []byte
		wantVer   string
		wantLAURL string
		wantAlgs  []string
		wantKID0  []byte
		wantErr   bool
	}{
		{"v4.0 UTF-8 XML", []byte(v40XML), "4.0.0.0", "https://la.example.test/v40", []string{AlgAESCTR}, kid1, false},
		{"v4.1 UTF-16LE with BOM", utf16BOM, "4.1.0.0", "https://la.example.test/v41", []string{AlgAESCTR}, kid1, false},
		{"v4.3 PSSH box", psshV43, "4.3.0.0", "https://la.example.test/v43", []string{AlgAESCBC, AlgAESCTR}, kid1, false},
		{"concatenated multi-DRM PSSH", multiPSSH, "4.3.0.0", "https://la.example.test/v43", []string{AlgAESCBC, AlgAESCTR}, kid1, false},
		{"empty", nil, "", "", nil, nil, true},
		{"non-PlayReady PSSH only", otherPSSH, "", "", nil, nil, true},
		{"no KIDs in XML", []byte(`<WRMHEADER version="4.0.0.0"><DATA><LA_URL>https://x</LA_URL></DATA></WRMHEADER>`), "", "", nil, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWRMHeader(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseWRMHeader: %v", err)
			}
			if got.Version != tc.wantVer || got.LAURL != tc.wantLAURL {
				t.Fatalf("got version=%q la=%q, want %q/%q", got.Version, got.LAURL, tc.wantVer, tc.wantLAURL)
			}
			if len(got.Keys) != len(tc.wantAlgs) {
				t.Fatalf("key count %d, want %d", len(got.Keys), len(tc.wantAlgs))
			}
			for i, alg := range tc.wantAlgs {
				if got.Keys[i].AlgID != alg {
					t.Fatalf("key[%d] alg=%q, want %q", i, got.Keys[i].AlgID, alg)
				}
			}
			if !bytes.Equal(got.Keys[0].KID, tc.wantKID0) {
				t.Fatalf("KID0 %x, want %x", got.Keys[0].KID, tc.wantKID0)
			}
			if got.Keys[0].KIDString != FormatUUID(tc.wantKID0) {
				t.Fatalf("KIDString %q, want %q", got.Keys[0].KIDString, FormatUUID(tc.wantKID0))
			}
		})
	}
}

func decryptChallengeClientData(t *testing.T, session *Session) ([]byte, error) {
	t.Helper()
	needle := []byte("<CipherValue>")
	end := []byte("</CipherValue>")
	rest := session.Challenge
	// The first CipherValue is the WMRM server-wrapped session key; the
	// second is the AES-CBC encrypted client Data XML.
	for i := 0; i < 2; i++ {
		start := bytes.Index(rest, needle)
		if start < 0 {
			return nil, fmt.Errorf("missing CipherValue #%d", i+1)
		}
		rest = rest[start+len(needle):]
		stop := bytes.Index(rest, end)
		if stop < 0 {
			return nil, errors.New("unterminated CipherValue")
		}
		text := rest[:stop]
		rest = rest[stop+len(end):]
		if i == 1 {
			raw, err := base64.StdEncoding.DecodeString(string(text))
			if err != nil {
				return nil, err
			}
			if len(raw) < 32 || !bytes.Equal(raw[:16], session.xmlIV) {
				return nil, errors.New("client data IV mismatch")
			}
			return aesCBCDecryptPKCS7(session.xmlKey, session.xmlIV, raw[16:])
		}
	}
	return nil, errors.New("unreachable")
}

func TestSessionEndToEnd(t *testing.T) {
	prdRaw, encKey, signKey := buildTestPRD(t, testPRDOpts{
		version:       3,
		securityLevel: SecurityLevel3000,
		includePub:    true,
	})
	dev, err := ParsePRD(prdRaw)
	if err != nil {
		t.Fatal(err)
	}

	kid := randBytes(t, 16)
	wrmXML := fmt.Sprintf(
		`<WRMHEADER xmlns="http://schemas.microsoft.com/DRM/2007/03/PlayReadyHeader" version="4.3.0.0">`+
			`<DATA><PROTECTINFO><KIDS><KID VALUE="%s" ALGID="AESCBC"/></KIDS></PROTECTINFO>`+
			`<LA_URL>https://la.example.test/rightsmanager.asmx</LA_URL></DATA></WRMHEADER>`,
		base64.StdEncoding.EncodeToString(SwapGUIDEndian(kid)),
	)
	pssh := BuildPSSHBox(wrmXML)

	session, err := dev.NewSessionFromInitData(pssh)
	if err != nil {
		t.Fatalf("NewSessionFromInitData: %v", err)
	}
	if session.LAURL != "https://la.example.test/rightsmanager.asmx" {
		t.Fatalf("LAURL = %q", session.LAURL)
	}
	if !bytes.Contains(session.Challenge, []byte("<Version>5</Version>")) {
		t.Fatal("v4.3 WRMHEADER challenge must use PlayReady protocol version 5")
	}
	if !bytes.Contains(session.Challenge, []byte("<EncryptedData ")) || !bytes.Contains(session.Challenge, []byte("<ClientTime>")) {
		t.Fatal("challenge missing EncryptedData/ClientTime")
	}
	if len(session.xmlKey) != 16 || len(session.xmlIV) != 16 || len(session.xmlPub) != 64 {
		t.Fatal("challenge session XML key material not initialized")
	}

	// Verify SOAP AcquireLicense XML signature, digest, WRMHEADER, and BCERT chain.
	verified, err := VerifyChallenge(session.Challenge)
	if err != nil {
		t.Fatalf("VerifyChallenge: %v", err)
	}
	if !verified.SigningPublicKey.Equal(&signKey.PublicKey) {
		t.Fatal("challenge signing key mismatch")
	}
	if verified.CertChain != nil && verified.CertChain.Leaf().SecurityLevel != SecurityLevel3000 {
		t.Fatal("challenge BCERT chain SL mismatch")
	}
	clientXML, err := decryptChallengeClientData(t, session)
	if err != nil {
		t.Fatalf("decrypt challenge client data: %v", err)
	}
	if !bytes.Contains(clientXML, []byte("<CertificateChains><CertificateChain> ")) ||
		!bytes.Contains(clientXML, []byte("<Feature Name=\"AESCBC\"></Feature><REE><AESCBCS></AESCBCS></REE>")) {
		t.Fatalf("unexpected decrypted client data: %.200s", clientXML)
	}
	if len(verified.Header.Keys) != 1 || !bytes.Equal(verified.Header.Keys[0].KID, kid) {
		t.Fatal("challenge WRMHEADER KID mismatch")
	}

	// Tampered challenge LA content must fail VerifyChallenge.
	if bytes.Contains(session.Challenge, []byte("<Version>5</Version>")) == false {
		t.Fatal("expected protocol version 5 in challenge")
	}
	tamperedChallenge := bytes.Replace(session.Challenge, []byte("<Version>5</Version>"), []byte("<Version>4</Version>"), 1)
	if _, err := VerifyChallenge(tamperedChallenge); err == nil {
		t.Fatal("VerifyChallenge accepted tampered LA element")
	}

	// Simulate license server issuing an XMR license inside a SOAP AcquireLicenseResponse.
	wantCK := randBytes(t, 16)
	xmr := buildTestXMR(t, &encKey.PublicKey, true, []Key{
		{KID: kid, Key: wantCK, KeyType: KeyTypeAESCBC},
	})
	soapResp := fmt.Sprintf(
		`<?xml version="1.0" encoding="utf-8"?>`+
			`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<soap:Body><AcquireLicenseResponse xmlns="http://schemas.microsoft.com/DRM/2007/03/protocols">`+
			`<AcquireLicenseResult><Response><LicenseResponse><Licenses>`+
			`<License>%s</License>`+
			`</Licenses></LicenseResponse></Response></AcquireLicenseResult>`+
			`</AcquireLicenseResponse></soap:Body></soap:Envelope>`,
		base64.StdEncoding.EncodeToString(xmr),
	)

	gotKeys, err := session.Keys([]byte(soapResp))
	if err != nil {
		t.Fatalf("Session.Keys(SOAP): %v", err)
	}
	if len(gotKeys) != 1 || !bytes.Equal(gotKeys[0].KID, kid) || !bytes.Equal(gotKeys[0].Key, wantCK) || gotKeys[0].KeyType != KeyTypeAESCBC {
		t.Fatalf("unexpected decrypted keys: %+v", gotKeys)
	}

	// Also accept raw XMR directly.
	rawKeys, err := session.Keys(xmr)
	if err != nil || len(rawKeys) != 1 || !bytes.Equal(rawKeys[0].Key, wantCK) {
		t.Fatalf("Session.Keys(raw XMR) failed: %v", err)
	}

	// Rejection cases: wrong recipient device key, corrupted XMR, empty SOAP.
	otherKey := genP256(t)
	wrongDeviceXMR := buildTestXMR(t, &otherKey.PublicKey, true, []Key{
		{KID: kid, Key: wantCK, KeyType: KeyTypeAESCTR},
	})
	corruptCipherXMR := bytes.Clone(xmr)
	corruptCipherXMR[len(corruptCipherXMR)-10] ^= 0xff

	errCases := []struct {
		name string
		resp []byte
	}{
		{"wrong recipient ECCDeviceKey", wrongDeviceXMR},
		{"corrupted XMR", corruptCipherXMR},
		{"truncated XMR", xmr[:len(xmr)/2]},
		{"SOAP with no License element", []byte(`<soap:Envelope><soap:Body/></soap:Envelope>`)},
		{"empty response", nil},
	}
	for _, tc := range errCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := session.Keys(tc.resp); err == nil {
				t.Fatalf("Session.Keys(%s) succeeded, want error", tc.name)
			}
		})
	}

	// Verify concurrent use of immutable Device under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := dev.NewSessionFromInitData(pssh)
			if err != nil {
				t.Errorf("concurrent NewSessionFromInitData: %v", err)
				return
			}
			if _, err := VerifyChallenge(s.Challenge); err != nil {
				t.Errorf("concurrent VerifyChallenge: %v", err)
				return
			}
			ks, err := s.Keys(xmr)
			if err != nil || len(ks) != 1 || !bytes.Equal(ks[0].Key, wantCK) {
				t.Errorf("concurrent Keys failed: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestSessionSymmetricXMR(t *testing.T) {
	prdRaw, _, _ := buildTestPRD(t, testPRDOpts{version: 3, securityLevel: SecurityLevel3000, includePub: true})
	dev, err := ParsePRD(prdRaw)
	if err != nil {
		t.Fatal(err)
	}
	kid := randBytes(t, 16)
	wrmXML := fmt.Sprintf(
		`<WRMHEADER xmlns="http://schemas.microsoft.com/DRM/2007/03/PlayReadyHeader" version="4.3.0.0">`+
			`<DATA><PROTECTINFO><KIDS><KID VALUE="%s" ALGID="AESCBC"/></KIDS></PROTECTINFO></DATA></WRMHEADER>`,
		base64.StdEncoding.EncodeToString(SwapGUIDEndian(kid)),
	)
	hdr, err := ParseWRMHeader([]byte(wrmXML))
	if err != nil {
		t.Fatal(err)
	}
	session, err := dev.NewSession(hdr)
	if err != nil {
		t.Fatal(err)
	}
	wantCI := randBytes(t, 16)
	wantCK := randBytes(t, 16)
	xmr := buildTestSymmetricXMR(t, dev.EncryptionPublicKey(), kid, wantCI, wantCK)
	keys, err := session.Keys(xmr)
	if err != nil {
		t.Fatalf("Session.Keys(symmetric XMR): %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("got %d keys, want 1", len(keys))
	}
	k := keys[0]
	if !bytes.Equal(k.KID, kid) || !bytes.Equal(k.Key, wantCK) || !bytes.Equal(k.IntegrityKey, wantCI) {
		t.Fatalf("unexpected key: %+v", k)
	}
	if k.KeyType != KeyTypeAESCBC || k.CipherType != CipherECC256ViaSymmetric {
		t.Fatalf("key/cipher type = %d/%d", k.KeyType, k.CipherType)
	}
	// Tampering with the license body must fail the AES-CMAC check.
	bad := bytes.Clone(xmr)
	bad[30] ^= 0xff
	if _, err := session.Keys(bad); err == nil {
		t.Fatal("accepted XMR with tampered integrity signature")
	}
}

func TestElGamalValidation(t *testing.T) {
	priv := genP256(t)
	other := genP256(t)
	ck := randBytes(t, 16)
	ct, err := elgamalEncrypt(&priv.PublicKey, nil, ck)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := elgamalDecrypt(priv, ct)
	if err != nil || !bytes.Equal(plain[16:32], ck) {
		t.Fatalf("round-trip failed: err=%v", err)
	}
	// Wrong private key must not recover ck.
	wrongPlain, err := elgamalDecrypt(other, ct)
	if err == nil && bytes.Equal(wrongPlain[16:32], ck) {
		t.Fatal("wrong private key recovered content key")
	}
	// Off-curve P1 and P2 must be rejected.
	badP1 := bytes.Clone(ct)
	badP1[63] ^= 0x01
	if _, err := elgamalDecrypt(priv, badP1); err == nil {
		t.Fatal("accepted off-curve P1")
	}
	badP2 := bytes.Clone(ct)
	badP2[127] ^= 0x01
	if _, err := elgamalDecrypt(priv, badP2); err == nil {
		t.Fatal("accepted off-curve P2")
	}
	if _, err := elgamalDecrypt(priv, ct[:64]); err == nil {
		t.Fatal("accepted short ciphertext")
	}
}
