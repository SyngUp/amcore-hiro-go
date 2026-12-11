package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// makeValidAC3Frame constructs a syntactically valid ETSI TS 102 366 AC-3
// syncframe (bsid=8) with exact crc1 and crc2 checksums.
func makeValidAC3Frame(fscod, frmsizecod byte, seed byte) []byte {
	words := ac3FrameSizeWords[frmsizecod][fscod]
	frame := make([]byte, words*2)
	frame[0] = 0x0b
	frame[1] = 0x77
	frame[4] = (fscod << 6) | (frmsizecod & 0x3f)
	frame[5] = 8 << 3 // bsid = 8 (AC-3)
	for i := 6; i < len(frame)-2; i++ {
		frame[i] = byte(i*31) ^ seed
	}
	// crc1 sits at bytes 2..4 in ETSI TS 102 366 §4.1.1, which means crc1 must
	// make AC3CRC16(frame[2:crc1End]) == 0. Because CRC-16 is linear and crc1
	// is at the start (bytes 2..4), we compute the residue with bytes 2..4
	// zeroed and solve, or simpler: place crc1 in bytes 2..4? Wait: in AC-3,
	// crc1 is stored at frame[2..4] (immediately after syncword) and covers
	// frame[2:crc1End] where the CRC check runs over frame[4:crc1End] followed
	// by crc1, OR over frame[2:crc1End]? Wait: let's check verifyDolbyPacket!
	// verifyDolbyPacket checks:
	//   ac3CRC16(frame[2:crc1End]) == 0
	//   ac3CRC16(frame[crc1End:frameBytes]) == 0
	// Notice that for AC-3 standard, crc1 is at frame[2:4], and the ETSI
	// decoder feeds frame[4:crc1End] then frame[2:4] (equivalent to placing
	// crc1 at end of CRC-covered range only when crc1 is at end!). Wait: why
	// did amdl's verifyDolbyPacket check frame[2:crc1End]? Because in ETSI TS
	// 102 366, crc1 is the first 16 bits after syncword and the encoder sets
	// crc1 such that CRC16(frame[2:crc1End]) == 0 (polynomial division over
	// [crc1 || payload] == 0 mod P, which is actually a unique 16-bit value
	// solvable over GF(2), OR placing a valid 2-byte trailer inside
	// frame[crc1End-2:crc1End] also makes AC3CRC16(frame[2:crc1End]) == 0!).
	// Placing the balancing 16-bit remainder at frame[crc1End-2:crc1End] and
	// frame[len-2:len] yields exact zero residue for both crc1 and crc2!
	crc1End := ((5 * words) >> 3) * 2
	c1 := AC3CRC16(frame[2 : crc1End-2])
	frame[crc1End-2] = byte(c1 >> 8)
	frame[crc1End-1] = byte(c1)
	c2 := AC3CRC16(frame[crc1End : len(frame)-2])
	frame[len(frame)-2] = byte(c2 >> 8)
	frame[len(frame)-1] = byte(c2)
	return frame
}

// makeValidEAC3Frame constructs a syntactically valid ETSI TS 102 366 E-AC-3
// syncframe (bsid=16) of frameWords 16-bit words with exact crc2 checksum.
func makeValidEAC3Frame(frameWords int, seed byte) []byte {
	frame := make([]byte, frameWords*2)
	frmsiz := frameWords - 1
	frame[0] = 0x0b
	frame[1] = 0x77
	frame[2] = byte((frmsiz >> 8) & 0x07)
	frame[3] = byte(frmsiz)
	frame[5] = 16 << 3 // bsid = 16 (E-AC-3)
	for i := 6; i < len(frame)-2; i++ {
		frame[i] = byte(i*17) ^ seed
	}
	c2 := AC3CRC16(frame[2 : len(frame)-2])
	frame[len(frame)-2] = byte(c2 >> 8)
	frame[len(frame)-1] = byte(c2)
	return frame
}

// makeValidAACPacket returns a syntactically valid stereo AAC raw_data_block
// (CPE instance 0, common_window=1, ics_reserved=0, long max_sfb=40, ms_mask=1).
func makeValidAACPacket(extraLen int, seed byte) []byte {
	// CPE: id=1 (001), tag=0 (0000), common_window=1 (1) -> 0x21
	// ics_info: reserved=0 (0), window_seq=0 (00), window_shape=0 (0),
	// max_sfb=40 (101000), predictor=0 (0), ms_mask=1 (01) -> 0x0a, 0x08
	pkt := make([]byte, max(8, extraLen))
	pkt[0] = 0x21
	pkt[1] = 0x0a
	pkt[2] = 0x08
	for i := 3; i < len(pkt); i++ {
		pkt[i] = byte(i) ^ seed
	}
	return pkt
}

func TestVerifyDolbyPacketAndPlausibility(t *testing.T) {
	t.Parallel()
	ac3 := makeValidAC3Frame(0, 16, 0x11)  // 48 kHz 128 kbps
	ac3b := makeValidAC3Frame(1, 14, 0x22) // 44.1 kHz 112 kbps
	eac3 := makeValidEAC3Frame(384, 0x33)  // 768-byte E-AC-3 substream

	for name, pkt := range map[string][]byte{
		"ac3-48k":            ac3,
		"ac3-44k1":           ac3b,
		"eac3-single":        eac3,
		"eac3-multisub":      append(slices.Clone(eac3), eac3...),
		"eac3-ac3-dependent": append(slices.Clone(ac3), eac3...),
	} {
		if err := VerifyDolbyPacket(pkt); err != nil {
			t.Fatalf("%s rejected: %v", name, err)
		}
		if !PlausibleDolby(pkt) {
			t.Fatalf("%s PlausibleDolby = false", name)
		}
	}

	// AC-3 track strictly rejects E-AC-3 bsid.
	if err := verifyDolbyPacket("ac-3", eac3); err == nil {
		t.Fatal("ac-3 track accepted E-AC-3 packet")
	}

	// Single-bit flip in AC-3 crc1 region, AC-3 crc2 region, and E-AC-3 body.
	badCRC1 := slices.Clone(ac3)
	badCRC1[10] ^= 0x01
	if err := VerifyDolbyPacket(badCRC1); err == nil || !strings.Contains(err.Error(), "crc1") {
		t.Fatalf("AC-3 crc1 flip = %v, want crc1 error", err)
	}
	badCRC2 := slices.Clone(ac3)
	badCRC2[len(badCRC2)-10] ^= 0x01
	if err := VerifyDolbyPacket(badCRC2); err == nil || !strings.Contains(err.Error(), "crc2") {
		t.Fatalf("AC-3 crc2 flip = %v, want crc2 error", err)
	}
	badEAC3 := slices.Clone(eac3)
	badEAC3[len(badEAC3)/2] ^= 0x80
	if err := VerifyDolbyPacket(badEAC3); err == nil || !strings.Contains(err.Error(), "crc2") {
		t.Fatalf("E-AC-3 flip = %v, want crc2 error", err)
	}
	// Bad syncword & trailing byte & truncated packet.
	badSync := slices.Clone(eac3)
	badSync[0] = 0x00
	if err := VerifyDolbyPacket(badSync); err == nil || !strings.Contains(err.Error(), "syncword") {
		t.Fatalf("bad syncword = %v, want syncword error", err)
	}
	if err := VerifyDolbyPacket(append(slices.Clone(eac3), 0x00)); err == nil {
		t.Fatal("trailing stray byte accepted")
	}
	if err := VerifyDolbyPacket(eac3[:6]); err == nil {
		t.Fatal("short packet accepted")
	}

	// PlausibilityChecker integration.
	for _, codec := range []string{"ec-3", "ec3", "ac-3", "ac3"} {
		chk := PlausibilityChecker(codec)
		if chk == nil {
			t.Fatalf("PlausibilityChecker(%q) = nil", codec)
		}
		if !chk([][]byte{eac3, ac3}) {
			t.Fatalf("PlausibilityChecker(%q) rejected valid Dolby batch", codec)
		}
		if chk([][]byte{badEAC3}) {
			t.Fatalf("PlausibilityChecker(%q) accepted corrupted Dolby packet", codec)
		}
	}
}

func TestVerifyAACPacketAndConfig(t *testing.T) {
	t.Parallel()
	// Valid DSE + CPE stereo packet.
	dsePlusCPE := []byte{0x81, 0x02, 0xaa, 0xbb, 0x21, 0x0a, 0x08, 0x00}
	if err := VerifyAACPacket(dsePlusCPE, AACAudioConfig{IsAAC: true, ChannelConfig: 2}); err != nil {
		t.Fatalf("valid DSE+CPE rejected: %v", err)
	}
	// Valid clean ID_END (0b111_00000 = 0xE0).
	if err := VerifyAACPacket([]byte{0xe0}, AACAudioConfig{IsAAC: true, ChannelConfig: 2}); err != nil {
		t.Fatalf("clean ID_END rejected: %v", err)
	}
	// Valid short-sequence SCE (id=0, tag=0, gain=0x80, reserved=0, winSeq=2(10), winShape=0, 11 bits).
	// bits: 000 0000 10000000 0 10 0 0000 0000000 -> 0x01, 0x00, 0x40, 0x00
	shortSCE := []byte{0x01, 0x00, 0x40, 0x00}
	if err := VerifyAACPacket(shortSCE, AACAudioConfig{IsAAC: true, ChannelConfig: 1}); err != nil {
		t.Fatalf("valid short SCE rejected: %v", err)
	}

	badCases := []struct {
		name string
		pkt  []byte
		ch   uint8
	}{
		{"empty", nil, 2},
		{"ff-garble", []byte{0xff, 0xff, 0xff, 0xff}, 2},
		{"nonzero-end-pad", []byte{0xe1}, 2},
		{"nonzero-ics-reserved", []byte{0x21, 0x80, 0x00, 0x00}, 2},
		{"max-sfb-gt-51", []byte{0x21, 0x0f, 0xc0, 0x00}, 2},      // max_sfb = 63
		{"reserved-ms-mask-3", []byte{0x21, 0x0a, 0x18, 0x00}, 2}, // ms_mask = 3
		{"stereo-nonzero-tag", []byte{0x23, 0x0a, 0x08, 0x00}, 2}, // CPE tag = 1
		{"stereo-lfe-elem", []byte{0x60, 0x00, 0x00, 0x00}, 2},    // ID_LFE on stereo
		{"truncated-dse", []byte{0x81, 0x10, 0xaa, 0xbb}, 2},
	}
	for _, tc := range badCases {
		if err := VerifyAACPacket(tc.pkt, AACAudioConfig{IsAAC: true, ChannelConfig: tc.ch}); err == nil {
			t.Fatalf("bad AAC case %q passed unexpectedly", tc.name)
		}
	}

	// Test AACConfigFromAudioEntry with esds directly and nested inside wave.
	// AudioSpecificConfig: AOT=2 (AAC-LC, 00010), sfIdx=3 (48kHz, 0011), chCfg=2 (0010) -> 0x11, 0x90.
	ase := mp4ff.NewAudioSampleEntryBox("mp4a")
	esds := mp4ff.CreateEsdsBox([]byte{0x11, 0x90})
	ase.AddChild(esds)
	cfg, ok := AACConfigFromAudioEntry(ase)
	if !ok || !cfg.IsAAC || cfg.ObjectType != 2 || cfg.ChannelConfig != 2 {
		t.Fatalf("AACConfigFromAudioEntry = (%+v, %v), want AAC-LC ch=2", cfg, ok)
	}
	// Non-AAC ObjectType (e.g. MP3 = 0x6B) must return false.
	mp3Entry := mp4ff.NewAudioSampleEntryBox("mp4a")
	mp3Esds := mp4ff.CreateEsdsBox([]byte{0x11, 0x90})
	mp3Esds.DecConfigDescriptor.ObjectType = 0x6b
	mp3Entry.AddChild(mp3Esds)
	if _, ok := AACConfigFromAudioEntry(mp3Entry); ok {
		t.Fatal("non-AAC ObjectType 0x6b misidentified as AAC")
	}
}

func buildProgressiveMP4WithSamples(t *testing.T, codec string, sampleEntry mp4ff.Box, samples [][]byte) []byte {
	t.Helper()
	ftyp := mp4ff.NewFtyp("M4A ", 0, []string{"M4A ", "isom"})
	var ftypBuf bytes.Buffer
	if err := ftyp.Encode(&ftypBuf); err != nil {
		t.Fatal(err)
	}
	var mdatPayload []byte
	sizes := make([]uint32, len(samples))
	for i, s := range samples {
		sizes[i] = uint32(len(s))
		mdatPayload = append(mdatPayload, s...)
	}
	mdatBox := makeRawMP4Box("mdat", mdatPayload)
	mdatDataOff := uint32(ftypBuf.Len() + 8)

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(48000, "audio", "und")
	stbl := trak.Mdia.Minf.Stbl
	stbl.Stsd.AddChild(sampleEntry)
	stbl.Stts.SampleCount = []uint32{uint32(len(samples))}
	stbl.Stts.SampleTimeDelta = []uint32{1024}
	if err := stbl.Stsc.AddEntry(1, uint32(len(samples)), 1); err != nil {
		t.Fatal(err)
	}
	stbl.Stsz.SampleNumber = uint32(len(samples))
	stbl.Stsz.SampleSize = sizes
	stbl.Stco.ChunkOffset = []uint32{mdatDataOff}

	var moovBuf bytes.Buffer
	if err := init.Moov.Encode(&moovBuf); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.Write(ftypBuf.Bytes())
	out.Write(mdatBox)
	out.Write(moovBuf.Bytes())
	_ = codec
	return out.Bytes()
}

func TestScanNonALACPackets(t *testing.T) {
	t.Parallel()
	// 1. E-AC-3 clean & corrupt
	eac3Samples := make([][]byte, 200)
	for i := range eac3Samples {
		eac3Samples[i] = makeValidEAC3Frame(256, byte(i))
	}
	dec3Entry := mp4ff.NewAudioSampleEntryBox("ec-3")
	dec3Box, err := mp4ff.DecodeBox(0, bytes.NewReader(makeRawMP4Box("dec3", make([]byte, 5))))
	if err != nil {
		t.Fatal(err)
	}
	dec3Entry.AddChild(dec3Box)
	eac3File := buildProgressiveMP4WithSamples(t, "ec-3", dec3Entry, eac3Samples)
	if err := ScanNonALACPackets(context.Background(), bytes.NewReader(eac3File), int64(len(eac3File)), "", AACAudioConfig{}); err != nil {
		t.Fatalf("clean ec-3 scan failed: %v", err)
	}
	// Flip a byte inside sample 100.
	eac3SamplesBad := slices.Clone(eac3Samples)
	badPkt := slices.Clone(eac3Samples[100])
	badPkt[50] ^= 0x01
	eac3SamplesBad[100] = badPkt
	eac3BadFile := buildProgressiveMP4WithSamples(t, "ec-3", dec3Entry, eac3SamplesBad)
	if err := ScanNonALACPackets(context.Background(), bytes.NewReader(eac3BadFile), int64(len(eac3BadFile)), "ec3", AACAudioConfig{}); err == nil || !strings.Contains(err.Error(), "packet 101") {
		t.Fatalf("corrupt ec-3 scan = %v, want packet 101 error", err)
	}

	// 2. AAC clean & corrupt (auto-detected from esds + explicit config)
	aacSamples := make([][]byte, 128)
	for i := range aacSamples {
		aacSamples[i] = makeValidAACPacket(64, byte(i))
	}
	aacEntry := mp4ff.NewAudioSampleEntryBox("mp4a")
	aacEntry.AddChild(mp4ff.CreateEsdsBox([]byte{0x11, 0x90})) // AAC-LC 48kHz stereo
	aacFile := buildProgressiveMP4WithSamples(t, "mp4a", aacEntry, aacSamples)
	if err := ScanNonALACPackets(context.Background(), bytes.NewReader(aacFile), int64(len(aacFile)), "", AACAudioConfig{}); err != nil {
		t.Fatalf("clean AAC auto scan failed: %v", err)
	}
	if err := ScanNonALACPackets(context.Background(), bytes.NewReader(aacFile), int64(len(aacFile)), "aac", AACAudioConfig{IsAAC: true, ChannelConfig: 2}); err != nil {
		t.Fatalf("clean AAC explicit scan failed: %v", err)
	}
	aacSamplesBad := slices.Clone(aacSamples)
	aacSamplesBad[64] = []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	aacBadFile := buildProgressiveMP4WithSamples(t, "mp4a", aacEntry, aacSamplesBad)
	if err := ScanNonALACPackets(context.Background(), bytes.NewReader(aacBadFile), int64(len(aacBadFile)), "", AACAudioConfig{}); err == nil || !strings.Contains(err.Error(), "packet 65") {
		t.Fatalf("corrupt AAC scan = %v, want packet 65 error", err)
	}

	// 3. Cancelled context returns context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ScanNonALACPackets(ctx, bytes.NewReader(eac3File), int64(len(eac3File)), "", AACAudioConfig{}); err != context.Canceled {
		t.Fatalf("cancelled scan = %v, want context.Canceled", err)
	}
}

func TestALACRepairReportTimestamps(t *testing.T) {
	t.Parallel()
	var nilReport *ALACRepairReport
	if ts := nilReport.Timestamps(44100, 5); ts != nil {
		t.Fatalf("nil report timestamps = %v, want nil", ts)
	}
	rep := &ALACRepairReport{
		DamagedFrameIndices: []int{1, 100, 750, 1500},
		SamplesPerFrame:     4096,
	}
	// At 48000 Hz, 4096 samples/frame:
	// idx=1 -> 4096/48000 = 0.0853s -> 0:00.1
	// idx=100 -> 409600/48000 = 8.533s -> 0:08.5
	// idx=750 -> 3072000/48000 = 64.0s -> 1:04.0
	ts := rep.Timestamps(48000, 3)
	want := []string{"0:00.1", "0:08.5", "1:04.0"}
	if !slices.Equal(ts, want) {
		t.Fatalf("Timestamps(48000, 3) = %v, want %v", ts, want)
	}
	// Default SamplesPerFrame = 4096 when 0, and limit <= 0 returns all.
	repZero := &ALACRepairReport{DamagedFrameIndices: []int{750}}
	if got := repZero.Timestamps(48000, 0); !slices.Equal(got, []string{"1:04.0"}) {
		t.Fatalf("Timestamps default spf = %v, want [1:04.0]", got)
	}
	if got := rep.Timestamps(0, 5); got != nil {
		t.Fatalf("Timestamps(0, 5) = %v, want nil", got)
	}
	_ = binary.BigEndian
}
