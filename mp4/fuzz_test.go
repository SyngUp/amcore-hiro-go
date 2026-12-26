package mp4

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func buildFuzzEscapePacket(sampleBits, channels int, left, right []int32, tail4 []byte) []byte {
	n := len(left)
	totalBits := 23 + n*channels*sampleBits + 3
	pkt := make([]byte, (totalBits+7)/8)
	elem := uint32(0)
	if channels == 2 {
		elem = 1
	}
	writeALACBits(pkt, 0, (elem<<20)|1, 23)
	mask := uint32((1 << uint(sampleBits)) - 1)
	pos := 23
	for i := 0; i < n; i++ {
		writeALACBits(pkt, pos, uint32(left[i])&mask, sampleBits)
		pos += sampleBits
		if channels == 2 {
			writeALACBits(pkt, pos, uint32(right[i])&mask, sampleBits)
			pos += sampleBits
		}
	}
	writeALACBits(pkt, pos, 0b111, 3)
	if len(tail4) > 0 && len(tail4) <= len(pkt) {
		copy(pkt[len(pkt)-len(tail4):], tail4)
	}
	return pkt
}

func buildFuzzALACMP4(params ALACParams, packets [][]byte, tags *TrackTags) []byte {
	ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))

	// Build alac cookie FullBox (4B flags + 24B ALACSpecificConfig).
	cookie := make([]byte, 28)
	binary.BigEndian.PutUint32(cookie[4:8], params.MaxSamplesPerFrame)
	cookie[9] = params.SampleSize
	cookie[10] = params.RiceHistoryMult
	cookie[11] = params.RiceInitialHistory
	cookie[12] = params.RiceLimit
	cookie[13] = params.Channels
	binary.BigEndian.PutUint32(cookie[24:28], params.SampleRate)
	alacCfg := makeRawMP4Box("alac", cookie)

	// AudioSampleEntry (28 bytes fixed header + alac config box).
	entryPayload := make([]byte, 28)
	binary.BigEndian.PutUint16(entryPayload[6:8], 1)
	binary.BigEndian.PutUint16(entryPayload[16:18], uint16(params.Channels))
	binary.BigEndian.PutUint16(entryPayload[18:20], uint16(params.SampleSize))
	binary.BigEndian.PutUint16(entryPayload[24:26], uint16(min(params.SampleRate, 65535)))
	entryPayload = append(entryPayload, alacCfg...)
	entryBox := makeRawMP4Box("alac", entryPayload)

	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, entryBox...)
	stsd := makeRawMP4Box("stsd", stsdPayload)

	sttsPayload := make([]byte, 16)
	binary.BigEndian.PutUint32(sttsPayload[4:8], 1)
	binary.BigEndian.PutUint32(sttsPayload[8:12], uint32(len(packets)))
	binary.BigEndian.PutUint32(sttsPayload[12:16], params.MaxSamplesPerFrame)
	stts := makeRawMP4Box("stts", sttsPayload)

	stscPayload := make([]byte, 20)
	binary.BigEndian.PutUint32(stscPayload[4:8], 1)
	binary.BigEndian.PutUint32(stscPayload[8:12], 1)
	binary.BigEndian.PutUint32(stscPayload[12:16], uint32(len(packets)))
	binary.BigEndian.PutUint32(stscPayload[16:20], 1)
	stsc := makeRawMP4Box("stsc", stscPayload)

	stszPayload := make([]byte, 12+4*len(packets))
	binary.BigEndian.PutUint32(stszPayload[8:12], uint32(len(packets)))
	for i, p := range packets {
		binary.BigEndian.PutUint32(stszPayload[12+i*4:16+i*4], uint32(len(p)))
	}
	stsz := makeRawMP4Box("stsz", stszPayload)

	var mdatBody []byte
	for _, p := range packets {
		mdatBody = append(mdatBody, p...)
	}
	mdat := makeRawMP4Box("mdat", mdatBody)

	buildMoov := func(chunkOff uint32) []byte {
		stcoPayload := make([]byte, 12)
		binary.BigEndian.PutUint32(stcoPayload[4:8], 1)
		binary.BigEndian.PutUint32(stcoPayload[8:12], chunkOff)
		stco := makeRawMP4Box("stco", stcoPayload)

		stbl := makeRawMP4Box("stbl", bytes.Join([][]byte{stsd, stts, stsc, stsz, stco}, nil))
		minf := makeRawMP4Box("minf", stbl)
		hdlrPayload := make([]byte, 25)
		copy(hdlrPayload[8:12], "soun")
		hdlr := makeRawMP4Box("hdlr", hdlrPayload)
		mdhdPayload := make([]byte, 24)
		binary.BigEndian.PutUint32(mdhdPayload[12:16], params.SampleRate)
		binary.BigEndian.PutUint32(mdhdPayload[16:20], uint32(len(packets))*params.MaxSamplesPerFrame)
		mdhd := makeRawMP4Box("mdhd", mdhdPayload)
		mdia := makeRawMP4Box("mdia", bytes.Join([][]byte{mdhd, hdlr, minf}, nil))
		tkhdPayload := make([]byte, 84)
		binary.BigEndian.PutUint32(tkhdPayload[12:16], 1)
		tkhd := makeRawMP4Box("tkhd", tkhdPayload)
		trak := makeRawMP4Box("trak", bytes.Join([][]byte{tkhd, mdia}, nil))

		mvhdPayload := make([]byte, 100)
		binary.BigEndian.PutUint32(mvhdPayload[4:8], uint32(macEpochUnixOffset+1700000000))
		binary.BigEndian.PutUint32(mvhdPayload[12:16], params.SampleRate)
		binary.BigEndian.PutUint32(mvhdPayload[16:20], uint32(len(packets))*params.MaxSamplesPerFrame)
		mvhd := makeRawMP4Box("mvhd", mvhdPayload)

		children := [][]byte{mvhd, trak}
		if tags != nil {
			children = append(children, BuildUdtaMetaBox(*tags))
		}
		return makeRawMP4Box("moov", bytes.Join(children, nil))
	}

	probe := buildMoov(0)
	moov := buildMoov(uint32(len(ftyp) + len(probe) + 8))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

func buildFuzzEncryptedFMP4(scheme string, key, iv, plainSample []byte) []byte {
	init := mp4ff.NewMP4Init()
	init.AddChild(mp4ff.NewFtyp("isom", 0x200, []string{"isom"}))
	moov := mp4ff.NewMoovBox()
	mvhd := mp4ff.CreateMvhd()
	mvhd.Timescale = 44100
	moov.AddChild(mvhd)
	trak := mp4ff.CreateEmptyTrak(1, 44100, "soun", "und")
	ivSize := byte(0)
	var constIV []byte
	if scheme == "cenc" {
		ivSize = 8
	} else {
		constIV = iv
	}
	entry := makeEncryptedAudioEntry("mp4a", scheme, make([]byte, 16), ivSize, constIV, 0, 0)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)
	moov.AddChild(trak)
	mvex := mp4ff.NewMvexBox()
	mvex.AddChild(mp4ff.CreateTrex(1))
	moov.AddChild(mvex)
	init.AddChild(moov)

	encSample := bytes.Clone(plainSample)
	block, _ := aes.NewCipher(key)
	if scheme == "cenc" {
		var fullIV [16]byte
		copy(fullIV[:], iv[:8])
		cipher.NewCTR(block, fullIV[:]).XORKeyStream(encSample, encSample)
	} else {
		aligned := (len(encSample) / 16) * 16
		if aligned > 0 {
			cipher.NewCBCEncrypter(block, iv).CryptBlocks(encSample[:aligned], encSample[:aligned])
		}
	}

	frag := mp4ff.NewFragment()
	moof := &mp4ff.MoofBox{}
	moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})
	traf := &mp4ff.TrafBox{}
	traf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
	traf.AddChild(mp4ff.CreateTfdt(0))
	if scheme == "cenc" {
		senc := mp4ff.CreateSencBox()
		senc.SetPerSampleIVSize(8)
		senc.AddSample(mp4ff.SencSample{IV: iv[:8]})
		traf.AddChild(senc)
	}
	trun := mp4ff.CreateTrun(1)
	trun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
	trun.Samples = []mp4ff.Sample{{Dur: 1024, Size: uint32(len(encSample))}}
	traf.AddChild(trun)
	moof.AddChild(traf)
	frag.AddChild(moof)
	mdat := &mp4ff.MdatBox{Data: encSample}
	frag.AddChild(mdat)
	trun.DataOffset = int32(moof.Size() + 8)

	var buf bytes.Buffer
	_ = init.Encode(&buf)
	_ = frag.Encode(&buf)
	return buf.Bytes()
}

func FuzzALACPacket(f *testing.F) {
	// Seed with all real Apple/FFmpeg ALAC packets in testdata.
	if files, err := filepath.Glob(filepath.Join("testdata", "*.alac")); err == nil {
		for _, file := range files {
			if data, err := os.ReadFile(file); err == nil {
				f.Add(data, uint8(16), uint8(2), uint8(40), uint8(10), uint8(14), uint16(4096))
			}
		}
	}
	l16, r16 := makeSmoothWave(128, 16, 0)
	f.Add(buildFuzzEscapePacket(16, 2, l16, r16, nil), uint8(16), uint8(2), uint8(40), uint8(10), uint8(14), uint16(128))
	f.Add(buildFuzzEscapePacket(16, 2, l16, r16, []byte{0x10, 0x40, 0x01, 0x00}), uint8(16), uint8(2), uint8(40), uint8(10), uint8(14), uint16(128))
	f.Add(buildFuzzEscapePacket(16, 2, l16, r16, []byte{0x10, 0x40, 0x01, 0xFF}), uint8(16), uint8(2), uint8(40), uint8(10), uint8(14), uint16(128))
	l24, r24 := makeSmoothWave(128, 24, 0)
	f.Add(buildFuzzEscapePacket(24, 2, l24, r24, []byte{0x10, 0x40, 0x01, 0x00}), uint8(24), uint8(2), uint8(40), uint8(10), uint8(14), uint16(128))
	f.Add(buildFuzzEscapePacket(16, 1, l16, nil, []byte{0x10, 0x40, 0x01, 0x00}), uint8(16), uint8(1), uint8(40), uint8(10), uint8(14), uint16(128))
	f.Add([]byte(nil), uint8(16), uint8(2), uint8(40), uint8(10), uint8(14), uint16(4096))

	f.Fuzz(func(t *testing.T, pkt []byte, sampleSize, channels, riceMult, riceInit, riceLimit uint8, maxSamples uint16) {
		_, _ = ParseALACMagicCookie(pkt)
		if len(pkt) > 64<<10 {
			return
		}
		// Map fuzzed parameters into mostly valid ALACParams while still reaching invalid parameter rejection.
		params := ALACParams{
			MaxSamplesPerFrame: uint32(maxSamples%4096) + 1,
			SampleSize:         sampleSize,
			RiceHistoryMult:    riceMult,
			RiceInitialHistory: riceInit,
			RiceLimit:          riceLimit,
			Channels:           channels,
			SampleRate:         44100,
		}
		if sampleSize%3 != 0 {
			choices := []uint8{8, 16, 20, 24, 32}
			params.SampleSize = choices[int(sampleSize)%len(choices)]
		}
		if channels%4 != 0 {
			params.Channels = (channels % 8) + 1
		}
		if riceLimit > 32 && riceLimit%2 == 0 {
			params.RiceLimit = riceLimit % 33
		}

		// Differential invariant: fast assembly/hot-path scanner MUST match slow reference scanner.
		fastEnd, fastEsc := findALACBodyEnd(pkt, &params)
		slowEnd, slowEsc := findALACBodyEndSlow(pkt, &params)
		if fastEnd != slowEnd || fastEsc != slowEsc {
			t.Fatalf("ALAC scanner fast/slow mismatch: fast=(%d,%v) slow=(%d,%v) params=%+v",
				fastEnd, fastEsc, slowEnd, slowEsc, params)
		}

		st := InspectALACPacket(pkt, params)
		if st.Valid() != (fastEnd >= 0) {
			t.Fatalf("InspectALACPacket.Valid()=%v != (fastEnd=%d >= 0)", st.Valid(), fastEnd)
		}

		// DecodeALACPacket must never panic and must respect channel/sample bounds.
		if chs, n, err := DecodeALACPacket(pkt, params); err == nil {
			if len(chs) != int(params.Channels) {
				t.Fatalf("DecodeALACPacket returned %d channels, want %d", len(chs), params.Channels)
			}
			if n < 1 || n > int(params.MaxSamplesPerFrame) {
				t.Fatalf("DecodeALACPacket sampleCount=%d out of [1, %d]", n, params.MaxSamplesPerFrame)
			}
			for c, ch := range chs {
				if len(ch) != n {
					t.Fatalf("DecodeALACPacket channel %d len=%d != %d", c, len(ch), n)
				}
			}
		}

		// PatchALACPacketTerminator invariant: never panics, and on valid repairable packets sets TYPE_END.
		if st.NeedsRepair() {
			cp := bytes.Clone(pkt)
			if PatchALACPacketTerminator(cp, st.BodyEndBit) {
				if !HasALACEndTag(cp, st.BodyEndBit) {
					t.Fatalf("PatchALACPacketTerminator succeeded but HasALACEndTag is false")
				}
				if !alacPaddingZero(cp, st.BodyEndBit+3) {
					t.Fatalf("PatchALACPacketTerminator succeeded but trailing padding non-zero")
				}
			}
		}

		// ConcealALACEscapePacket invariant: preserves surviving prefix bytes before CBCS 16-byte boundary
		// and always leaves a clean terminator when returning true.
		if st.DamagedEscape() && st.NeedsRepair() {
			cp := bytes.Clone(pkt)
			clearStart := (len(cp) / 16) * 16
			origPrefix := bytes.Clone(cp[:clearStart])
			if ConcealALACEscapePacket(cp, nil, params) {
				if !bytes.Equal(cp[:clearStart], origPrefix) {
					t.Fatalf("ConcealALACEscapePacket modified intact bytes before 16-byte CBCS boundary %d", clearStart)
				}
				after := InspectALACPacket(cp, params)
				if !after.Valid() || !after.CleanTerminator() {
					t.Fatalf("ConcealALACEscapePacket left unclean terminator: %+v", after)
				}
			}
		}
	})
}

func FuzzMP4ContainerInspectAndRepair(f *testing.F) {
	// Seed 1: valid 16-bit stereo ALAC MP4 with damaged escape frame + AlacBroken tag.
	p16 := ALACParams{
		MaxSamplesPerFrame: 128,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(128, 16, 0)
	l1, r1 := makeSmoothWave(128, 16, 128)
	l2, r2 := makeSmoothWave(128, 16, 256)
	pkts := [][]byte{
		buildFuzzEscapePacket(16, 2, l0, r0, nil),
		buildFuzzEscapePacket(16, 2, l1, r1, []byte{0x10, 0x40, 0x01, 0x00}),
		buildFuzzEscapePacket(16, 2, l2, r2, nil),
	}
	tags := &TrackTags{
		Title:  "Fuzz Song",
		Artist: "Fuzz Artist",
		Custom: map[string]string{
			"AlacBroken": "result=damaged; noEnd=1; bad=#1@0.006:noEnd",
		},
	}
	f.Add(buildFuzzALACMP4(p16, pkts, tags))

	// Seed 2: video MP4.
	f.Add(makeTestVideoMP4("encv", "hvc1", 1920, 1080))

	// Seed 3: loudness box + package info moov.
	f.Add(makeLoudnessSetV1(0, 0, 0, 640, 620, 167))

	// Seed 4: adversarial huge stsz sampleCount / stco chunkCount in tiny file (OOM test!).
	badStsz := make([]byte, 12)
	binary.BigEndian.PutUint32(badStsz[8:12], 0x7fffffff)
	badStco := make([]byte, 8)
	binary.BigEndian.PutUint32(badStco[4:8], 0x7fffffff)
	badStsc := make([]byte, 8)
	badEntry := makeRawMP4Box("alac", make([]byte, 28))
	badStsdP := append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, badEntry...)
	badStbl := makeRawMP4Box("stbl", bytes.Join([][]byte{
		makeRawMP4Box("stsd", badStsdP),
		makeRawMP4Box("stsz", badStsz),
		makeRawMP4Box("stsc", badStsc),
		makeRawMP4Box("stco", badStco),
	}, nil))
	badHdlrP := make([]byte, 25)
	copy(badHdlrP[8:12], "soun")
	badMoov := makeRawMP4Box("moov", makeRawMP4Box("trak", makeRawMP4Box("mdia", bytes.Join([][]byte{
		makeRawMP4Box("hdlr", badHdlrP),
		makeRawMP4Box("minf", badStbl),
	}, nil))))
	f.Add(bytes.Join([][]byte{makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00")), badMoov, makeRawMP4Box("mdat", []byte{0})}, nil))

	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512<<10 {
			return
		}
		ctx := context.Background()
		r := bytes.NewReader(data)
		size := int64(len(data))

		_, _ = InspectMP4Layout(r, size)
		_ = VerifyMP4Layout(ctx, r, size)
		_, _ = ProbeAudioInfo(r, size)
		if vi, err := ProbeVideoInfo(r, size); err == nil {
			if math.IsNaN(vi.FrameRate) || math.IsInf(vi.FrameRate, 0) || vi.FrameRate < 0 {
				t.Fatalf("ProbeVideoInfo invalid FrameRate=%v", vi.FrameRate)
			}
			if vi.Duration < 0 || vi.Bitrate < 0 {
				t.Fatalf("ProbeVideoInfo negative Duration=%v Bitrate=%d", vi.Duration, vi.Bitrate)
			}
		}
		_, _ = ReadPackageInfo(r, size)
		_ = ExtractPackageInfo(data)
		_, _ = ReadLoudness(data)
		_, _ = ReadLoudnessAt(r, size)
		_, _ = ParseLoudnessBox(data)
		_, _ = ReadTags(r, size)
		_ = ScanNonALACPackets(ctx, r, size, "", AACAudioConfig{})

		if repaired, _, err := RepairALAC(data); err == nil {
			if len(repaired) != len(data) {
				t.Fatalf("RepairALAC changed size: %d -> %d", len(data), len(repaired))
			}
		}
		if repaired, _, err := RepairALACWithOptions(data, ALACRepairOptions{ConcealEscapeSamples: true}); err == nil {
			if len(repaired) != len(data) {
				t.Fatalf("RepairALACWithOptions changed size: %d -> %d", len(data), len(repaired))
			}
		}

		_, _, _ = parseAlacBrokenTag(string(data))

		// ALAC v2 exact repair challenge extraction + zero-trust gate verification invariants.
		ch, err := ExtractALACTrackChallenge(ctx, r, size, ALACDamageProbeOptions{
			AnchorLen:     32,
			ContextRadius: 64,
		})
		if err == nil && ch != nil && ch.HasDamage() {
			nonce := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
			channels := int(ch.Params.Channels)
			for i := range ch.Frames {
				fc := &ch.Frames[i]
				if fc.AnchorLen <= 0 || len(fc.AnchorPCM) != fc.AnchorLen*channels {
					t.Fatalf("frame %d invalid AnchorPCM len=%d want=%d", i, len(fc.AnchorPCM), fc.AnchorLen*channels)
				}
				if fc.CtxLeft < 0 || fc.CtxRight < 0 {
					t.Fatalf("frame %d negative context bounds (%d, %d)", i, fc.CtxLeft, fc.CtxRight)
				}
				if !slices.Contains(fc.CtxExcludedRel, 0) {
					t.Fatalf("frame %d CtxExcludedRel missing 0: %v", i, fc.CtxExcludedRel)
				}
				proof, perr := fc.ComputeProofSHA256(nonce)
				if perr != nil || len(proof) != 64 {
					t.Fatalf("ComputeProofSHA256 failed: len=%d err=%v", len(proof), perr)
				}
				// Gate 2: wrong proof MUST fail with ErrALACProofMismatch.
				badProof := ALACSamplePatch{
					Pkt0:         fc.Pkt0,
					TargetSample: fc.TargetSample,
					L:            fc.OrigL,
					R:            fc.OrigR,
					ProofSHA256:  "0000000000000000000000000000000000000000000000000000000000000000",
				}
				if badProof.ProofSHA256 != proof {
					if verr := ch.VerifyPatch(nonce, badProof); !errors.Is(verr, ErrALACProofMismatch) {
						t.Fatalf("wrong proof returned %v, want ErrALACProofMismatch", verr)
					}
				}
				// Gate 1: out-of-range sample MUST fail with ErrALACPatchInvalid.
				outOfRange := ALACSamplePatch{
					Pkt0:        fc.Pkt0,
					L:           math.MaxInt32,
					R:           fc.OrigR,
					ProofSHA256: proof,
				}
				if verr := ch.VerifyPatch(nonce, outOfRange); !errors.Is(verr, ErrALACPatchInvalid) {
					t.Fatalf("out-of-range L returned %v, want ErrALACPatchInvalid", verr)
				}
			}
		}
	})
}

func FuzzFMP4DecryptAndFlatten(f *testing.F) {
	key := []byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	iv := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 0x01}

	aacPkt := makeValidAACPacket(32, 0x5a)
	ac3Pkt := makeValidAC3Frame(0, 0, 0x11)
	eac3Pkt := makeValidEAC3Frame(32, 0x22)

	f.Add(buildFuzzEncryptedFMP4("cbcs", key, iv, aacPkt), uint8(0))
	f.Add(buildFuzzEncryptedFMP4("cenc", key, iv, aacPkt), uint8(1))
	f.Add(aacPkt, uint8(2))
	f.Add(ac3Pkt, uint8(3))
	f.Add(eac3Pkt, uint8(4))
	f.Add([]byte(nil), uint8(0))

	// Hostile fMP4 with tiny init + moof + giant mdat size header (must reject without OOM!).
	giant := buildFuzzEncryptedFMP4("cbcs", key, iv, aacPkt)
	if idx := bytes.LastIndex(giant, []byte("mdat")); idx >= 4 {
		bad := bytes.Clone(giant[:idx+4])
		binary.BigEndian.PutUint32(bad[idx-4:idx], 0x7fffffff)
		f.Add(bad, uint8(0))
	}

	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		if len(data) > 512<<10 {
			return
		}
		ctx := context.Background()

		// Bitstream verifiers on raw packet bytes.
		_ = VerifyDolbyPacket(data)
		_ = VerifyAACPacket(data, AACAudioConfig{IsAAC: true, ChannelConfig: mode % 8})

		// Init & timestamp rebasing & raw segment decryption.
		_, _, _ = PrepareInitBytes(data)
		_, _, _ = rebaseFragmentTimestamps(data, nil)

		cbcsDec, err := NewCBCSDecrypter(key, iv, mode&0x03, (mode>>2)&0x03)
		if err != nil {
			t.Fatalf("NewCBCSDecrypter: %v", err)
		}
		cencDec, err := NewCENCDecrypterWithDefaultIV(key, iv[:8])
		if err != nil {
			t.Fatalf("NewCENCDecrypterWithDefaultIV: %v", err)
		}
		var activeDec SampleDecrypter = cbcsDec
		if mode&1 != 0 {
			activeDec = cencDec
		}
		keyOf := func(int, bool) (SampleDecrypter, error) { return activeDec, nil }

		// Subsample decrypter bounds check on raw data.
		if len(data) >= 6 {
			sub := mp4ff.SubSamplePattern{
				BytesOfClearData:     binary.BigEndian.Uint16(data[0:2]),
				BytesOfProtectedData: binary.BigEndian.Uint32(data[2:6]),
			}
			cp := bytes.Clone(data)
			_ = activeDec.DecryptSample(cp, SampleEncryption{IV: iv[:8], SubSamples: []mp4ff.SubSamplePattern{sub}})
		}

		// Segment-level CBCS/CENC decrypt.
		_, _ = decryptSegment(data, InitEncryption{Scheme: "cbcs", DefaultConstantIV: iv}, cbcsDec)

		// Streaming fMP4 decrypt: Passthrough & Refragment modes.
		var out bytes.Buffer
		_ = DecryptStream(ctx, bytes.NewReader(data), &out, keyOf, StreamOptions{
			Mode:       OutputPassthrough,
			Workers:    1,
			ALACRepair: ALACRepairMode(mode % 3),
		})
		out.Reset()
		_ = DecryptStream(ctx, bytes.NewReader(data), &out, keyOf, StreamOptions{
			Mode:       OutputRefragment,
			Workers:    1,
			ALACRepair: ALACRepairMode(mode % 3),
		})

		// Direct flatten to progressive M4A + verify structural integrity on success.
		var ws memWriteSeeker
		res, err := DecryptToProgressiveM4A(ctx, bytes.NewReader(data), &ws, keyOf, ProgressiveDecryptOptions{
			MaxMdatBytes: 1 << 20,
			VerifyInline: true,
			ALACRepair:   ALACRepairMode(mode % 3),
			Workers:      1,
		})
		if err == nil && res != nil && res.SampleCount > 0 {
			if _, ierr := InspectMP4Layout(bytes.NewReader(ws.buf), int64(len(ws.buf))); ierr != nil {
				t.Fatalf("DecryptToProgressiveM4A produced uninspectable M4A: %v", ierr)
			}
		}

		// Interleaved muxer source track reader.
		_, _ = readSourceTrack(ctx, bytes.NewReader(data), "soun")
		_, _ = readSourceTrack(ctx, bytes.NewReader(data), "vide")
	})
}

func FuzzTagsAndIlstRoundtrip(f *testing.F) {
	baseTags := TrackTags{
		Title:       "夜に駆ける",
		Artist:      "YOASOBI",
		Album:       "THE BOOK",
		AlbumArtist: "YOASOBI",
		TrackNumber: 1,
		TrackTotal:  9,
		DiscNumber:  1,
		DiscTotal:   1,
		Advisory:    AdvisoryExplicit,
		MediaType:   MediaTypeMusic,
		Compilation: true,
		AlbumID:     1544711289,
		CatalogID:   1544711290,
		Custom:      map[string]string{"ISRC": "JPU902003084"},
		MultiCustom: map[string][]string{"ARTISTS": {"YOASOBI", "Ayase"}},
	}
	ilst := BuildIlstBox(baseTags)
	moov := makeRawMP4Box("moov", BuildUdtaMetaBox(baseTags))
	f.Add(ilst, "Title", "Artist", "Album", "CUSTOM_KEY", "custom-val", 2, 10)
	f.Add(moov, "New Title", "New Artist", "", "AlacBroken", "", 0, 0)
	f.Add([]byte(nil), "", "", "", "", "", -1, 70000)

	f.Fuzz(func(t *testing.T, raw []byte, title, artist, album, cKey, cVal string, trkNum, trkTot int) {
		if len(raw) > 256<<10 {
			return
		}
		_, _ = ParseIlstBox(raw)

		tags := TrackTags{
			Title:       title,
			Artist:      artist,
			Album:       album,
			TrackNumber: trkNum,
			TrackTotal:  trkTot,
		}
		if cKey != "" && cVal != "" {
			tags.Custom = map[string]string{cKey: cVal}
		}
		encoded := BuildIlstBox(tags)
		parsed, err := ParseIlstBox(encoded)
		if err != nil {
			t.Fatalf("ParseIlstBox(BuildIlstBox) failed: %v", err)
		}
		if parsed.Title != title || parsed.Artist != artist || parsed.Album != album {
			t.Fatalf("tags roundtrip text mismatch: got (%q,%q,%q), want (%q,%q,%q)",
				parsed.Title, parsed.Artist, parsed.Album, title, artist, album)
		}
		if trkNum > 0 || trkTot > 0 {
			wantN := max(0, min(trkNum, math.MaxUint16))
			wantT := max(0, min(trkTot, math.MaxUint16))
			if parsed.TrackNumber != wantN || parsed.TrackTotal != wantT {
				t.Fatalf("trkn roundtrip mismatch: got %d/%d, want %d/%d",
					parsed.TrackNumber, parsed.TrackTotal, wantN, wantT)
			}
		}

		// Exercise ReplaceMoovMeta on arbitrary raw moov bytes.
		if updated, err := ReplaceMoovMeta(raw, tags, TagWriteOptions{}); err == nil {
			if len(updated) < 8 || string(updated[4:8]) != "moov" {
				t.Fatalf("ReplaceMoovMeta produced invalid moov header: len=%d", len(updated))
			}
			if got := int(binary.BigEndian.Uint32(updated[0:4])); got != len(updated) {
				t.Fatalf("ReplaceMoovMeta size mismatch: header=%d len=%d", got, len(updated))
			}
		}
	})
}

func TestRegressionSampleTableOOMGuards(t *testing.T) {
	t.Parallel()
	makeBadMP4 := func(defaultSize, sampleCount, chunkCount uint32) []byte {
		badStsz := make([]byte, 12)
		binary.BigEndian.PutUint32(badStsz[4:8], defaultSize)
		binary.BigEndian.PutUint32(badStsz[8:12], sampleCount)
		badStco := make([]byte, 8)
		binary.BigEndian.PutUint32(badStco[4:8], chunkCount)
		badStsc := make([]byte, 8)
		badEntry := makeRawMP4Box("alac", make([]byte, 28))
		badStsdP := append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, badEntry...)
		badStbl := makeRawMP4Box("stbl", bytes.Join([][]byte{
			makeRawMP4Box("stsd", badStsdP),
			makeRawMP4Box("stsz", badStsz),
			makeRawMP4Box("stsc", badStsc),
			makeRawMP4Box("stco", badStco),
		}, nil))
		badHdlrP := make([]byte, 25)
		copy(badHdlrP[8:12], "soun")
		badMoov := makeRawMP4Box("moov", makeRawMP4Box("trak", makeRawMP4Box("mdia", bytes.Join([][]byte{
			makeRawMP4Box("hdlr", badHdlrP),
			makeRawMP4Box("minf", badStbl),
		}, nil))))
		return bytes.Join([][]byte{
			makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00")),
			badMoov,
			makeRawMP4Box("mdat", []byte{0}),
		}, nil)
	}

	cases := []struct {
		name        string
		defaultSize uint32
		sampleCount uint32
		chunkCount  uint32
	}{
		{"truncated_stsz_table", 0, 0x7fffffff, 1},
		{"uniform_stsz_exceeds_file", 1, 0x7fffffff, 1},
		{"truncated_stco_table", 1, 1, 0x7fffffff},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := makeBadMP4(tc.defaultSize, tc.sampleCount, tc.chunkCount)
			if _, err := InspectMP4Layout(bytes.NewReader(raw), int64(len(raw))); err == nil {
				t.Fatalf("InspectMP4Layout(%s) succeeded, want error", tc.name)
			}
			if _, _, err := RepairALAC(raw); err == nil {
				t.Fatalf("RepairALAC(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestRegressionFMP4GiantMdatReject(t *testing.T) {
	t.Parallel()
	key := make([]byte, 16)
	iv := make([]byte, 16)
	valid := buildFuzzEncryptedFMP4("cbcs", key, iv, makeValidAACPacket(32, 0x11))
	idx := bytes.LastIndex(valid, []byte("mdat"))
	if idx < 4 {
		t.Fatal("mdat not found in seed fMP4")
	}
	// Truncated fMP4 declaring a 2 GiB mdat box (previously allocated 2.5 GiB upfront in DecryptStream).
	hostile := bytes.Clone(valid[:idx+4])
	binary.BigEndian.PutUint32(hostile[idx-4:idx], 0x7fffffff)

	dec, err := NewCBCSDecrypter(key, iv, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(int, bool) (SampleDecrypter, error) { return dec, nil }

	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		var out bytes.Buffer
		if err := DecryptStream(context.Background(), bytes.NewReader(hostile), &out, keyOf, StreamOptions{
			Mode:    mode,
			Workers: 1,
		}); err == nil {
			t.Fatalf("DecryptStream(mode=%d) succeeded on giant truncated mdat", mode)
		}
	}
	if err := DecryptFragments(context.Background(), bytes.NewReader(hostile), keyOf, FragmentOptions{
		OnFragment: func(context.Context, *FragmentInput) error { return nil },
	}); err == nil {
		t.Fatal("DecryptFragments succeeded on giant truncated mdat")
	}
}

func TestRegressionCo64MaxInt64OffsetNoPanic(t *testing.T) {
	t.Parallel()
	makeCo64ALACMP4 := func(chunkOffset uint64, sampleSizes []uint32) []byte {
		cookie := make([]byte, 28)
		binary.BigEndian.PutUint32(cookie[4:8], 128)
		cookie[9] = 16
		cookie[10] = 40
		cookie[11] = 10
		cookie[12] = 14
		cookie[13] = 2
		binary.BigEndian.PutUint32(cookie[24:28], 44100)
		alacCfg := makeRawMP4Box("alac", cookie)

		entryPayload := make([]byte, 28)
		binary.BigEndian.PutUint16(entryPayload[6:8], 1)
		binary.BigEndian.PutUint16(entryPayload[16:18], 2)
		binary.BigEndian.PutUint16(entryPayload[18:20], 16)
		binary.BigEndian.PutUint16(entryPayload[24:26], 44100)
		entryPayload = append(entryPayload, alacCfg...)
		entryBox := makeRawMP4Box("alac", entryPayload)

		stsdPayload := append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, entryBox...)
		stszPayload := make([]byte, 12+4*len(sampleSizes))
		binary.BigEndian.PutUint32(stszPayload[8:12], uint32(len(sampleSizes)))
		for i, sz := range sampleSizes {
			binary.BigEndian.PutUint32(stszPayload[12+i*4:16+i*4], sz)
		}
		stscPayload := make([]byte, 20)
		binary.BigEndian.PutUint32(stscPayload[4:8], 1)
		binary.BigEndian.PutUint32(stscPayload[8:12], 1)
		binary.BigEndian.PutUint32(stscPayload[12:16], uint32(len(sampleSizes)))
		binary.BigEndian.PutUint32(stscPayload[16:20], 1)
		co64Payload := make([]byte, 16)
		binary.BigEndian.PutUint32(co64Payload[4:8], 1)
		binary.BigEndian.PutUint64(co64Payload[8:16], chunkOffset)

		stbl := makeRawMP4Box("stbl", bytes.Join([][]byte{
			makeRawMP4Box("stsd", stsdPayload),
			makeRawMP4Box("stsz", stszPayload),
			makeRawMP4Box("stsc", stscPayload),
			makeRawMP4Box("co64", co64Payload),
		}, nil))
		hdlrPayload := make([]byte, 25)
		copy(hdlrPayload[8:12], "soun")
		moov := makeRawMP4Box("moov", makeRawMP4Box("trak", makeRawMP4Box("mdia", bytes.Join([][]byte{
			makeRawMP4Box("hdlr", hdlrPayload),
			makeRawMP4Box("minf", stbl),
		}, nil))))
		return bytes.Join([][]byte{
			makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00")),
			moov,
			makeRawMP4Box("mdat", make([]byte, 32)),
		}, nil)
	}

	cases := []struct {
		name        string
		chunkOffset uint64
		sizes       []uint32
	}{
		{"max_int64_plus_8", math.MaxInt64, []uint32{8}},
		{"high_bit_uint64", uint64(1) << 63, []uint32{8}},
		{"cursor_advance_overflow", math.MaxInt64 - 4, []uint32{8, 8}},
		{"past_file_end", 1 << 30, []uint32{8}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := makeCo64ALACMP4(tc.chunkOffset, tc.sizes)
			if _, err := InspectMP4Layout(bytes.NewReader(raw), int64(len(raw))); err == nil {
				t.Fatalf("InspectMP4Layout(%s) succeeded, want error", tc.name)
			}
			if err := VerifyMP4Layout(context.Background(), bytes.NewReader(raw), int64(len(raw))); err == nil {
				t.Fatalf("VerifyMP4Layout(%s) succeeded, want error", tc.name)
			}
			if _, _, err := RepairALAC(raw); err == nil {
				t.Fatalf("RepairALAC(%s) succeeded, want error", tc.name)
			}
			if _, _, err := RepairALACWithOptions(raw, ALACRepairOptions{ConcealEscapeSamples: true}); err == nil {
				t.Fatalf("RepairALACWithOptions(%s) succeeded, want error", tc.name)
			}
		})
	}

	// Direct sampleWindow / audioSampleWindow / insideBox overflow defense.
	overflowLoc := SampleLocation{Offset: math.MaxInt64, Size: 8}
	if insideBox([]boxRange{{start: 0, body: 8, end: 64}}, overflowLoc) {
		t.Fatal("insideBox accepted MaxInt64+8 wraparound")
	}
	params := ALACParams{MaxSamplesPerFrame: 128, SampleSize: 16, RiceHistoryMult: 40, RiceInitialHistory: 10, RiceLimit: 14, Channels: 2, SampleRate: 44100}
	if err := ScanALACPackets(context.Background(), bytes.NewReader(make([]byte, 64)), 64, params, []SampleLocation{overflowLoc}); err == nil {
		t.Fatal("ScanALACPackets accepted MaxInt64+8 wraparound")
	}
	aw := &audioSampleWindow{r: bytes.NewReader(make([]byte, 64)), size: 64}
	if _, err := aw.readSample(overflowLoc); err == nil {
		t.Fatal("audioSampleWindow.readSample accepted MaxInt64+8 wraparound")
	}
}

func TestRegressionRefragmentZeroDurationSampleCap(t *testing.T) {
	t.Parallel()
	key := []byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	iv := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 0x01}

	const sampleCount = 4200
	plain := makeValidAACPacket(16, 0x33)
	encSample := bytes.Clone(plain)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encSample, encSample)

	init := mp4ff.NewMP4Init()
	init.AddChild(mp4ff.NewFtyp("isom", 0x200, []string{"isom"}))
	moov := mp4ff.NewMoovBox()
	mvhd := mp4ff.CreateMvhd()
	mvhd.Timescale = 44100
	moov.AddChild(mvhd)
	trak := mp4ff.CreateEmptyTrak(1, 44100, "soun", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("mp4a", "cbcs", make([]byte, 16), 0, iv, 0, 0))
	moov.AddChild(trak)
	mvex := mp4ff.NewMvexBox()
	mvex.AddChild(mp4ff.CreateTrex(1))
	moov.AddChild(mvex)
	init.AddChild(moov)

	frag := mp4ff.NewFragment()
	moof := &mp4ff.MoofBox{}
	moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})
	traf := &mp4ff.TrafBox{}
	traf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
	traf.AddChild(mp4ff.CreateTfdt(0))
	trun := mp4ff.CreateTrun(1)
	trun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
	trun.Samples = make([]mp4ff.Sample, sampleCount)
	mdatData := make([]byte, 0, sampleCount*len(encSample))
	for i := range sampleCount {
		trun.Samples[i] = mp4ff.Sample{Dur: 0, Size: uint32(len(encSample))}
		mdatData = append(mdatData, encSample...)
	}
	traf.AddChild(trun)
	moof.AddChild(traf)
	frag.AddChild(moof)
	frag.AddChild(&mp4ff.MdatBox{Data: mdatData})
	trun.DataOffset = int32(moof.Size() + 8)

	var in bytes.Buffer
	if err := init.Encode(&in); err != nil {
		t.Fatal(err)
	}
	if err := frag.Encode(&in); err != nil {
		t.Fatal(err)
	}

	dec, err := NewCBCSDecrypter(key, iv, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(int, bool) (SampleDecrypter, error) { return dec, nil }

	var out bytes.Buffer
	if err := DecryptStream(context.Background(), bytes.NewReader(in.Bytes()), &out, keyOf, StreamOptions{
		Mode:             OutputRefragment,
		FragmentDuration: time.Second,
		Workers:          1,
	}); err != nil {
		t.Fatalf("DecryptStream(OutputRefragment): %v", err)
	}

	decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile(refragmented): %v", err)
	}
	var fragCount, totalOutSamples int
	for _, seg := range decoded.Segments {
		for _, f := range seg.Fragments {
			fragCount++
			if f.Moof != nil && f.Moof.Traf != nil {
				for _, tr := range f.Moof.Traf.Truns {
					totalOutSamples += int(tr.SampleCount())
				}
			}
		}
	}
	if fragCount < 2 {
		t.Fatalf("emitted %d fragment(s) for %d zero-duration samples, want >= 2 due to batch sample cap", fragCount, sampleCount)
	}
	if totalOutSamples != sampleCount {
		t.Fatalf("total refragmented samples = %d, want %d", totalOutSamples, sampleCount)
	}
}

func TestRegressionRefragmentBatchByteCapAndSlabOverflow(t *testing.T) {
	t.Parallel()
	// Pre-grow integer overflow and cap guards in growRefragmentSlab.
	if _, err := growRefragmentSlab(make([]byte, 10), math.MaxInt-5, maxRefragmentBatchBytes); err == nil {
		t.Fatal("growRefragmentSlab accepted len+add int overflow")
	}
	if _, err := growRefragmentSlab(make([]byte, 10), -1, maxRefragmentBatchBytes); err == nil {
		t.Fatal("growRefragmentSlab accepted negative add")
	}
	if _, err := growRefragmentSlab(make([]byte, 64), 1, 64); err == nil {
		t.Fatal("growRefragmentSlab accepted growth past maxBytes")
	}
	if got, err := growRefragmentSlab(nil, 32, 64); err != nil || len(got) != 32 || cap(got) > 64 {
		t.Fatalf("growRefragmentSlab(nil, 32, 64) = (len=%d cap=%d, err=%v), want len=32 cap<=64", len(got), cap(got), err)
	}

	// Byte-cap early emit on zero-duration samples keeps slab bounded.
	const (
		nSamples   = 10
		sampleSize = 32
		byteCap    = 64
	)
	moof := &mp4ff.MoofBox{}
	moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})
	traf := &mp4ff.TrafBox{}
	traf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
	traf.AddChild(mp4ff.CreateTfdt(0))
	trun := mp4ff.CreateTrun(1)
	trun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
	mdatPayload := make([]byte, 0, nSamples*sampleSize)
	for i := range nSamples {
		trun.Samples = append(trun.Samples, mp4ff.Sample{Dur: 0, Size: sampleSize})
		mdatPayload = append(mdatPayload, bytes.Repeat([]byte{byte(i + 1)}, sampleSize)...)
	}
	traf.AddChild(trun)
	moof.AddChild(traf)
	trun.DataOffset = int32(moof.Size() + 8)

	var out bytes.Buffer
	rf := &refragmenter{
		ctx:             context.Background(),
		bw:              bufio.NewWriter(&out),
		trackID:         1,
		every:           44100,
		maxBatchBytes:   byteCap,
		maxBatchSamples: 100,
		encInfo: InitEncryption{
			Scheme:                 "cenc",
			TrackID:                1,
			Timescale:              44100,
			DefaultSampleDescIndex: 1,
		},
	}
	hdr := mp4ff.BoxHeader{Name: "mdat", Size: uint64(8 + len(mdatPayload)), Hdrlen: 8}
	if err := rf.mdat(bytes.NewReader(mdatPayload), moof, moof.Size(), hdr, nil); err != nil {
		t.Fatalf("refragmenter.mdat: %v", err)
	}
	if err := rf.bw.Flush(); err != nil {
		t.Fatalf("bw.Flush: %v", err)
	}
	if rf.seq < 5 {
		t.Fatalf("emitted %d fragments for %d bytes with byteCap=%d, want >= 5", rf.seq, len(mdatPayload), byteCap)
	}
	if cap(rf.slab) > byteCap {
		t.Fatalf("slab cap grew to %d, exceeds byteCap=%d", cap(rf.slab), byteCap)
	}
}
