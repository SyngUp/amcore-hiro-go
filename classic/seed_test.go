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
	sinf := makeSeedTestSinf2(TrackTypeVideo, kID, "avc1", uid)
	meta10, meta18, err := ParseSinf2Metadata(sinf)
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
	want, err := DeriveSeed(x16, c384, mid, meta10, meta18)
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
	iv, err := IVFromSinf2(blob)
	if err != nil || !bytes.Equal(iv, last) {
		t.Fatalf("IVFromSinf2 = %x, %v", iv, err)
	}
	if tt, ok := Sinf2TrackType(blob); !ok || tt != TrackTypeVideo {
		t.Fatalf("Sinf2TrackType = %x, %v", tt, ok)
	}
	if kid := Sinf2KeyID(blob); !bytes.Equal(kid, []byte{5, 0, 0, 2}) {
		t.Fatalf("Sinf2KeyID = %x", kid)
	}
	if _, err := IVFromSinf2([]byte("no-iv-marker")); err == nil {
		t.Fatal("expected missing IV error")
	}
}

func TestParseSinf2PKCS7Metadata(t *testing.T) {
	blob, _ := hex.DecodeString("000001f65555494400000000000000000000000000000000308201da06092a864886f70d010702a08201cb308201c7020101308201c006092a864886f70d010701a08201b1048201ad318201a9303d02010102010104353033020461766331020511223344550c1075736572406578616d706c652e636f6d31000410000102030405060708090a0b0c0d0e0f3082016602010a0201010482015c000000250000000005000006070707070707070707070707070707070909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909090909")
	isPKCS7, fourcc, uid, iv := parseSinf2DERMetadata(blob)
	if !isPKCS7 || string(fourcc) != "avc1" || uid == nil || iv == nil || !bytes.Equal(iv, bytesRepeatRange(16)) {
		t.Fatalf("der metadata = %v %q %v %x", isPKCS7, fourcc, uid, iv)
	}
	gotIV, err := IVFromSinf2(blob)
	if err != nil || !bytes.Equal(gotIV, bytesRepeatRange(16)) {
		t.Fatalf("PKCS7 IV = %x, %v", gotIV, err)
	}
	if tt, ok := Sinf2TrackType(blob); !ok || tt != TrackTypeVideo {
		t.Fatalf("PKCS7 track type = %x, %v", tt, ok)
	}
	meta10, meta18, err := ParseSinf2Metadata(blob)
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
	sids, _ := hex.DecodeString("000a000206ee7cdd8183a7533c85ed0818707305458a2d63758286974c1033aa23a1dc5b20d4efb1dd079f1f6b9282b238c1f81b186be2e0c4f6b9fd007f3c6f04de8a24ad22afc4db2b98ed77168adbef6eadb817fa0dd8f2096476650952da48adaf44d90eb3c21bea5a93340c490adebd3c57c9a80068cff5563dd65bbcf4f4ae27877182a7b862dd3d9a19a16320dad1b758fddb995d1e2a75293f89d696bd8d23b2b6e156fca13fba40e288cce6ce94b02f4e77e0ca0c50d63094353f729a037e91507f45ff968c7544d76c51d468855bfd5cdd34509197a2aa65ebf810cc8ba4e10619ecf193bcc02e73e6569fd873d55ea492e82ee2c9ed1a885255fd423d9653a4631f6f59f0f2c2c8b5aea05607195f46193ca3856d42b341495c2e61b13c0c8cdfbe0fce8925f7e82a46a0c52e68816e0a65753003213fec65dd5bf54b064ab7f9d55de266c1fb55c0a93b222b85f621eaa55ad7c148a42be46104d4f080bcff8a7bcb2a2688e905ddca530065895d31fedabdf8bfea6eeb7e865632c1550c65c5871cf829744645f0d8cadb02fbc940bad0554c293ded0af70c584eccb161b144417f7bd41596e9cbf759377e89d8a847c29f01da7240b009f58b3fa8d079e8ac206a6c87f43f963fcdad8a28ec55d17c1971f4cdc1a9dc5dae08944249ae72b6f8c46ceedcce384352c8aabea3704bc128004116549b7cb7c2518ceebfabb4b6c9a7b49cd07e0ceb25a0308c39639d07da5510c0af72d0bab3ade409e28acb599e77667401b93ec53db198d9c4016157611d28c2bb3b55e68256b2d6f95af03d9a19c75408a8cb8590daaa8453e6e0d7cfd7e36324df60195d")
	aid := "9e1d4bc5ffc163b0"
	sinf := makeSeedTestSinf2(TrackTypeVideo, 6, "avc1", 1)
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
	want, err := DeriveSeedForSinf2(sids, aid, midB, sinf)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(old, got) || !bytes.Equal(got, want) {
		t.Fatal("material cache returned stale mid60-derived seed")
	}
}

func TestSeedContextZeroValueUsable(t *testing.T) {
	var c ClassicSeedContext
	sinf := makeSeedTestSinf2(TrackTypeVideo, 6, "avc1", 1)
	if err := c.SetAccountFields(rampBytes(16), rampBytes(384), rampBytes(60)); err != nil {
		t.Fatal(err)
	}
	got, err := c.ResolveSeed(sinf)
	if err != nil {
		t.Fatal(err)
	}
	meta10, meta18, err := ParseSinf2Metadata(sinf)
	if err != nil {
		t.Fatal(err)
	}
	want, err := DeriveSeed(rampBytes(16), rampBytes(384), rampBytes(60), meta10, meta18)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("zero-value context seed mismatch: %v", err)
	}
}
