package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"math/rand"
	"testing"
)

func TestAES128ScheduleAndInvert(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for iter := range 200 {
		var key [16]byte
		rng.Read(key[:])
		decRK := expandAES128DecryptKeys(key)
		gotKey := invertAES128KeySchedule(decRK[0])
		if gotKey != key {
			t.Fatalf("iter %d: invertAES128KeySchedule(%x) = %x, want %x", iter, decRK[0], gotKey, key)
		}
		if decRK[10] != key {
			t.Fatalf("iter %d: decRK[10] = %x, want %x", iter, decRK[10], key)
		}
	}
}

func TestAESCBCMatchesStdlibAllSizesAndAlignments(t *testing.T) {
	rng := rand.New(rand.NewSource(1337))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	k, err := NewKey(key[:], iv[:])
	if err != nil {
		t.Fatal(err)
	}
	if !k.FastPath() {
		t.Fatal("expected FastPath() == true")
	}
	stdBlk, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	sizes := make([]int, 0, 120)
	for b := 0; b <= 72; b++ {
		sizes = append(sizes, b*16)
	}
	sizes = append(sizes, 0, 1, 7, 15, 17, 31, 33, 65, 127, 129, 255, 257, 511, 513, 1024*16+13, 4096)

	for _, sz := range sizes {
		raw := make([]byte, sz+32)
		rng.Read(raw)
		for align := range 16 {
			src := raw[align : align+sz]
			got := bytes.Clone(src)
			k.DecryptSample(got)

			want := bytes.Clone(src)
			aligned := sz &^ 15
			if aligned > 0 {
				cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want[:aligned], want[:aligned])
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("sz=%d align=%d: mismatch", sz, align)
			}
		}
	}
}

func TestKeyMarshalAndUnmarshal(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 16)
	iv := bytes.Repeat([]byte{0x22}, 16)
	k, err := NewKey(key, iv)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := k.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(bin) != BinaryKeySize {
		t.Fatalf("MarshalBinary len=%d, want %d", len(bin), BinaryKeySize)
	}
	k2, err := UnmarshalKey(bin)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k2.KeyBytes(), key) || !bytes.Equal(k2.IVBytes(), iv) {
		t.Fatal("binary round-trip mismatch")
	}

	rawJSON, _ := json.Marshal(map[string]string{
		"arch": "aes128cbc",
		"key":  base64.RawStdEncoding.EncodeToString(key),
		"iv":   base64.RawStdEncoding.EncodeToString(iv),
	})
	k3, err := UnmarshalKey(rawJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k3.KeyBytes(), key) || !bytes.Equal(k3.IVBytes(), iv) {
		t.Fatal("json round-trip mismatch")
	}

	if _, err := NewKey(key[:8], iv); err == nil {
		t.Fatal("expected error for short key")
	}
	if _, err := NewKey(key, iv[:8]); err == nil {
		t.Fatal("expected error for short iv")
	}
}
