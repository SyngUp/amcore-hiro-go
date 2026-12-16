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

func generateTestRSA2048Cert(t *testing.T) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "test-fps-leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	return der, priv
}

func TestSPCV3AndDeviceAuthGoldenVectors(t *testing.T) {
	mk := make([]byte, 16)
	for i := range mk {
		mk[i] = byte(i)
	}
	ek, eiv, ik, err := DeriveSPCV3Keys(mk)
	if err != nil {
		t.Fatalf("DeriveSPCV3Keys: %v", err)
	}
	if hex.EncodeToString(ek) != "c9712223b6fe18c5b838f3f738a62c18" ||
		hex.EncodeToString(eiv) != "39c0b3e706db0c8fd5871266541df355" ||
		hex.EncodeToString(ik) != "a0a2ec93907a5c4c882d94127c8eb566" {
		t.Fatalf("unexpected v3 keys: ek=%x iv=%x ik=%x", ek, eiv, ik)
	}

	cmacCases := []struct {
		in   []byte
		want string
	}{
		{nil, "904f7879ca210ee0a5139f17d68c0c98"},
		{mk, "86c1ea03e3db26df82b26c4b81582a7d"},
		{func() []byte {
			b := make([]byte, 20)
			for i := range b {
				b[i] = byte(i)
			}
			return b
		}(), "10bbe762a1ca2ef82b61e7046d2f52ab"},
	}
	for i, tc := range cmacCases {
		got, err := ComputeSPCV3CMAC(ik, tc.in)
		if err != nil {
			t.Fatalf("cmac[%d]: %v", i, err)
		}
		if hex.EncodeToString(got) != tc.want {
			t.Fatalf("cmac[%d] = %x, want %s", i, got, tc.want)
		}
	}

	certSHA1 := make([]byte, 20)
	for i := range certSHA1 {
		certSHA1[i] = byte(i)
	}
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	mat := make([]byte, 32)
	for i := range mat {
		mat[i] = byte(i)
	}
	eda, err := EncodeExtDeviceAuthBlock(ExtDeviceAuthOptions{
		CertSHA1:        certSHA1,
		Nonce:           nonce,
		SessionMaterial: mat,
	})
	if err != nil {
		t.Fatalf("EncodeExtDeviceAuthBlock: %v", err)
	}
	wantEDA := "0000000200000050e92c2ed8770c3303ccd8a474b1bf1d54e77c12d44b1d064930e5477758fc2be183917e0c3bbff90549aa0ec7d3903c39e5308212737b5d4bd07b0149f4a2e148082c47680f3af0109fd8ce842c9f5530"
	if hex.EncodeToString(eda) != wantEDA {
		t.Fatalf("ext_dev_auth = %x\nwant           %s", eda, wantEDA)
	}
	decEDA, err := DecodeExtDeviceAuthBlock(eda)
	if err != nil {
		t.Fatalf("DecodeExtDeviceAuthBlock: %v", err)
	}
	if decEDA.Version != 2 || decEDA.Flags != ExtDeviceAuthFlags || decEDA.AuthType != ExtDeviceAuthType || !bytes.Equal(decEDA.CertSHA1, certSHA1) {
		t.Fatalf("unexpected decoded ExtDeviceAuth: %+v", decEDA)
	}

	macID, err := EncodeMacOSDeviceIdentityFromUUID("11223344-5566-7788-99AA-BBCCDDEEFF00", 1, 2, 0x001A0703)
	if err != nil {
		t.Fatalf("EncodeMacOSDeviceIdentityFromUUID: %v", err)
	}
	if hex.EncodeToString(macID) != "0000000100000002112233445566778899aabbccddeeff000000000000000000001a0703" {
		t.Fatalf("macos_dev_id = %x", macID)
	}
	decMac, err := DecodeMacOSDeviceIdentityValue(macID)
	if err != nil {
		t.Fatalf("DecodeMacOSDeviceIdentityValue: %v", err)
	}
	if decMac.PlatformUUIDStr != "11223344-5566-7788-99AA-BBCCDDEEFF00" || decMac.OSVersion != 0x001A0703 {
		t.Fatalf("unexpected decoded macOS DeviceIdentity: %+v", decMac)
	}
}

func TestBuildSPCV3VideoAndInspectRoundTrip(t *testing.T) {
	certDER, priv := generateTestRSA2048Cert(t)
	r2v3 := bytes.Repeat([]byte{0xAB}, R2V3StdLen)
	skr1v3 := bytes.Repeat([]byte{0xCD}, SKR1V3StdLen)
	winCtx := EncodeWindowsExtContextValue(0x0102030405060708, 0, 0, []byte{1, 2, 3, 4})
	opts := WindowsV3VideoTLLVOptions(2, nil, nil, r2v3, skr1v3, winCtx)

	art, err := BuildSPCV3Video(SPCRequest{
		CertDER:     certDER,
		KeyURI:      "skd://itunes.apple.com/P123456789/s1/e1",
		AdamID:      123456789,
		TLLVOptions: &opts,
	})
	if err != nil {
		t.Fatalf("BuildSPCV3Video: %v", err)
	}

	insp, err := InspectSPC(art.Data, certDER, nil, priv)
	if err != nil {
		t.Fatalf("InspectSPC(priv): %v", err)
	}
	if !insp.Valid || insp.Version != SPCv3Version || !insp.Decrypted {
		t.Fatalf("unexpected SPC v3 inspection: %+v", insp)
	}
	tags := make(map[uint64][]byte)
	for _, b := range insp.Blocks {
		tags[b.Tag] = b.Value
	}
	if !bytes.Equal(tags[TagR2V3], r2v3) {
		t.Fatalf("TagR2V3 mismatch")
	}
	if !bytes.Equal(tags[TagSKR1V3], skr1v3) {
		t.Fatalf("TagSKR1V3 mismatch")
	}
	if !bytes.Equal(tags[TagWindowsExtContext], winCtx) {
		t.Fatalf("TagWindowsExtContext mismatch")
	}
	if _, ok := tags[TagSupportedKeyFormats]; !ok {
		t.Fatal("missing TagSupportedKeyFormats")
	}
	if _, ok := tags[TagWindowsExtFlags]; !ok {
		t.Fatal("missing TagWindowsExtFlags")
	}
}
