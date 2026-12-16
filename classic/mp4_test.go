package classic

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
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
