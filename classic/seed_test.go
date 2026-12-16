package classic

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func makeSeedTestSinf2(trackType uint32, keyID uint32, fourcc string, userID uint32) []byte {
	block := []byte{0x04, 0x82, 0x01, 0x5c}
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], trackType)
	block = append(block, hdr[:]...)
	var kid [4]byte
	binary.BigEndian.PutUint32(kid[:], keyID)
	block = append(block, kid[:]...)
	block = append(block, bytes.Repeat([]byte{0x33}, 16)...)
	block = append(block, bytes.Repeat([]byte{0x44}, 320)...)
	block = append(block, []byte(fourcc)...)
	block = append(block, 0x02, 0x05)
	var uid [5]byte
	copy(uid[1:], []byte{byte(userID >> 24), byte(userID >> 16), byte(userID >> 8), byte(userID)})
	block = append(block, uid[:]...)
	return append(bytes.Repeat([]byte{0}, 16), block...)
}

func TestParseSinf2MetadataAndSeedContext(t *testing.T) {
	kID := uint32(0x05000006)
	uid := uint32(0x11223344)
	sinf := makeSeedTestSinf2(trackTypeVideo, kID, "avc1", uid)
	meta10, meta18, err := parseSinf2Metadata(sinf)
	if err != nil {
		t.Fatal(err)
	}
	if meta10 != uint64(kID)^descriptorMetaMask || meta18 != uint64(uid)^descriptorMetaMask {
		t.Fatalf("metadata = %x/%x", meta10, meta18)
	}
	x16 := rampBytes(16)
	c384 := rampBytes(384)
	mid := rampBytes(60)
	ctxA, err := NewClassicSeedContext(SeedContextOptions{AccountFields: &SeedAccountFields{X16: x16, Context384: c384, Mid60: mid}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ctxA.ResolveSeed(sinf)
	if err != nil {
		t.Fatal(err)
	}
	want, err := deriveSeed(x16, c384, mid, meta10, meta18)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("resolved seed mismatch: %v", err)
	}
	ctxB, _ := NewClassicSeedContext(SeedContextOptions{FallbackSeed: rampBytes(384)})
	fb, err := ctxB.ResolveSeed(sinf)
	if err != nil || !bytes.Equal(fb, rampBytes(384)) {
		t.Fatalf("fallback seed mismatch: %v", err)
	}
	if ctxA.HasAccountMaterial() == false || ctxB.HasAccountMaterial() != false {
		t.Fatal("HasAccountMaterial mismatch")
	}
	if _, err := NewClassicSeedContext(SeedContextOptions{AccountFields: &SeedAccountFields{X16: x16[:15], Context384: c384, Mid60: mid}}); err == nil {
		t.Fatal("expected invalid fields error")
	}
	if _, err := NewClassicSeedContext(SeedContextOptions{FallbackSeed: make([]byte, 383)}); err == nil {
		t.Fatal("expected invalid fallback seed error")
	}
}

func TestIVFromSinf2AndTrackTypes(t *testing.T) {
	first := bytes.Repeat([]byte{0x01}, 16)
	last := bytes.Repeat([]byte{0x02}, 16)
	blob := append(bytes.Repeat([]byte{0}, 64), 0x04, 0x10)
	blob = append(blob, first...)
	blob = append(blob, bytes.Repeat([]byte{0}, 12)...)
	blob = append(blob, 0x04, 0x10)
	blob = append(blob, last...)
	blob = append(blob, bytes.Repeat([]byte{0}, 16)...)
	blob = append(blob, 0x04, 0x82, 0x01, 0x5c, 0, 0, 0, 0x25, 0, 0, 0, 0, 5, 0, 0, 2)
	blob = append(blob, bytes.Repeat([]byte{0x55}, 352)...)
	iv, err := ivFromSinf2(blob)
	if err != nil || !bytes.Equal(iv, last) {
		t.Fatalf("IVFromSinf2 = %x, %v", iv, err)
	}
	if tt, ok := sinf2TrackType(blob); !ok || tt != trackTypeVideo {
		t.Fatalf("Sinf2TrackType = %x, %v", tt, ok)
	}
	if kid := sinf2KeyID(blob); !bytes.Equal(kid, []byte{5, 0, 0, 2}) {
		t.Fatalf("Sinf2KeyID = %x", kid)
	}
	if _, err := ivFromSinf2([]byte("no-iv-marker")); err == nil {
		t.Fatal("expected missing IV error")
	}
}

func TestParseSinf2PKCS7Metadata(t *testing.T) {
	blob, _ := hex.DecodeString("000001f65555494400000000000000000000000000000000308201da06092a864886f70d010702a08201cb308201c7020101308201c006092a864886f70d010701a08201b1048201ad318201a9303d02010102010104353033020461766331020511223344550c1075736572406578616d706c652e636f6d31000410000102030405060708090a0b0c0d0e0f3082016602010a0201010482015c000000250000000005000006070707070707070707070707070707070909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909")
	isPKCS7, fourcc, uid, iv := parseSinf2DERMetadata(blob)
	if !isPKCS7 || string(fourcc) != "avc1" || uid == nil || iv == nil || !bytes.Equal(iv, bytesRepeatRange(16)) {
		t.Fatalf("der metadata = %v %q %v %x", isPKCS7, fourcc, uid, iv)
	}
	gotIV, err := ivFromSinf2(blob)
	if err != nil || !bytes.Equal(gotIV, bytesRepeatRange(16)) {
		t.Fatalf("PKCS7 IV = %x, %v", gotIV, err)
	}
	if tt, ok := sinf2TrackType(blob); !ok || tt != trackTypeVideo {
		t.Fatalf("PKCS7 track type = %x, %v", tt, ok)
	}
	meta10, meta18, err := parseSinf2Metadata(blob)
	if err != nil || meta10 != uint64(0x05000006)^descriptorMetaMask || meta18 != uint64(0x1122334455)^descriptorMetaMask {
		t.Fatalf("PKCS7 metadata = %x/%x %v", meta10, meta18, err)
	}
}

func bytesRepeatRange(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func TestSeedContextMaterialCacheTracksMid60(t *testing.T) {
	aid := "0123456789abcdef"
	recID := uint64(101)
	sids := buildTestSIDSSnapshot(t, aid, []byte{0x11, 0x22, 0x33, 0x44}, 18, []testSIDSRecordSpec{
		{id: &recID, x16: rampBytes(16), c384: rampBytes(384)},
	})
	sinf := makeSeedTestSinf2(trackTypeVideo, 6, "avc1", 1)
	midA := rampBytes(60)
	midB := bytes.Repeat([]byte{7}, 60)
	c, err := NewClassicSeedContext(SeedContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetAccountMaterial(sids, aid, midA); err != nil {
		t.Fatal(err)
	}
	old, err := c.ResolveSeed(sinf)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetAccountMaterial(sids, aid, midB); err != nil {
		t.Fatal(err)
	}
	got, err := c.ResolveSeed(sinf)
	if err != nil {
		t.Fatal(err)
	}
	want, err := deriveSeedForSinf2(sids, aid, midB, sinf)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(old, got) || !bytes.Equal(got, want) {
		t.Fatal("material cache returned stale mid60-derived seed")
	}
}

func TestSeedContextZeroValueUsable(t *testing.T) {
	var c ClassicSeedContext
	sinf := makeSeedTestSinf2(trackTypeVideo, 6, "avc1", 1)
	if err := c.SetAccountFields(rampBytes(16), rampBytes(384), rampBytes(60)); err != nil {
		t.Fatal(err)
	}
	got, err := c.ResolveSeed(sinf)
	if err != nil {
		t.Fatal(err)
	}
	meta10, meta18, err := parseSinf2Metadata(sinf)
	if err != nil {
		t.Fatal(err)
	}
	want, err := deriveSeed(rampBytes(16), rampBytes(384), rampBytes(60), meta10, meta18)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("zero-value context seed mismatch: %v", err)
	}
}
