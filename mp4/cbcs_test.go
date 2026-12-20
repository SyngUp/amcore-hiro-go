package mp4

import (
	"bytes"
	"context"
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

func TestDecryptStreamConstantIVCBCSSubsamples(t *testing.T) {
	key := bytes.Repeat([]byte{0x51}, 16)
	iv := bytes.Repeat([]byte{0x62}, 16)

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(48000, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", bytes.Repeat([]byte{0x73}, 16), 0, iv, 1, 9))
	var in bytes.Buffer
	if err := init.Encode(&in); err != nil {
		t.Fatal(err)
	}

	clearPart := []byte{0x00, 0x00, 0x00, 0x01, 0x65}
	protectedPlain := make([]byte, 32)
	for i := range protectedPlain {
		protectedPlain[i] = byte(0x80 + i)
	}
	plain := append(bytes.Clone(clearPart), protectedPlain...)
	cipherPart := encryptCBCSRegionForTest(key, iv, protectedPlain, 1, 9)
	sample := append(bytes.Clone(clearPart), cipherPart...)

	// senc v0 flags=2: one sample, one subsample (clear prefix + protected range), constant IV.
	var sencP []byte
	sencP = binary.BigEndian.AppendUint32(sencP, 2)
	sencP = binary.BigEndian.AppendUint32(sencP, 1)
	sencP = binary.BigEndian.AppendUint16(sencP, 1)
	sencP = binary.BigEndian.AppendUint16(sencP, uint16(len(clearPart)))
	sencP = binary.BigEndian.AppendUint32(sencP, uint32(len(protectedPlain)))
	senc := makeRawBox("senc", sencP)

	var tfhdP [8]byte
	binary.BigEndian.PutUint32(tfhdP[4:8], 1)
	tfhd := makeRawBox("tfhd", tfhdP[:])
	buildTrun := func(dataOff int32) []byte {
		var p [16]byte
		binary.BigEndian.PutUint32(p[0:4], 0x000201)
		binary.BigEndian.PutUint32(p[4:8], 1)
		binary.BigEndian.PutUint32(p[8:12], uint32(dataOff))
		binary.BigEndian.PutUint32(p[12:16], uint32(len(sample)))
		return makeRawBox("trun", p[:])
	}
	placeholderMoof := makeRawBox("moof", makeRawBox("traf", append(append(bytes.Clone(tfhd), senc...), buildTrun(0)...)))
	moof := makeRawBox("moof", makeRawBox("traf", append(append(tfhd, senc...), buildTrun(int32(len(placeholderMoof)+8))...)))
	seg := append(moof, makeRawBox("mdat", sample)...)
	in.Write(seg)

	dec, err := newCBCSDecrypter(key, iv, 1, 9)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := DecryptStream(context.Background(), &in, &out, func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, StreamOptions{}); err != nil {
		t.Fatalf("DecryptStream: %v", err)
	}
	var got []byte
	walkRawBoxes(out.Bytes(), 0, out.Len(), func(boxType string, _, payload, end int) {
		if boxType == "mdat" {
			got = out.Bytes()[payload:end]
		}
	})
	if !bytes.Equal(got, plain) {
		t.Fatalf("DecryptStream constant-IV CBCS subsample mismatch: got %x want %x", got, plain)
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
	dec, err := NewSampleDecrypter(InitEncryption{Scheme: "cbc1", DefaultConstantIV: iv}, key)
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

func TestDecryptSegmentSampleSizeFlagsAndTrexDefault(t *testing.T) {
	mkBox := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	mfhd := mkBox("mfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})

	// 1) Explicit trun sample_size=0 must NOT fall back to tfhd.DefaultSampleSize.
	tfhd := mkBox("tfhd", []byte{0, 0, 0, 0x10, 0, 0, 0, 1, 0, 0, 0, 16})
	// trun flags=0x200 (sample_size_present), sample_count=2, sizes=[0, 16]
	trun := mkBox("trun", []byte{0, 0, 0x02, 0x00, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 16})
	moof := mkBox("moof", append(mfhd, mkBox("traf", append(tfhd, trun...))...))
	seg := append(moof, mkBox("mdat", bytes.Repeat([]byte{0xAA}, 16))...)
	var lengths []int
	rec := SampleDecrypterFunc(func(sample []byte, _ SampleEncryption) error {
		lengths = append(lengths, len(sample))
		return nil
	})
	if _, err := decryptSegment(seg, InitEncryption{Scheme: "cbcs", DefaultConstantIV: make([]byte, 16)}, rec); err != nil {
		t.Fatalf("explicit zero sample size failed: %v", err)
	}
	if len(lengths) != 2 || lengths[0] != 0 || lengths[1] != 16 {
		t.Fatalf("explicit zero sample sizes = %v, want [0 16]", lengths)
	}

	// 2) Omitted trun & tfhd sample size must use trex (encInfo.DefaultSampleSize) and fail if absent.
	tfhdNoSize := mkBox("tfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	trunNoSize := mkBox("trun", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	moofNoSize := mkBox("moof", append(mfhd, mkBox("traf", append(tfhdNoSize, trunNoSize...))...))
	segNoSize := append(moofNoSize, mkBox("mdat", bytes.Repeat([]byte{0xBB}, 16))...)
	lengths = nil
	if _, err := decryptSegment(segNoSize, InitEncryption{Scheme: "cbcs", DefaultConstantIV: make([]byte, 16), DefaultSampleSize: 16}, rec); err != nil {
		t.Fatalf("trex default sample size failed: %v", err)
	}
	if len(lengths) != 1 || lengths[0] != 16 {
		t.Fatalf("trex sample sizes = %v, want [16]", lengths)
	}
	if _, err := decryptSegment(segNoSize, InitEncryption{Scheme: "cbcs", DefaultConstantIV: make([]byte, 16)}, rec); err == nil {
		t.Fatal("expected error when trun, tfhd, and trex all omit sample size")
	}
}

func TestRebaseFragmentTimestampsRejectsMultiTrack(t *testing.T) {
	mkBox := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	mkTraf := func(trackID uint32, bdt uint64) []byte {
		tfhd := mkBox("tfhd", []byte{0, 0, 0, 0, byte(trackID >> 24), byte(trackID >> 16), byte(trackID >> 8), byte(trackID)})
		var tfdtP [12]byte
		tfdtP[0] = 1
		binary.BigEndian.PutUint64(tfdtP[4:12], bdt)
		return mkBox("traf", append(tfhd, mkBox("tfdt", tfdtP[:])...))
	}
	moof := mkBox("moof", append(mkTraf(1, 48000), mkTraf(2, 90000)...))
	if _, _, err := rebaseFragmentTimestamps(moof, nil); err == nil {
		t.Fatal("expected error for multi-track segment with distinct track IDs")
	}
}

func TestStreamAndFragmentsRejectOrphanMoofAndKeepConstantIVAudioHotPath(t *testing.T) {
	initSeg := mp4ff.CreateEmptyInit()
	track := initSeg.AddEmptyTrack(44100, "audio", "und")
	if err := track.SetAACDescriptor(2, 44100); err != nil {
		t.Fatal(err)
	}
	var initBuf bytes.Buffer
	if err := initSeg.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, track.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	frag.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, 16, 0),
		DecodeTime: 0,
		Data:       bytes.Repeat([]byte{0x12}, 16),
	})
	var fragBuf bytes.Buffer
	if err := frag.Encode(&fragBuf); err != nil {
		t.Fatal(err)
	}
	var moofOnly bytes.Buffer
	if err := frag.Moof.Encode(&moofOnly); err != nil {
		t.Fatal(err)
	}
	ks := func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}
	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		trailing := append(append(bytes.Clone(initBuf.Bytes()), fragBuf.Bytes()...), moofOnly.Bytes()...)
		if err := DecryptStream(context.Background(), bytes.NewReader(trailing), &bytes.Buffer{}, ks, StreamOptions{Mode: mode}); err == nil {
			t.Fatalf("DecryptStream(mode=%d) accepted trailing orphan moof", mode)
		}
		double := append(append(bytes.Clone(initBuf.Bytes()), moofOnly.Bytes()...), fragBuf.Bytes()...)
		if err := DecryptStream(context.Background(), bytes.NewReader(double), &bytes.Buffer{}, ks, StreamOptions{Mode: mode}); err == nil {
			t.Fatalf("DecryptStream(mode=%d) accepted consecutive moof without mdat", mode)
		}
	}
	double := append(append(bytes.Clone(initBuf.Bytes()), moofOnly.Bytes()...), fragBuf.Bytes()...)
	if err := DecryptFragments(context.Background(), bytes.NewReader(double), ks, FragmentOptions{
		OnFragment: func(context.Context, *FragmentInput) error { return nil },
	}); err == nil {
		t.Fatal("DecryptFragments accepted consecutive moof without mdat")
	}

	// Foreground constant-IV CBCS audio hot path must not parse/fail on unread senc when ivSize==0.
	mkBox := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	badSencMoof := mkBox("moof", mkBox("traf", append(
		mkBox("tfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1}),
		mkBox("senc", []byte{0, 0, 0, 0, 0, 0, 0, 2, 0xde, 0xad, 0xbe, 0xef})...,
	)))
	box, err := mp4ff.DecodeBox(0, bytes.NewReader(badSencMoof))
	if err != nil {
		t.Fatal(err)
	}
	m := box.(*mp4ff.MoofBox)
	if err := parseMoofSenc(m, InitEncryption{Scheme: "cbcs", DefaultPerSampleIVSize: 0, DefaultConstantIV: make([]byte, 16)}); err != nil {
		t.Fatalf("constant-IV cbcs audio hot path parsed senc unexpectedly: %v", err)
	}
}

func TestNewCBCSDecrypterAndNewSampleDecrypter(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 16)
	iv := bytes.Repeat([]byte{0x24}, 16)
	plain := make([]byte, 48)
	for i := range plain {
		plain[i] = byte(i + 1)
	}

	// Exported NewCBCSDecrypter validation and roundtrip.
	if _, err := NewCBCSDecrypter([]byte("short"), iv, 1, 9); err == nil {
		t.Fatal("expected error for short CBCS key")
	}
	if _, err := NewCBCSDecrypter(key, []byte{1, 2, 3}, 1, 9); err == nil {
		t.Fatal("expected error for invalid CBCS default IV length")
	}
	cbcsDec, err := NewCBCSDecrypter(key, iv, 1, 9)
	if err != nil {
		t.Fatalf("NewCBCSDecrypter: %v", err)
	}
	buf := encryptCBCSRegionForTest(key, iv, plain, 1, 9)
	if err := cbcsDec.DecryptSample(buf, SampleEncryption{}); err != nil {
		t.Fatalf("CBCS DecryptSample: %v", err)
	}
	if !bytes.Equal(buf, plain) {
		t.Fatalf("CBCS roundtrip mismatch")
	}

	// NewSampleDecrypter for CBCS (explicit and empty scheme).
	for _, scheme := range []string{"cbcs", ""} {
		dec, err := NewSampleDecrypter(InitEncryption{
			Scheme:                scheme,
			DefaultConstantIV:     iv,
			DefaultCryptByteBlock: 1,
			DefaultSkipByteBlock:  9,
		}, key)
		if err != nil {
			t.Fatalf("NewSampleDecrypter(%q): %v", scheme, err)
		}
		got := encryptCBCSRegionForTest(key, iv, plain, 1, 9)
		if err := dec.DecryptSample(got, SampleEncryption{}); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("NewSampleDecrypter(%q) roundtrip err=%v match=%v", scheme, err, bytes.Equal(got, plain))
		}
	}

	// NewSampleDecrypter for CENC (both with and without DefaultConstantIV).
	blk, _ := aes.NewCipher(key)
	cencCT := bytes.Clone(plain)
	cipher.NewCTR(blk, iv).XORKeyStream(cencCT, cencCT)

	cencWithIV, err := NewSampleDecrypter(InitEncryption{Scheme: "cenc", DefaultConstantIV: iv}, key)
	if err != nil {
		t.Fatalf("NewSampleDecrypter(cenc+defaultIV): %v", err)
	}
	gotCENC := bytes.Clone(cencCT)
	if err := cencWithIV.DecryptSample(gotCENC, SampleEncryption{}); err != nil || !bytes.Equal(gotCENC, plain) {
		t.Fatalf("CENC default IV roundtrip err=%v match=%v", err, bytes.Equal(gotCENC, plain))
	}

	cencPerSample, err := NewSampleDecrypter(InitEncryption{Scheme: "cenc"}, key)
	if err != nil {
		t.Fatalf("NewSampleDecrypter(cenc): %v", err)
	}
	gotCENC = bytes.Clone(cencCT)
	if err := cencPerSample.DecryptSample(gotCENC, SampleEncryption{IV: iv}); err != nil || !bytes.Equal(gotCENC, plain) {
		t.Fatalf("CENC per-sample IV roundtrip err=%v match=%v", err, bytes.Equal(gotCENC, plain))
	}

	if _, err := NewSampleDecrypter(InitEncryption{Scheme: "unknown"}, key); err == nil {
		t.Fatal("expected error for unsupported encryption scheme")
	}
}

func TestCBCSInteropWithMP4FFMultiSubsample(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x31}, 16)
	iv := bytes.Repeat([]byte{0x77}, 16)

	cases := []struct {
		name       string
		cryptBlock byte
		skipBlock  byte
		subsamples []mp4ff.SubSamplePattern
	}{
		{
			name:       "unpatterned_0_0_two_aligned_subsamples",
			cryptBlock: 0,
			skipBlock:  0,
			subsamples: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 4, BytesOfProtectedData: 32},
				{BytesOfClearData: 5, BytesOfProtectedData: 48},
			},
		},
		{
			name:       "unpatterned_0_0_with_partial_tail",
			cryptBlock: 0,
			skipBlock:  0,
			subsamples: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 4, BytesOfProtectedData: 35},
				{BytesOfClearData: 6, BytesOfProtectedData: 20},
			},
		},
		{
			name:       "patterned_1_9_multi_subsample",
			cryptBlock: 1,
			skipBlock:  9,
			subsamples: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 5, BytesOfProtectedData: 200},
				{BytesOfClearData: 4, BytesOfProtectedData: 48},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			total := 0
			for _, s := range tc.subsamples {
				total += int(s.BytesOfClearData) + int(s.BytesOfProtectedData)
			}
			plain := make([]byte, total)
			for i := range plain {
				plain[i] = byte((i*37 + 11) & 0xff)
			}
			tenc := &mp4ff.TencBox{
				DefaultIsProtected:    1,
				DefaultCryptByteBlock: tc.cryptBlock,
				DefaultSkipByteBlock:  tc.skipBlock,
				DefaultConstantIV:     iv,
			}
			encrypted := bytes.Clone(plain)
			if err := mp4ff.EncryptSampleCbcs(encrypted, key, iv, tc.subsamples, tenc); err != nil {
				t.Fatalf("mp4ff.EncryptSampleCbcs: %v", err)
			}

			for _, ctor := range []struct {
				label string
				dec   func() (SampleDecrypter, error)
			}{
				{"NewCBCSDecrypter", func() (SampleDecrypter, error) {
					return NewCBCSDecrypter(key, iv, tc.cryptBlock, tc.skipBlock)
				}},
				{"NewSampleDecrypter", func() (SampleDecrypter, error) {
					return NewSampleDecrypter(InitEncryption{
						Scheme:                "cbcs",
						DefaultConstantIV:     iv,
						DefaultCryptByteBlock: tc.cryptBlock,
						DefaultSkipByteBlock:  tc.skipBlock,
					}, key)
				}},
			} {
				dec, err := ctor.dec()
				if err != nil {
					t.Fatalf("%s: %v", ctor.label, err)
				}
				got := bytes.Clone(encrypted)
				if err := dec.DecryptSample(got, SampleEncryption{SubSamples: tc.subsamples}); err != nil {
					t.Fatalf("%s DecryptSample: %v", ctor.label, err)
				}
				if !bytes.Equal(got, plain) {
					t.Fatalf("%s mismatch against mp4ff EncryptSampleCbcs", ctor.label)
				}
			}
		})
	}
}

func TestNewSampleDecrypterWithIVOverridesConstantIV(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x11}, 16)
	realIV := bytes.Repeat([]byte{0x22}, 16)
	wrongIV := bytes.Repeat([]byte{0xee}, 16)
	plain := bytes.Repeat([]byte{0x5a}, 64)
	tenc := &mp4ff.TencBox{
		DefaultIsProtected: 1,
		DefaultConstantIV:  realIV,
	}
	encrypted := bytes.Clone(plain)
	if err := mp4ff.EncryptSampleCbcs(encrypted, key, realIV, nil, tenc); err != nil {
		t.Fatalf("EncryptSampleCbcs: %v", err)
	}

	// Constant-IV stream (DefaultPerSampleIVSize == 0): explicit contentIV
	// overrides any fallback tenc constant IV passed in SampleEncryption.IV.
	dec, err := NewSampleDecrypterWithIV(InitEncryption{
		Scheme:                 "cbcs",
		DefaultPerSampleIVSize: 0,
		DefaultConstantIV:      wrongIV,
	}, key, realIV)
	if err != nil {
		t.Fatalf("NewSampleDecrypterWithIV: %v", err)
	}
	got := bytes.Clone(encrypted)
	if err := dec.DecryptSample(got, SampleEncryption{IV: wrongIV}); err != nil {
		t.Fatalf("DecryptSample constant override: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("constant IV override did not use contentIV")
	}

	// Per-sample IV stream (DefaultPerSampleIVSize == 16): sample's own IV
	// must NOT be cleared.
	perSampleDec, err := NewSampleDecrypterWithIV(InitEncryption{
		Scheme:                 "cbcs",
		DefaultPerSampleIVSize: 16,
	}, key, wrongIV)
	if err != nil {
		t.Fatalf("NewSampleDecrypterWithIV per-sample: %v", err)
	}
	gotPerSample := bytes.Clone(encrypted)
	if err := perSampleDec.DecryptSample(gotPerSample, SampleEncryption{IV: realIV}); err != nil {
		t.Fatalf("DecryptSample per-sample: %v", err)
	}
	if !bytes.Equal(gotPerSample, plain) {
		t.Fatal("per-sample IV was unexpectedly overridden")
	}
}

func TestDecryptStaleSaioOffsetCBCS(t *testing.T) {
	t.Parallel()
	key1 := bytes.Repeat([]byte{0x19}, 16)
	key2 := bytes.Repeat([]byte{0x2b}, 16)
	iv1 := bytes.Repeat([]byte{0x31}, 16)
	iv2 := bytes.Repeat([]byte{0x47}, 16)

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(96000, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", bytes.Repeat([]byte{0x11}, 16), 0, iv1, 0, 0))
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", bytes.Repeat([]byte{0x22}, 16), 0, iv2, 0, 0))
	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	buildFrag := func(seq uint32, tfhdPayload []byte, clearPrefix, plainProtected []byte, key, iv []byte, saioDelta int32) ([]byte, []byte) {
		cipherPart := encryptCBCSRegionForTest(key, iv, plainProtected, 0, 0)
		sample := append(bytes.Clone(clearPrefix), cipherPart...)
		plain := append(bytes.Clone(clearPrefix), plainProtected...)

		var mfhdP [8]byte
		binary.BigEndian.PutUint32(mfhdP[4:8], seq)
		mfhd := makeRawBox("mfhd", mfhdP[:])

		tfhd := makeRawBox("tfhd", tfhdPayload)

		// senc v0 flags=2: 1 sample, 1 subsample, constant IV (ivSize=0).
		var sencP []byte
		sencP = binary.BigEndian.AppendUint32(sencP, 2)
		sencP = binary.BigEndian.AppendUint32(sencP, 1)
		sencP = binary.BigEndian.AppendUint16(sencP, 1)
		sencP = binary.BigEndian.AppendUint16(sencP, uint16(len(clearPrefix)))
		sencP = binary.BigEndian.AppendUint32(sencP, uint32(len(plainProtected)))
		senc := makeRawBox("senc", sencP)

		// saiz: defaultSampleInfoSize=8, sampleCount=1.
		saizP := []byte{0, 0, 0, 0, 8, 0, 0, 0, 1}
		saiz := makeRawBox("saiz", saizP)

		// senc data starts right after: moof hdr(8) + mfhd + traf hdr(8) + tfhd + senc hdr(16).
		exactSencDataOff := int32(8 + len(mfhd) + 8 + len(tfhd) + 16)
		var saioP [12]byte
		binary.BigEndian.PutUint32(saioP[4:8], 1)
		binary.BigEndian.PutUint32(saioP[8:12], uint32(exactSencDataOff+saioDelta))
		saio := makeRawBox("saio", saioP[:])

		buildTrun := func(dataOff int32) []byte {
			var p [20]byte
			binary.BigEndian.PutUint32(p[0:4], 0x000301) // data_offset + sample_duration + sample_size
			binary.BigEndian.PutUint32(p[4:8], 1)
			binary.BigEndian.PutUint32(p[8:12], uint32(dataOff))
			binary.BigEndian.PutUint32(p[12:16], 4096)
			binary.BigEndian.PutUint32(p[16:20], uint32(len(sample)))
			return makeRawBox("trun", p[:])
		}
		buildMoof := func(dataOff int32) []byte {
			var trafBody []byte
			trafBody = append(trafBody, tfhd...)
			trafBody = append(trafBody, senc...)
			trafBody = append(trafBody, saiz...)
			trafBody = append(trafBody, saio...)
			trafBody = append(trafBody, buildTrun(dataOff)...)
			return makeRawBox("moof", append(bytes.Clone(mfhd), makeRawBox("traf", trafBody)...))
		}
		placeholder := buildMoof(0)
		moof := buildMoof(int32(len(placeholder) + 8))
		return append(moof, makeRawBox("mdat", sample)...), plain
	}

	// Fragment 1: default desc=1 (no sample_description_index in tfhd), exact saio offset.
	var tfhd1 [8]byte
	binary.BigEndian.PutUint32(tfhd1[0:4], 0x020000)
	binary.BigEndian.PutUint32(tfhd1[4:8], 1)
	frag1, plain1 := buildFrag(1, tfhd1[:], []byte{0x01, 0x02, 0x03, 0x04}, bytes.Repeat([]byte{0xa1}, 32), key1, iv1, 0)

	// Fragment 2: Apple Hi-Res ALAC layout — tfhd adds sample_description_index=2 (+4B),
	// while saio keeps fragment 1's offset (lagging senc data start by 4 bytes).
	var tfhd2 [12]byte
	binary.BigEndian.PutUint32(tfhd2[0:4], 0x020002)
	binary.BigEndian.PutUint32(tfhd2[4:8], 1)
	binary.BigEndian.PutUint32(tfhd2[8:12], 2)
	frag2, plain2 := buildFrag(2, tfhd2[:], nil, bytes.Repeat([]byte{0xb2}, 48), key2, iv2, -4)

	// Fragment 3: tfhd grows by +8B (sample_description_index + default_sample_duration),
	// saio lags by 8 bytes, with a non-zero clear subsample prefix.
	var tfhd3 [16]byte
	binary.BigEndian.PutUint32(tfhd3[0:4], 0x02000a)
	binary.BigEndian.PutUint32(tfhd3[4:8], 1)
	binary.BigEndian.PutUint32(tfhd3[8:12], 2)
	binary.BigEndian.PutUint32(tfhd3[12:16], 4096)
	frag3, plain3 := buildFrag(3, tfhd3[:], []byte{0xde, 0xad, 0xbe, 0xef, 0x05, 0x06}, bytes.Repeat([]byte{0xc3}, 32), key2, iv2, -8)

	want := [][]byte{plain1, plain2, plain3}
	stream := append(append(append(bytes.Clone(initBuf.Bytes()), frag1...), frag2...), frag3...)

	dec1, err := newCBCSDecrypter(key1, iv1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	dec2, err := newCBCSDecrypter(key2, iv2, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	keySource := func(desc int, _ bool) (SampleDecrypter, error) {
		if desc == 2 {
			return dec2, nil
		}
		return dec1, nil
	}

	// 1. DecryptStream (OutputPassthrough & OutputRefragment).
	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		var out bytes.Buffer
		if err := DecryptStream(context.Background(), bytes.NewReader(stream), &out, keySource, StreamOptions{Mode: mode}); err != nil {
			t.Fatalf("DecryptStream(mode=%d) failed on stale saio: %v", mode, err)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("DecodeFile(mode=%d): %v", mode, err)
		}
		var got [][]byte
		for _, seg := range decoded.Segments {
			for _, f := range seg.Fragments {
				if ok, _ := f.Moof.Traf.ContainsSencBox(); ok {
					t.Fatalf("mode=%d left senc box in output", mode)
				}
				if f.Moof.Traf.Saio != nil {
					t.Fatalf("mode=%d left saio box in output", mode)
				}
				ss, err := f.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
				if err != nil {
					t.Fatalf("GetFullSamples(mode=%d): %v", mode, err)
				}
				for _, s := range ss {
					got = append(got, s.Data)
				}
			}
		}
		if len(got) != len(want) {
			t.Fatalf("mode=%d got %d samples, want %d", mode, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("mode=%d sample[%d] mismatch: got %x want %x", mode, i, got[i], want[i])
			}
		}
	}

	// 2. DecryptFragments (progressive M4A & live player path).
	var fragGot [][]byte
	if err := DecryptFragments(context.Background(), bytes.NewReader(stream), keySource, FragmentOptions{
		OnFragment: func(_ context.Context, fi *FragmentInput) error {
			if fi.Encrypted && fi.DecryptFrom < len(fi.Samples) {
				var encs []SampleEncryption
				if len(fi.Encs) > 0 {
					encs = fi.Encs[fi.DecryptFrom:]
				}
				if err := DecryptSamples(fi.Decrypter, fi.Samples[fi.DecryptFrom:], encs, 1); err != nil {
					return err
				}
			}
			for _, s := range fi.Samples {
				fragGot = append(fragGot, bytes.Clone(s))
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("DecryptFragments failed on stale saio: %v", err)
	}
	if len(fragGot) != len(want) {
		t.Fatalf("DecryptFragments got %d samples, want %d", len(fragGot), len(want))
	}
	for i := range want {
		if !bytes.Equal(fragGot[i], want[i]) {
			t.Fatalf("DecryptFragments sample[%d] mismatch: got %x want %x", i, fragGot[i], want[i])
		}
	}

	// 3. decryptSegment (CBCS segment / MV path) on stale-saio fragments.
	segOut, err := decryptSegment(append(bytes.Clone(frag2), frag3...), InitEncryption{
		Scheme:                 "cbcs",
		DefaultPerSampleIVSize: 0,
		DefaultConstantIV:      iv2,
	}, dec2)
	if err != nil {
		t.Fatalf("decryptSegment failed on stale saio: %v", err)
	}
	var segGot [][]byte
	walkRawBoxes(segOut, 0, len(segOut), func(boxType string, _, payload, end int) {
		if boxType == "mdat" {
			segGot = append(segGot, bytes.Clone(segOut[payload:end]))
		}
	})
	if len(segGot) != 2 || !bytes.Equal(segGot[0], plain2) || !bytes.Equal(segGot[1], plain3) {
		t.Fatalf("decryptSegment output mismatch on stale saio: got %x", segGot)
	}

	// 4. parseMoofSenc and parseCBCSMoofSenc must preserve traf.Saio after parsing.
	for _, fn := range []struct {
		name string
		call func(*mp4ff.MoofBox, InitEncryption) error
	}{
		{"parseMoofSenc", parseMoofSenc},
		{"parseCBCSMoofSenc", parseCBCSMoofSenc},
	} {
		hdr, err := mp4ff.DecodeHeader(bytes.NewReader(frag2))
		if err != nil {
			t.Fatal(err)
		}
		box, err := mp4ff.DecodeBox(1024, bytes.NewReader(frag2[:hdr.Size]))
		if err != nil {
			t.Fatal(err)
		}
		moof := box.(*mp4ff.MoofBox)
		origSaio := moof.Traf.Saio
		if origSaio == nil {
			t.Fatal("expected saio in test fragment")
		}
		if err := fn.call(moof, InitEncryption{Scheme: "cbcs", DefaultPerSampleIVSize: 0, DefaultConstantIV: iv2}); err != nil {
			t.Fatalf("%s: %v", fn.name, err)
		}
		if moof.Traf.Saio != origSaio {
			t.Fatalf("%s mutated traf.Saio", fn.name)
		}
		if len(moof.Traf.Senc.SubSamples) != 1 {
			t.Fatalf("%s did not parse senc subsamples", fn.name)
		}
	}
}

func TestParseTrafSencRejectsCorruptPayloadDespiteStaleSaio(t *testing.T) {
	t.Parallel()
	// Truncated senc (claims 1 sample with subsample flag=2, but subsample pair is cut short)
	// paired with a stale saio offset must still fail senc parsing.
	var sencP []byte
	sencP = binary.BigEndian.AppendUint32(sencP, 2) // flags=UseSubSampleEncryption
	sencP = binary.BigEndian.AppendUint32(sencP, 1) // sampleCount=1
	sencP = binary.BigEndian.AppendUint16(sencP, 1) // subsampleCount=1, missing 6-byte pair
	senc := makeRawBox("senc", sencP)

	var saioP [12]byte
	binary.BigEndian.PutUint32(saioP[4:8], 1)
	binary.BigEndian.PutUint32(saioP[8:12], 12) // deliberately stale offset
	saio := makeRawBox("saio", saioP[:])

	var tfhdP [8]byte
	binary.BigEndian.PutUint32(tfhdP[4:8], 1)
	tfhd := makeRawBox("tfhd", tfhdP[:])

	moofRaw := makeRawBox("moof", makeRawBox("traf", append(append(tfhd, senc...), saio...)))
	for _, fn := range []struct {
		name string
		call func(*mp4ff.MoofBox, InitEncryption) error
	}{
		{"parseMoofSenc", parseMoofSenc},
		{"parseCBCSMoofSenc", parseCBCSMoofSenc},
	} {
		box, err := mp4ff.DecodeBox(0, bytes.NewReader(moofRaw))
		if err != nil {
			t.Fatal(err)
		}
		moof := box.(*mp4ff.MoofBox)
		if err := fn.call(moof, InitEncryption{Scheme: "cbcs", DefaultPerSampleIVSize: 0, DefaultConstantIV: make([]byte, 16)}); err == nil {
			t.Fatalf("%s accepted truncated senc payload", fn.name)
		}
		if moof.Traf.Saio == nil {
			t.Fatalf("%s cleared traf.Saio on error", fn.name)
		}
	}
}

func TestDecryptMultiStsdMixedIVSizesAndPIFFUUIDSenc(t *testing.T) {
	t.Parallel()
	key1 := bytes.Repeat([]byte{0x51}, 16)
	key2 := bytes.Repeat([]byte{0x62}, 16)
	perSampleIV := bytes.Repeat([]byte{0x73}, 16)
	constIV := bytes.Repeat([]byte{0x84}, 16)

	// stsd[1]: 16-byte per-sample IV; stsd[2]: constant IV (ivSize=0) with subsamples.
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(48000, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", bytes.Repeat([]byte{0x11}, 16), 16, nil, 0, 0))
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", bytes.Repeat([]byte{0x22}, 16), 0, constIV, 0, 0))
	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	// Fragment 1 (desc=1): 16-byte per-sample IV in standard senc.
	plain1 := bytes.Repeat([]byte{0xaa}, 32)
	cipher1 := encryptCBCSRegionForTest(key1, perSampleIV, plain1, 0, 0)
	var senc1P []byte
	senc1P = binary.BigEndian.AppendUint32(senc1P, 0)
	senc1P = binary.BigEndian.AppendUint32(senc1P, 1)
	senc1P = append(senc1P, perSampleIV...)
	senc1 := makeRawBox("senc", senc1P)

	// Fragment 2 (desc=2): constant-IV CBCS subsample inside a PIFF UUID senc box
	// (UUID a2394f52-5a9b-4f14-a244-6c427c648df4) plus a stale saio box.
	clear2 := []byte{0x00, 0x01, 0x02, 0x03}
	prot2 := bytes.Repeat([]byte{0xbb}, 32)
	plain2 := append(bytes.Clone(clear2), prot2...)
	sample2 := append(bytes.Clone(clear2), encryptCBCSRegionForTest(key2, constIV, prot2, 0, 0)...)
	piffSencUUID := []byte{0xa2, 0x39, 0x4f, 0x52, 0x5a, 0x9b, 0x4f, 0x14, 0xa2, 0x44, 0x6c, 0x42, 0x7c, 0x64, 0x8d, 0xf4}
	var uuidSencP []byte
	uuidSencP = append(uuidSencP, piffSencUUID...)
	uuidSencP = binary.BigEndian.AppendUint32(uuidSencP, 2) // flags=UseSubSampleEncryption
	uuidSencP = binary.BigEndian.AppendUint32(uuidSencP, 1) // sampleCount=1
	uuidSencP = binary.BigEndian.AppendUint16(uuidSencP, 1) // subsampleCount=1
	uuidSencP = binary.BigEndian.AppendUint16(uuidSencP, uint16(len(clear2)))
	uuidSencP = binary.BigEndian.AppendUint32(uuidSencP, uint32(len(prot2)))
	uuidSenc := makeRawBox("uuid", uuidSencP)

	var saioP [12]byte
	binary.BigEndian.PutUint32(saioP[4:8], 1)
	binary.BigEndian.PutUint32(saioP[8:12], 16) // stale offset
	saio := makeRawBox("saio", saioP[:])

	buildFrag := func(seq uint32, desc uint32, sencBox, extraBox, sample []byte) []byte {
		var mfhdP [8]byte
		binary.BigEndian.PutUint32(mfhdP[4:8], seq)
		mfhd := makeRawBox("mfhd", mfhdP[:])

		var tfhd []byte
		if desc == 1 {
			var p [8]byte
			binary.BigEndian.PutUint32(p[0:4], 0x020000)
			binary.BigEndian.PutUint32(p[4:8], 1)
			tfhd = makeRawBox("tfhd", p[:])
		} else {
			var p [12]byte
			binary.BigEndian.PutUint32(p[0:4], 0x020002)
			binary.BigEndian.PutUint32(p[4:8], 1)
			binary.BigEndian.PutUint32(p[8:12], desc)
			tfhd = makeRawBox("tfhd", p[:])
		}
		buildTrun := func(dataOff int32) []byte {
			var p [20]byte
			binary.BigEndian.PutUint32(p[0:4], 0x000301)
			binary.BigEndian.PutUint32(p[4:8], 1)
			binary.BigEndian.PutUint32(p[8:12], uint32(dataOff))
			binary.BigEndian.PutUint32(p[12:16], 4096)
			binary.BigEndian.PutUint32(p[16:20], uint32(len(sample)))
			return makeRawBox("trun", p[:])
		}
		buildMoof := func(dataOff int32) []byte {
			var body []byte
			body = append(body, tfhd...)
			body = append(body, sencBox...)
			body = append(body, extraBox...)
			body = append(body, buildTrun(dataOff)...)
			return makeRawBox("moof", append(bytes.Clone(mfhd), makeRawBox("traf", body)...))
		}
		placeholder := buildMoof(0)
		moof := buildMoof(int32(len(placeholder) + 8))
		return append(moof, makeRawBox("mdat", sample)...)
	}

	frag1 := buildFrag(1, 1, senc1, nil, cipher1)
	frag2 := buildFrag(2, 2, uuidSenc, saio, sample2)
	stream := append(append(bytes.Clone(initBuf.Bytes()), frag1...), frag2...)

	dec1, err := newCBCSDecrypter(key1, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	dec2, err := newCBCSDecrypter(key2, constIV, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	keySource := func(desc int, _ bool) (SampleDecrypter, error) {
		if desc == 2 {
			return dec2, nil
		}
		return dec1, nil
	}

	want := [][]byte{plain1, plain2}
	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		var out bytes.Buffer
		if err := DecryptStream(context.Background(), bytes.NewReader(stream), &out, keySource, StreamOptions{Mode: mode}); err != nil {
			t.Fatalf("DecryptStream(mode=%d): %v", mode, err)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("DecodeFile(mode=%d): %v", mode, err)
		}
		var got [][]byte
		for _, seg := range decoded.Segments {
			for _, f := range seg.Fragments {
				ss, err := f.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range ss {
					got = append(got, s.Data)
				}
			}
		}
		if len(got) != len(want) || !bytes.Equal(got[0], want[0]) || !bytes.Equal(got[1], want[1]) {
			t.Fatalf("mode=%d mismatch: got %x want %x", mode, got, want)
		}
	}

	// Verify decryptSegment also honors PIFF UUID senc subsamples.
	segOut, err := decryptSegment(frag2, InitEncryption{
		Scheme:                 "cbcs",
		DefaultPerSampleIVSize: 0,
		DefaultConstantIV:      constIV,
	}, dec2)
	if err != nil {
		t.Fatalf("decryptSegment(UUIDSenc): %v", err)
	}
	var segGot []byte
	walkRawBoxes(segOut, 0, len(segOut), func(boxType string, _, payload, end int) {
		if boxType == "mdat" {
			segGot = bytes.Clone(segOut[payload:end])
		}
	})
	if !bytes.Equal(segGot, plain2) {
		t.Fatalf("decryptSegment(UUIDSenc) mismatch: got %x want %x", segGot, plain2)
	}
}
