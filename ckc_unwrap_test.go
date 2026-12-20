package amcore

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func buildExtendedCKCTest(t *testing.T, r1, arSeed, sk, ivSeed, contentIV, wrappedKey []byte, payload []byte) []byte {
	t.Helper()
	ct := make([]byte, len(payload))
	blk, err := aes.NewCipher(sk)
	if err != nil {
		t.Fatal(err)
	}
	cipher.NewCBCEncrypter(blk, wrappedKey).CryptBlocks(ct, payload)
	ext := make([]byte, 0, 72+len(ct))
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], 32)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(ct)))
	ext = append(ext, hdr[:]...)
	ext = append(ext, contentIV...)
	ext = append(ext, wrappedKey...)
	ext = append(ext, 0, 0, 0, 2, 0xCA, 0xFE, 0xBA, 0xBE)
	ext = append(ext, bytes.Repeat([]byte{0x66}, 24)...)
	ext = append(ext, ct...)
	slab := func(tag uint64, val []byte) []byte {
		total := ((len(val) / 16) + 1) * 16
		out := make([]byte, 16+total)
		binary.BigEndian.PutUint64(out[0:8], tag)
		binary.BigEndian.PutUint32(out[8:12], uint32(total))
		binary.BigEndian.PutUint32(out[12:16], uint32(len(val)))
		copy(out[16:], val)
		return out
	}
	slabs := append(slab(0xEA74C4645D5EFEE9, r1), slab(0x657F8B8DA628EF83, ext)...)
	sum := sha1.Sum(r1)
	wrapBlock, err := aes.NewCipher(sum[:16])
	if err != nil {
		t.Fatal(err)
	}
	wrapKey := make([]byte, 16)
	wrapBlock.Encrypt(wrapKey, arSeed)
	wrapped := make([]byte, len(slabs))
	blk2, err := aes.NewCipher(wrapKey)
	if err != nil {
		t.Fatal(err)
	}
	cipher.NewCBCEncrypter(blk2, ivSeed).CryptBlocks(wrapped, slabs)
	raw := make([]byte, 28+len(wrapped))
	binary.BigEndian.PutUint32(raw[0:4], 1)
	copy(raw[8:24], ivSeed)
	binary.BigEndian.PutUint32(raw[24:28], uint32(len(wrapped)))
	copy(raw[28:], wrapped)
	return raw
}

func TestUnwrapCKCKeyMaterialExtendedVideoKey(t *testing.T) {
	r1 := bytes.Repeat([]byte{0x11}, 44)
	arSeed := bytes.Repeat([]byte{0x22}, 16)
	sk := bytes.Repeat([]byte{0x44}, 16)
	ivSeed := bytes.Repeat([]byte{0x33}, 16)
	contentIV := bytes.Repeat([]byte{0x45}, 16)
	wrappedKey := bytes.Repeat([]byte{0x55}, 16)
	payload, err := hex.DecodeString("c1b051be302ef95b90c55944105674d740c18c36af75c6d36f45d8a5968dead47d5156236a482a0c7a8a52ec9389dd78637a943d3955d13193ab0a0eaf4996002dbff790d98cf8cac278b6ad2d2db504979be370aaf47b3689b11498603471c61c966bc59e4a339e591868ba88e1dff261dcc2cd4d621d56290a933e17c99df7506d242e492c73de113d41148673a1c9c1814e3a50840d6a17437c3ee123b2a25edca46f571f69d48cd52947760ce740f99c398e25bac7d2cb097beddedc555fb44c9de874149966bf27735e847a050f011c5c4a4257058533393c5ca6dfbb04a36fd698816f67a717ce7e826480f3250828dc3061df8fd4df70eacfdd172e68d215129da64dcbc0191383984ca561c7224e9624fe5b1230b15cf6dd2f906010bb3bf63cd1fb25bfad30e6347ed3a0af36df88275d557ce36f5d0671c3833d78445d60b073489cf98e223bd71f8265e943d7b3f9fb57b503fa31d7f144b6de655a5dd94725ee79240bb324f71b256e1f19e8eb260d6726de4e8e207b448c7ee54dc5e0d3d7394ac5489397d5f2f685a1b6ddf8b466c6a318b778e4affa9e2d36b64e21116ebf546a4a14353fcc25787928492fa45a5a50638eda724f5aac2b67")
	if err != nil {
		t.Fatal(err)
	}
	raw := buildExtendedCKCTest(t, r1, arSeed, sk, ivSeed, contentIV, wrappedKey, payload)
	if _, err := fairplay.ParseCKC(raw); err != nil {
		t.Fatal(err)
	}
	km, err := unwrapCKCKeyMaterial(raw, r1, arSeed, sk, "skd://video")
	if err != nil {
		t.Fatalf("unwrapCKCKeyMaterial: %v", err)
	}
	if !km.Extended || !bytes.Equal(km.ExtendedPayload, payload) || !bytes.Equal(km.ContentIV, contentIV) {
		t.Fatalf("extended metadata mismatch: %+v", km)
	}
	if hex.EncodeToString(km.Key.KeyBytes()) != "7dba0311ee31b98e0ea8c804862a9020" {
		t.Fatalf("derived key = %x, want 7dba0311ee31b98e0ea8c804862a9020", km.Key.KeyBytes())
	}
	if hex.EncodeToString(km.Key.IVBytes()) != hex.EncodeToString(contentIV) {
		t.Fatalf("key IV = %x, want %x", km.Key.IVBytes(), contentIV)
	}
}
