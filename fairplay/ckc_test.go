package fairplay

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// buildCKCForTest constructs a synthetic CKC blob mirroring server-side wrapping.
func buildCKCForTest(r1, antiReplaySeed, sk, contentKey, contentIV, ivSeed []byte) ([]byte, error) {
	if len(contentKey) != 16 || len(contentIV) != 16 || len(ivSeed) != 16 {
		return nil, errors.New("kotone: test CKC inputs must be 16 bytes each")
	}
	encParcel, err := aesECBEncrypt(sk, contentKey)
	if err != nil {
		return nil, err
	}
	encCK := append(append([]byte(nil), contentIV...), encParcel...)
	payload := append(ckcSlabBytes(CKCTagR1, r1), ckcSlabBytes(CKCTagEncryptedCK, encCK)...)
	return wrapCKCPayloadForTest(r1, antiReplaySeed, ivSeed, payload)
}

func wrapCKCPayloadForTest(r1, antiReplaySeed, ivSeed, payload []byte) ([]byte, error) {
	wrapKey, err := ckcWrapKey(r1, antiReplaySeed)
	if err != nil {
		return nil, err
	}
	ct, err := aesCBCEncrypt(wrapKey, ivSeed, payload)
	if err != nil {
		return nil, err
	}
	out := make([]byte, ckcHeaderLen+len(ct))
	binary.BigEndian.PutUint32(out[0:4], 1)
	binary.BigEndian.PutUint32(out[4:8], 0)
	copy(out[8:24], ivSeed)
	binary.BigEndian.PutUint32(out[24:28], uint32(len(ct)))
	copy(out[28:], ct)
	return out, nil
}

func ckcSlabBytes(tag uint64, val []byte) []byte {
	total := ((len(val) / 16) + 1) * 16
	out := make([]byte, ckcSlabHeaderLen+total)
	binary.BigEndian.PutUint64(out[0:8], tag)
	binary.BigEndian.PutUint32(out[8:12], uint32(total))
	binary.BigEndian.PutUint32(out[12:16], uint32(len(val)))
	copy(out[16:16+len(val)], val)
	return out
}

func TestCKCExtendedAndMetadata(t *testing.T) {
	r1 := bytes.Repeat([]byte{0x11}, 44)
	arSeed := bytes.Repeat([]byte{0x22}, 16)
	ivSeed := bytes.Repeat([]byte{0x33}, 16)
	contentIV := bytes.Repeat([]byte{0x44}, 16)
	wrappedKey := bytes.Repeat([]byte{0x55}, 16)
	headerExtra := bytes.Repeat([]byte{0x66}, 24)
	extBlob := bytes.Repeat([]byte{0x77}, 448)

	extVal := make([]byte, 0, 72+len(extBlob))
	var hdr8 [8]byte
	binary.BigEndian.PutUint32(hdr8[0:4], extendedCKPrimaryLen)
	binary.BigEndian.PutUint32(hdr8[4:8], uint32(len(extBlob)))
	extVal = append(extVal, hdr8[:]...)
	extVal = append(extVal, contentIV...)
	extVal = append(extVal, wrappedKey...)
	var magic8 [8]byte
	binary.BigEndian.PutUint32(magic8[0:4], 2)
	binary.BigEndian.PutUint32(magic8[4:8], 0xCAFEBABE)
	extVal = append(extVal, magic8[:]...)
	extVal = append(extVal, headerExtra...)
	extVal = append(extVal, extBlob...)

	var skVer [16]byte
	binary.BigEndian.PutUint32(skVer[0:4], 1)
	binary.BigEndian.PutUint64(skVer[8:16], sessionKeyVideo)

	var hdcp [16]byte
	binary.BigEndian.PutUint64(hdcp[0:8], hdcpType1)

	var secReq [16]byte
	binary.BigEndian.PutUint64(secReq[8:16], securityLevelMain)

	payload := append([]byte(nil), ckcSlabBytes(CKCTagR1, r1)...)
	payload = append(payload, ckcSlabBytes(ckcTagExtendedCK, extVal)...)
	payload = append(payload, ckcSlabBytes(ckcTagSessionKeyVersionUsed, skVer[:])...)
	payload = append(payload, ckcSlabBytes(CKCTagHDCP, hdcp[:])...)
	payload = append(payload, ckcSlabBytes(ckcTagSecurityLevelRequired, secReq[:])...)

	raw, err := wrapCKCPayloadForTest(r1, arSeed, ivSeed, payload)
	if err != nil {
		t.Fatalf("wrapCKCPayloadForTest: %v", err)
	}
	msg, err := ParseCKC(raw)
	if err != nil {
		t.Fatalf("ParseCKC: %v", err)
	}

	ext, meta, slabs, err := unwrapCKCExtended(msg, r1, arSeed)
	if err != nil {
		t.Fatalf("UnwrapCKCExtended: %v", err)
	}
	if len(slabs) != 5 {
		t.Fatalf("got %d slabs, want 5", len(slabs))
	}
	if slabs[1].Name() != "ExtendedCK" || slabs[2].Name() != "SessionKeyVersionUsed" {
		t.Fatalf("unexpected slab names: %q %q", slabs[1].Name(), slabs[2].Name())
	}
	if !bytes.Equal(ext.ContentIV, contentIV) || !bytes.Equal(ext.WrappedKey, wrappedKey) || !bytes.Equal(ext.ExtendedBlob, extBlob) {
		t.Fatalf("extended CK payload mismatch")
	}
	if ext.HeaderVersion != 2 || ext.HeaderMagic != 0xCAFEBABE {
		t.Fatalf("unexpected header: ver=%d magic=0x%x", ext.HeaderVersion, ext.HeaderMagic)
	}
	if meta.KeyFormatTag != ckcTagExtendedCK || meta.HDCPLevel != "type-1" || meta.SecurityLevelRequired != "main" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if meta.SessionKeyVersion == nil || meta.SessionKeyVersion.Kind() != "video" {
		t.Fatalf("unexpected session key version: %+v", meta.SessionKeyVersion)
	}

	// UnwrapCKC should return a descriptive error explaining ExtendedCK format.
	_, err = UnwrapCKC(msg, r1, arSeed, bytes.Repeat([]byte{0x99}, 16))
	if err == nil || !strings.Contains(err.Error(), "extended video key format") || !strings.Contains(err.Error(), "sessionKey=video") {
		t.Fatalf("expected descriptive ExtendedCK error, got: %v", err)
	}
}

func TestUnwrapCKCVideoExtended(t *testing.T) {
	r1 := bytes.Repeat([]byte{0x11}, 44)
	arSeed := bytes.Repeat([]byte{0x22}, 16)
	ivSeed := bytes.Repeat([]byte{0x33}, 16)
	sk := bytes.Repeat([]byte{0x44}, 16)
	contentIV := bytes.Repeat([]byte{0x45}, 16)
	wrappedKey := bytes.Repeat([]byte{0x55}, 16)
	payload, err := hex.DecodeString("c1b051be302ef95b90c55944105674d740c18c36af75c6d36f45d8a5968dead47d5156236a482a0c7a8a52ec9389dd78637a943d3955d13193ab0a0eaf4996002dbff790d98cf8cac278b6ad2d2db504979be370aaf47b3689b11498603471c61c966bc59e4a339e591868ba88e1dff261dcc2cd4d621d56290a933e17c99df7506d242e492c73de113d41148673a1c9c1814e3a50840d6a17437c3ee123b2a25edca46f571f69d48cd52947760ce740f99c398e25bac7d2cb097beddedc555fb44c9de874149966bf27735e847a050f011c5c4a4257058533393c5ca6dfbb04a36fd698816f67a717ce7e826480f3250828dc3061df8fd4df70eacfdd172e68d215129da64dcbc0191383984ca561c7224e9624fe5b1230b15cf6dd2f906010bb3bf63cd1fb25bfad30e6347ed3a0af36df88275d557ce36f5d0671c3833d78445d60b073489cf98e223bd71f8265e943d7b3f9fb57b503fa31d7f144b6de655a5dd94725ee79240bb324f71b256e1f19e8eb260d6726de4e8e207b448c7ee54dc5e0d3d7394ac5489397d5f2f685a1b6ddf8b466c6a318b778e4affa9e2d36b64e21116ebf546a4a14353fcc25787928492fa45a5a50638eda724f5aac2b67")
	if err != nil {
		t.Fatal(err)
	}
	ct, err := aesCBCEncrypt(sk, wrappedKey, payload)
	if err != nil {
		t.Fatal(err)
	}
	extVal := make([]byte, 0, 72+len(ct))
	var hdr8 [8]byte
	binary.BigEndian.PutUint32(hdr8[0:4], extendedCKPrimaryLen)
	binary.BigEndian.PutUint32(hdr8[4:8], uint32(len(ct)))
	extVal = append(extVal, hdr8[:]...)
	extVal = append(extVal, contentIV...)
	extVal = append(extVal, wrappedKey...)
	var magic8 [8]byte
	binary.BigEndian.PutUint32(magic8[0:4], 2)
	binary.BigEndian.PutUint32(magic8[4:8], 0xCAFEBABE)
	extVal = append(extVal, magic8[:]...)
	extVal = append(extVal, bytes.Repeat([]byte{0x66}, 24)...)
	extVal = append(extVal, ct...)
	var skVer [16]byte
	binary.BigEndian.PutUint64(skVer[8:16], sessionKeyVideo)
	slabPayload := append(ckcSlabBytes(CKCTagR1, r1), ckcSlabBytes(ckcTagExtendedCK, extVal)...)
	slabPayload = append(slabPayload, ckcSlabBytes(ckcTagSessionKeyVersionUsed, skVer[:])...)
	raw, err := wrapCKCPayloadForTest(r1, arSeed, ivSeed, slabPayload)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ParseCKC(raw)
	if err != nil {
		t.Fatal(err)
	}
	ck, gotPayload, err := UnwrapCKCVideo(msg, r1, arSeed, sk)
	if err != nil {
		t.Fatalf("UnwrapCKCVideo: %v", err)
	}
	if hex.EncodeToString(ck.Key) != "7dba0311ee31b98e0ea8c804862a9020" {
		t.Fatalf("derived key = %x, want 7dba0311ee31b98e0ea8c804862a9020", ck.Key)
	}
	if !bytes.Equal(ck.IV, contentIV) || !bytes.Equal(gotPayload, payload) {
		t.Fatal("content IV or decrypted payload mismatch")
	}
	// A standard EncryptedCK CKC is not an ExtendedCK video CKC.
	standardRaw, err := buildCKCForTest(r1, arSeed, sk, sk, contentIV, ivSeed)
	if err != nil {
		t.Fatal(err)
	}
	standardMsg, err := ParseCKC(standardRaw)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := UnwrapCKCVideo(standardMsg, r1, arSeed, sk); !errors.Is(err, ErrNoExtendedCK) {
		t.Fatalf("non-extended CKC err = %v, want ErrNoExtendedCK", err)
	}
}
