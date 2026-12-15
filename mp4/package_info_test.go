package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func buildTestMoovWithPackageInfo(mvhdVersion byte, creationSecs uint64, swrePayload []byte) []byte {
	var mvhdPayload []byte
	if mvhdVersion == 1 {
		mvhdPayload = make([]byte, 32)
		mvhdPayload[0] = 1
		binary.BigEndian.PutUint64(mvhdPayload[4:12], creationSecs)
	} else {
		mvhdPayload = make([]byte, 20)
		binary.BigEndian.PutUint32(mvhdPayload[4:8], uint32(creationSecs))
	}
	children := makeRawMP4Box("mvhd", mvhdPayload)
	if swrePayload != nil {
		swre := makeRawMP4Box("swre", swrePayload)
		children = append(children, makeRawMP4Box("udta", swre)...)
	}
	return makeRawMP4Box("moov", children)
}

func TestExtractAndReadPackageInfo(t *testing.T) {
	t.Parallel()

	wantTime := time.Date(2024, 5, 12, 8, 30, 0, 0, time.UTC)
	macSecs := uint64(wantTime.Unix() + macEpochUnixOffset)

	cases := []struct {
		name         string
		mvhdVersion  byte
		creationSecs uint64
		swre         []byte
		wantTime     time.Time
		wantPackager string
	}{
		{
			name:         "v0_fullbox_swre",
			mvhdVersion:  0,
			creationSecs: macSecs,
			swre:         append([]byte{0, 0, 0, 0, 0x55, 0xC4}, []byte("Apple Core Media 1.25.36.42\x00")...),
			wantTime:     wantTime,
			wantPackager: "Apple Core Media 1.25.36.42",
		},
		{
			name:         "v1_compact_und_swre",
			mvhdVersion:  1,
			creationSecs: macSecs,
			swre:         append([]byte{0x55, 0xC4}, []byte("1.25.36.42")...),
			wantTime:     wantTime,
			wantPackager: "1.25.36.42",
		},
		{
			name:         "plain_ascii_swre_not_stripped",
			mvhdVersion:  0,
			creationSecs: 0,
			swre:         []byte("ApplePackager 2.0\x00"),
			wantTime:     time.Time{},
			wantPackager: "ApplePackager 2.0",
		},
		{
			name:         "no_udta",
			mvhdVersion:  0,
			creationSecs: macSecs,
			swre:         nil,
			wantTime:     wantTime,
			wantPackager: "",
		},
		{
			name:         "invalid_utf8_swre_ignored",
			mvhdVersion:  0,
			creationSecs: 0,
			swre:         []byte{0, 0, 0, 0, 0x55, 0xC4, 0xff, 0xfe},
			wantTime:     time.Time{},
			wantPackager: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			moov := buildTestMoovWithPackageInfo(tc.mvhdVersion, tc.creationSecs, tc.swre)
			got := ExtractPackageInfo(moov)
			if !got.PackagedAt.Equal(tc.wantTime) || got.Packager != tc.wantPackager {
				t.Fatalf("ExtractPackageInfo = %+v, want time=%v packager=%q", got, tc.wantTime, tc.wantPackager)
			}

			ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42"))
			fileBytes := append(ftyp, moov...)
			fileBytes = append(fileBytes, makeRawMP4Box("mdat", []byte{1, 2, 3, 4})...)
			readGot, err := ReadPackageInfo(bytes.NewReader(fileBytes), int64(len(fileBytes)))
			if err != nil {
				t.Fatalf("ReadPackageInfo: %v", err)
			}
			if !readGot.PackagedAt.Equal(tc.wantTime) || readGot.Packager != tc.wantPackager {
				t.Fatalf("ReadPackageInfo = %+v, want time=%v packager=%q", readGot, tc.wantTime, tc.wantPackager)
			}
		})
	}
}

func TestRepairALACReportVerdictsAndPackageInfo(t *testing.T) {
	t.Parallel()

	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         24,
		Channels:           2,
		SampleRate:         96000,
	}
	makeEscape := func(tail4 [4]byte) []byte {
		pkt := make([]byte, 388) // 23 + 64*2*24 = 3095 bits -> 387 bytes + 1 -> 388 bytes
		pkt[0] = 0x20            // CPE
		pkt[2] = 0x02            // notCompressed=1 (bit 22)
		copy(pkt[len(pkt)-4:], tail4[:])
		return pkt
	}
	clean := makeEscape([4]byte{0x00, 0x00, 0x01, 0xC0})
	noEnd := makeEscape([4]byte{0x10, 0x40, 0x00, 0x00})
	hidden := makeEscape([4]byte{0xab, 0xcd, 0x01, 0xFD})

	raw := minimalALACMP4WithParams(params, [][]byte{clean, noEnd, hidden})
	// minimalALACMP4WithParams leaves SampleRate at 0; verify BitDepth is read
	// and also verify a full cookie with SampleRate + mvhd/swre.
	_, report, err := RepairALAC(raw)
	if err != nil {
		t.Fatalf("RepairALAC: %v", err)
	}
	if report.EscapeFrames != 3 || report.DamagedEscapeFrames != 2 || report.InvisibleDamagedFrames != 1 || report.OversizeFrames != 0 {
		t.Fatalf("counts = %+v, want escape=3 damaged=2 invisible=1 oversize=0", report)
	}
	if report.BitDepth != 24 {
		t.Fatalf("BitDepth = %d, want 24", report.BitDepth)
	}
	wantFrames := []ALACDamagedFrame{
		{Index: 2, Verdict: ALACVerdictNoEnd},
		{Index: 3, Verdict: ALACVerdictHidden},
	}
	if !slices.Equal(report.DamagedFrames, wantFrames) {
		t.Fatalf("DamagedFrames = %+v, want %+v", report.DamagedFrames, wantFrames)
	}
}

func TestProgressiveMuxerReportsVerdictsAndPackageInfo(t *testing.T) {
	t.Parallel()

	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         16,
		Channels:           2,
		SampleRate:         44100,
	}
	makeEscape := func(tail4 [4]byte) []byte {
		pkt := make([]byte, 260) // 23 + 64*2*16 = 2071 bits + 3 = 2074 -> 260 bytes
		pkt[0] = 0x20
		pkt[2] = 0x02
		copy(pkt[len(pkt)-4:], tail4[:])
		return pkt
	}
	clean := makeEscape([4]byte{0x00, 0x00, 0x01, 0xC0})
	noEnd := makeEscape([4]byte{0x10, 0x40, 0x00, 0x00})
	hidden := makeEscape([4]byte{0x12, 0x34, 0x01, 0xFD})

	wantTime := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	initSeg := buildClearALACInitSegment(t, params)
	initSeg.Moov.Mvhd.CreationTime = uint64(wantTime.Unix() + macEpochUnixOffset)
	swrePayload := append([]byte{0, 0, 0, 0, 0x55, 0xC4}, []byte("ApplePack 1.25.36\x00")...)
	swreBox := mp4ff.CreateUnknownBox("swre", uint64(8+len(swrePayload)), swrePayload)
	udta := &mp4ff.UdtaBox{}
	udta.AddChild(swreBox)
	initSeg.Moov.AddChild(udta)

	var stream bytes.Buffer
	if err := initSeg.Encode(&stream); err != nil {
		t.Fatalf("encode init: %v", err)
	}
	frag := buildClearFragment(t, 1, 1, 0, 64, [][]byte{clean, noEnd, hidden})
	if err := frag.Encode(&stream); err != nil {
		t.Fatalf("encode frag: %v", err)
	}

	out := &memWriteSeeker{}
	res, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(stream.Bytes()), out, clearKeySource, ProgressiveDecryptOptions{
		VerifyInline: true,
		ALACRepair:   ALACRepairTerminatorsOnly,
	})
	if err != nil {
		t.Fatalf("DecryptToProgressiveM4A: %v", err)
	}
	rep := res.InlineVerify.ALACReport
	if rep == nil {
		t.Fatalf("expected non-nil ALACReport, got %+v", res.InlineVerify)
	}
	if rep.EscapeFrames != 3 || rep.DamagedEscapeFrames != 2 || rep.InvisibleDamagedFrames != 1 || rep.TotalPackets != 3 {
		t.Fatalf("counts = %+v", rep)
	}
	if rep.BitDepth != 16 || rep.SampleRate != 44100 {
		t.Fatalf("format = %d/%d, want 16/44100", rep.BitDepth, rep.SampleRate)
	}
	if !rep.PackagedAt.Equal(wantTime) || rep.Packager != "ApplePack 1.25.36" {
		t.Fatalf("package info = (%v, %q), want (%v, %q)", rep.PackagedAt, rep.Packager, wantTime, "ApplePack 1.25.36")
	}
	wantFrames := []ALACDamagedFrame{
		{Index: 2, Verdict: ALACVerdictNoEnd},
		{Index: 3, Verdict: ALACVerdictHidden},
	}
	if !slices.Equal(rep.DamagedFrames, wantFrames) {
		t.Fatalf("DamagedFrames = %+v, want %+v", rep.DamagedFrames, wantFrames)
	}
}

type noopDecrypter struct{}

func (noopDecrypter) DecryptSample([]byte, SampleEncryption) error { return nil }

func clearKeySource(int, bool) (SampleDecrypter, error) { return noopDecrypter{}, nil }

func buildClearALACInitSegment(t *testing.T, p ALACParams) *mp4ff.InitSegment {
	t.Helper()
	cookie := make([]byte, 28)
	binary.BigEndian.PutUint32(cookie[4:8], p.MaxSamplesPerFrame)
	cookie[9] = p.SampleSize
	cookie[10] = 40
	cookie[11] = 10
	cookie[12] = 14
	cookie[13] = p.Channels
	binary.BigEndian.PutUint16(cookie[14:16], 255)
	binary.BigEndian.PutUint32(cookie[24:28], p.SampleRate)
	alacBox := mp4ff.CreateUnknownBox("alac", uint64(8+len(cookie)), cookie)
	entry := mp4ff.CreateAudioSampleEntryBox("alac", uint16(p.Channels), uint16(p.SampleSize), uint16(p.SampleRate), alacBox)

	stsd := mp4ff.NewStsdBox()
	stsd.AddChild(entry)
	stbl := mp4ff.NewStblBox()
	stbl.AddChild(stsd)
	stbl.AddChild(&mp4ff.SttsBox{})
	stbl.AddChild(&mp4ff.StscBox{})
	stbl.AddChild(&mp4ff.StszBox{})
	stbl.AddChild(&mp4ff.StcoBox{})
	dinf := &mp4ff.DinfBox{}
	dinf.AddChild(mp4ff.CreateDref())
	minf := mp4ff.NewMinfBox()
	minf.AddChild(&mp4ff.SmhdBox{})
	minf.AddChild(dinf)
	minf.AddChild(stbl)
	hdlr, err := mp4ff.CreateHdlr("soun")
	if err != nil {
		t.Fatalf("CreateHdlr: %v", err)
	}
	mdia := mp4ff.NewMdiaBox()
	mdia.AddChild(&mp4ff.MdhdBox{Timescale: p.SampleRate, Language: 0x55c4})
	mdia.AddChild(hdlr)
	mdia.AddChild(minf)
	trak := mp4ff.NewTrakBox()
	trak.AddChild(&mp4ff.TkhdBox{TrackID: 1})
	trak.AddChild(mdia)
	mvex := mp4ff.NewMvexBox()
	mvex.AddChild(&mp4ff.TrexBox{TrackID: 1, DefaultSampleDescriptionIndex: 1, DefaultSampleDuration: p.MaxSamplesPerFrame})
	moov := mp4ff.NewMoovBox()
	moov.AddChild(&mp4ff.MvhdBox{Timescale: p.SampleRate, NextTrackID: 2})
	moov.AddChild(trak)
	moov.AddChild(mvex)

	initSeg := mp4ff.NewMP4Init()
	initSeg.AddChild(mp4ff.NewFtyp("iso5", 512, []string{"iso5", "mp41"}))
	initSeg.AddChild(moov)
	return initSeg
}

func buildClearFragment(t *testing.T, trackID, seqNum uint32, baseTime uint64, sampleDur uint32, samples [][]byte) *mp4ff.Fragment {
	t.Helper()
	frag, err := mp4ff.CreateFragment(seqNum, trackID)
	if err != nil {
		t.Fatalf("CreateFragment: %v", err)
	}
	for _, s := range samples {
		frag.AddFullSample(mp4ff.FullSample{
			Sample: mp4ff.Sample{
				Dur:  sampleDur,
				Size: uint32(len(s)),
			},
			DecodeTime: baseTime,
			Data:       s,
		})
		baseTime += uint64(sampleDur)
	}
	return frag
}
