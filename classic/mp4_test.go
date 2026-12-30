package classic

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func makeTestBox(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func buildClassicMP4Test(t *testing.T, vidSamples [][]byte, vk, viv []byte, audSamples [][]byte, ak, aiv []byte, subSamples [][]byte, sk, siv []byte, useCo64 bool, subEntryTag string, extraAudSamples [][]byte) []byte {
	t.Helper()
	encryptAudio := func(s, k, iv []byte) []byte {
		out := bytes.Clone(s)
		nblk := (len(out) / 16) * 16
		if nblk > 0 {
			blk, _ := aes.NewCipher(k)
			cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out[:nblk], out[:nblk])
		}
		return out
	}
	encryptVideo := func(s, k, iv []byte) []byte {
		out := bytes.Clone(s)
		type sp struct{ pos, n int }
		var chunks []sp
		var tot int
		for pos := classicVideoOffset; pos < len(out); pos += classicVideoStride {
			rem := min(classicVideoChunk, len(out)-pos)
			nblk := (rem / 16) * 16
			if nblk > 0 {
				chunks = append(chunks, sp{pos, nblk})
				tot += nblk
			}
		}
		if len(chunks) == 0 {
			return out
		}
		buf := make([]byte, tot)
		cur := 0
		for _, c := range chunks {
			copy(buf[cur:cur+c.n], out[c.pos:c.pos+c.n])
			cur += c.n
		}
		blk, _ := aes.NewCipher(k)
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(buf, buf)
		cur = 0
		for _, c := range chunks {
			copy(out[c.pos:c.pos+c.n], buf[cur:cur+c.n])
			cur += c.n
		}
		return out
	}
	ftyp := makeTestBox("ftyp", []byte("M4V \x00\x00\x00\x00M4V mp42"))
	var mdatPayload []byte
	type trackDef struct {
		hdlr, entryTag string
		samples        [][]byte
		offs           []int
	}
	var defs []trackDef
	if len(vidSamples) > 0 {
		td := trackDef{hdlr: "vide", entryTag: "drmi"}
		for _, s := range vidSamples {
			td.offs = append(td.offs, len(mdatPayload))
			enc := encryptVideo(s, vk, viv)
			td.samples = append(td.samples, enc)
			mdatPayload = append(mdatPayload, enc...)
		}
		defs = append(defs, td)
	}
	if len(audSamples) > 0 {
		td := trackDef{hdlr: "soun", entryTag: "drms"}
		for _, s := range audSamples {
			td.offs = append(td.offs, len(mdatPayload))
			enc := encryptAudio(s, ak, aiv)
			td.samples = append(td.samples, enc)
			mdatPayload = append(mdatPayload, enc...)
		}
		defs = append(defs, td)
	}
	if len(extraAudSamples) > 0 {
		td := trackDef{hdlr: "soun", entryTag: "drms"}
		for _, s := range extraAudSamples {
			td.offs = append(td.offs, len(mdatPayload))
			enc := encryptAudio(s, ak, aiv)
			td.samples = append(td.samples, enc)
			mdatPayload = append(mdatPayload, enc...)
		}
		defs = append(defs, td)
	}
	if len(subSamples) > 0 {
		if subEntryTag == "" {
			subEntryTag = "c608"
		}
		td := trackDef{hdlr: "clcp", entryTag: subEntryTag}
		for _, s := range subSamples {
			td.offs = append(td.offs, len(mdatPayload))
			enc := encryptAudio(s, sk, siv)
			td.samples = append(td.samples, enc)
			mdatPayload = append(mdatPayload, enc...)
		}
		defs = append(defs, td)
	}
	mdatStart := len(ftyp) + 8
	var traks []byte
	for _, td := range defs {
		hdlrP := make([]byte, 16)
		copy(hdlrP[8:12], td.hdlr)
		hdlr := makeTestBox("hdlr", hdlrP)
		sinf := makeTestBox("sinf", make([]byte, 12))
		entry := makeTestBox(td.entryTag, append(make([]byte, 8), sinf...))
		stsdP := make([]byte, 8)
		binary.BigEndian.PutUint32(stsdP[4:8], 1)
		stsd := makeTestBox("stsd", append(stsdP, entry...))
		stszP := make([]byte, 12+len(td.samples)*4)
		binary.BigEndian.PutUint32(stszP[8:12], uint32(len(td.samples)))
		for i, s := range td.samples {
			binary.BigEndian.PutUint32(stszP[12+i*4:16+i*4], uint32(len(s)))
		}
		stsz := makeTestBox("stsz", stszP)
		stscP := make([]byte, 20)
		binary.BigEndian.PutUint32(stscP[4:8], 1)
		binary.BigEndian.PutUint32(stscP[8:12], 1)
		binary.BigEndian.PutUint32(stscP[12:16], uint32(len(td.samples)))
		binary.BigEndian.PutUint32(stscP[16:20], 1)
		stsc := makeTestBox("stsc", stscP)
		var chunkBox []byte
		if useCo64 {
			coP := make([]byte, 16)
			binary.BigEndian.PutUint32(coP[4:8], 1)
			binary.BigEndian.PutUint64(coP[8:16], uint64(mdatStart+td.offs[0]))
			chunkBox = makeTestBox("co64", coP)
		} else {
			coP := make([]byte, 12)
			binary.BigEndian.PutUint32(coP[4:8], 1)
			binary.BigEndian.PutUint32(coP[8:12], uint32(mdatStart+td.offs[0]))
			chunkBox = makeTestBox("stco", coP)
		}
		stbl := makeTestBox("stbl", append(append(append(stsd, stsz...), stsc...), chunkBox...))
		minf := makeTestBox("minf", stbl)
		traks = append(traks, makeTestBox("trak", makeTestBox("mdia", append(hdlr, minf...)))...)
	}
	moov := makeTestBox("moov", traks)
	mdat := makeTestBox("mdat", mdatPayload)
	return append(append(ftyp, mdat...), moov...)
}

func TestDecryptClassicMP4TracksAndScopedBoxPatch(t *testing.T) {
	kv, ivv := make([]byte, 16), make([]byte, 16)
	ka, iva := make([]byte, 16), make([]byte, 16)
	ks, ivs := make([]byte, 16), make([]byte, 16)
	for i := 0; i < 16; i++ {
		kv[i], ivv[i] = byte(i), byte(16+i)
		ka[i], iva[i] = byte(32+i), byte(48+i)
		ks[i], ivs[i] = byte(64+i), byte(80+i)
	}
	vidS0 := append(append([]byte{0, 0, 4, 0, 0x65}, []byte("HEADER_16B_")...), bytes.Repeat([]byte("V"), 1200)...)
	vidS0 = append(vidS0, []byte("drmssinfTAIL7")...)
	vidS1 := append(append([]byte{0, 0, 0, 0x20, 0x41}, []byte("CLEAR_PREFIX")...), bytes.Repeat([]byte("A"), 24)...)
	audS0 := append(bytes.Repeat([]byte("AUDIO_SAMPLE_0__"), 4), []byte("TAIL3")...)
	audS1 := []byte("SHORT9BYT")
	subS0 := append([]byte{0, 0, 0, 0x20, 'c', 'd', 'a', 't'}, []byte("HELLO_SUBTITLE!!END5")...)
	enc := buildClassicMP4Test(t, [][]byte{vidS0, vidS1}, kv, ivv, [][]byte{audS0, audS1}, ka, iva, [][]byte{subS0}, ks, ivs, false, "p608", nil)
	pt, stats, err := DecryptMP4(enc, map[string]TrackKey{
		"video": {Key: kv, IV: ivv}, "audio": {Key: ka, IV: iva}, "subtitle": {Key: ks, IV: ivs},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TracksDecrypted["video"] != 2 || stats.TracksDecrypted["audio"] != 1 || stats.TracksDecrypted["subtitle"] != 1 {
		t.Fatalf("tracks %+v", stats.TracksDecrypted)
	}
	if stats.BoxesPatched["mp4a"] != 1 || stats.BoxesPatched["avc1"] != 1 || stats.BoxesPatched["c608"] != 1 || stats.BoxesPatched["free"] != 3 {
		t.Fatalf("patched %+v", stats.BoxesPatched)
	}
	vSpans, _ := listTrackSamples(pt, "vide")
	if !bytes.Equal(pt[vSpans[0].Offset:vSpans[0].Offset+vSpans[0].Size], vidS0) || !bytes.Equal(pt[vSpans[1].Offset:vSpans[1].Offset+vSpans[1].Size], vidS1) {
		t.Fatal("video samples mismatch")
	}
	aSpans, _ := listTrackSamples(pt, "soun")
	if !bytes.Equal(pt[aSpans[0].Offset:aSpans[0].Offset+aSpans[0].Size], audS0) || !bytes.Equal(pt[aSpans[1].Offset:aSpans[1].Offset+aSpans[1].Size], audS1) {
		t.Fatal("audio samples mismatch")
	}
	sSpans, _ := listTrackSamples(pt, "clcp")
	if !bytes.Equal(pt[sSpans[0].Offset:sSpans[0].Offset+sSpans[0].Size], subS0) {
		t.Fatal("subtitle sample mismatch")
	}
}

func TestDecryptClassicMP4PartialTrackKeepsUnprocessedSubtitle(t *testing.T) {
	ka, iva := rampBytes(16), rampBytes(16)
	ks, ivs := rampBytes(32)[:16], rampBytes(32)[16:]
	subPT := []byte("SUBTITLE_SAMPLE!SUBTITLE_SAMPLE!")
	enc := buildClassicMP4Test(t, nil, nil, nil, [][]byte{bytes.Repeat([]byte("A"), 32)}, ka, iva, [][]byte{subPT}, ks, ivs, false, "p608", nil)
	subBefore, _ := listTrackSamples(enc, "clcp")
	encSub := bytes.Clone(enc[subBefore[0].Offset : subBefore[0].Offset+subBefore[0].Size])
	pt, stats, err := DecryptMP4(enc, map[string]TrackKey{"audio": {Key: ka, IV: iva}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.BoxesPatched["mp4a"] != 1 || stats.BoxesPatched["c608"] != 0 {
		t.Fatalf("patched %+v", stats.BoxesPatched)
	}
	if !bytes.Contains(pt, []byte("p608")) {
		t.Fatal("unprocessed subtitle codec box was patched")
	}
	subAfter, _ := listTrackSamples(pt, "clcp")
	if !bytes.Equal(pt[subAfter[0].Offset:subAfter[0].Offset+subAfter[0].Size], encSub) {
		t.Fatal("unprocessed subtitle sample modified")
	}
}

func TestDecryptClassicMP4MultipleAudioTracks(t *testing.T) {
	ka, iva := rampBytes(16), rampBytes(16)
	aud0 := bytes.Repeat([]byte("FIRST_TRACK_AUDIO!"), 4)
	aud1 := bytes.Repeat([]byte("SECOND_TRACK_AUDIO"), 4)
	enc := buildClassicMP4Test(t, nil, nil, nil, [][]byte{aud0}, ka, iva, nil, nil, nil, false, "", [][]byte{aud1})
	pt, stats, err := DecryptMP4(enc, map[string]TrackKey{"audio": {Key: ka, IV: iva}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TracksDecrypted["audio"] != 2 || stats.BoxesPatched["mp4a"] != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	spans, err := listTrackSamples(pt, "soun")
	if err != nil || len(spans) != 2 {
		t.Fatalf("spans = %+v, %v", spans, err)
	}
	if !bytes.Equal(pt[spans[0].Offset:spans[0].Offset+spans[0].Size], aud0) ||
		!bytes.Equal(pt[spans[1].Offset:spans[1].Offset+spans[1].Size], aud1) {
		t.Fatal("multi-track audio samples mismatch")
	}
}

func TestDecryptClassicMP4RejectsIncompleteSampleMapping(t *testing.T) {
	ka, iva := rampBytes(16), rampBytes(16)
	enc := buildClassicMP4Test(t, nil, nil, nil, [][]byte{bytes.Repeat([]byte("A"), 32), bytes.Repeat([]byte("B"), 32)}, ka, iva, nil, nil, nil, false, "", nil)
	idx := bytes.Index(enc, []byte("stsc"))
	if idx < 0 {
		t.Fatal("stsc not found")
	}
	missing := bytes.Clone(enc)
	copy(missing[idx:idx+4], "free")
	if _, _, err := DecryptMP4(missing, map[string]TrackKey{"audio": {Key: ka, IV: iva}}, true); err == nil {
		t.Fatal("expected error for missing stsc")
	}
	partial := bytes.Clone(enc)
	copy(partial[idx+16:idx+20], []byte{0, 0, 0, 1})
	if _, _, err := DecryptMP4(partial, map[string]TrackKey{"audio": {Key: ka, IV: iva}}, true); err == nil {
		t.Fatal("expected error for partially mapped sample table")
	}
}

func TestIterRawBoxesHandlesUint64Overflow(t *testing.T) {
	buf := make([]byte, 32)
	binary.BigEndian.PutUint32(buf[0:4], 1)
	copy(buf[4:8], "free")
	binary.BigEndian.PutUint64(buf[8:16], 0xFFFFFFFFFFFFFFFF)
	if got := iterRawBoxes(buf, 0, len(buf)); len(got) != 0 {
		t.Fatalf("iterRawBoxes returned %d boxes on invalid largesize", len(got))
	}
}

func TestDecryptMP4PreservesClearTrackAndRejectsMixedSTSD(t *testing.T) {
	ka, iva := rampBytes(16), rampBytes(16)
	aud0 := bytes.Repeat([]byte("ENCRYPTED_AUDIO!"), 2)
	clearSample := bytes.Repeat([]byte("CLEAR_AUDIO_DATA"), 2)
	enc := buildClassicMP4Test(t, nil, nil, nil, [][]byte{aud0}, ka, iva, nil, nil, nil, false, "", [][]byte{clearSample})

	// Convert the second audio track into a clear mp4a track (no drms, no sinf) with plaintext sample.
	spans, err := listTrackSamples(enc, "soun")
	if err != nil || len(spans) != 2 {
		t.Fatalf("spans = %+v, %v", spans, err)
	}
	copy(enc[spans[1].Offset:spans[1].Offset+spans[1].Size], clearSample)
	firstDrms := bytes.Index(enc, []byte("drms"))
	secondDrms := firstDrms + 4 + bytes.Index(enc[firstDrms+4:], []byte("drms"))
	copy(enc[secondDrms:secondDrms+4], "mp4a")
	secondSinf := secondDrms + bytes.Index(enc[secondDrms:], []byte("sinf"))
	copy(enc[secondSinf:secondSinf+4], "free")

	pt, stats, err := DecryptMP4(enc, map[string]TrackKey{"audio": {Key: ka, IV: iva}}, true)
	if err != nil {
		t.Fatalf("DecryptMP4 mixed tracks: %v", err)
	}
	if stats.TracksDecrypted["audio"] != 1 {
		t.Fatalf("TracksDecrypted = %+v, want audio=1", stats.TracksDecrypted)
	}
	if !bytes.Equal(pt[spans[0].Offset:spans[0].Offset+spans[0].Size], aud0) {
		t.Fatal("encrypted track 0 not decrypted cleanly")
	}
	if !bytes.Equal(pt[spans[1].Offset:spans[1].Offset+spans[1].Size], clearSample) {
		t.Fatal("clear track 1 was corrupted during decryption")
	}

	// Mixed encrypted + clear sample entries inside a single track's stsd must be rejected.
	mixedSTSD := make([]byte, 8)
	binary.BigEndian.PutUint32(mixedSTSD[4:8], 2)
	e1 := makeTestBox("drms", make([]byte, 8))
	e2 := makeTestBox("mp4a", make([]byte, 8))
	stsd := makeTestBox("stsd", append(mixedSTSD, append(e1, e2...)...))
	hdlrP := make([]byte, 16)
	copy(hdlrP[8:12], "soun")
	stbl := makeTestBox("stbl", stsd)
	minf := makeTestBox("minf", stbl)
	mdia := makeTestBox("mdia", append(makeTestBox("hdlr", hdlrP), minf...))
	moov := makeTestBox("moov", makeTestBox("trak", mdia))
	if _, _, err := DecryptMP4(moov, map[string]TrackKey{"audio": {Key: ka, IV: iva}}, true); err == nil {
		t.Fatal("expected error for mixed encrypted/clear sample entries in single stsd")
	}
}

func TestExtractTrackSamplesRejectsCraftedStszOOM(t *testing.T) {
	// Crafted tiny MP4 with fixed sampleSize=1 and sampleCount=0xFFFFFFFF must fail cleanly without OOM.
	hdlrP := make([]byte, 16)
	copy(hdlrP[8:12], "soun")
	stsdP := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdP[4:8], 1)
	stsd := makeTestBox("stsd", append(stsdP, makeTestBox("drms", make([]byte, 8))...))
	stszP := make([]byte, 12)
	binary.BigEndian.PutUint32(stszP[4:8], 1)
	binary.BigEndian.PutUint32(stszP[8:12], 0xFFFFFFFF)
	stsz := makeTestBox("stsz", stszP)
	stscP := make([]byte, 20)
	binary.BigEndian.PutUint32(stscP[4:8], 1)
	binary.BigEndian.PutUint32(stscP[8:12], 1)
	binary.BigEndian.PutUint32(stscP[12:16], 1)
	binary.BigEndian.PutUint32(stscP[16:20], 1)
	stsc := makeTestBox("stsc", stscP)
	stcoP := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoP[4:8], 1)
	binary.BigEndian.PutUint32(stcoP[8:12], 0)
	stco := makeTestBox("stco", stcoP)
	stbl := makeTestBox("stbl", append(append(append(stsd, stsz...), stsc...), stco...))
	moov := makeTestBox("moov", makeTestBox("trak", makeTestBox("mdia", append(makeTestBox("hdlr", hdlrP), makeTestBox("minf", stbl)...))))
	if _, err := listTrackSamples(moov, "soun"); err == nil {
		t.Fatal("expected error for crafted stsz fixed sampleCount=0xFFFFFFFF")
	}
}

func buildHeadMoovClassicAudioMP4(t *testing.T, ftypBrand string, sinfPayload []byte, audSamples [][]byte, ak, aiv []byte) []byte {
	t.Helper()
	encryptAudio := func(s []byte) []byte {
		out := bytes.Clone(s)
		nblk := (len(out) / 16) * 16
		if nblk > 0 {
			blk, _ := aes.NewCipher(ak)
			cipher.NewCBCEncrypter(blk, aiv).CryptBlocks(out[:nblk], out[:nblk])
		}
		return out
	}
	ftypPayload := append([]byte(ftypBrand), 0, 0, 0, 0)
	ftypPayload = append(ftypPayload, []byte(ftypBrand)...)
	ftypPayload = append(ftypPayload, []byte("mp42isom")...)
	ftyp := makeTestBox("ftyp", ftypPayload)

	var mdatPayload []byte
	var encSamples [][]byte
	for _, s := range audSamples {
		enc := encryptAudio(s)
		encSamples = append(encSamples, enc)
		mdatPayload = append(mdatPayload, enc...)
	}

	buildMoov := func(baseOffset uint32) []byte {
		hdlrP := make([]byte, 16)
		copy(hdlrP[8:12], "soun")
		hdlr := makeTestBox("hdlr", hdlrP)
		sinf := makeTestBox("sinf", sinfPayload)
		// AudioSampleEntry v0 (28 bytes) + sinf child
		entryBody := make([]byte, 28)
		entryBody = append(entryBody, sinf...)
		entry := makeTestBox("drms", entryBody)
		stsdP := make([]byte, 8)
		binary.BigEndian.PutUint32(stsdP[4:8], 1)
		stsd := makeTestBox("stsd", append(stsdP, entry...))

		stszP := make([]byte, 12+4*len(encSamples))
		binary.BigEndian.PutUint32(stszP[8:12], uint32(len(encSamples)))
		for i, s := range encSamples {
			binary.BigEndian.PutUint32(stszP[12+i*4:16+i*4], uint32(len(s)))
		}
		stsz := makeTestBox("stsz", stszP)

		stscP := make([]byte, 20)
		binary.BigEndian.PutUint32(stscP[4:8], 1)
		binary.BigEndian.PutUint32(stscP[8:12], 1)
		binary.BigEndian.PutUint32(stscP[12:16], uint32(len(encSamples)))
		binary.BigEndian.PutUint32(stscP[16:20], 1)
		stsc := makeTestBox("stsc", stscP)

		stcoP := make([]byte, 12)
		binary.BigEndian.PutUint32(stcoP[4:8], 1)
		binary.BigEndian.PutUint32(stcoP[8:12], baseOffset)
		stco := makeTestBox("stco", stcoP)

		stbl := makeTestBox("stbl", append(append(append(stsd, stsz...), stsc...), stco...))
		minf := makeTestBox("minf", stbl)
		mdia := makeTestBox("mdia", append(hdlr, minf...))
		return makeTestBox("moov", makeTestBox("trak", mdia))
	}

	probeMoov := buildMoov(0)
	freeBox := makeTestBox("free", make([]byte, 64))
	mdatDataOff := uint32(len(ftyp) + len(probeMoov) + len(freeBox) + 8)
	moov := buildMoov(mdatDataOff)
	mdat := makeTestBox("mdat", mdatPayload)
	out := append([]byte(nil), ftyp...)
	out = append(out, moov...)
	out = append(out, freeBox...)
	out = append(out, mdat...)
	return out
}

func TestDecryptMP4PatchesM4PFtypZeroesSinfAndStreamsBitIdentically(t *testing.T) {
	t.Parallel()
	ka := bytes.Repeat([]byte{0x11}, 16)
	iva := bytes.Repeat([]byte{0x22}, 16)
	kv := bytes.Repeat([]byte{0x33}, 16)
	ivv := bytes.Repeat([]byte{0x44}, 16)
	secretSinf := []byte("frmamp4aschiUSER_EMAIL_SECRET_DATA")
	aud0 := bytes.Repeat([]byte{0xAB}, 48)
	aud1 := bytes.Repeat([]byte{0xCD}, 37) // non-16-byte multiple tail

	headMP4 := buildHeadMoovClassicAudioMP4(t, "M4P ", secretSinf, [][]byte{aud0, aud1}, ka, iva)
	keys := map[string]TrackKey{"audio": {Key: ka, IV: iva}}

	want, stats, err := DecryptMP4(headMP4, keys, true)
	if err != nil {
		t.Fatalf("DecryptMP4: %v", err)
	}
	if !stats.HeadFaststart || stats.BoxesPatched["ftyp"] != 2 || stats.BoxesPatched["mp4a"] != 1 || stats.BoxesPatched["free"] != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if bytes.Contains(want, []byte("M4P ")) {
		t.Fatal("M4P brand still present in decrypted ftyp")
	}
	if bytes.Contains(want, []byte("USER_EMAIL_SECRET_DATA")) {
		t.Fatal("sinf payload was not zeroed when patched to free")
	}

	// Head-moov DecryptMP4Stream must flush before mdat and match DecryptMP4 bit-for-bit.
	var flushedAt int
	var streamOut bytes.Buffer
	stStats, err := DecryptMP4Stream(context.Background(), struct{ io.Reader }{bytes.NewReader(headMP4)}, &streamOut, keys, DecryptStreamOptions{
		OnFlush: func() { flushedAt = streamOut.Len() },
	})
	if err != nil {
		t.Fatalf("DecryptMP4Stream head-moov: %v", err)
	}
	if flushedAt <= 0 || flushedAt >= len(want) {
		t.Fatalf("expected OnFlush after ftyp+moov before mdat, got flushedAt=%d total=%d", flushedAt, len(want))
	}
	if !stStats.HeadFaststart || !bytes.Equal(streamOut.Bytes(), want) {
		t.Fatalf("DecryptMP4Stream head-moov mismatch: stats=%+v", stStats)
	}

	// Tail-moov multi-track container: both seekable and non-seekable DecryptMP4Stream must match DecryptMP4 bit-for-bit.
	vid0 := bytes.Repeat([]byte{0x77}, 1200)
	tailMP4 := buildClassicMP4Test(t, [][]byte{vid0}, kv, ivv, [][]byte{aud0, aud1}, ka, iva, nil, nil, nil, false, "", nil)
	bothKeys := map[string]TrackKey{"video": {Key: kv, IV: ivv}, "audio": {Key: ka, IV: iva}}
	wantTail, _, err := DecryptMP4(tailMP4, bothKeys, true)
	if err != nil {
		t.Fatalf("DecryptMP4 tail: %v", err)
	}

	var seekOut bytes.Buffer
	if _, err := DecryptMP4Stream(context.Background(), bytes.NewReader(tailMP4), &seekOut, bothKeys, DecryptStreamOptions{}); err != nil {
		t.Fatalf("DecryptMP4Stream tail seekable: %v", err)
	}
	if !bytes.Equal(seekOut.Bytes(), wantTail) {
		t.Fatal("DecryptMP4Stream tail seekable mismatch")
	}

	var nonSeekOut bytes.Buffer
	if _, err := DecryptMP4Stream(context.Background(), struct{ io.Reader }{bytes.NewReader(tailMP4)}, &nonSeekOut, bothKeys, DecryptStreamOptions{}); err != nil {
		t.Fatalf("DecryptMP4Stream tail non-seekable: %v", err)
	}
	if !bytes.Equal(nonSeekOut.Bytes(), wantTail) {
		t.Fatal("DecryptMP4Stream tail non-seekable mismatch")
	}
}

func TestPatchClassicCodecBoxesPreservesFrmaHEVC(t *testing.T) {
	t.Parallel()
	hdlrP := make([]byte, 16)
	copy(hdlrP[8:12], "vide")
	hdlr := makeTestBox("hdlr", hdlrP)
	frma := makeTestBox("frma", []byte("hvc1"))
	sinf := makeTestBox("sinf", frma)
	entryBody := append(make([]byte, 78), sinf...)
	entry := makeTestBox("drmi", entryBody)
	stsdP := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdP[4:8], 1)
	stsd := makeTestBox("stsd", append(stsdP, entry...))
	stbl := makeTestBox("stbl", stsd)
	minf := makeTestBox("minf", stbl)
	mdia := makeTestBox("mdia", append(hdlr, minf...))
	trak := makeTestBox("trak", mdia)
	moov := makeTestBox("moov", trak)

	counts := patchClassicCodecBoxes(moov, nil, nil)
	if counts["hvc1"] != 1 || counts["avc1"] != 0 || counts["free"] != 1 {
		t.Fatalf("patchClassicCodecBoxes counts = %+v, want hvc1=1 avc1=0 free=1", counts)
	}
	if !bytes.Contains(moov, []byte("hvc1")) {
		t.Fatalf("expected patched moov to contain hvc1 sample entry")
	}
	if bytes.Contains(moov, []byte("drmi")) || bytes.Contains(moov, []byte("sinf")) {
		t.Fatalf("expected drmi and sinf to be rewritten")
	}
}

func buildStz2ClassicAudioMP4(t *testing.T, fieldSize uint8, audSamples [][]byte, ak, aiv []byte) []byte {
	t.Helper()
	encryptAudio := func(s []byte) []byte {
		out := bytes.Clone(s)
		nblk := (len(out) / 16) * 16
		if nblk > 0 {
			blk, _ := aes.NewCipher(ak)
			cipher.NewCBCEncrypter(blk, aiv).CryptBlocks(out[:nblk], out[:nblk])
		}
		return out
	}
	ftypPayload := append([]byte("M4P "), 0, 0, 0, 0)
	ftypPayload = append(ftypPayload, []byte("M4P mp42isom")...)
	ftyp := makeTestBox("ftyp", ftypPayload)

	var mdatPayload []byte
	var encSamples [][]byte
	for _, s := range audSamples {
		enc := encryptAudio(s)
		encSamples = append(encSamples, enc)
		mdatPayload = append(mdatPayload, enc...)
	}

	buildMoov := func(baseOffset uint32) []byte {
		hdlrP := make([]byte, 16)
		copy(hdlrP[8:12], "soun")
		hdlr := makeTestBox("hdlr", hdlrP)
		sinf := makeTestBox("sinf", makeTestBox("frma", []byte("mp4a")))
		entryBody := append(make([]byte, 28), sinf...)
		entry := makeTestBox("drms", entryBody)
		stsdP := make([]byte, 8)
		binary.BigEndian.PutUint32(stsdP[4:8], 1)
		stsd := makeTestBox("stsd", append(stsdP, entry...))

		stz2P := make([]byte, 12)
		stz2P[7] = fieldSize
		binary.BigEndian.PutUint32(stz2P[8:12], uint32(len(encSamples)))
		switch fieldSize {
		case 16:
			for _, s := range encSamples {
				var b [2]byte
				binary.BigEndian.PutUint16(b[:], uint16(len(s)))
				stz2P = append(stz2P, b[:]...)
			}
		case 8:
			for _, s := range encSamples {
				stz2P = append(stz2P, byte(len(s)))
			}
		case 4:
			for i := 0; i < len(encSamples); i += 2 {
				hi := byte(len(encSamples[i])) & 0x0f
				var lo byte
				if i+1 < len(encSamples) {
					lo = byte(len(encSamples[i+1])) & 0x0f
				}
				stz2P = append(stz2P, (hi<<4)|lo)
			}
		default:
			t.Fatalf("unsupported test fieldSize %d", fieldSize)
		}
		stz2 := makeTestBox("stz2", stz2P)

		stscP := make([]byte, 20)
		binary.BigEndian.PutUint32(stscP[4:8], 1)
		binary.BigEndian.PutUint32(stscP[8:12], 1)
		binary.BigEndian.PutUint32(stscP[12:16], uint32(len(encSamples)))
		binary.BigEndian.PutUint32(stscP[16:20], 1)
		stsc := makeTestBox("stsc", stscP)

		stcoP := make([]byte, 12)
		binary.BigEndian.PutUint32(stcoP[4:8], 1)
		binary.BigEndian.PutUint32(stcoP[8:12], baseOffset)
		stco := makeTestBox("stco", stcoP)

		stbl := makeTestBox("stbl", append(append(append(stsd, stz2...), stsc...), stco...))
		mdia := makeTestBox("mdia", append(hdlr, makeTestBox("minf", stbl)...))
		return makeTestBox("moov", makeTestBox("trak", mdia))
	}

	probeMoov := buildMoov(0)
	mdatDataOff := uint32(len(ftyp) + len(probeMoov) + 8)
	moov := buildMoov(mdatDataOff)
	mdat := makeTestBox("mdat", mdatPayload)
	out := append([]byte(nil), ftyp...)
	out = append(out, moov...)
	out = append(out, mdat...)
	return out
}

func TestDecryptClassicMP4Stz2FieldSizesAndErrors(t *testing.T) {
	t.Parallel()
	ka := bytes.Repeat([]byte{0x12}, 16)
	iva := bytes.Repeat([]byte{0x34}, 16)
	keys := map[string]TrackKey{"audio": {Key: ka, IV: iva}}

	cases := []struct {
		name      string
		fieldSize uint8
		samples   [][]byte
	}{
		{
			name:      "16bit_lwhq",
			fieldSize: 16,
			samples:   [][]byte{bytes.Repeat([]byte("LWHQ_FRAME_0____"), 20), append(bytes.Repeat([]byte("LWHQ_FRAME_1____"), 18), "END"...)},
		},
		{
			name:      "8bit_lw",
			fieldSize: 8,
			samples:   [][]byte{bytes.Repeat([]byte("LW_SAMPLE_0_____"), 4), []byte("SHORT7B"), bytes.Repeat([]byte("LW_SAMPLE_2_____"), 2)},
		},
		{
			name:      "4bit_odd_count",
			fieldSize: 4,
			samples:   [][]byte{[]byte("123456789012345"), []byte("ABCDEF"), []byte("123456789")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc := buildStz2ClassicAudioMP4(t, tc.fieldSize, tc.samples, ka, iva)
			if bytes.Contains(enc, []byte("stsz")) || !bytes.Contains(enc, []byte("stz2")) {
				t.Fatalf("expected synthetic container to use stz2 only")
			}

			dec, stats, err := DecryptMP4(enc, keys, true)
			if err != nil {
				t.Fatalf("DecryptMP4(stz2/%d): %v", tc.fieldSize, err)
			}
			if stats.BoxesPatched["mp4a"] != 1 || stats.BoxesPatched["free"] != 1 {
				t.Fatalf("unexpected patch stats: %+v", stats)
			}
			spans, err := listTrackSamples(dec, "soun")
			if err != nil {
				t.Fatalf("listTrackSamples: %v", err)
			}
			if len(spans) != len(tc.samples) {
				t.Fatalf("sample count = %d, want %d", len(spans), len(tc.samples))
			}
			for i, sp := range spans {
				got := dec[sp.Offset : sp.Offset+sp.Size]
				if !bytes.Equal(got, tc.samples[i]) {
					t.Fatalf("sample[%d] mismatch: got %q, want %q", i, got, tc.samples[i])
				}
			}

			// DecryptMP4Stream and OpenRandomAccess must produce bit-identical output.
			var streamOut bytes.Buffer
			if _, err := DecryptMP4Stream(context.Background(), struct{ io.Reader }{bytes.NewReader(enc)}, &streamOut, keys, DecryptStreamOptions{}); err != nil {
				t.Fatalf("DecryptMP4Stream(stz2/%d): %v", tc.fieldSize, err)
			}
			if !bytes.Equal(streamOut.Bytes(), dec) {
				t.Fatalf("DecryptMP4Stream(stz2/%d) mismatch vs DecryptMP4", tc.fieldSize)
			}
			ra, err := OpenRandomAccess(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, RandomAccessOptions{})
			if err != nil {
				t.Fatalf("OpenRandomAccess(stz2/%d): %v", tc.fieldSize, err)
			}
			raBuf := make([]byte, len(dec))
			if _, err := io.ReadFull(io.NewSectionReader(ra, 0, int64(len(dec))), raBuf); err != nil {
				t.Fatalf("RandomAccessReader ReadFull: %v", err)
			}
			if !bytes.Equal(raBuf, dec) {
				t.Fatalf("RandomAccessReader(stz2/%d) mismatch vs DecryptMP4", tc.fieldSize)
			}
		})
	}

	// Error cases: unsupported field_size and truncated / crafted OOM sample_count.
	base := buildStz2ClassicAudioMP4(t, 16, [][]byte{bytes.Repeat([]byte{0xAA}, 32)}, ka, iva)
	idx := bytes.Index(base, []byte("stz2"))
	if idx < 0 {
		t.Fatal("missing stz2 in base test fixture")
	}

	badField := bytes.Clone(base)
	badField[idx+4+7] = 12
	if _, _, err := DecryptMP4(badField, keys, true); err == nil {
		t.Fatal("expected error for unsupported stz2 field_size=12")
	}

	trunc := bytes.Clone(base)
	binary.BigEndian.PutUint32(trunc[idx+4+8:idx+4+12], 0xFFFFFFFF)
	if _, _, err := DecryptMP4(trunc, keys, true); err == nil {
		t.Fatal("expected error for truncated/crafted stz2 sample_count=0xFFFFFFFF")
	}

	// Over-mapped stsc (stz2.sample_count=1 while stsc maps 2) and declared-0 with mapped samples must fail.
	twoSamples := buildStz2ClassicAudioMP4(t, 16, [][]byte{bytes.Repeat([]byte{0xAA}, 32), bytes.Repeat([]byte{0xBB}, 32)}, ka, iva)
	twoIdx := bytes.Index(twoSamples, []byte("stz2"))
	if twoIdx < 0 {
		t.Fatal("missing stz2 in two-sample fixture")
	}
	overMapped := bytes.Clone(twoSamples)
	binary.BigEndian.PutUint32(overMapped[twoIdx+4+8:twoIdx+4+12], 1)
	if _, _, err := DecryptMP4(overMapped, keys, true); err == nil {
		t.Fatal("expected error when stz2.sample_count=1 < stsc mapped=2")
	}
	zeroMapped := bytes.Clone(twoSamples)
	binary.BigEndian.PutUint32(zeroMapped[twoIdx+4+8:twoIdx+4+12], 0)
	if _, _, err := DecryptMP4(zeroMapped, keys, true); err == nil {
		t.Fatal("expected error when stz2.sample_count=0 while stsc maps 2 samples")
	}
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestDecryptMP4ErrDecryptSentinelAndWriterErrors(t *testing.T) {
	t.Parallel()

	ka := bytes.Repeat([]byte{0x11}, 16)
	iva := bytes.Repeat([]byte{0x22}, 16)
	kv := bytes.Repeat([]byte{0x33}, 16)
	ivv := bytes.Repeat([]byte{0x44}, 16)
	aud := bytes.Repeat([]byte{0xAB}, 48)
	vid := bytes.Repeat([]byte{0x77}, 1200)

	headMP4 := buildHeadMoovClassicAudioMP4(t, "M4P ", []byte("frmamp4a"), [][]byte{aud}, ka, iva)
	tailMP4 := buildClassicMP4Test(t, [][]byte{vid}, kv, ivv, [][]byte{aud}, ka, iva, nil, nil, nil, false, "", nil)
	audioKeys := map[string]TrackKey{"audio": {Key: ka, IV: iva}}
	bothKeys := map[string]TrackKey{"video": {Key: kv, IV: ivv}, "audio": {Key: ka, IV: iva}}

	// 1) Container/key/truncation errors wrap ErrDecrypt in both DecryptMP4 and DecryptMP4Stream.
	if _, _, err := DecryptMP4([]byte("not an mp4"), audioKeys, true); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("DecryptMP4 corrupt err = %v, want ErrDecrypt", err)
	}
	if _, _, err := DecryptMP4(headMP4, map[string]TrackKey{"audio": {Key: []byte("short"), IV: iva}}, true); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("DecryptMP4 bad key err = %v, want ErrDecrypt", err)
	}
	if _, err := DecryptMP4Stream(t.Context(), bytes.NewReader([]byte("not an mp4")), io.Discard, audioKeys, DecryptStreamOptions{}); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("DecryptMP4Stream corrupt err = %v, want ErrDecrypt", err)
	}
	// Truncated head-moov stream (missing sample bytes) wraps both ErrDecrypt and io.ErrUnexpectedEOF.
	if _, err := DecryptMP4Stream(t.Context(), struct{ io.Reader }{bytes.NewReader(headMP4[:len(headMP4)-10])}, io.Discard, audioKeys, DecryptStreamOptions{}); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("DecryptMP4Stream truncated head-moov err = %v, want ErrDecrypt", err)
	}
	// Tail-moov container missing moov wraps ErrDecrypt on both seekable and buffered paths.
	ftypOnly := makeTestBox("ftyp", []byte("M4V \x00\x00\x00\x00M4V "))
	mdatOnly := append(ftypOnly, makeTestBox("mdat", bytes.Repeat([]byte{1}, 64))...)
	if _, err := DecryptMP4Stream(t.Context(), bytes.NewReader(mdatOnly), io.Discard, bothKeys, DecryptStreamOptions{}); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("DecryptMP4Stream seekable no-moov err = %v, want ErrDecrypt", err)
	}
	if _, err := DecryptMP4Stream(t.Context(), struct{ io.Reader }{bytes.NewReader(mdatOnly)}, io.Discard, bothKeys, DecryptStreamOptions{}); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("DecryptMP4Stream buffered no-moov err = %v, want ErrDecrypt", err)
	}

	// 2) Output io.Writer failures MUST NEVER wrap ErrDecrypt (even if the error text mentions "classic:").
	errDiskFull := errors.New("write /mnt/classic:/track.m4a: no space left on device")
	for _, tc := range []struct {
		name string
		r    io.Reader
		keys map[string]TrackKey
	}{
		{"head-moov", struct{ io.Reader }{bytes.NewReader(headMP4)}, audioKeys},
		{"tail-seekable", bytes.NewReader(tailMP4), bothKeys},
		{"tail-buffered", struct{ io.Reader }{bytes.NewReader(tailMP4)}, bothKeys},
	} {
		_, err := DecryptMP4Stream(t.Context(), tc.r, failingWriter{err: errDiskFull}, tc.keys, DecryptStreamOptions{})
		if !errors.Is(err, errDiskFull) {
			t.Fatalf("%s writer error = %v, want errDiskFull", tc.name, err)
		}
		if errors.Is(err, ErrDecrypt) {
			t.Fatalf("%s output write error MUST NOT wrap ErrDecrypt: %v", tc.name, err)
		}
	}

	// 3) Context cancellation MUST NOT wrap ErrDecrypt.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := DecryptMP4Stream(canceledCtx, bytes.NewReader(headMP4), io.Discard, audioKeys, DecryptStreamOptions{}); !errors.Is(err, context.Canceled) || errors.Is(err, ErrDecrypt) {
		t.Fatalf("canceled err = %v, want context.Canceled without ErrDecrypt", err)
	}
}
