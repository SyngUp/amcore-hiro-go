package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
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
// 16-byte content key under recipientPub via ECC-P256 ElGamal.
func buildTestXMR(t *testing.T, recipientPub *ecdsa.PublicKey, includeDeviceKey bool, entries []Key) []byte {
	t.Helper()
	var kmPayload []byte
	for _, e := range entries {
		cipherKey, err := elgamalEncrypt(recipientPub, e.IntegrityKey, e.Key)
		if err != nil {
			t.Fatalf("elgamalEncrypt: %v", err)
		}
		keyType := e.KeyType
		if keyType == 0 {
			keyType = KeyTypeAESCTR
		}
		var ckPayload []byte
		ckPayload = append(ckPayload, SwapGUIDEndian(e.KID)...)
		ckPayload = binary.BigEndian.AppendUint16(ckPayload, keyType)
		ckPayload = binary.BigEndian.AppendUint16(ckPayload, CipherECC256)
		ckPayload = binary.BigEndian.AppendUint16(ckPayload, uint16(len(cipherKey)))
		ckPayload = append(ckPayload, cipherKey...)
		kmPayload = appendXMRObj(kmPayload, xmrFlagMustUnderstand, xmrObjContentKey, ckPayload)
	}
	if includeDeviceKey {
		var dkPayload []byte
		dkPayload = binary.BigEndian.AppendUint16(dkPayload, 1) // P-256
		dkPayload = binary.BigEndian.AppendUint16(dkPayload, p256PointSize)
		dkPayload = append(dkPayload, encodeP256Point(recipientPub)...)
		kmPayload = appendXMRObj(kmPayload, xmrFlagMustUnderstand, xmrObjECCDeviceKey, dkPayload)
	}

	kmContainer := appendXMRObj(nil, xmrFlagMustUnderstand|xmrFlagContainer, xmrObjKeyMaterialContainer, kmPayload)
	outerContainer := appendXMRObj(nil, xmrFlagMustUnderstand|xmrFlagContainer, xmrObjOuterContainer, kmContainer)

	xmr := make([]byte, 0, 24+len(outerContainer))
	xmr = append(xmr, 'X', 'M', 'R', ' ')
	xmr = binary.BigEndian.AppendUint32(xmr, 3)
	xmr = append(xmr, randBytes(t, 16)...) // rights_id
	xmr = append(xmr, outerContainer...)
	return xmr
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

	// Verify SOAP AcquireLicense XML signature, digest, WRMHEADER, and BCERT chain.
	verified, err := VerifyChallenge(session.Challenge)
	if err != nil {
		t.Fatalf("VerifyChallenge: %v", err)
	}
	if !verified.SigningPublicKey.Equal(&signKey.PublicKey) {
		t.Fatal("challenge signing key mismatch")
	}
	if verified.CertChain == nil || verified.CertChain.Leaf().SecurityLevel != SecurityLevel3000 {
		t.Fatal("challenge BCERT chain missing or SL mismatch")
	}
	if len(verified.Header.Keys) != 1 || !bytes.Equal(verified.Header.Keys[0].KID, kid) {
		t.Fatal("challenge WRMHEADER KID mismatch")
	}

	// Tampered challenge LA content must fail VerifyChallenge.
	tamperedChallenge := bytes.Replace(session.Challenge, []byte("<Version>1</Version>"), []byte("<Version>2</Version>"), 1)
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
