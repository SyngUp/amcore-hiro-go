package subtitles

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func checkCuesInvariants(t *testing.T, cues []Cue) {
	t.Helper()
	for i, c := range cues {
		if c.Start < 0 {
			t.Fatalf("cue[%d] negative Start=%v", i, c.Start)
		}
		if c.End <= c.Start {
			t.Fatalf("cue[%d] End=%v <= Start=%v", i, c.End, c.Start)
		}
		if c.Text == "" {
			t.Fatalf("cue[%d] empty Text", i)
		}
		if i > 0 && c.Start < cues[i-1].Start {
			t.Fatalf("cues unsorted: [%d].Start=%v < [%d].Start=%v", i, c.Start, i-1, cues[i-1].Start)
		}
	}
}

func FuzzParseWebVTT(f *testing.F) {
	f.Add("WEBVTT\n\n00:00:01.000 --> 00:00:03.500\nHello <b>world</b> &amp; friends\n\n", int64(0), int64(0))
	f.Add("WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n1\n00:00:01.000 --> 00:00:04.000 align:middle\n\nApple blank line cue\n\n", int64(10*time.Second), int64(60*time.Second))
	f.Add("WEBVTT\nNOTE comment\nstill comment\n\nSTYLE\n::cue { color: white }\n\n00:00.500 --> 00:02.000\nLine 1\nLine 2\n", int64(-1), int64(0))
	f.Add("WEBVTT\n\n999999999999:00.000 --> 999999999999:05.000\nOverflow\n\n00:-1.-5 --> 00:02.000\nNeg\n", int64(0), int64(0))

	f.Fuzz(func(t *testing.T, body string, originNS, maxDurNS int64) {
		cues := ParseWebVTT(body)
		checkCuesInvariants(t, cues)
		if len(cues) > 0 {
			vtt := FormatWebVTT(cues)
			rt := ParseWebVTT(vtt)
			checkCuesInvariants(t, rt)
			_ = FormatSRT(cues)
		}

		var opts WebVTTOptions
		if originNS >= 0 {
			d := time.Duration(originNS)
			opts.MediaOrigin = &d
		}
		if maxDurNS > 0 {
			opts.MaxDuration = time.Duration(maxDurNS)
		}
		cues2 := ParseWebVTTWithOptions(body, opts)
		checkCuesInvariants(t, cues2)
	})
}

func makeFuzzCdatSample(pairs ...[2]byte) []byte {
	body := make([]byte, 0, len(pairs)*2)
	for _, p := range pairs {
		body = append(body, p[0], p[1])
	}
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], "cdat")
	copy(out[8:], body)
	return out
}

func FuzzCEA608AndSEI(f *testing.F) {
	// Valid H.264 SEI NAL carrying ATSC A/53 GA94 CC1 Pop-on caption ("HI" + EOC).
	ga94 := []byte{
		0xB5, 0x00, 0x31, 'G', 'A', '9', '4', 0x03,
		0x40 | 0x03, 0xFF,
		0xFC, 0x14, 0x20, // RCL
		0xFC, 'H', 'I', // text
		0xFC, 0x14, 0x2F, // EOC
	}
	seiPayload := append([]byte{0x04, byte(len(ga94))}, ga94...)
	avcNAL := append([]byte{0x06}, seiPayload...)
	avcSample := binary.BigEndian.AppendUint32(nil, uint32(len(avcNAL)))
	avcSample = append(avcSample, avcNAL...)

	hevcNAL := append([]byte{39 << 1, 0x01}, seiPayload...)
	hevcSample := binary.BigEndian.AppendUint32(nil, uint32(len(hevcNAL)))
	hevcSample = append(hevcSample, hevcNAL...)

	clcpSample := makeFuzzCdatSample([2]byte{0x14, 0x20}, [2]byte{'O', 'K'}, [2]byte{0x14, 0x2F})

	f.Add(avcSample, uint8(0))
	f.Add(hevcSample, uint8(1))
	f.Add(clcpSample, uint8(2))
	f.Add([]byte{0x06, 0xFF, 0xFF, 0x04, 0xFF, 0xFF}, uint8(0))
	f.Add([]byte(nil), uint8(0))

	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		nalLen := int(mode%4) + 1
		isHEVC := (mode & 4) != 0

		pairs := ExtractCC1FromSample(data, nalLen, isHEVC)
		for i, p := range pairs {
			if p[0] >= 0x80 || p[1] >= 0x80 || (p[0] == 0 && p[1] == 0) {
				t.Fatalf("ExtractCC1FromSample invalid pair[%d]=%x", i, p)
			}
		}
		nalPairs := ExtractCC1FromNALUnit(data, isHEVC)
		for i, p := range nalPairs {
			if p[0] >= 0x80 || p[1] >= 0x80 || (p[0] == 0 && p[1] == 0) {
				t.Fatalf("ExtractCC1FromNALUnit invalid pair[%d]=%x", i, p)
			}
		}
		clcpPairs := ExtractCC1FromClcpSample(data)
		for i, p := range clcpPairs {
			if p[0] >= 0x80 || p[1] >= 0x80 || (p[0] == 0 && p[1] == 0) {
				t.Fatalf("ExtractCC1FromClcpSample invalid pair[%d]=%x", i, p)
			}
		}

		// Also feed raw bytes directly as CC1 byte pairs to stress every CEA-608 state transition.
		var pkts []CEA608Packet
		for i := 0; i+1 < len(data) && len(pkts) < 512; i += 2 {
			pkts = append(pkts, CEA608Packet{
				PTS: time.Duration(len(pkts)) * 100 * time.Millisecond,
				Seq: len(pkts),
				B1:  data[i],
				B2:  data[i+1],
			})
		}
		cues := DecodeCEA608(pkts)
		checkCuesInvariants(t, cues)

		if len(pkts) > 0 {
			var col CC1Collector
			col.ObserveOriginWithDuration(0, 0, 2*time.Second, 10*time.Second)
			half := len(pkts) / 2
			checkCuesInvariants(t, col.Add(0, pkts[:half]))
			checkCuesInvariants(t, col.Add(2, pkts[half:]))
			checkCuesInvariants(t, col.ObserveOrigin(2, 4*time.Second, 14*time.Second))
		}
	})
}

func buildFuzzCLCPSeed(t testing.TB) (*mp4ff.InitSegment, []byte) {
	t.Helper()
	init := makeCLCPInit(t)

	frag := mp4ff.NewFragment()
	moof := &mp4ff.MoofBox{}
	moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})
	traf := &mp4ff.TrafBox{}
	traf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
	traf.AddChild(mp4ff.CreateTfdt(10000))
	trun := mp4ff.CreateTrun(1)
	trun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
	sample := makeFuzzCdatSample([2]byte{0x14, 0x20}, [2]byte{'H', 'I'}, [2]byte{0x14, 0x2F})
	trun.Samples = []mp4ff.Sample{{Dur: 1000, Size: uint32(len(sample))}}
	traf.AddChild(trun)
	moof.AddChild(traf)
	frag.AddChild(moof)
	mdat := &mp4ff.MdatBox{Data: sample}
	frag.AddChild(mdat)
	trun.DataOffset = int32(moof.Size() + 8)

	var validBuf bytes.Buffer
	if err := init.Encode(&validBuf); err != nil {
		t.Fatalf("init.Encode: %v", err)
	}
	if err := frag.Encode(&validBuf); err != nil {
		t.Fatalf("frag.Encode: %v", err)
	}
	return init, validBuf.Bytes()
}

func FuzzExtractFromMP4(f *testing.F) {
	// Seed with valid tx3g and clcp fMP4s plus hostile 64-bit box size wraparound.
	f.Add([]byte(nil))
	// 64-bit largesize mdat box wrapping pos+hdr.Size around uint64(0) at offset 8.
	wrapBox := []byte{
		0, 0, 0, 8, 'f', 'r', 'e', 'e',
		0, 0, 0, 1, 'm', 'd', 'a', 't', 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xf8,
	}
	f.Add(wrapBox)
	// Minimal ftyp + moov + moof + mdat with clcp track.
	init, validBytes := buildFuzzCLCPSeed(f)
	if pkts, err := ExtractFragmentCC1Packets(init, validBytes); err != nil || len(pkts) == 0 {
		f.Fatalf("valid clcp fuzz seed extracted (%d, %v), want >0 CC1 packets", len(pkts), err)
	}
	f.Add(validBytes)

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512<<10 {
			return
		}
		tracks, err := ExtractFromMP4(bytes.NewReader(data))
		if err == nil {
			for _, tr := range tracks {
				checkCuesInvariants(t, tr.Cues)
			}
		}
		_, _ = MP4PresentationOrigin(bytes.NewReader(data))
		_, _ = FragmentMediaOrigin(init, data)
		_, _ = ExtractFragmentCC1Packets(init, data)
	})
}

func TestRegressionMP4LargeSizeWraparound(t *testing.T) {
	t.Parallel()
	// 24-byte input: 8-byte free box followed by 64-bit largesize mdat whose
	// uint64 size wraps pos+hdr.Size back to 0 (previously caused infinite loop
	// in MP4PresentationOrigin/FragmentMediaOrigin and slice panic in decodeStandaloneFragments).
	wrapBox := []byte{
		0, 0, 0, 8, 'f', 'r', 'e', 'e',
		0, 0, 0, 1, 'm', 'd', 'a', 't', 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xf8,
	}
	if _, ok := MP4PresentationOrigin(bytes.NewReader(wrapBox)); ok {
		t.Fatal("MP4PresentationOrigin unexpectedly succeeded on malformed wrapBox")
	}
	init := makeCLCPInit(t)
	if _, ok := FragmentMediaOrigin(init, wrapBox); ok {
		t.Fatal("FragmentMediaOrigin unexpectedly succeeded on malformed wrapBox")
	}
	if pkts, err := ExtractFragmentCC1Packets(init, wrapBox); err != nil || len(pkts) != 0 {
		t.Fatalf("ExtractFragmentCC1Packets(wrapBox) = (%d, %v), want (0, nil)", len(pkts), err)
	}
}

func TestRegressionWebVTTTimestampOverflowAndNegative(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"00:-1.000", "00:00.-5", "00:00.+5", "999999999999:00.000"} {
		if d, ok := parseVTTTimestamp(raw); ok {
			t.Errorf("parseVTTTimestamp(%q) = %v, want false", raw, d)
		}
	}
	cues := NormalizeCues([]Cue{{Start: time.Duration(1<<63 - 10), End: 0, Text: "edge"}})
	checkCuesInvariants(t, cues)
}

func makeCLCPInit(t testing.TB) *mp4ff.InitSegment {
	t.Helper()
	init := mp4ff.NewMP4Init()
	init.AddChild(mp4ff.NewFtyp("isom", 0x200, []string{"isom"}))
	moov := mp4ff.NewMoovBox()
	moov.AddChild(mp4ff.CreateMvhd())
	trak := mp4ff.CreateEmptyTrak(1, 1000, "subt", "und")
	trak.Mdia.Hdlr.HandlerType = "clcp"
	c608Raw := []byte{0, 0, 0, 16, 'c', '6', '0', '8', 0, 0, 0, 0, 0, 0, 0, 1}
	c608, err := mp4ff.DecodeBox(0, bytes.NewReader(c608Raw))
	if err != nil {
		t.Fatalf("DecodeBox(c608): %v", err)
	}
	trak.Mdia.Minf.Stbl.Stsd.AddChild(c608)
	moov.AddChild(trak)
	mvex := mp4ff.NewMvexBox()
	mvex.AddChild(mp4ff.CreateTrex(1))
	moov.AddChild(mvex)
	init.AddChild(moov)
	return init
}

func TestRegressionFuzzCLCPSeedExtractsPackets(t *testing.T) {
	t.Parallel()
	init, validBytes := buildFuzzCLCPSeed(t)
	if got := trakHandler(init.Moov.Traks[0]); got != "clcp" {
		t.Fatalf("fuzz seed handler = %q, want \"clcp\"", got)
	}
	pkts, err := ExtractFragmentCC1Packets(init, validBytes)
	if err != nil {
		t.Fatalf("ExtractFragmentCC1Packets(valid seed): %v", err)
	}
	if len(pkts) == 0 {
		t.Fatal("ExtractFragmentCC1Packets(valid seed) extracted 0 CC1 packets, want > 0")
	}
}

func TestRegressionFragmentBaseDataOffsetNearMaxInt64(t *testing.T) {
	t.Parallel()
	init := makeCLCPInit(t)

	cases := []struct {
		name       string
		baseOff    uint64
		hasDataOff bool
		dataOff    int32
		sampleSize []uint32
	}{
		{"max_int64_rel_plus_size_overflow", math.MaxInt64, false, 0, []uint32{256}},
		{"uint64_above_max_int64", uint64(math.MaxInt64) + 128, false, 0, []uint32{16}},
		{"base_plus_data_offset_overflow", math.MaxInt64 - 8, true, 64, []uint32{16}},
		{"cursor_advance_overflow", math.MaxInt64 - 4, false, 0, []uint32{16, 16}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			frag := mp4ff.NewFragment()
			moof := &mp4ff.MoofBox{}
			moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})
			traf := &mp4ff.TrafBox{}
			traf.AddChild(&mp4ff.TfhdBox{
				TrackID:        1,
				Flags:          mp4ff.TfhdBaseDataOffsetPresentFlag,
				BaseDataOffset: tc.baseOff,
			})
			traf.AddChild(mp4ff.CreateTfdt(1000))
			trun := mp4ff.CreateTrun(1)
			trun.Flags = mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
			if tc.hasDataOff {
				trun.Flags |= mp4ff.TrunDataOffsetPresentFlag
				trun.DataOffset = tc.dataOff
			}
			for _, sz := range tc.sampleSize {
				trun.Samples = append(trun.Samples, mp4ff.Sample{Dur: 1000, Size: sz})
			}
			traf.AddChild(trun)
			moof.AddChild(traf)
			frag.AddChild(moof)
			frag.AddChild(&mp4ff.MdatBox{Data: make([]byte, 64)})

			var fragBuf bytes.Buffer
			if err := frag.Encode(&fragBuf); err != nil {
				t.Fatalf("frag.Encode: %v", err)
			}
			pkts, err := ExtractFragmentCC1Packets(init, fragBuf.Bytes())
			if err != nil {
				t.Fatalf("ExtractFragmentCC1Packets(%s): %v", tc.name, err)
			}
			if len(pkts) != 0 {
				t.Fatalf("ExtractFragmentCC1Packets(%s) = %d packets, want 0", tc.name, len(pkts))
			}
		})
	}
}

func TestRegressionMdatLargeSize16ByteParity(t *testing.T) {
	t.Parallel()
	init := makeCLCPInit(t)
	sample := makeFuzzCdatSample([2]byte{0x14, 0x20}, [2]byte{'H', 'I'}, [2]byte{0x14, 0x2F})

	buildFrag := func(largeSize bool) []byte {
		frag := mp4ff.NewFragment()
		moof := &mp4ff.MoofBox{}
		moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})
		traf := &mp4ff.TrafBox{}
		traf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
		traf.AddChild(mp4ff.CreateTfdt(10000))
		trun := mp4ff.CreateTrun(1)
		trun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
		trun.Samples = []mp4ff.Sample{{Dur: 1000, Size: uint32(len(sample))}}
		traf.AddChild(trun)
		moof.AddChild(traf)
		frag.AddChild(moof)
		mdat := &mp4ff.MdatBox{Data: sample, LargeSize: largeSize}
		frag.AddChild(mdat)
		trun.DataOffset = int32(moof.Size() + mdat.HeaderSize())
		var buf bytes.Buffer
		if err := frag.Encode(&buf); err != nil {
			t.Fatalf("frag.Encode(large=%v): %v", largeSize, err)
		}
		return buf.Bytes()
	}

	pkts8, err := ExtractFragmentCC1Packets(init, buildFrag(false))
	if err != nil {
		t.Fatalf("ExtractFragmentCC1Packets(8B mdat): %v", err)
	}
	if len(pkts8) == 0 {
		t.Fatal("8B mdat extracted 0 CC1 packets")
	}
	pkts16, err := ExtractFragmentCC1Packets(init, buildFrag(true))
	if err != nil {
		t.Fatalf("ExtractFragmentCC1Packets(16B mdat): %v", err)
	}
	if !slices.Equal(pkts16, pkts8) {
		t.Fatalf("16B mdat packets = %+v, want parity with 8B mdat %+v", pkts16, pkts8)
	}
}
