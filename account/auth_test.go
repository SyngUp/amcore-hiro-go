package account

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
)

func TestADIHashesAndOTPsParity(t *testing.T) {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	dk := make([]byte, 16)
	for i := range dk {
		dk[i] = byte(16 + i)
	}
	counter := uint32(56666666)

	ah := arithmeticHash(seed)
	if hex.EncodeToString(ah[:]) != "d9a9fc1a9856ce095dc0bd918967db7ea5d2d8628a22b63d84f434db37c0ab69" {
		t.Fatalf("arithmeticHash = %x", ah)
	}
	storeOTP, err := generateStoreOTP(seed, counter, dk)
	if err != nil || hex.EncodeToString(storeOTP) != "a5c371a19e8bacbf69fe0b7699fa8b41" {
		t.Fatalf("generateStoreOTP = %x, err=%v", storeOTP, err)
	}

	anh := androidHash(seed)
	if hex.EncodeToString(anh[:]) != "e9dd7d71dec6cdabd564b4d24f126bd2ff89480acc12cd6e43c590b87e5fef4b" {
		t.Fatalf("androidHash = %x", anh)
	}
	andOTP, err := generateAndroidOTP(seed, counter, dk)
	if err != nil || hex.EncodeToString(andOTP) != "6c8d27936fa1776b422678d21e595400" {
		t.Fatalf("generateAndroidOTP = %x, err=%v", andOTP, err)
	}

	mh := macHash(seed)
	if hex.EncodeToString(mh[:]) != "4a5d47fe89794cfa050cd3d702eefd2590d8ba4e96a300e2e7f1d592cd1f97bf" {
		t.Fatalf("macHash = %x", mh)
	}
	macOTP, err := generateMacOTP(seed, counter, dk)
	if err != nil || hex.EncodeToString(macOTP) != "cbf0bbb9999ba774c2c116f103bc51a4" {
		t.Fatalf("generateMacOTP = %x, err=%v", macOTP, err)
	}
}

func TestDeviceKeyDecodingParity(t *testing.T) {
	sec272 := make([]byte, 272)
	for i := range sec272 {
		sec272[i] = byte(i*17 + 5)
	}
	dec272, err := decodeStoreSecondary(sec272)
	if err != nil {
		t.Fatalf("decodeStoreSecondary: %v", err)
	}
	kStore, err := decodeStoreDeviceKey(dec272)
	if err != nil || hex.EncodeToString(kStore) != "3cdab46dab6a5f837f851ea5ea2ef4c3" {
		t.Fatalf("decodeStoreDeviceKey = %x, err=%v", kStore, err)
	}

	sec384 := make([]byte, 384)
	for i := range sec384 {
		sec384[i] = byte(i*23 + 11)
	}
	kAnd, err := decodeAndroidDeviceKey(sec384)
	if err != nil || hex.EncodeToString(kAnd) != "c0519fc33889ef81e24b8f05a1932cf2" {
		t.Fatalf("decodeAndroidDeviceKey = %x, err=%v", kAnd, err)
	}

	sec400 := make([]byte, 400)
	for i := range sec400 {
		sec400[i] = byte(i*29 + 13)
	}
	kMac, err := decodeMacDeviceKey(sec400)
	if err != nil || hex.EncodeToString(kMac) != "55590ec149653664a681bf49e2ba7ab4" {
		t.Fatalf("decodeMacDeviceKey = %x, err=%v", kMac, err)
	}
}

func TestProvisioningHardwareDigestParity(t *testing.T) {
	hw := make([]byte, 20)
	for i := range hw {
		hw[i] = byte(i)
	}
	sp, err := parseProvStartParams()
	if err != nil {
		t.Fatalf("parseProvStartParams: %v", err)
	}
	dig, err := makeProvisioningHardwareDigest(hw, sp.hardware[:256])
	if err != nil {
		t.Fatalf("makeProvisioningHardwareDigest: %v", err)
	}
	if hex.EncodeToString(dig) != "449ecba50794c26b710a5a59f30e417159a2349e" {
		t.Fatalf("makeProvisioningHardwareDigest = %x", dig)
	}
}

func TestSAPCryptoParity(t *testing.T) {
	skey := make([]byte, 16)
	snonce := make([]byte, 16)
	for i := 0; i < 16; i++ {
		skey[i] = byte(i + 1)
		snonce[i] = byte(i + 17)
	}
	sblob := make([]byte, 448)
	for i := range sblob {
		sblob[i] = byte(i * 7)
	}
	sbody := []byte("<plist>hello</plist>")
	sig, err := signSAPRequest(skey, snonce, sblob, sbody)
	if err != nil {
		t.Fatalf("signSAPRequest: %v", err)
	}
	sum := sha256.Sum256(sig)
	if hex.EncodeToString(sum[:]) != "9d6006a26b66d9ee19eede664414c66f8c1d0448bd9f1846ad6336cabd9a41a9" {
		t.Fatalf("SAP sig SHA-256 = %x", sum)
	}

	msg := make([]byte, 36)
	for i := range msg {
		msg[i] = byte(i)
	}
	seed := make([]byte, 20)
	for i := range seed {
		seed[i] = byte(i)
	}
	oaep, err := encodeInitialOAEP(msg, seed)
	if err != nil {
		t.Fatalf("encodeInitialOAEP: %v", err)
	}
	oaepSum := sha256.Sum256(oaep)
	if hex.EncodeToString(oaepSum[:]) != "4400cab9404347548e920cf6ecaf094e525f4fc9e0be8ff60d4d73e9dcbf1f45" {
		t.Fatalf("OAEP SHA-256 = %x", oaepSum)
	}

	b := make([]byte, 64)
	for i := range b {
		b[i] = byte(i)
	}
	enc, err := encryptInitialPayload(b[0:16], b[16:32], b[0:11], b[32:48], b[48:64], 66)
	if err != nil {
		t.Fatalf("encryptInitialPayload: %v", err)
	}
	if hex.EncodeToString(enc) != "6968e23d9728cbbe0b54e1f5e1e77911d9a902ee38abb94e95b5754650020b1db53f46ce8889b6b7efdf3cab02bb4522" {
		t.Fatalf("encryptInitialPayload = %x", enc)
	}
}

func TestCookieJarAndSessionCompat(t *testing.T) {
	jar := &CookieJar{}
	hdr := http.Header{}
	hdr.Add("Set-Cookie", "itspod=42; Domain=.apple.com; Path=/")
	hdr.Add("Set-Cookie", "mz_at0-123=tokval; Domain=.itunes.apple.com; Path=/WebObjects")
	jar.UpdateFromHeaders("https://play.itunes.apple.com/WebObjects/MZPlay.woa/music/fps", hdr)

	got := jar.HeaderFor("https://play.itunes.apple.com/WebObjects/MZPlay.woa/music/fps")
	if got != "mz_at0-123=tokval; itspod=42" {
		t.Fatalf("HeaderFor = %q", got)
	}

	flat := []byte(`{"dsid":"12345","passwordToken":"tok","storefront":"143441-1,29","guid":"abc","cookies":[{"name":"a","value":"b","domain":".apple.com","path":"/"}]}`)
	sess, err := UnmarshalStoreSession(flat)
	if err != nil {
		t.Fatalf("UnmarshalStoreSession(flat): %v", err)
	}
	if sess.DSID != "12345" || sess.PasswordToken != "tok" || sess.GUID != "abc" {
		t.Fatalf("flat session mismatch: %+v", sess)
	}

	nested := []byte(`{"guid":"xyz","storefront":"143441","account":{"dsPersonId":99999,"passwordToken":"ptok"},"cookies":{"list":[{"name":"k","value":"v"}]}}`)
	sess2, err := UnmarshalStoreSession(nested)
	if err != nil {
		t.Fatalf("UnmarshalStoreSession(nested): %v", err)
	}
	if sess2.DSID != "99999" || sess2.PasswordToken != "ptok" || sess2.GUID != "xyz" {
		t.Fatalf("nested session mismatch: %+v", sess2)
	}
}
