package mp4

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func encryptCBCSRegionForTest(key, iv, plain []byte, cryptBlocks, skipBlocks int) []byte {
	out := bytes.Clone(plain)
	blk, _ := aes.NewCipher(key)
	if cryptBlocks == 0 || skipBlocks == 0 {
		aligned := (len(out) / 16) * 16
		if aligned > 0 {
			cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out[:aligned], out[:aligned])
		}
		return out
	}
	chainIV := bytes.Clone(iv)
	cryptBytes := cryptBlocks * 16
	patternBytes := (cryptBlocks + skipBlocks) * 16
	for idx := 0; idx < len(out); idx += patternBytes {
		cryptEnd := min(idx+cryptBytes, len(out))
		aligned := ((cryptEnd - idx) / 16) * 16
		if aligned == 0 {
			break
		}
		cipher.NewCBCEncrypter(blk, chainIV).CryptBlocks(out[idx:idx+aligned], out[idx:idx+aligned])
		chainIV = bytes.Clone(out[idx+aligned-16 : idx+aligned])
	}
	return out
}

func makeRawBox(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func makeMultiMoofMdat(t *testing.T, samplePlain, key, iv []byte) []byte {
	t.Helper()
	ct := encryptCBCSRegionForTest(key, iv, samplePlain, 0, 0)
	var tfhdP [8]byte
	binary.BigEndian.PutUint32(tfhdP[4:8], 1)
	tfhd := makeRawBox("tfhd", tfhdP[:])

	sencP := make([]byte, 8+len(iv))
	binary.BigEndian.PutUint32(sencP[4:8], 1)
	copy(sencP[8:], iv)
	senc := makeRawBox("senc", sencP)

	// trun flags: data_offset (0x01) + sample_size (0x200)
	buildTrun := func(dataOff int32) []byte {
		var p [16]byte
		binary.BigEndian.PutUint32(p[0:4], 0x000201)
		binary.BigEndian.PutUint32(p[4:8], 1)
		binary.BigEndian.PutUint32(p[8:12], uint32(dataOff))
		binary.BigEndian.PutUint32(p[12:16], uint32(len(ct)))
		return makeRawBox("trun", p[:])
	}
	placeholderMoof := makeRawBox("moof", makeRawBox("traf", append(append(bytes.Clone(tfhd), senc...), buildTrun(0)...)))
	moof := makeRawBox("moof", makeRawBox("traf", append(append(tfhd, senc...), buildTrun(int32(len(placeholderMoof)+8))...)))
	mdat := makeRawBox("mdat", ct)
	return append(moof, mdat...)
}

func TestCBCSDecrypterPatternAndSubsamples(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 16)
	iv := bytes.Repeat([]byte{0x22}, 16)

	// Subsample 1: 5 clear bytes (NAL header) + 200 protected bytes (1:9 pattern -> 12 blocks + 8 tail bytes).
	// Subsample 2: 4 clear bytes + 32 protected bytes (2 blocks -> block 0 encrypted, block 1 skipped).
	clear1 := []byte{0x00, 0x00, 0x00, 0x01, 0x65}
	prot1 := make([]byte, 200)
	for i := range prot1 {
		prot1[i] = byte(i + 1)
	}
	clear2 := []byte{0x00, 0x00, 0x00, 0x01}
	prot2 := make([]byte, 32)
	for i := range prot2 {
		prot2[i] = byte(0xA0 + i)
	}

	plain := append(append(append(bytes.Clone(clear1), prot1...), clear2...), prot2...)
	ct := append(
		append(
			append(bytes.Clone(clear1), encryptCBCSRegionForTest(key, iv, prot1, 1, 9)...),
			clear2...,
		),
		encryptCBCSRegionForTest(key, iv, prot2, 1, 9)...,
	)

	dec, err := newCBCSDecrypter(key, iv, 1, 9)
	if err != nil {
		t.Fatalf("NewCBCSDecrypter: %v", err)
	}
	got := bytes.Clone(ct)
	err = dec.DecryptSample(got, SampleEncryption{
		SubSamples: []mp4ff.SubSamplePattern{
			{BytesOfClearData: uint16(len(clear1)), BytesOfProtectedData: uint32(len(prot1))},
			{BytesOfClearData: uint16(len(clear2)), BytesOfProtectedData: uint32(len(prot2))},
		},
	})
	if err != nil {
		t.Fatalf("DecryptSample: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("CBCS 1:9 subsample decryption mismatch")
	}
}

func TestDecryptSegmentMultiMoof(t *testing.T) {
	key := make([]byte, 16)
	iv1 := make([]byte, 16)
	iv2 := make([]byte, 16)
	for i := range 16 {
		key[i] = byte(i)
		iv1[i] = byte(16 + i)
		iv2[i] = byte(32 + i)
	}
	plain1 := bytes.Repeat([]byte("A"), 32)
	plain2 := bytes.Repeat([]byte("B"), 48)

	seg := append(makeMultiMoofMdat(t, plain1, key, iv1), makeMultiMoofMdat(t, plain2, key, iv2)...)
	dec, err := newCBCSDecrypter(key, nil, 0, 0)
	if err != nil {
		t.Fatalf("NewCBCSDecrypter: %v", err)
	}
	encInfo := InitEncryption{
		Scheme:                 "cbcs",
		DefaultPerSampleIVSize: 16,
	}
	out, err := decryptSegment(seg, encInfo, dec)
	if err != nil {
		t.Fatalf("DecryptSegment: %v", err)
	}
	var mdats [][]byte
	walkRawBoxes(out, 0, len(out), func(boxType string, _, payload, end int) {
		if boxType == "mdat" {
			mdats = append(mdats, out[payload:end])
		}
	})
	if len(mdats) != 2 || !bytes.Equal(mdats[0], plain1) || !bytes.Equal(mdats[1], plain2) {
		t.Fatalf("unexpected decrypted multi-moof mdats: count=%d", len(mdats))
	}
}

func TestRebaseFragmentTimestamps(t *testing.T) {
	// Build sidx (v1, earliest_presentation_time = 100000) + moof/traf/tfdt (v1, base_decode_time = 100000).
	var sidxP [28]byte
	sidxP[0] = 1
	binary.BigEndian.PutUint64(sidxP[12:20], 100000)
	sidx := makeRawBox("sidx", sidxP[:])

	var tfdtP [12]byte
	tfdtP[0] = 1
	binary.BigEndian.PutUint64(tfdtP[4:12], 100000)
	moof := makeRawBox("moof", makeRawBox("traf", makeRawBox("tfdt", tfdtP[:])))
	seg1 := append(sidx, moof...)

	rebased1, base, err := rebaseFragmentTimestamps(seg1, nil)
	if err != nil {
		t.Fatalf("RebaseFragmentTimestamps(seg1): %v", err)
	}
	if base == nil || *base != 100000 {
		t.Fatalf("resolved base = %v, want 100000", base)
	}

	// Build second segment at timestamp 148000 -> should rebase to 48000.
	binary.BigEndian.PutUint64(sidxP[12:20], 148000)
	binary.BigEndian.PutUint64(tfdtP[4:12], 148000)
	seg2 := append(makeRawBox("sidx", sidxP[:]), makeRawBox("moof", makeRawBox("traf", makeRawBox("tfdt", tfdtP[:])))...)
	rebased2, _, err := rebaseFragmentTimestamps(seg2, base)
	if err != nil {
		t.Fatalf("RebaseFragmentTimestamps(seg2): %v", err)
	}

	checkSeg := func(buf []byte, want uint64) {
		t.Helper()
		var gotSidx, gotTfdt uint64
		walkRawBoxes(buf, 0, len(buf), func(bt string, _, p, e int) {
			if bt == "sidx" {
				gotSidx = binary.BigEndian.Uint64(buf[p+12 : p+20])
			}
			if bt == "moof" {
				walkRawBoxes(buf, p, e, func(ct string, _, cp, ce int) {
					if ct == "traf" {
						walkRawBoxes(buf, cp, ce, func(tt string, _, tp, _ int) {
							if tt == "tfdt" {
								gotTfdt = binary.BigEndian.Uint64(buf[tp+4 : tp+12])
							}
						})
					}
				})
			}
		})
		if gotSidx != want || gotTfdt != want {
			t.Fatalf("rebased sidx=%d tfdt=%d, want %d", gotSidx, gotTfdt, want)
		}
	}
	checkSeg(rebased1, 0)
	checkSeg(rebased2, 48000)
}

func TestCBCSSubsampleCompactScatter(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 16)
	iv := bytes.Repeat([]byte{0x22}, 16)
	// Split block across two subsamples: encrypted ranges 8 + 24 bytes total 32.
	plain := make([]byte, 32)
	for i := range plain {
		plain[i] = byte(i)
	}
	blk, _ := aes.NewCipher(key)
	ct := bytes.Clone(plain)
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, ct[:32])
	dec, err := newCBCSDecrypter(key, iv, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := bytes.Clone(ct)
	err = dec.DecryptSample(got, SampleEncryption{SubSamples: []mp4ff.SubSamplePattern{
		{BytesOfClearData: 0, BytesOfProtectedData: 8},
		{BytesOfClearData: 0, BytesOfProtectedData: 24},
	}})
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("split block scatter = %x err=%v want %x", got, err, plain)
	}

	// Clear regions preserved while encrypted split blocks chain continuously.
	plainEnc := make([]byte, 48)
	for i := range plainEnc {
		plainEnc[i] = byte(i)
	}
	enc := bytes.Clone(plainEnc)
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(enc, enc)
	sample := append([]byte("HEAD"), append(append(append([]byte{}, enc[:8]...), []byte("MID")...), enc[8:]...)...)
	got = bytes.Clone(sample)
	err = dec.DecryptSample(got, SampleEncryption{SubSamples: []mp4ff.SubSamplePattern{
		{BytesOfClearData: 4, BytesOfProtectedData: 8},
		{BytesOfClearData: 3, BytesOfProtectedData: 40},
	}})
	want := append([]byte("HEAD"), append(append(append([]byte{}, plainEnc[:8]...), []byte("MID")...), plainEnc[8:]...)...)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("clear region scatter = %x err=%v want %x", got, err, want)
	}
}

func TestWalkRawBoxesHandlesUint64OverflowAndDecryptSegmentNoDataOffset(t *testing.T) {
	// Crafted largesize = 0xFFFFFFFFFFFFFFFF must not wrap int(sz) negative or panic.
	bad := make([]byte, 32)
	binary.BigEndian.PutUint32(bad[0:4], 1)
	copy(bad[4:8], "free")
	binary.BigEndian.PutUint64(bad[8:16], 0xFFFFFFFFFFFFFFFF)
	calls := 0
	walkRawBoxes(bad, 0, len(bad), func(string, int, int, int) { calls++ })
	if calls != 0 {
		t.Fatalf("walkRawBoxes invoked callback %d times on invalid largesize box", calls)
	}

	// DecryptSegment must succeed when trun omits the optional data-offset flag
	// and must not leak tfhd.DefaultSampleSize across traf boxes.
	mkBox := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	key := bytes.Repeat([]byte{0x33}, 16)
	iv := bytes.Repeat([]byte{0x44}, 16)
	plain := bytes.Repeat([]byte{0x5A}, 16)
	blk, _ := aes.NewCipher(key)
	ct := bytes.Clone(plain)
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, ct)

	mfhd := mkBox("mfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	tfhd := mkBox("tfhd", []byte{0, 0, 0, 0x10, 0, 0, 0, 1, 0, 0, 0, 16})
	trun := mkBox("trun", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	traf := mkBox("traf", append(tfhd, trun...))
	moof := mkBox("moof", append(mfhd, traf...))
	mdat := mkBox("mdat", ct)
	seg := append(moof, mdat...)

	dec, err := newCBCSDecrypter(key, iv, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := decryptSegment(seg, InitEncryption{Scheme: "cbcs", DefaultConstantIV: iv}, dec)
	if err != nil {
		t.Fatalf("DecryptSegment without trun data-offset: %v", err)
	}
	if !bytes.Equal(out[len(moof)+8:], plain) {
		t.Fatalf("decrypted payload = %x, want %x", out[len(moof)+8:], plain)
	}
}

func TestDecryptSegmentMultiTrafBaseDataOffsetAndOrphanMoof(t *testing.T) {
	mkBox := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	// Two trafs, each with explicit tfhd.base_data_offset pointing to distinct 16-byte samples in mdat.
	mfhd := mkBox("mfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	// Build placeholder trafs to measure moof size (base_data_offset=0x000001 | default_sample_size=0x000010).
	mkTraf := func(trackID uint32, baseOff uint64) []byte {
		tfhdPayload := make([]byte, 4+4+8+4)
		binary.BigEndian.PutUint32(tfhdPayload[0:4], 0x000011)
		binary.BigEndian.PutUint32(tfhdPayload[4:8], trackID)
		binary.BigEndian.PutUint64(tfhdPayload[8:16], baseOff)
		binary.BigEndian.PutUint32(tfhdPayload[16:20], 16)
		tfhd := mkBox("tfhd", tfhdPayload)
		trun := mkBox("trun", []byte{0, 0, 0, 0, 0, 0, 0, 1})
		return mkBox("traf", append(tfhd, trun...))
	}
	dummyMoof := mkBox("moof", append(mfhd, append(mkTraf(1, 0), mkTraf(2, 0)...)...))
	mdatPayloadStart := uint64(len(dummyMoof) + 8)
	moof := mkBox("moof", append(mfhd, append(mkTraf(1, mdatPayloadStart), mkTraf(2, mdatPayloadStart+16)...)...))
	s1 := bytes.Repeat([]byte{0x01}, 16)
	s2 := bytes.Repeat([]byte{0x02}, 16)
	mdat := mkBox("mdat", append(bytes.Clone(s1), s2...))
	seg := append(bytes.Clone(moof), mdat...)

	var seen []byte
	rec := SampleDecrypterFunc(func(sample []byte, _ SampleEncryption) error {
		seen = append(seen, sample[0])
		return nil
	})
	if _, err := decryptSegment(seg, InitEncryption{Scheme: "cbcs", DefaultConstantIV: make([]byte, 16)}, rec); err != nil {
		t.Fatalf("DecryptSegment multi-traf: %v", err)
	}
	if !bytes.Equal(seen, []byte{1, 2}) {
		t.Fatalf("multi-traf decrypted sample markers = %v, want [1 2]", seen)
	}

	// Trailing orphan moof without matching mdat must return an error.
	withTrailing := append(bytes.Clone(seg), moof...)
	if _, err := decryptSegment(withTrailing, InitEncryption{Scheme: "cbcs", DefaultConstantIV: make([]byte, 16)}, rec); err == nil {
		t.Fatal("expected error for trailing orphan moof without mdat")
	}

	// Back-to-back moof without intervening mdat must return an error.
	doubleMoof := append(bytes.Clone(moof), seg...)
	if _, err := decryptSegment(doubleMoof, InitEncryption{Scheme: "cbcs", DefaultConstantIV: make([]byte, 16)}, rec); err == nil {
		t.Fatal("expected error for consecutive moof without mdat")
	}
}
