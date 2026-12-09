package fairplay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestParseTemplateGoldenX86WhiteBox(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/track_1720704575_s1.json")
	if err != nil {
		t.Fatalf("read golden template: %v", err)
	}
	ct, err := os.ReadFile("testdata/track_1720704575_s1.ct")
	if err != nil {
		t.Fatalf("read golden ct: %v", err)
	}
	pt, err := os.ReadFile("testdata/track_1720704575_s1.pt")
	if err != nil {
		t.Fatalf("read golden pt: %v", err)
	}

	k, err := ParseTemplate(raw)
	if err != nil {
		t.Fatalf("ParseTemplate: %v", err)
	}
	if !k.FastPath() {
		t.Fatal("expected FastPath() == true")
	}

	got := append([]byte(nil), ct...)
	k.DecryptSample(got)
	if !bytes.Equal(got, pt) {
		t.Fatal("decrypted sample does not match golden plaintext")
	}

	// Verify additive Rinha fields (device_id, short contentKey) are safely ignored.
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal golden: %v", err)
	}
	obj["device_id"] = "0123456789abcdef"
	obj["contentKey"] = base64.StdEncoding.EncodeToString(make([]byte, 468))
	enriched, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal enriched: %v", err)
	}
	k2, err := ParseTemplate(enriched)
	if err != nil {
		t.Fatalf("ParseTemplate with additive Rinha fields: %v", err)
	}
	if !bytes.Equal(k.KeyBytes(), k2.KeyBytes()) || !bytes.Equal(k.IVBytes(), k2.IVBytes()) {
		t.Fatal("extracted key/iv mismatch with additive fields")
	}
}

func TestParseTemplateCompactAndAdditiveAESCBC(t *testing.T) {
	t.Parallel()
	key := []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f}
	iv := []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}

	// Canonical compact form (native-lite ?format=aes128cbc)
	canonical := []byte(`{"arch":"aes128cbc","key":"` + base64.RawStdEncoding.EncodeToString(key) + `","iv":"` + base64.RawStdEncoding.EncodeToString(iv) + `"}`)
	k1, err := ParseTemplate(canonical)
	if err != nil {
		t.Fatalf("canonical compact parse: %v", err)
	}
	if !bytes.Equal(k1.KeyBytes(), key) || !bytes.Equal(k1.IVBytes(), iv) {
		t.Fatal("canonical compact key/iv mismatch")
	}

	// Standard padded JSON with extra fields (native-lite additive aesKey/aesIv)
	additive := []byte(`{"adamId":"1","aesKey":"` + base64.StdEncoding.EncodeToString(key) + `","aesIv":"` + base64.StdEncoding.EncodeToString(iv) + `","device_id":"abc"}`)
	k2, err := ParseTemplate(additive)
	if err != nil {
		t.Fatalf("additive aesKey/aesIv parse: %v", err)
	}
	if !bytes.Equal(k2.KeyBytes(), key) || !bytes.Equal(k2.IVBytes(), iv) {
		t.Fatal("additive key/iv mismatch")
	}
}

func TestParseTemplateRejectsCorruptedWhiteBox(t *testing.T) {
	t.Parallel()
	// Zeroed ctx/state cannot form a GF(2)-linear bijection and must fail closed.
	body, err := json.Marshal(map[string]string{
		"ctx":   base64.StdEncoding.EncodeToString(make([]byte, ctxSize)),
		"state": base64.StdEncoding.EncodeToString(make([]byte, stateSize)),
		"rcx":   "0x1",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParseTemplate(body)
	if !errors.Is(err, ErrAESExtractFailed) {
		t.Fatalf("err = %v, want ErrAESExtractFailed", err)
	}
}
