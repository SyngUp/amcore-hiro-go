package mp4

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

// memWriteSeeker is an in-memory io.WriteSeeker (and io.ReaderAt) that behaves
// like *os.File: seeking past EOF zero-fills gaps on write.
type memWriteSeeker struct {
	buf []byte
	pos int64
}

func (m *memWriteSeeker) Write(p []byte) (int, error) {
	end := m.pos + int64(len(p))
	if end > int64(len(m.buf)) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[m.pos:end], p)
	m.pos = end
	return len(p), nil
}

func (m *memWriteSeeker) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative WriteAt offset")
	}
	end := off + int64(len(p))
	if end > int64(len(m.buf)) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[off:end], p)
	return len(p), nil
}

func (m *memWriteSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = m.pos + offset
	case io.SeekEnd:
		next = int64(len(m.buf)) + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek position")
	}
	m.pos = next
	return m.pos, nil
}

func (m *memWriteSeeker) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(m.buf)) {
		return 0, io.EOF
	}
	n := copy(p, m.buf[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memWriteSeeker) Bytes() []byte { return m.buf }

func buildFragmentedAudioStream(
	t *testing.T,
	timescale uint32,
	sampleEntry mp4ff.Box,
	sampleDur uint32,
	fragSamples [][][]byte,
	xorMask byte,
	withRollGroups bool,
) []byte {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = 1000 // coarse movie timescale to test priming adoption
	trak := init.AddEmptyTrack(timescale, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(sampleEntry)

	// Add a seig sample group to init to confirm it gets stripped.
	seig := &mp4ff.SgpdBox{Version: 1, GroupingType: "seig"}
	trak.Mdia.Minf.Stbl.AddChild(seig)

	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		t.Fatal(err)
	}

	var decodeTime uint64
	for fi, samples := range fragSamples {
		frag, err := mp4ff.CreateFragment(uint32(fi+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		for si, s := range samples {
			enc := slices.Clone(s)
			if xorMask != 0 {
				for i := range len(enc) {
					enc[i] ^= xorMask
				}
			}
			var cto int32
			if si%2 == 1 {
				cto = 512
			}
			frag.AddFullSample(mp4ff.FullSample{
				Sample: mp4ff.Sample{
					Flags:                 0x02000000,
					Dur:                   sampleDur,
					Size:                  uint32(len(enc)),
					CompositionTimeOffset: cto,
				},
				DecodeTime: decodeTime,
				Data:       enc,
			})
			decodeTime += uint64(sampleDur)
		}
		if withRollGroups && len(samples) > 0 {
			// Fragment-local roll sgpd + sbgp referencing 0x10001 (65537).
			sgpd := &mp4ff.SgpdBox{
				Version:            1,
				GroupingType:       "roll",
				DefaultLength:      2,
				SampleGroupEntries: []mp4ff.SampleGroupEntry{&mp4ff.RollSampleGroupEntry{RollDistance: -1}},
			}
			sbgp := &mp4ff.SbgpBox{
				Version:                 0,
				GroupingType:            "roll",
				SampleCounts:            []uint32{uint32(len(samples))},
				GroupDescriptionIndices: []uint32{sbgpFragmentIndexBase + 1},
			}
			frag.Moof.Traf.AddChild(sgpd)
			frag.Moof.Traf.AddChild(sbgp)
		}
		if err := frag.Encode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

func makeALACSampleEntry(name string, params ALACParams, sampleRate uint32) *mp4ff.AudioSampleEntryBox {
	entry := mp4ff.NewAudioSampleEntryBox(name)
	entry.ChannelCount = uint16(params.Channels)
	entry.SampleSize = 16 // intentionally 16 like Apple fragmented init
	if sampleRate > 65535 {
		entry.SampleRate = 1 // intentionally 1 Hz like Apple Hi-Res init
	} else {
		entry.SampleRate = uint16(sampleRate)
	}
	entry.AddChild(&mp4ff.AlacBox{
		FrameLength: params.MaxSamplesPerFrame,
		BitDepth:    params.SampleSize,
		Pb:          params.RiceHistoryMult,
		Mb:          params.RiceInitialHistory,
		Kb:          params.RiceLimit,
		NumChannels: params.Channels,
		MaxRun:      255,
		SampleRate:  sampleRate,
	})
	return entry
}

func TestDecryptToProgressiveM4A_ALAC_HiRes_CrossFragmentConceal(t *testing.T) {
	t.Parallel()
	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         96000,
	}
	keyBytes := bytes.Repeat([]byte{0x42}, 16)
	ivBytes := bytes.Repeat([]byte{0x24}, 16)
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := NewFairPlayDecrypter(fpKey)
	if err != nil {
		t.Fatal(err)
	}

	// Build 4 smooth stereo escape packets; packet 1 (last sample of fragment 0)
	// has a clobbered 4-byte tail, testing cross-fragment pendingEscapeSample lookahead!
	var pkts [][]byte
	for i := range 4 {
		l, r := makeSmoothWave(64, 24, i*64)
		var tail []byte
		if i == 1 {
			tail = []byte{0xde, 0xad, 0xbe, 0xef}
		}
		pkts = append(pkts, buildTestEscapePacket(t, 24, 2, l, r, tail))
	}

	// Build 2-fragment encrypted FairPlay ALAC stream (2 samples per fragment).
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(96000, "audio", "und")
	alacEntry := makeALACSampleEntry("enca", params, 96000)
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "alac"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
	schi := &mp4ff.SchiBox{}
	schi.AddChild(&mp4ff.TencBox{
		DefaultIsProtected: 1,
		DefaultKID:         bytes.Repeat([]byte{0xaa}, 16),
		DefaultConstantIV:  ivBytes,
	})
	sinf.AddChild(schi)
	alacEntry.AddChild(sinf)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(alacEntry)

	var inBuf bytes.Buffer
	if err := init.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	var decodeTime uint64
	for fi := range 2 {
		frag, err := mp4ff.CreateFragment(uint32(fi+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, plain := range pkts[fi*2 : fi*2+2] {
			enc := encryptFairPlaySample(t, keyBytes, ivBytes, plain)
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 64, Size: uint32(len(enc))},
				DecodeTime: decodeTime,
				Data:       enc,
			})
			decodeTime += 64
		}
		if err := frag.Encode(&inBuf); err != nil {
			t.Fatal(err)
		}
	}

	outPath := filepath.Join(t.TempDir(), "alac-96k.m4a")
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(inBuf.Bytes()), f, func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{
		VerifyInline: true,
		ALACRepair:   ALACRepairConceal,
		HeadReserveHint: &HeadReserveHint{
			DurationMS: 5000,
		},
		Workers: 2,
	})
	if closeErr := f.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatalf("DecryptToProgressiveM4A failed: %v", err)
	}

	if res.Codec != "alac" || res.SampleCount != 4 || !res.HeadFaststart {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !res.InlineVerify.Verified || res.InlineVerify.Err != nil {
		t.Fatalf("InlineVerify = %+v, want clean verified", res.InlineVerify)
	}
	rep := res.InlineVerify.ALACReport
	if rep == nil || rep.DamagedEscapeFrames != 1 || rep.ConcealedEscapeFrames != 1 || !slices.Equal(rep.DamagedFrameIndices, []int{2}) {
		t.Fatalf("ALACReport = %+v, want 1 damaged & 1 concealed at frame 2", rep)
	}

	// Verify output file is faststart compliant, passes ScanALACPackets, and
	// normalizes AudioSampleEntry + exposes 24-bit/96000 Hz via ProbeAudioInfo.
	fs, err := ProbeFaststart(outPath)
	if err != nil || !fs.Compliant() {
		t.Fatalf("ProbeFaststart = (%+v, %v), want compliant", fs, err)
	}
	rf, err := os.Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	st, err := rf.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyMP4Layout(context.Background(), rf, st.Size()); err != nil {
		t.Fatalf("VerifyMP4Layout failed: %v", err)
	}
	layout, err := InspectMP4Layout(rf, st.Size())
	if err != nil {
		t.Fatalf("InspectMP4Layout failed: %v", err)
	}
	if err := ScanALACPackets(context.Background(), rf, st.Size(), *layout.Tracks[0].ALAC, layout.Tracks[0].Samples); err != nil {
		t.Fatalf("ScanALACPackets failed after concealment: %v", err)
	}
	audioInfo, err := ProbeAudioInfo(rf, st.Size())
	if err != nil {
		t.Fatalf("ProbeAudioInfo failed: %v", err)
	}
	if audioInfo.Codec != "alac" || audioInfo.BitDepth != 24 || audioInfo.SampleRate != 96000 || audioInfo.Channels != 2 {
		t.Fatalf("ProbeAudioInfo = %+v, want alac 24-bit/96000Hz/2ch", audioInfo)
	}
	// Check normalized sample entry header (24-bit, 48000 Hz halved from 96000 Hz).
	decoded, err := mp4ff.DecodeFile(rf)
	if err != nil {
		t.Fatalf("mp4ff.DecodeFile: %v", err)
	}
	ase := decoded.Moov.Trak.Mdia.Minf.Stbl.Stsd.Children[0].(*mp4ff.AudioSampleEntryBox)
	if ase.SampleSize != 24 || ase.SampleRate != 48000 {
		t.Fatalf("normalized ALAC sample entry = (%d-bit, %d Hz), want (24-bit, 48000 Hz)", ase.SampleSize, ase.SampleRate)
	}
}

func TestDecryptToProgressiveM4A_AAC_Priming_SampleGroups_And_Overflow(t *testing.T) {
	t.Parallel()
	const xorKey byte = 0x5a
	aacEntry := mp4ff.NewAudioSampleEntryBox("enca")
	aacEntry.ChannelCount = 2
	aacEntry.SampleRate = 48000
	aacEntry.AddChild(mp4ff.CreateEsdsBox([]byte{0x11, 0x90}))
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "mp4a"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
	sinf.AddChild(&mp4ff.SchiBox{})
	aacEntry.AddChild(sinf)

	frag0 := make([][]byte, 16)
	frag1 := make([][]byte, 16)
	for i := range 16 {
		frag0[i] = makeValidAACPacket(48, byte(i))
		frag1[i] = makeValidAACPacket(48, byte(i+16))
	}
	stream := buildFragmentedAudioStream(t, 48000, aacEntry, 1024, [][][]byte{frag0, frag1}, xorKey, true)

	xorDec := func(mask byte) SampleDecrypter {
		return SampleDecrypterFunc(func(s []byte, _ SampleEncryption) error {
			for i := range s {
				s[i] ^= mask
			}
			return nil
		})
	}
	encStream := bytes.NewBuffer(stream)

	keyCalls := 0
	var out memWriteSeeker
	res, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(encStream.Bytes()), &out, func(_ int, fresh bool) (SampleDecrypter, error) {
		keyCalls++
		if !fresh {
			return xorDec(0x00), nil // stale key -> fails AAC plausibility
		}
		return xorDec(xorKey), nil // fresh key -> clean AAC
	}, ProgressiveDecryptOptions{
		PrimingSamples: AACPrimingSamples,
		VerifyInline:   true,
		HeadReserve:    32 << 10,
		ForceCo64:      true,
	})
	if err != nil {
		t.Fatalf("DecryptToProgressiveM4A AAC failed: %v", err)
	}
	if keyCalls != 2 {
		t.Fatalf("keyCalls = %d, want 2 (stale key refresh)", keyCalls)
	}
	if res.Codec != "mp4a" || res.SampleCount != 32 || !res.HeadFaststart {
		t.Fatalf("unexpected AAC result: %+v", res)
	}
	if !res.InlineVerify.Verified || res.InlineVerify.Err != nil {
		t.Fatalf("AAC InlineVerify = %+v", res.InlineVerify)
	}

	// Verify co64, ctts v1, edts/elst exact timescale, merged roll sgpd/sbgp, and stripped seig.
	raw := out.Bytes()
	if err := ScanNonALACPackets(context.Background(), bytes.NewReader(raw), int64(len(raw)), "aac", AACAudioConfig{}); err != nil {
		t.Fatalf("ScanNonALACPackets on output failed: %v", err)
	}
	parsed, err := mp4ff.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile output: %v", err)
	}
	moov := parsed.Moov
	if moov.Mvhd.Timescale != 48000 {
		t.Fatalf("mvhd.Timescale = %d, want 48000 (adopted from mdhd for exact priming)", moov.Mvhd.Timescale)
	}
	wantDur := uint64(32*1024) - AACPrimingSamples
	if moov.Mvhd.Duration != wantDur {
		t.Fatalf("mvhd.Duration = %d, want %d", moov.Mvhd.Duration, wantDur)
	}
	stbl := moov.Trak.Mdia.Minf.Stbl
	if stbl.Co64 == nil || stbl.Stco != nil {
		t.Fatalf("expected co64 (ForceCo64=true), got stco=%v co64=%v", stbl.Stco, stbl.Co64)
	}
	// Empty download shell keeps the legacy head reserve. A real tag edit
	// must absorb it without touching co64 or the first media byte.
	boxes, err := readTopLevelMP4Boxes(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(boxes) != 4 || boxes[2].typ != "free" || boxes[3].typ != "mdat" {
		t.Fatalf("untagged layout: %+v (%v)", boxes, err)
	}
	path := filepath.Join(t.TempDir(), "co64.m4a")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteTags(t.Context(), path, TrackTags{Title: "first"}, TagWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	tagged, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	after, err := readTopLevelMP4Boxes(bytes.NewReader(tagged), int64(len(tagged)))
	if err != nil || len(after) != 3 || after[2] != boxes[3] || !bytes.Equal(raw[boxes[3].start:], tagged[after[2].start:]) {
		t.Fatalf("tagged layout: %+v (%v)", after, err)
	}
	parsedTagged, err := mp4ff.DecodeFile(bytes.NewReader(tagged))
	if err != nil {
		t.Fatal(err)
	}
	if got := parsedTagged.Moov.Trak.Mdia.Minf.Stbl.Co64; got == nil || !slices.Equal(got.ChunkOffset, stbl.Co64.ChunkOffset) {
		t.Fatal("in-place tagging changed co64")
	}
	if stbl.Ctts == nil || stbl.Ctts.Version != 0 {
		t.Fatalf("expected ctts v0 for non-negative offsets, got %v", stbl.Ctts)
	}
	foundRollSgpd, foundRollSbgp := false, false
	for _, ch := range stbl.Children {
		switch b := ch.(type) {
		case *mp4ff.SgpdBox:
			if b.GroupingType == "seig" || b.GroupingType == "seam" {
				t.Fatalf("encryption sgpd %q leaked into output", b.GroupingType)
			}
			if b.GroupingType == "roll" && len(b.SampleGroupEntries) == 1 {
				foundRollSgpd = true
			}
		case *mp4ff.SbgpBox:
			if b.GroupingType == "roll" && len(b.SampleCounts) == 1 && b.SampleCounts[0] == 32 && b.GroupDescriptionIndices[0] == 1 {
				foundRollSbgp = true
			}
		}
	}
	if !foundRollSgpd || !foundRollSbgp {
		t.Fatalf("merged roll sample groups missing: sgpd=%v sbgp=%v", foundRollSgpd, foundRollSbgp)
	}

	// Test tiny head reserve overflow -> graceful tail moov fallback.
	var tailOut memWriteSeeker
	tailRes, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(encStream.Bytes()), &tailOut, func(int, bool) (SampleDecrypter, error) {
		return xorDec(xorKey), nil
	}, ProgressiveDecryptOptions{
		HeadReserve: 64, // far too small for moov -> falls back to tail moov
	})
	if err != nil {
		t.Fatalf("overflow fallback failed: %v", err)
	}
	if tailRes.HeadFaststart {
		t.Fatal("expected HeadFaststart=false when HeadReserve overflows")
	}
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(tailOut.Bytes()), int64(len(tailOut.Bytes()))); err != nil {
		t.Fatalf("VerifyMP4Layout on tail fallback failed: %v", err)
	}
}

func TestDecryptToProgressiveM4A_EAC3_InlineCorruptDetection(t *testing.T) {
	t.Parallel()
	dec3Entry := mp4ff.NewAudioSampleEntryBox("ec-3")
	dec3Entry.ChannelCount = 6
	dec3Entry.SampleRate = 48000
	dec3Box, err := mp4ff.DecodeBox(0, bytes.NewReader(makeRawMP4Box("dec3", make([]byte, 5))))
	if err != nil {
		t.Fatal(err)
	}
	dec3Entry.AddChild(dec3Box)

	frag := make([][]byte, 70) // >= dolbyMinPacketsPerWorker*2 to exercise multi-core parallel verify!
	for i := range frag {
		frag[i] = makeValidEAC3Frame(192, byte(i))
	}
	// Clean stream passes.
	cleanStream := buildFragmentedAudioStream(t, 48000, dec3Entry, 1536, [][][]byte{frag}, 0, false)
	var cleanOut memWriteSeeker
	res, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(cleanStream), &cleanOut, func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}, ProgressiveDecryptOptions{
		VerifyInline: true,
		Workers:      4,
	})
	if err != nil {
		t.Fatalf("clean E-AC-3 progressive mux failed: %v", err)
	}
	if !res.InlineVerify.Verified || res.InlineVerify.Err != nil || res.SampleCount != 70 {
		t.Fatalf("clean E-AC-3 result = %+v", res)
	}

	// Corrupt packet 50 -> caught inline by parallel multi-core verifier.
	corruptFrag := make([][]byte, len(frag))
	for i := range frag {
		corruptFrag[i] = slices.Clone(frag[i])
	}
	corruptFrag[50][40] ^= 0x04
	corruptStream := buildFragmentedAudioStream(t, 48000, dec3Entry, 1536, [][][]byte{corruptFrag}, 0, false)
	var badOut memWriteSeeker
	badRes, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(corruptStream), &badOut, func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}, ProgressiveDecryptOptions{
		VerifyInline: true,
		Workers:      4,
	})
	if err != nil {
		t.Fatalf("corrupt E-AC-3 mux returned hard error: %v", err)
	}
	if !badRes.InlineVerify.Verified || badRes.InlineVerify.Err == nil {
		t.Fatalf("corrupt E-AC-3 InlineVerify = %+v, want non-nil Err", badRes.InlineVerify)
	}
}

type recordingSampleHandler struct {
	initInfo  SampleStreamInfo
	initErr   error
	sampleErr error
	samples   [][]byte
	indices   []int
}

func (h *recordingSampleHandler) OnInit(info SampleStreamInfo) error {
	h.initInfo = info
	return h.initErr
}

func (h *recordingSampleHandler) OnSamples(_ context.Context, samples [][]byte, baseSampleIndex int) error {
	if h.sampleErr != nil {
		return h.sampleErr
	}
	for i, s := range samples {
		h.samples = append(h.samples, slices.Clone(s))
		h.indices = append(h.indices, baseSampleIndex+i)
	}
	return nil
}

func TestDecryptAudioSamples_ALAC_CrossFragmentConceal(t *testing.T) {
	t.Parallel()
	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}
	keyBytes := bytes.Repeat([]byte{0x42}, 16)
	ivBytes := bytes.Repeat([]byte{0x13}, 16)
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := NewFairPlayDecrypter(fpKey)
	if err != nil {
		t.Fatal(err)
	}

	var pkts [][]byte
	for i := range 4 {
		l, r := makeSmoothWave(64, 24, i*64)
		var tail []byte
		if i == 1 || i == 3 {
			tail = []byte{0xde, 0xad, 0xbe, 0xef}
		}
		pkts = append(pkts, buildTestEscapePacket(t, 24, 2, l, r, tail))
	}

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(96000, "audio", "und")
	alacEntry := makeALACSampleEntry("enca", params, 96000)
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "alac"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
	schi := &mp4ff.SchiBox{}
	schi.AddChild(&mp4ff.TencBox{
		DefaultIsProtected: 1,
		DefaultKID:         bytes.Repeat([]byte{0xaa}, 16),
		DefaultConstantIV:  ivBytes,
	})
	sinf.AddChild(schi)
	alacEntry.AddChild(sinf)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(alacEntry)

	var inBuf bytes.Buffer
	if err := init.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	var decodeTime uint64
	for fi := range 2 {
		frag, err := mp4ff.CreateFragment(uint32(fi+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, plain := range pkts[fi*2 : fi*2+2] {
			enc := encryptFairPlaySample(t, keyBytes, ivBytes, plain)
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 64, Size: uint32(len(enc))},
				DecodeTime: decodeTime,
				Data:       enc,
			})
			decodeTime += 64
		}
		if err := frag.Encode(&inBuf); err != nil {
			t.Fatal(err)
		}
	}
	wire := inBuf.Bytes()

	// 1. Reference progressive M4A output with SampleObserver attached.
	var m4aBuf memWriteSeeker
	obs := &recordingSampleHandler{}
	m4aRes, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(wire), &m4aBuf, func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{
		VerifyInline:   true,
		ALACRepair:     ALACRepairConceal,
		Workers:        2,
		SampleObserver: obs,
	})
	if err != nil {
		t.Fatalf("DecryptToProgressiveM4A: %v", err)
	}
	layout, err := InspectMP4Layout(bytes.NewReader(m4aBuf.Bytes()), int64(len(m4aBuf.Bytes())))
	if err != nil {
		t.Fatalf("InspectMP4Layout: %v", err)
	}
	if obs.initInfo.Codec != "alac" || obs.initInfo.ALAC == nil || obs.initInfo.ALACSampleRate != 96000 || obs.initInfo.Timescale != 96000 || obs.initInfo.Encryption.Scheme != "cbcs" {
		t.Fatalf("unexpected SampleObserver initInfo: %+v", obs.initInfo)
	}
	if len(obs.samples) != 4 || !slices.Equal(obs.indices, []int{0, 1, 2, 3}) {
		t.Fatalf("SampleObserver count/indices mismatch: len=%d indices=%v", len(obs.samples), obs.indices)
	}

	// 2. Direct sample stream via DecryptAudioSamples must match byte-for-byte.
	h := &recordingSampleHandler{}
	streamRes, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{
		VerifyInline: true,
		ALACRepair:   ALACRepairConceal,
		Workers:      2,
	}, h)
	if err != nil {
		t.Fatalf("DecryptAudioSamples: %v", err)
	}
	if h.initInfo.Codec != "alac" || h.initInfo.ALAC == nil || h.initInfo.ALACSampleRate != 96000 || h.initInfo.Timescale != 96000 {
		t.Fatalf("unexpected SampleStreamInfo: %+v", h.initInfo)
	}
	if streamRes.SampleCount != 4 || len(h.samples) != 4 || !slices.Equal(h.indices, []int{0, 1, 2, 3}) {
		t.Fatalf("sample count/indices mismatch: res=%+v indices=%v", streamRes, h.indices)
	}
	if !streamRes.InlineVerify.Verified || streamRes.InlineVerify.Err != nil {
		t.Fatalf("InlineVerify = %+v", streamRes.InlineVerify)
	}
	if streamRes.InlineVerify.ALACReport == nil || streamRes.InlineVerify.ALACReport.ConcealedEscapeFrames != 2 {
		t.Fatalf("ALACReport = %+v, want 2 concealed frames (cross-frag + EOF)", streamRes.InlineVerify.ALACReport)
	}
	if m4aRes.SampleCount != len(layout.Tracks[0].Samples) {
		t.Fatalf("m4a samples = %d, want 4", len(layout.Tracks[0].Samples))
	}
	m4aRaw := m4aBuf.Bytes()
	for i, loc := range layout.Tracks[0].Samples {
		want := m4aRaw[loc.Offset : loc.Offset+int64(loc.Size)]
		if !bytes.Equal(h.samples[i], want) {
			t.Fatalf("sample %d differs from DecryptToProgressiveM4A output", i)
		}
		if !bytes.Equal(obs.samples[i], want) {
			t.Fatalf("SampleObserver sample %d differs from DecryptToProgressiveM4A output", i)
		}
	}

	// 3. Handler and observer error propagation.
	wantErr := errors.New("stop init")
	if _, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{}, &recordingSampleHandler{initErr: wantErr}); !errors.Is(err, wantErr) {
		t.Fatalf("OnInit error = %v, want %v", err, wantErr)
	}
	wantSampleErr := errors.New("stop sample")
	if _, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{}, &recordingSampleHandler{sampleErr: wantSampleErr}); !errors.Is(err, wantSampleErr) {
		t.Fatalf("OnSamples error = %v, want %v", err, wantSampleErr)
	}
	var errBuf memWriteSeeker
	if _, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(wire), &errBuf, func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{SampleObserver: &recordingSampleHandler{initErr: wantErr}}); !errors.Is(err, wantErr) {
		t.Fatalf("SampleObserver OnInit error = %v, want %v", err, wantErr)
	}
	errBuf = memWriteSeeker{}
	if _, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(wire), &errBuf, func(int, bool) (SampleDecrypter, error) {
		return dec, nil
	}, ProgressiveDecryptOptions{SampleObserver: &recordingSampleHandler{sampleErr: wantSampleErr}}); !errors.Is(err, wantSampleErr) {
		t.Fatalf("SampleObserver OnSamples error = %v, want %v", err, wantSampleErr)
	}
}

func TestProgressiveMuxPreservesLudtAndExposesLoudness(t *testing.T) {
	t.Parallel()
	params := ALACParams{MaxSamplesPerFrame: 64, SampleSize: 16, Channels: 2}
	alacEntry := makeALACSampleEntry("alac", params, 44100)
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(alacEntry)

	// Attach moov/trak/udta/ludt with both tlou and alou.
	tlouBody := append([]byte{1, 0, 0, 0, 1}, makeLoudnessSetV1(0, 0, 0, 800, 782, 167)...) // -16 LKFS, samplePeak=-5 dB, truePeak=-4.4375 dB
	alouBody := append([]byte{1, 0, 0, 0, 1}, makeLoudnessSetV1(0, 0, 0, 704, 672, 180)...) // -12.75 LKFS
	ludtRaw := mp4Box("ludt", append(mp4Box("tlou", tlouBody), mp4Box("alou", alouBody)...))
	udtaBox := &mp4ff.UdtaBox{}
	ludtBox, err := mp4ff.DecodeBox(0, bytes.NewReader(ludtRaw))
	if err != nil {
		t.Fatalf("decode ludt box: %v", err)
	}
	udtaBox.AddChild(ludtBox)
	trak.AddChild(udtaBox)
	// An init can already carry tags. Keep a sibling after meta to exercise
	// the sparse backfill with a nonempty suffix.
	existing := BuildUdtaMetaBox(TrackTags{Title: "initial title"})
	sibling := makeRawMP4Box("swre", []byte("opaque"))
	movieUdta, err := mp4ff.DecodeBox(0, bytes.NewReader(makeRawMP4Box("udta", append(existing[8:], sibling...))))
	if err != nil {
		t.Fatal(err)
	}
	init.Moov.AddChild(movieUdta)

	var inBuf bytes.Buffer
	if err := init.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	lWave, rWave := makeSmoothWave(64, 16, 0)
	pkt := buildTestEscapePacket(t, 16, 2, lWave, rWave, nil)
	frag.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 64, Size: uint32(len(pkt))},
		DecodeTime: 0,
		Data:       pkt,
	})
	if err := frag.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	wire := inBuf.Bytes()
	noopKey := func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}

	// 1. DecryptToProgressiveM4A preserves trak/udta/ludt and returns Loudness.
	var out memWriteSeeker
	res, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(wire), &out, noopKey, ProgressiveDecryptOptions{})
	if err != nil {
		t.Fatalf("DecryptToProgressiveM4A: %v", err)
	}
	if res.Loudness == nil || res.Loudness.LKFS != -16.0 || res.Loudness.Album == nil || res.Loudness.Album.LKFS != -12.75 {
		t.Fatalf("DecryptToProgressiveM4A Loudness = %+v, want -16 / -12.75", res.Loudness)
	}
	if gotDB := 20 * math.Log10(res.Loudness.SamplePeak); math.Abs(gotDB-(-5.0)) > 1e-9 {
		t.Fatalf("SamplePeak = %v dB, want -5.0 dB", gotDB)
	}
	if gotDB := 20 * math.Log10(res.Loudness.TruePeak); math.Abs(gotDB-(-4.4375)) > 1e-9 {
		t.Fatalf("TruePeak = %v dB, want -4.4375 dB", gotDB)
	}

	// Output M4A must preserve moov/trak/udta/ludt both immediately and after WriteTags.
	tmpPath := filepath.Join(t.TempDir(), "track.m4a")
	if err := os.WriteFile(tmpPath, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	start, pad := checkTaggedHead(t, tmpPath, pkt)
	if pad < 8 || !bytes.Equal(out.Bytes()[start-len(sibling):start], sibling) {
		t.Fatal("initial tags missing padding or udta sibling")
	}
	if err := WriteTags(context.Background(), tmpPath, TrackTags{
		Title: "Track",
		Custom: map[string]string{
			"replaygain_track_gain": "-2.00 dB",
			"replaygain_track_peak": "0.562341",
		},
	}, TagWriteOptions{}); err != nil {
		t.Fatalf("WriteTags: %v", err)
	}
	if got, left := checkTaggedHead(t, tmpPath, pkt); got != start || left < 8 || left >= pad {
		t.Fatalf("ReplayGain edit: mdat=%d padding=%d", got, left)
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	gotLoudness, ok := ReadLoudnessAt(f, fi.Size())
	if !ok || gotLoudness.LKFS != -16.0 || gotLoudness.Album == nil || gotLoudness.Album.LKFS != -12.75 {
		t.Fatalf("ReadLoudnessAt after WriteTags = (%+v, %v), want -16 / -12.75", gotLoudness, ok)
	}
	gotTags, err := ReadTags(f, fi.Size())
	if err != nil {
		t.Fatalf("ReadTags: %v", err)
	}
	if gotTags.Custom["replaygain_track_gain"] != "-2.00 dB" || gotTags.Custom["replaygain_track_peak"] != "0.562341" {
		t.Fatalf("ReadTags custom ReplayGain mismatch: %+v", gotTags.Custom)
	}

	// 2. DecryptAudioSamples also exposes Loudness in SampleStreamInfo and result.
	h := &recordingSampleHandler{}
	sRes, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), noopKey, ProgressiveDecryptOptions{}, h)
	if err != nil {
		t.Fatalf("DecryptAudioSamples: %v", err)
	}
	if h.initInfo.Loudness == nil || h.initInfo.Loudness.LKFS != -16.0 {
		t.Fatalf("SampleStreamInfo.Loudness = %+v, want -16", h.initInfo.Loudness)
	}
	if sRes.Loudness == nil || sRes.Loudness.LKFS != -16.0 {
		t.Fatalf("DecryptAudioSamples Loudness = %+v, want -16", sRes.Loudness)
	}
}

type recordingDecodedALACHandler struct {
	initInfo     SampleStreamInfo
	initErr      error
	sampleErr    error
	decodedErr   error
	failAtSample int
	onSamplesHit int
	rawSamples   [][]byte
	pcm          [][][]int32 // [packet][channel][sample]
	indices      []int
}

func (h *recordingDecodedALACHandler) OnInit(info SampleStreamInfo) error {
	h.initInfo = info
	return h.initErr
}

func (h *recordingDecodedALACHandler) OnSamples(_ context.Context, samples [][]byte, baseSampleIndex int) error {
	h.onSamplesHit++
	if h.sampleErr != nil {
		return h.sampleErr
	}
	for i, s := range samples {
		h.rawSamples = append(h.rawSamples, slices.Clone(s))
		h.indices = append(h.indices, baseSampleIndex+i)
	}
	return nil
}

func (h *recordingDecodedALACHandler) OnDecodedALAC(_ context.Context, channels [][]int32, sampleCount int, sampleIndex int) error {
	if h.decodedErr != nil && (h.failAtSample <= 0 || sampleIndex == h.failAtSample) {
		return h.decodedErr
	}
	frame := make([][]int32, len(channels))
	for ch := range channels {
		if len(channels[ch]) != sampleCount {
			return errors.New("channel slice length mismatch")
		}
		frame[ch] = slices.Clone(channels[ch])
	}
	h.pcm = append(h.pcm, frame)
	h.indices = append(h.indices, sampleIndex)
	return nil
}

func buildEncryptedALACTestWire(t *testing.T, params ALACParams, sampleRate uint32, frags [][][]byte) ([]byte, SampleDecrypter) {
	t.Helper()
	keyBytes := bytes.Repeat([]byte{0x42}, 16)
	ivBytes := bytes.Repeat([]byte{0x13}, 16)
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := NewFairPlayDecrypter(fpKey)
	if err != nil {
		t.Fatal(err)
	}

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(sampleRate, "audio", "und")
	alacEntry := makeALACSampleEntry("enca", params, sampleRate)
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "alac"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
	schi := &mp4ff.SchiBox{}
	schi.AddChild(&mp4ff.TencBox{
		DefaultIsProtected: 1,
		DefaultKID:         bytes.Repeat([]byte{0xaa}, 16),
		DefaultConstantIV:  ivBytes,
	})
	sinf.AddChild(schi)
	alacEntry.AddChild(sinf)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(alacEntry)

	var inBuf bytes.Buffer
	if err := init.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	var decodeTime uint64
	for fi, pkts := range frags {
		frag, err := mp4ff.CreateFragment(uint32(fi+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, plain := range pkts {
			enc := encryptFairPlaySample(t, keyBytes, ivBytes, plain)
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: params.MaxSamplesPerFrame, Size: uint32(len(enc))},
				DecodeTime: decodeTime,
				Data:       enc,
			})
			decodeTime += uint64(params.MaxSamplesPerFrame)
		}
		if err := frag.Encode(&inBuf); err != nil {
			t.Fatal(err)
		}
	}
	return inBuf.Bytes(), dec
}

func assertALACReportEqual(t *testing.T, label string, got, want *ALACRepairReport) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s: ALACReport nil mismatch: got=%+v want=%+v", label, got, want)
	}
	if got == nil {
		return
	}
	if got.PatchedPackets != want.PatchedPackets ||
		got.DamagedEscapeFrames != want.DamagedEscapeFrames ||
		got.InvisibleDamagedFrames != want.InvisibleDamagedFrames ||
		got.ConcealedEscapeFrames != want.ConcealedEscapeFrames ||
		got.EscapeFrames != want.EscapeFrames ||
		got.OversizeFrames != want.OversizeFrames ||
		got.TotalPackets != want.TotalPackets ||
		got.SamplesPerFrame != want.SamplesPerFrame ||
		got.BitDepth != want.BitDepth ||
		got.SampleRate != want.SampleRate ||
		!slices.Equal(got.DamagedFrameIndices, want.DamagedFrameIndices) ||
		!slices.Equal(got.DamagedFrames, want.DamagedFrames) {
		t.Fatalf("%s: ALACReport mismatch:\n  got =%+v\n  want=%+v", label, got, want)
	}
}

func TestDecodedALACSampleHandler_FullParityAndBoundaries(t *testing.T) {
	t.Parallel()
	// Use 4096-sample stereo escape frames? No, 64-sample 24-bit stereo frames
	// keep the test fast while exercising multi-worker batching and concealment.
	// With MaxSamplesPerFrame=64, 2ch, 40 packets per fragment exercises 4 workers
	// (40 / 6 >= 4) and cross-fragment lookahead; a second test below uses
	// MaxSamplesPerFrame=4096 with >64 packets to exercise multi-batch splits.
	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         96000,
	}

	makePkt := func(idx int, dmg string) []byte {
		l, r := makeSmoothWave(64, 24, idx*64)
		switch dmg {
		case "visible":
			return buildTestEscapePacket(t, 24, 2, l, r, []byte{0xde, 0xad, 0xbe, 0xef})
		case "hidden":
			p := buildTestEscapePacket(t, 24, 2, l, r, nil)
			p[len(p)-1] |= 0x05 // keeps 0b111 END, dirties trailing pad bits
			return p
		default:
			return buildTestEscapePacket(t, 24, 2, l, r, nil)
		}
	}

	// Fragment 0 (20 pkts): damaged at 0 (visible), 7 (hidden), 19 (cross-frag pendingEscape).
	// Fragment 1 (20 pkts): damaged at 0 (right after pendingEscape!), 10 (visible), 19 (EOF pendingEscape).
	frag0 := make([][]byte, 20)
	frag1 := make([][]byte, 20)
	for i := range 20 {
		dmg0 := ""
		switch i {
		case 0, 19:
			dmg0 = "visible"
		case 7:
			dmg0 = "hidden"
		}
		frag0[i] = makePkt(i, dmg0)

		dmg1 := ""
		switch i {
		case 0, 10:
			dmg1 = "visible"
		case 19:
			dmg1 = "hidden"
		}
		frag1[i] = makePkt(20+i, dmg1)
	}
	wire, dec := buildEncryptedALACTestWire(t, params, 96000, [][][]byte{frag0, frag1})
	keyOf := func(int, bool) (SampleDecrypter, error) { return dec, nil }

	for _, repair := range []ALACRepairMode{ALACRepairNone, ALACRepairTerminatorsOnly, ALACRepairConceal} {
		for _, verifyInline := range []bool{false, true} {
			// Baseline 2-pass reference (DecryptToProgressiveM4A + SampleObserver).
			var wantM4A memWriteSeeker
			baseObs := &recordingSampleHandler{}
			baseRes, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(wire), &wantM4A, keyOf, ProgressiveDecryptOptions{
				VerifyInline:   verifyInline,
				ALACRepair:     repair,
				Workers:        2,
				SampleObserver: baseObs,
			})
			if err != nil {
				t.Fatalf("baseline repair=%v verify=%v: %v", repair, verifyInline, err)
			}
			refDec, err := NewALACDecoder(params)
			if err != nil {
				t.Fatal(err)
			}
			wantPCM := make([][][]int32, len(baseObs.samples))
			for i, pkt := range baseObs.samples {
				ch, n, err := refDec.DecodePacket(pkt)
				if err != nil {
					t.Fatalf("ref decode %d: %v", i, err)
				}
				frame := make([][]int32, len(ch))
				for c := range ch {
					frame[c] = slices.Clone(ch[c][:n])
				}
				wantPCM[i] = frame
			}

			for _, workers := range []int{1, 4} {
				// 1. DecryptAudioSamples with DecodedALACSampleHandler.
				fh := &recordingDecodedALACHandler{}
				sRes, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), keyOf, ProgressiveDecryptOptions{
					VerifyInline: verifyInline,
					ALACRepair:   repair,
					Workers:      workers,
				}, fh)
				if err != nil {
					t.Fatalf("DecryptAudioSamples fused repair=%v verify=%v w=%d: %v", repair, verifyInline, workers, err)
				}
				if fh.onSamplesHit != 0 {
					t.Fatalf("OnSamples unexpectedly called %d times for ALAC DecodedALACSampleHandler", fh.onSamplesHit)
				}
				if sRes.SampleCount != baseRes.SampleCount || len(fh.pcm) != len(wantPCM) || !slices.Equal(fh.indices, baseObs.indices) {
					t.Fatalf("sample count/indices mismatch (repair=%v verify=%v w=%d): got=%d/%v want=%d/%v",
						repair, verifyInline, workers, len(fh.pcm), fh.indices, len(wantPCM), baseObs.indices)
				}
				if sRes.InlineVerify.Verified != baseRes.InlineVerify.Verified || (sRes.InlineVerify.Err == nil) != (baseRes.InlineVerify.Err == nil) {
					t.Fatalf("InlineVerify mismatch (repair=%v verify=%v w=%d): got=%+v want=%+v",
						repair, verifyInline, workers, sRes.InlineVerify, baseRes.InlineVerify)
				}
				assertALACReportEqual(t, "DecryptAudioSamples", sRes.InlineVerify.ALACReport, baseRes.InlineVerify.ALACReport)
				for i := range wantPCM {
					for c := range wantPCM[i] {
						if !slices.Equal(fh.pcm[i][c], wantPCM[i][c]) {
							t.Fatalf("PCM mismatch repair=%v verify=%v w=%d pkt=%d ch=%d", repair, verifyInline, workers, i, c)
						}
					}
				}

				// 2. DecryptToProgressiveM4A with SampleObserver implementing DecodedALACSampleHandler.
				var gotM4A memWriteSeeker
				fo := &recordingDecodedALACHandler{}
				mRes, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(wire), &gotM4A, keyOf, ProgressiveDecryptOptions{
					VerifyInline:   verifyInline,
					ALACRepair:     repair,
					Workers:        workers,
					SampleObserver: fo,
				})
				if err != nil {
					t.Fatalf("DecryptToProgressiveM4A fused repair=%v verify=%v w=%d: %v", repair, verifyInline, workers, err)
				}
				if fo.onSamplesHit != 0 {
					t.Fatalf("SampleObserver OnSamples unexpectedly called %d times", fo.onSamplesHit)
				}
				if !bytes.Equal(gotM4A.Bytes(), wantM4A.Bytes()) {
					t.Fatalf("M4A output bytes differ from baseline (repair=%v verify=%v w=%d)", repair, verifyInline, workers)
				}
				if mRes.InlineVerify.Verified != baseRes.InlineVerify.Verified || (mRes.InlineVerify.Err == nil) != (baseRes.InlineVerify.Err == nil) {
					t.Fatalf("M4A InlineVerify mismatch: got=%+v want=%+v", mRes.InlineVerify, baseRes.InlineVerify)
				}
				assertALACReportEqual(t, "DecryptToProgressiveM4A", mRes.InlineVerify.ALACReport, baseRes.InlineVerify.ALACReport)
				for i := range wantPCM {
					for c := range wantPCM[i] {
						if !slices.Equal(fo.pcm[i][c], wantPCM[i][c]) {
							t.Fatalf("Observer PCM mismatch repair=%v verify=%v w=%d pkt=%d ch=%d", repair, verifyInline, workers, i, c)
						}
					}
				}
			}
		}
	}

	// Error propagation: OnDecodedALAC error mid-fragment & corrupt packet error (w=1 and w=4).
	wantErr := errors.New("stop decoded")
	for _, workers := range []int{1, 4} {
		fh := &recordingDecodedALACHandler{decodedErr: wantErr, failAtSample: 5}
		if _, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), keyOf, ProgressiveDecryptOptions{
			VerifyInline: true,
			ALACRepair:   ALACRepairConceal,
			Workers:      workers,
		}, fh); !errors.Is(err, wantErr) {
			t.Fatalf("w=%d OnDecodedALAC err = %v, want %v", workers, err, wantErr)
		}
	}

	// Corrupt ALAC packet must return an error cleanly.
	badFrag := slices.Clone(frag0)
	badFrag[8] = []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	badWire, badDec := buildEncryptedALACTestWire(t, params, 96000, [][][]byte{badFrag})
	badKeyOf := func(int, bool) (SampleDecrypter, error) { return badDec, nil }
	for _, workers := range []int{1, 4} {
		fh := &recordingDecodedALACHandler{}
		if _, err := DecryptAudioSamples(context.Background(), bytes.NewReader(badWire), badKeyOf, ProgressiveDecryptOptions{
			VerifyInline: true,
			ALACRepair:   ALACRepairConceal,
			Workers:      workers,
		}, fh); err == nil {
			t.Fatalf("w=%d expected decode error on corrupt ALAC packet", workers)
		}
	}
}

func TestDecodedALACSampleHandler_MultiBatchBoundaryConceal(t *testing.T) {
	t.Parallel()
	// 4096-sample 2ch frames -> 32 KiB per slot -> 2 MiB slab caps each batch at
	// 64 packets, so a 72-packet fragment splits into two 36-packet batches.
	// Place damaged escape frames right on the batch-0/batch-1 boundary (index 35)
	// and at the fragment end (index 71) to exercise on-demand lookahead decryption
	// without double-decrypting index 36.
	params := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(4096, 16, 0)
	cleanPkt := buildTestEscapePacket(t, 16, 2, l0, r0, nil)
	dmgPkt := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0xde, 0xad, 0xbe, 0xef})

	frag0 := make([][]byte, 72)
	for i := range frag0 {
		if i == 0 || i == 35 || i == 36 || i == 71 {
			frag0[i] = bytes.Clone(dmgPkt)
		} else {
			frag0[i] = bytes.Clone(cleanPkt)
		}
	}
	frag1 := [][]byte{bytes.Clone(cleanPkt), bytes.Clone(cleanPkt)}

	wire, dec := buildEncryptedALACTestWire(t, params, 44100, [][][]byte{frag0, frag1})
	keyOf := func(int, bool) (SampleDecrypter, error) { return dec, nil }

	baseH := &recordingSampleHandler{}
	baseRes, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), keyOf, ProgressiveDecryptOptions{
		VerifyInline: true,
		ALACRepair:   ALACRepairConceal,
		Workers:      4,
	}, baseH)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}

	fusedH := &recordingDecodedALACHandler{}
	fusedRes, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), keyOf, ProgressiveDecryptOptions{
		VerifyInline: true,
		ALACRepair:   ALACRepairConceal,
		Workers:      4,
	}, fusedH)
	if err != nil {
		t.Fatalf("fused: %v", err)
	}

	assertALACReportEqual(t, "multi-batch", fusedRes.InlineVerify.ALACReport, baseRes.InlineVerify.ALACReport)
	if fusedRes.InlineVerify.Err != nil || !fusedRes.InlineVerify.Verified {
		t.Fatalf("InlineVerify = %+v", fusedRes.InlineVerify)
	}
	refDec, err := NewALACDecoder(params)
	if err != nil {
		t.Fatal(err)
	}
	if len(fusedH.pcm) != len(baseH.samples) {
		t.Fatalf("got %d packets, want %d", len(fusedH.pcm), len(baseH.samples))
	}
	for i, pkt := range baseH.samples {
		ch, n, err := refDec.DecodePacket(pkt)
		if err != nil {
			t.Fatalf("ref decode %d: %v", i, err)
		}
		for c := range ch {
			if !slices.Equal(fusedH.pcm[i][c], ch[c][:n]) {
				t.Fatalf("multi-batch PCM mismatch at pkt=%d ch=%d", i, c)
			}
		}
	}
}

func TestDecodedALACSampleHandler_NonALACFallback(t *testing.T) {
	t.Parallel()
	aacEntry := mp4ff.NewAudioSampleEntryBox("mp4a")
	aacEntry.ChannelCount = 2
	aacEntry.SampleRate = 48000
	aacEntry.AddChild(mp4ff.CreateEsdsBox([]byte{0x11, 0x90}))

	frag := make([][]byte, 8)
	for i := range frag {
		frag[i] = makeValidAACPacket(48, byte(i))
	}
	wire := buildFragmentedAudioStream(t, 48000, aacEntry, 1024, [][][]byte{frag}, 0, false)
	noopKey := func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}

	h := &recordingDecodedALACHandler{}
	res, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire), noopKey, ProgressiveDecryptOptions{
		VerifyInline: true,
	}, h)
	if err != nil {
		t.Fatalf("DecryptAudioSamples AAC: %v", err)
	}
	if res.Codec != "mp4a" || len(h.pcm) != 0 || h.onSamplesHit == 0 || len(h.rawSamples) != 8 {
		t.Fatalf("AAC fallback failed: codec=%s pcm=%d onSamplesHit=%d raw=%d", res.Codec, len(h.pcm), h.onSamplesHit, len(h.rawSamples))
	}
}

func TestDecodedALACSampleHandler_MultiChannelAndConcurrentPools(t *testing.T) {
	t.Parallel()
	// 1. Multi-channel (4ch) ALAC exercises non-pooled decoder & >2ch slab views.
	pkt4ch, err := os.ReadFile("testdata/apple-4ch.alac")
	if err != nil {
		t.Fatal(err)
	}
	params4ch := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           4,
		SampleRate:         44100,
	}
	frag4ch := make([][]byte, 16)
	for i := range frag4ch {
		frag4ch[i] = bytes.Clone(pkt4ch)
	}
	wire4ch, dec4ch := buildEncryptedALACTestWire(t, params4ch, 44100, [][][]byte{frag4ch})
	key4ch := func(int, bool) (SampleDecrypter, error) { return dec4ch, nil }
	want4ch, wantN, err := DecodeALACPacket(pkt4ch, params4ch)
	if err != nil {
		t.Fatal(err)
	}
	for _, workers := range []int{1, 4} {
		h := &recordingDecodedALACHandler{}
		res, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire4ch), key4ch, ProgressiveDecryptOptions{
			VerifyInline: true,
			ALACRepair:   ALACRepairConceal,
			Workers:      workers,
		}, h)
		if err != nil || !res.InlineVerify.Verified || res.InlineVerify.Err != nil {
			t.Fatalf("4ch w=%d: res=%+v err=%v", workers, res, err)
		}
		if len(h.pcm) != 16 {
			t.Fatalf("4ch w=%d: got %d packets, want 16", workers, len(h.pcm))
		}
		for i, frame := range h.pcm {
			if len(frame) != 4 {
				t.Fatalf("4ch pkt %d: got %d channels", i, len(frame))
			}
			for c := range 4 {
				if len(frame[c]) != wantN || !slices.Equal(frame[c], want4ch[c][:wantN]) {
					t.Fatalf("4ch pkt %d ch %d mismatch", i, c)
				}
			}
		}
	}

	// 2. Concurrent stereo streams share pooled decoders and slabs cleanly under -race.
	params2ch := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(64, 16, 0)
	clean2ch := buildTestEscapePacket(t, 16, 2, l0, r0, nil)
	frag2ch := make([][]byte, 24)
	for i := range frag2ch {
		frag2ch[i] = bytes.Clone(clean2ch)
	}
	wire2ch, dec2ch := buildEncryptedALACTestWire(t, params2ch, 44100, [][][]byte{frag2ch})
	key2ch := func(int, bool) (SampleDecrypter, error) { return dec2ch, nil }

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := &recordingDecodedALACHandler{}
			res, err := DecryptAudioSamples(context.Background(), bytes.NewReader(wire2ch), key2ch, ProgressiveDecryptOptions{
				VerifyInline: true,
				ALACRepair:   ALACRepairConceal,
				Workers:      4,
			}, h)
			if err != nil {
				errCh <- err
				return
			}
			if !res.InlineVerify.Verified || res.InlineVerify.Err != nil || len(h.pcm) != 24 {
				errCh <- errors.New("unexpected concurrent fused result")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
