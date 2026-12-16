package fairplay

import (
	"bytes"
	"encoding/binary"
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
