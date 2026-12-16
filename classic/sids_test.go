package classic

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

type testSIDSRecordSpec struct {
	id   *uint64
	x16  []byte
	c384 []byte
}

// buildTestSIDSSnapshot synthesizes an authenticated IC-Info.sids test fixture
// for androidID using the same synthetic layout as Hiro's test_classic_seed.py.
func buildTestSIDSSnapshot(t *testing.T, androidID string, salt []byte, stride int, specs []testSIDSRecordSpec) []byte {
	t.Helper()
	src18, err := sidsDeviceSource(androidID)
	if err != nil {
		t.Fatalf("sidsDeviceSource: %v", err)
	}
	ks, err := sidsDeriveParserKeystream(src18, salt, stride)
	if err != nil {
		t.Fatalf("sidsDeriveParserKeystream: %v", err)
	}
	ksLen := len(ks)
	divKS := ksLen - 5
	ksU32 := func(off int) uint32 {
		p := off % divKS
		return binary.BigEndian.Uint32(ks[p : p+4])
	}
	hdrSize := func(pos int) int {
		return (4 + int(ks[pos%ksLen]%5)) +
			int(ks[(0x137*pos)%ksLen]%13) +
			8 +
			int((ks[(0xD3*pos)%ksLen]^0x77)%13)
	}
	encTLV := func(pos, tagID int, body []byte) []byte {
		tagLen := 4 + int(ks[pos%ksLen]%5)
		pad2 := int(ks[(0x137*pos)%ksLen] % 13)
		pad3 := int((ks[(0xD3*pos)%ksLen] ^ 0x77) % 13)
		toff := tagID + stride*(pos%(10*stride))
		mulK := ksU32(0x14) | 1
		rawLen := ((uint32(len(body)) ^ ksU32(0x1BBC)) * mulK) + ksU32(0x226)
		var hdr8 [8]byte
		binary.BigEndian.PutUint32(hdr8[4:8], rawLen)
		for k := 0; k < 16; k++ {
			a := ks[(k+17)%ksLen] & 7
			b := ks[(2*k+15)%ksLen] & 7
			if a != b {
				hdr8[a], hdr8[b] = hdr8[b], hdr8[a]
			}
		}
		out := make([]byte, 0, tagLen+pad2+8+pad3+len(body))
		out = append(out, ks[toff:toff+tagLen]...)
		out = append(out, make([]byte, pad2)...)
		out = append(out, hdr8[:]...)
		out = append(out, make([]byte, pad3)...)
		out = append(out, body...)
		return out
	}
	encAffine := func(plain []byte) []byte {
		out := make([]byte, len(plain))
		for i, v := range plain {
			out[i] = byte((int(v)*(2*i+1) + i) & 0xFF)
		}
		return out
	}
	encRecID := func(posBody int, recID uint64) []byte {
		mulID := ksU32(0x11E3) | 1
		addID := ksU32(0x2746) * uint32(2*posBody+1)
		xorID := ksU32(0x193D)
		hi := uint32(recID >> 32)
		lo := uint32(recID)
		hiIn := ((hi ^ addID) * mulID) + xorID
		loIn := ((lo ^ xorID) * mulID) + addID
		var out [8]byte
		binary.BigEndian.PutUint32(out[0:4], hiIn)
		binary.BigEndian.PutUint32(out[4:8], loIn)
		return out[:]
	}

	ptBase := 4 + len(salt) + 1
	pad0 := int(ks[0] % 35)
	pos := ptBase + 12 + pad0
	mulC := ksU32(0x0C) | 1
	addC := ksU32(0x14A)
	xorC := ksU32(0x9FC)
	var tlvs []byte
	for _, spec := range specs {
		p := pos + hdrSize(pos)
		var rparts []byte
		if spec.id != nil {
			t1 := encTLV(p, 1, encRecID(p+hdrSize(p), *spec.id))
			rparts = append(rparts, t1...)
			p += len(t1)
		}
		if spec.x16 != nil && spec.c384 != nil {
			dp := p + hdrSize(p)
			clenRaw := ((uint32(384) ^ xorC) * mulC) + addC
			var clenBuf [4]byte
			binary.BigEndian.PutUint32(clenBuf[:], clenRaw)
			t12 := encTLV(dp, 12, append(clenBuf[:], encAffine(spec.c384)...))
			dp += len(t12)
			t13 := encTLV(dp, 13, encAffine(spec.x16))
			td := encTLV(p, 2, append(t12, t13...))
			rparts = append(rparts, td...)
			p += len(td)
		}
		rec := encTLV(pos, 0, rparts)
		tlvs = append(tlvs, rec...)
		pos += len(rec)
	}

	raw := make([]byte, 0, 12+pad0+len(tlvs)+16)
	hdrMagic, _ := hex.DecodeString("8a817f1c831a2b65")
	raw = append(raw, hdrMagic...)
	var strideBuf [4]byte
	binary.BigEndian.PutUint32(strideBuf[:], uint32(stride))
	raw = append(raw, strideBuf[:]...)
	raw = append(raw, make([]byte, pad0)...)
	raw = append(raw, tlvs...)
	padByte := 16 - (len(raw) % 16)
	raw = append(raw, make([]byte, padByte)...)

	h1 := sidsComputeH1(salt, src18)
	h1Pre := make([]byte, 16)
	for i := 0; i < 16; i++ {
		h1Pre[i] = h1[i] ^ sidsPreCipherXor[i]
	}
	kAES, err := sidsAESECBEncrypt(sidsS3KEnc1, h1Pre)
	if err != nil {
		t.Fatalf("sidsAESECBEncrypt: %v", err)
	}
	ct, err := sidsAESCBCEncrypt(kAES, sidsS3CBCIV, raw)
	if err != nil {
		t.Fatalf("sidsAESCBCEncrypt: %v", err)
	}
	body := make([]byte, 0, 5+len(salt)+len(ct)+1+20)
	body = append(body, 0x00, 0x0a, 0x00, 0x02, byte(len(salt)+1))
	body = append(body, salt...)
	body = append(body, ct...)
	body = append(body, byte(padByte))
	mac := hmac.New(sha1.New, sidsDeriveHMACKeyFromH1(h1))
	mac.Write(body)
	return append(body, mac.Sum(nil)...)
}

func TestSIDSDeviceSourceVectors(t *testing.T) {
	cases := []struct{ aid, want string }{
		{"0123456789abcdef", "7fbe646bcd4d162291e240cfa89313660770"},
		{"0123456789ABCDEF", "ba69c18be26274b3482cb3009b401b781627"},
		{"0123456789abcdef0123456789abcdef01234567", "11637e2f552955e633224703a4258b20ae8a"},
	}
	for _, tc := range cases {
		got, err := sidsDeviceSource(tc.aid)
		if err != nil || hex.EncodeToString(got) != tc.want {
			t.Fatalf("device_source(%q) = %x, %v; want %s", tc.aid, got, err, tc.want)
		}
	}
	src, _ := sidsDeviceSource("0123456789abcdef")
	salt := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	h1 := sidsComputeH1(salt, src)
	if got := hex.EncodeToString(sidsDeriveHMACKeyFromH1(h1)); got != "797e6892525a2496274912fdd4c66ffc" {
		t.Fatalf("hmac key = %s", got)
	}
}

func TestSIDSSnapshotVectors(t *testing.T) {
	const aid = "0123456789abcdef"
	salt := []byte{0x11, 0x22, 0x33, 0x44}
	id101 := uint64(101)
	id202 := uint64(202)
	x16A := make([]byte, 16)
	x16B := make([]byte, 16)
	for i := 0; i < 16; i++ {
		x16A[i] = byte(i)
		x16B[i] = byte(16 + i)
	}
	c384A := make([]byte, 384)
	c384B := make([]byte, 384)
	for i := 0; i < 384; i++ {
		c384A[i] = byte((i*7 + 3) & 0xFF)
		c384B[i] = byte((i*11 + 5) & 0xFF)
	}
	wantX16A := sidsEncodeBytes(x16A)

	sids1 := buildTestSIDSSnapshot(t, aid, salt, 18, []testSIDSRecordSpec{
		{id: &id101, x16: x16A, c384: c384A},
	})
	x16, c384, err := deriveAccountFields(sids1, aid)
	if err != nil || !bytes.Equal(x16, wantX16A) || !bytes.Equal(c384, c384A) {
		t.Fatalf("single-record fields = %x/%x %v", x16, c384, err)
	}
	if gx16, err := deriveX16(sids1, nil, aid); err != nil || !bytes.Equal(gx16, wantX16A) {
		t.Fatalf("deriveX16 = %x, %v", gx16, err)
	}

	// Two-record full h3: prepended in reverse wire order; record2 is index 1.
	h3Full := buildTestSIDSSnapshot(t, aid, salt, 18, []testSIDSRecordSpec{
		{id: &id101, x16: x16A, c384: c384A},
		{id: &id202, x16: x16B, c384: c384B},
	})
	fh, err := deriveH3AccountFields(h3Full, aid)
	if err != nil || fh == nil || !bytes.Equal(fh.X16, wantX16A) || !bytes.Equal(fh.C384, c384A) {
		t.Fatalf("h3 full mismatch: %+v %v", fh, err)
	}

	// Two-record partial h3 where record2 (index 1) has no fields -> nil.
	h3Part := buildTestSIDSSnapshot(t, aid, salt, 18, []testSIDSRecordSpec{
		{id: &id101},
		{id: &id202, x16: x16B, c384: c384B},
	})
	fp, err := deriveH3AccountFields(h3Part, aid)
	if err != nil || fp != nil {
		t.Fatalf("h3 partial expected (nil, nil), got (%+v, %v)", fp, err)
	}

	// Duplicate record ID across different offsets is deduplicated.
	sidsDup := buildTestSIDSSnapshot(t, aid, salt, 18, []testSIDSRecordSpec{
		{id: &id101, x16: x16A, c384: c384A},
		{id: &id101, x16: x16B, c384: c384B},
	})
	recs, err := deriveAccountRecords(sidsDup, aid)
	if err != nil || len(recs) != 1 || len(recs[0]) != 1 || !bytes.Equal(recs[0][0].X16, wantX16A) || !bytes.Equal(recs[0][0].C384, c384A) {
		t.Fatalf("duplicate record dedup mismatch: %+v %v", recs, err)
	}
}
