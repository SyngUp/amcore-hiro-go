package widevine

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"testing"
)

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

type testWVDOpts struct {
	deviceType    uint8
	securityLevel uint8
	flags         uint8
	systemID      uint32
	providerID    string
	serialNumber  []byte
	clientInfo    map[string]string
	privKey       *rsa.PrivateKey
	certPubKey    *rsa.PublicKey // defaults to &privKey.PublicKey
	usePKCS8Priv  bool
	usePKIXPub    bool
}

// buildTestWVD dynamically constructs a valid .wvd v2 binary using an
// ephemeral RSA key pair so zero real credentials exist in the repository.
func buildTestWVD(t *testing.T, opts testWVDOpts) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	priv := opts.privKey
	if priv == nil {
		var err error
		priv, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
	}
	pub := opts.certPubKey
	if pub == nil {
		pub = &priv.PublicKey
	}
	if opts.deviceType == 0 {
		opts.deviceType = DeviceTypeAndroid
	}
	if opts.securityLevel == 0 {
		opts.securityLevel = SecurityLevelL3
	}
	if opts.systemID == 0 {
		opts.systemID = 12345
	}

	var privDER []byte
	var err error
	if opts.usePKCS8Priv {
		privDER, err = x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			t.Fatalf("marshal PKCS8 key: %v", err)
		}
	} else {
		privDER = x509.MarshalPKCS1PrivateKey(priv)
	}

	var pubDER []byte
	if opts.usePKIXPub {
		pubDER, err = x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatalf("marshal PKIX pubkey: %v", err)
		}
	} else {
		pubDER = x509.MarshalPKCS1PublicKey(pub)
	}

	certFields := []field{
		{1, 2}, // DrmCertificate.Type = DEVICE
		{4, pubDER},
		{5, opts.systemID},
	}
	if len(opts.serialNumber) > 0 {
		certFields = append(certFields, field{2, opts.serialNumber})
	}
	if opts.providerID != "" {
		certFields = append(certFields, field{7, opts.providerID})
	}
	drmCert := encode(certFields...)
	signedCert := encode(
		field{1, drmCert},
		field{2, bytes.Repeat([]byte{0xaa}, 32)},
	)

	cidFields := []field{
		{1, 1}, // TokenType = DRM_DEVICE_CERTIFICATE
		{2, signedCert},
	}
	for k, v := range opts.clientInfo {
		cidFields = append(cidFields, field{3, encode(field{1, k}, field{2, v})})
	}
	clientID := encode(cidFields...)

	out := make([]byte, 0, 11+len(privDER)+len(clientID))
	out = append(out, 'W', 'V', 'D', 2, opts.deviceType, opts.securityLevel, opts.flags)
	out = binary.BigEndian.AppendUint16(out, uint16(len(privDER)))
	out = append(out, privDER...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(clientID)))
	out = append(out, clientID...)
	return out, priv
}

// makeSignedLicense synthesizes a spec-compliant Widevine SignedMessage
// (LICENSE) with RSA-OAEP session key, AES-CMAC encrypted keys, and HMAC-SHA256
// signature over the license body.
func makeSignedLicense(t *testing.T, pub *rsa.PublicKey, request []byte, entries []Key) []byte {
	t.Helper()
	sessionKey := randomBytes(t, 16)
	encKey, err := deriveEncKey(sessionKey, request)
	if err != nil {
		t.Fatal(err)
	}
	authKey, err := deriveAuthKey(sessionKey, request)
	if err != nil {
		t.Fatal(err)
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		t.Fatal(err)
	}
	var bodyFields []field
	for _, k := range entries {
		iv := k.IV
		if len(iv) == 0 {
			iv = randomBytes(t, 16)
		}
		pad := aes.BlockSize - len(k.Key)%aes.BlockSize
		padded := append(bytes.Clone(k.Key), bytes.Repeat([]byte{byte(pad)}, pad)...)
		enc := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(enc, padded)
		kc := encode(
			field{1, k.KID},
			field{2, iv},
			field{3, enc},
			field{4, k.Type},
		)
		bodyFields = append(bodyFields, field{3, kc})
	}
	body := encode(bodyFields...)

	mac := hmac.New(sha256.New, authKey)
	mac.Write(body)
	sig := mac.Sum(nil)

	wrapped, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, sessionKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	return encode(
		field{1, 2}, // LICENSE
		field{2, body},
		field{3, sig},
		field{4, wrapped},
	)
}

func TestAESCBC(t *testing.T) {
	key, iv := randomBytes(t, 16), randomBytes(t, 16)
	for _, length := range []int{1, 15, 16, 17, 100} {
		plain := randomBytes(t, length)
		pad := aes.BlockSize - length%aes.BlockSize
		padded := append(bytes.Clone(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
		block, _ := aes.NewCipher(key)
		encrypted := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
		got, err := aesCBCDecrypt(key, iv, encrypted)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("length %d: got %x, %v, want %x", length, got, err, plain)
		}
	}

	// Reject malformed PKCS#7 padding.
	block, _ := aes.NewCipher(key)
	badPlain := bytes.Repeat([]byte{0x01}, 16)
	badPlain[15] = 4
	badEnc := make([]byte, 16)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(badEnc, badPlain)
	if _, err := aesCBCDecrypt(key, iv, badEnc); err == nil {
		t.Fatal("accepted invalid PKCS#7 padding")
	}
}

func TestAESCMAC(t *testing.T) {
	// RFC 4493 official test vectors.
	key, _ := hex.DecodeString("2b7e151628aed2a6abf7158809cf4f3c")
	msg, _ := hex.DecodeString("6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	want := map[int]string{
		0:  "bb1d6929e95937287fa37d129b756746",
		16: "070a16b46b4d4144f79bdd9dd04a287c",
		40: "dfa66747de9ae63030ca32611497c827",
		64: "51f0bebf7e3b9d92fc49741779363cfe",
	}
	for length, mac := range want {
		got, err := aesCMAC(key, msg[:length])
		if err != nil || hex.EncodeToString(got) != mac {
			t.Fatalf("length %d: got %x, %v, want %s", length, got, err, mac)
		}
	}
}

func TestProtobufRoundTrip(t *testing.T) {
	msg := encode(field{1, 300}, field{2, []byte("abc")}, field{3, "xyz"}, field{2, []byte{}})
	got, err := decode(msg)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := got.numberOf(1); !ok || n != 300 {
		t.Fatalf("field 1: %d %v", n, ok)
	}
	if b, ok := got.bytesOf(3); !ok || string(b) != "xyz" {
		t.Fatalf("field 3: %q %v", b, ok)
	}
	if all := got.allBytesOf(2); len(all) != 2 || string(all[0]) != "abc" || len(all[1]) != 0 {
		t.Fatalf("field 2: %q", all)
	}
	if _, ok := got.bytesOf(1); ok {
		t.Fatal("a varint was read as bytes")
	}
	if _, err := decode(msg[:len(msg)-5]); err == nil {
		t.Fatal("a cut-off message decoded")
	}
}

func TestParseWVD(t *testing.T) {
	privA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privB, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("valid PKCS1+PKCS1 L3 Android", func(t *testing.T) {
		raw, _ := buildTestWVD(t, testWVDOpts{
			deviceType:    DeviceTypeAndroid,
			securityLevel: SecurityLevelL3,
			flags:         1,
			systemID:      24567,
			providerID:    "test-provider",
			serialNumber:  []byte{0x01, 0x02, 0x03, 0x04},
			clientInfo: map[string]string{
				"company_name": "SyntheticOEM",
				"model_name":   "TestPhone",
			},
			privKey: privA,
		})
		dev, err := ParseWVDBase64(base64.StdEncoding.EncodeToString(raw))
		if err != nil {
			t.Fatalf("ParseWVDBase64: %v", err)
		}
		if dev.DeviceType != DeviceTypeAndroid || dev.SecurityLevel != SecurityLevelL3 || dev.Flags != 1 {
			t.Fatalf("header mismatch: type=%d level=%d flags=%d", dev.DeviceType, dev.SecurityLevel, dev.Flags)
		}
		if dev.SystemID != 24567 || dev.ProviderID != "test-provider" {
			t.Fatalf("cert metadata mismatch: sysID=%d provider=%q", dev.SystemID, dev.ProviderID)
		}
		if dev.Info("company_name") != "SyntheticOEM" || dev.Info("model_name") != "TestPhone" {
			t.Fatalf("client_info mismatch: %v", dev.ClientInfo())
		}
		if !dev.PublicKey().Equal(&privA.PublicKey) {
			t.Fatal("PublicKey mismatch")
		}
		// Mutating returned ClientInfo copy must not affect Device.
		ci := dev.ClientInfo()
		ci["company_name"] = "mutated"
		if dev.Info("company_name") != "SyntheticOEM" {
			t.Fatal("ClientInfo did not return defensive copy")
		}
	})

	t.Run("valid PKCS8+PKIX L1 Chrome", func(t *testing.T) {
		raw, _ := buildTestWVD(t, testWVDOpts{
			deviceType:    DeviceTypeChrome,
			securityLevel: SecurityLevelL1,
			systemID:      99001,
			privKey:       privA,
			usePKCS8Priv:  true,
			usePKIXPub:    true,
		})
		dev, err := ParseWVD(raw)
		if err != nil {
			t.Fatalf("ParseWVD: %v", err)
		}
		if dev.DeviceType != DeviceTypeChrome || dev.SecurityLevel != SecurityLevelL1 || dev.SystemID != 99001 {
			t.Fatalf("unexpected device fields: %+v", dev)
		}
	})

	// Build error cases.
	validRaw, _ := buildTestWVD(t, testWVDOpts{privKey: privA})
	mismatchedRaw, _ := buildTestWVD(t, testWVDOpts{privKey: privA, certPubKey: &privB.PublicKey})
	badLevelRaw := bytes.Clone(validRaw)
	badLevelRaw[5] = 4
	trailingRaw := append(bytes.Clone(validRaw), 0x00)

	cases := []struct {
		name string
		raw  []byte
	}{
		{"nil", nil},
		{"wrong version v1", []byte("WVD\x01\x02\x03\x00\x00\x01x\x00\x01y")},
		{"bad magic", []byte("BAD\x02\x02\x03\x00\x00\x01x\x00\x01y")},
		{"invalid security level", badLevelRaw},
		{"mismatched public and private key", mismatchedRaw},
		{"trailing bytes", trailingRaw},
		{"truncated", validRaw[:len(validRaw)-10]},
	}
	for _, tc := range cases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := ParseWVD(tc.raw); err == nil {
				t.Fatalf("ParseWVD(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestParsePSSH(t *testing.T) {
	kid1 := randomBytes(t, 16)
	kid2 := randomBytes(t, 16)

	v0Box := BuildPSSHBox(kid1, kid2)

	// Build v1 PSSH box with empty data payload and 1 KID.
	v1Box := make([]byte, 32+4+16)
	binary.BigEndian.PutUint32(v1Box[0:4], uint32(len(v1Box)))
	copy(v1Box[4:8], "pssh")
	v1Box[8] = 1
	copy(v1Box[12:28], SystemID[:])
	binary.BigEndian.PutUint32(v1Box[28:32], 1)
	copy(v1Box[32:48], kid1)
	binary.BigEndian.PutUint32(v1Box[48:52], 0)

	// Non-Widevine PSSH box followed by Widevine PSSH box.
	otherBox := make([]byte, 32)
	binary.BigEndian.PutUint32(otherBox[0:4], 32)
	copy(otherBox[4:8], "pssh")
	copy(otherBox[12:28], bytes.Repeat([]byte{0x9a}, 16))
	multiBox := append(bytes.Clone(otherBox), v0Box...)

	// Raw WidevinePsshData with provider and content_id.
	rawProto := encode(
		field{2, kid1},
		field{3, "example-provider"},
		field{4, []byte("track-123")},
	)

	cases := []struct {
		name         string
		input        []byte
		wantKIDs     int
		wantProvider string
		wantErr      bool
	}{
		{"v0 box", v0Box, 2, "", false},
		{"v1 box empty payload", v1Box, 1, "", false},
		{"concatenated multi-DRM boxes", multiBox, 2, "", false},
		{"raw protobuf", rawProto, 1, "example-provider", false},
		{"empty", nil, 0, "", true},
		{"non-Widevine only", otherBox, 0, "", true},
		{"truncated box", v0Box[:20], 0, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePSSH(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePSSH: %v", err)
			}
			if len(got.KIDs) != tc.wantKIDs {
				t.Fatalf("KID count %d, want %d", len(got.KIDs), tc.wantKIDs)
			}
			if got.Provider != tc.wantProvider {
				t.Fatalf("provider %q, want %q", got.Provider, tc.wantProvider)
			}
			if len(got.InitData) == 0 {
				t.Fatal("empty InitData")
			}
		})
	}
}

func TestSessionEndToEnd(t *testing.T) {
	wvdRaw, priv := buildTestWVD(t, testWVDOpts{
		deviceType:    DeviceTypeAndroid,
		securityLevel: SecurityLevelL3,
		systemID:      55555,
	})
	dev, err := ParseWVD(wvdRaw)
	if err != nil {
		t.Fatal(err)
	}

	kid := randomBytes(t, 16)
	psshBox := BuildPSSHBox(kid)
	session, err := dev.NewSessionFromPSSH(psshBox)
	if err != nil {
		t.Fatal(err)
	}

	// Verify Challenge SignedMessage structure and RSA-PSS-SHA1 signature.
	signed, err := decode(session.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	if typ, _ := signed.numberOf(1); typ != 1 {
		t.Fatalf("message type %d, want 1 (LICENSE_REQUEST)", typ)
	}
	request, ok := signed.bytesOf(2)
	if !ok {
		t.Fatal("missing request body")
	}
	sig, ok := signed.bytesOf(3)
	if !ok {
		t.Fatal("missing signature")
	}
	hashed := sha1.Sum(request)
	if err := rsa.VerifyPSS(&priv.PublicKey, crypto.SHA1, hashed[:], sig, &rsa.PSSOptions{SaltLength: 20}); err != nil {
		t.Fatalf("RSA-PSS verify failed: %v", err)
	}

	// Simulate license server issuing signing + content keys.
	signingKey, contentKey := randomBytes(t, 16), randomBytes(t, 16)
	license := makeSignedLicense(t, &priv.PublicKey, request, []Key{
		{KID: randomBytes(t, 16), Type: KeyTypeSigning, Key: signingKey},
		{KID: kid, Type: KeyTypeContent, Key: contentKey},
	})

	keys, err := session.Keys(license)
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if len(keys) != 2 || !bytes.Equal(keys[1].KID, kid) || !bytes.Equal(keys[1].Key, contentKey) {
		t.Fatalf("unexpected keys: %+v", keys)
	}

	ck, err := session.ContentKeys(license)
	if err != nil {
		t.Fatalf("ContentKeys: %v", err)
	}
	if len(ck) != 1 || !bytes.Equal(ck[0].Key, contentKey) || !bytes.Equal(ck[0].KID, kid) {
		t.Fatalf("unexpected content keys: %+v", ck)
	}

	// Error cases for tampered/corrupted/mismatched responses.
	sf, _ := decode(license)
	body, _ := sf.bytesOf(2)
	goodSig, _ := sf.bytesOf(3)
	wrappedKey, _ := sf.bytesOf(4)

	badSig := bytes.Clone(goodSig)
	badSig[0] ^= 0xff

	otherPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wrongKeyLicense := makeSignedLicense(t, &otherPriv.PublicKey, request, []Key{
		{KID: kid, Type: KeyTypeContent, Key: contentKey},
	})
	signingOnlyLicense := makeSignedLicense(t, &priv.PublicKey, request, []Key{
		{KID: kid, Type: KeyTypeSigning, Key: signingKey},
	})

	errCases := []struct {
		name string
		resp []byte
	}{
		{"tampered HMAC signature", encode(field{1, 2}, field{2, body}, field{3, badSig}, field{4, wrappedKey})},
		{"missing signature", encode(field{1, 2}, field{2, body}, field{4, wrappedKey})},
		{"wrong SignedMessage type", encode(field{1, 3}, field{2, body}, field{3, goodSig}, field{4, wrappedKey})},
		{"wrong RSA key encrypting session key", wrongKeyLicense},
		{"truncated protobuf", license[:len(license)/2]},
	}
	for _, tc := range errCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := session.Keys(tc.resp); err == nil {
				t.Fatalf("Keys(%s) succeeded, want error", tc.name)
			}
		})
	}
	if _, err := session.ContentKeys(signingOnlyLicense); err == nil {
		t.Fatal("ContentKeys accepted license with no content keys")
	}

	// Verify concurrent use of immutable Device under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := dev.NewSession(kid)
			if err != nil {
				t.Errorf("concurrent NewSession: %v", err)
				return
			}
			m, _ := decode(s.Challenge)
			req, _ := m.bytesOf(2)
			lic := makeSignedLicense(t, &priv.PublicKey, req, []Key{
				{KID: kid, Type: KeyTypeContent, Key: contentKey},
			})
			got, err := s.ContentKeys(lic)
			if err != nil || len(got) != 1 || !bytes.Equal(got[0].Key, contentKey) {
				t.Errorf("concurrent ContentKeys failed: %v", err)
			}
		}()
	}
	wg.Wait()
}
