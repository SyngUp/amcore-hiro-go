package fairplay

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"testing"
	"time"
)

func TestGUIDAndF1Parity(t *testing.T) {
	vectors := []struct {
		aid      string
		digest20 string
		guid     string
	}{
		{"4b83c5e60a33f2d6", "2c3362d531abd4c8b7ad8024e64f1d0a63caf312", "2c3362d531abd4c8b7ad8024e64f1d0a63ca.00000000000000.00000000000000.56630dc1f5028e.00000000000000.00000000000000"},
		{"0000000000000000", "8b8b4e6a39ef24afd3bd1de82b7c0ccebfd0bc3f", "8b8b4e6a39ef24afd3bd1de82b7c0ccebfd0.00000000000000.00000000000000.e6c2e29326a662.00000000000000.00000000000000"},
		{"ffffffffffffffff", "d2acbf71a51822f7a3c82a5f91f1089d5ccd42aa", "d2acbf71a51822f7a3c82a5f91f1089d5ccd.00000000000000.00000000000000.66b06ade021c3f.00000000000000.00000000000000"},
		{"1234567890abcdef", "f7ac910086890f9e8e87bf596475f7555929ee19", "f7ac910086890f9e8e87bf596475f7555929.00000000000000.00000000000000.368e44c8916e9c.00000000000000.00000000000000"},
		{"deadbeefcafebabe", "1b3ab6cab41bc775742b2b664a973067b53062f9", "1b3ab6cab41bc775742b2b664a973067b530.00000000000000.00000000000000.27116ee176270d.00000000000000.00000000000000"},
	}
	for _, v := range vectors {
		d, err := f1Digest20(v.aid)
		if err != nil {
			t.Fatalf("f1Digest20(%q): %v", v.aid, err)
		}
		if got := hex.EncodeToString(d); got != v.digest20 {
			t.Fatalf("f1Digest20(%q) = %s, want %s", v.aid, got, v.digest20)
		}
		g, err := BuildGUID(v.aid, "", "")
		if err != nil {
			t.Fatalf("BuildGUID(%q): %v", v.aid, err)
		}
		if g != v.guid {
			t.Fatalf("BuildGUID(%q) = %s, want %s", v.aid, g, v.guid)
		}
		if ok, err := VerifyGUID(g, v.aid); err != nil || !ok {
			t.Fatalf("VerifyGUID(%q): ok=%v err=%v", v.aid, ok, err)
		}
	}
}

func TestIdentityParity(t *testing.T) {
	vectors := []struct {
		user       string
		aid        string
		f1         string
		f4         string
		devID      string
		hwHash     string
		legacyGUID string
	}{
		{
			user:       "alice@example.com",
			aid:        "0eb37c145f84e3a8",
			f1:         "76263e599f02ef886032754b434efcafebfd",
			f4:         "633f87b7520755",
			devID:      "10bf36e7-bc51-3d0b-53f4-6dc45a6bfaa1",
			hwHash:     "688c67e6d108e620ce9bb6575b733815b8c919fb",
			legacyGUID: "76263e599f02ef886032754b434efcafebfd.00000000000000.00000000000000.633f87b7520755.00000000000000.00000000000000",
		},
		{
			user:       "test-user",
			aid:        "a8191118ede3d7a1",
			f1:         "cef574988d2d119376bae97c2e2bccf5367b",
			f4:         "e6d7cc314d98a1",
			devID:      "4ce9a6cd-163e-e465-ad3b-0ad749342c00",
			hwHash:     "b304eb5100c4e5d69a82bed523c3dca78290b15f",
			legacyGUID: "cef574988d2d119376bae97c2e2bccf5367b.00000000000000.00000000000000.e6d7cc314d98a1.00000000000000.00000000000000",
		},
	}
	seenF2 := map[string]bool{}
	for _, v := range vectors {
		id, err := IdentityFromUsername(v.user)
		if err != nil {
			t.Fatalf("IdentityFromUsername(%q): %v", v.user, err)
		}
		wantF2, err := F2FromAndroidID(v.aid)
		if err != nil {
			t.Fatalf("F2FromAndroidID(%q): %v", v.aid, err)
		}
		if wantF2 == DefaultF2 || len(wantF2) != 14 {
			t.Fatalf("F2FromAndroidID(%q) = %q, want 14-hex non-zero", v.aid, wantF2)
		}
		seenF2[wantF2] = true
		wantGUID := v.f1 + "." + wantF2 + ".00000000000000." + v.f4 + ".00000000000000.00000000000000"
		if id.AndroidID != v.aid || id.GUID != wantGUID || id.DeviceID != v.devID {
			t.Fatalf("IdentityFromUsername(%q) = %+v, want GUID %s", v.user, id, wantGUID)
		}
		if gotF2, ok := GUIDF2(id.GUID); !ok || gotF2 != wantF2 {
			t.Fatalf("GUIDF2(%q) = (%q, %v), want (%q, true)", id.GUID, gotF2, ok, wantF2)
		}
		legacy, err := IdentityFromUsernameWithF2(v.user, DefaultF2)
		if err != nil || legacy.GUID != v.legacyGUID {
			t.Fatalf("IdentityFromUsernameWithF2(%q, DefaultF2) = (%+v, %v), want %s", v.user, legacy, err, v.legacyGUID)
		}
		hw, err := id.HardwareHash()
		if err != nil || hex.EncodeToString(hw) != v.hwHash {
			t.Fatalf("HardwareHash(%q) = %x, want %s", v.user, hw, v.hwHash)
		}
	}
	if len(seenF2) != len(vectors) {
		t.Fatalf("expected distinct per-device F2 segments, got %v", seenF2)
	}

	// Verify deterministic per-device Android User-Agent and AuthKit Client-Info derivation.
	for _, entry := range AndroidDeviceModels {
		if entry.DT != "66" {
			t.Fatalf("AndroidDeviceModels entry %q has DT=%q, want \"66\"", entry.Model, entry.DT)
		}
	}
	if got := NormalizeAndroidUserAgent("Music/6.0 Android/13 model/Pixel 7 build/TQ3A.230805.001 (dt:65) "); got != "Music/6.0 Android/13 model/Pixel 7 build/TQ3A.230805.001 (dt:66)" {
		t.Fatalf("NormalizeAndroidUserAgent = %q", got)
	}
	if got := NormalizeAndroidUserAgent("CustomAgent/1.0 (dt:65)"); got != "CustomAgent/1.0 (dt:65)" {
		t.Fatalf("NormalizeAndroidUserAgent altered non-Android UA: %q", got)
	}
	m := AndroidDeviceModelFor("4b83c5e60a33f2d6")
	ua := AndroidUserAgent("4b83c5e60a33f2d6")
	ci := AndroidClientInfo("4b83c5e60a33f2d6")
	if ua != "Music/6.0 Android/"+m.OSVersion+" model/"+m.Model+" build/"+m.Build+" (dt:"+m.DT+")" {
		t.Fatalf("unexpected AndroidUserAgent: %q", ua)
	}
	if ci != "<"+m.Model+"> <Android;"+m.OSVersion+";"+m.Build+"> <com.apple.AuthKit/1 (com.apple.android.music/6.0)>" {
		t.Fatalf("unexpected AndroidClientInfo: %q", ci)
	}
}

func TestMovieIDParity(t *testing.T) {
	vectors := []struct {
		seed uint32
		want uint64
	}{
		{0, 0x076f88c6cb384deb},
		{1, 0x70bcdd092d86b362},
		{7, 0x5cbde29b54cfb7e8},
		{42, 0x68773a9e18a69b21},
		{305419896, 0x9e4f05e381d0d404},
	}
	for _, v := range vectors {
		got := generateMovieIDSeeded(v.seed)
		if got != v.want {
			t.Fatalf("generateMovieIDSeeded(%d) = 0x%016x, want 0x%016x", v.seed, got, v.want)
		}
		if !isValidMovieID(got) {
			t.Fatalf("movieID 0x%016x invalid", got)
		}
	}
}

func TestDFuncParity(t *testing.T) {
	vectors := []struct {
		r2Hex   string
		daskHex string
	}{
		{"000d1a2734414e5b6875828f9ca9b6c3d0ddeaf704", "386fc032f786ca10c0a0f99215ad92e5"},
		{"25323f4c596673808d9aa7b4c1cedbe8f5020f1c29", "9923b852c37791b65603d1ec5e86480f"},
		{"4a5764717e8b98a5b2bfccd9e6f3000d1a2734414e", "acc57fe3971a3a119907773cd4293de7"},
	}
	for _, v := range vectors {
		r2, _ := hex.DecodeString(v.r2Hex)
		got, err := dFunc(r2)
		if err != nil {
			t.Fatalf("dFunc: %v", err)
		}
		if hex.EncodeToString(got) != v.daskHex {
			t.Fatalf("dFunc(%s) = %x, want %s", v.r2Hex, got, v.daskHex)
		}
	}
}

func TestCKCParity(t *testing.T) {
	r1 := make([]byte, 44)
	for i := range r1 {
		r1[i] = byte(i)
	}
	ar := make([]byte, 16)
	sk := make([]byte, 16)
	ck := make([]byte, 16)
	civ := make([]byte, 16)
	for i := 0; i < 16; i++ {
		ar[i] = byte(16 + i)
		sk[i] = byte(32 + i)
		ck[i] = byte(48 + i)
		civ[i] = byte(64 + i)
	}
	ivSeed := []byte("0123456789abcdef")

	wrapKey, err := ckcWrapKey(r1, ar)
	if err != nil {
		t.Fatalf("ckcWrapKey: %v", err)
	}
	if hex.EncodeToString(wrapKey) != "d0d67b09f340d52579b79da5c2ac031b" {
		t.Fatalf("ckcWrapKey = %x", wrapKey)
	}

	blob, err := buildCKCForTest(r1, ar, sk, ck, civ, ivSeed)
	if err != nil {
		t.Fatalf("buildCKCForTest: %v", err)
	}
	wantBlob := "00000001000000003031323334353637383961626364656600000080edba85abac85ee8bb191d9a0e9eb0538f218430324e19fcae041884ba806e9b15e568cbda0e4e754fc1ca87236751b774dcb793766f7a7159cb7b9bc01d16e71109ea784e296a6074e32cf869c88504f5f1511ee6b5fad73eb65456d6b3b22a8ed2713871cd2a623b34dd1f916c5d2fe94bb680574a399f300bacb32f18ea664"
	if hex.EncodeToString(blob) != wantBlob {
		t.Fatalf("CKC blob mismatch:\ngot:  %x\nwant: %s", blob, wantBlob)
	}

	msg, err := ParseCKC(blob)
	if err != nil {
		t.Fatalf("ParseCKC: %v", err)
	}
	key, err := UnwrapCKC(msg, r1, ar, sk)
	if err != nil {
		t.Fatalf("UnwrapCKC: %v", err)
	}
	if !bytes.Equal(key.Key, ck) || !bytes.Equal(key.IV, civ) {
		t.Fatalf("unwrapped key/iv mismatch")
	}
}

func makeTestRSA2048Cert(t *testing.T) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-fps-leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return der, priv
}

func TestSPCEndToEndWithCKC(t *testing.T) {
	certDER, priv := makeTestRSA2048Cert(t)
	keyURI := "skd://itunes.apple.com/P000000000/s1/e1"

	art, err := BuildSPC(SPCRequest{
		CertDER: certDER,
		KeyURI:  keyURI,
		AdamID:  1479599888,
		Now:     1700000000,
	})
	if err != nil {
		t.Fatalf("BuildSPC: %v", err)
	}

	parsed, err := parseSPCContainer(art.Data, certDER, art.Materials.SPCK, priv)
	if err != nil {
		t.Fatalf("parseSPCContainer with privKey: %v", err)
	}
	if !bytes.Equal(parsed.UnwrappedSPCK, art.Materials.SPCK) {
		t.Fatalf("unwrapped SPCK mismatch")
	}
	if !bytes.Equal(parsed.PlaintextTLLV, art.TLLV) {
		t.Fatalf("plaintext TLLV mismatch")
	}
	if art.Materials.AssetID != keyURI {
		t.Fatalf("AssetID = %q, want %q", art.Materials.AssetID, keyURI)
	}

	// Simulate server wrapping a content key into a CKC using the SPC materials.
	wantKey := []byte("0123456789abcdef")
	wantIV := []byte("fedcba9876543210")
	ckcBytes, err := buildCKCForTest(
		art.Materials.R1,
		art.Materials.AntiReplaySeed,
		art.Materials.SK,
		wantKey,
		wantIV,
		[]byte("1122334455667788"),
	)
	if err != nil {
		t.Fatalf("buildCKCForTest: %v", err)
	}
	msg, err := ParseCKC(ckcBytes)
	if err != nil {
		t.Fatalf("ParseCKC: %v", err)
	}
	got, err := UnwrapCKC(msg, art.Materials.R1, art.Materials.AntiReplaySeed, art.Materials.SK)
	if err != nil {
		t.Fatalf("UnwrapCKC: %v", err)
	}
	if !bytes.Equal(got.Key, wantKey) || !bytes.Equal(got.IV, wantIV) {
		t.Fatalf("unwrapped content key/iv mismatch")
	}
}
