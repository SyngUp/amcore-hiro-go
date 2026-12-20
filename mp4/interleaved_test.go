package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// buildSyntheticMP4Track constructs a minimal but ISO-compliant single-track
// progressive MP4 or fragmented fMP4 in memory for deterministic unit testing.
type syntheticTrackSpec struct {
	handlerType string // "vide" or "soun"
	codec       string // e.g. "avc1", "dvh1", "mp4a", "ec-3"
	timescale   uint32
	movieTS     uint32
	width       uint32 // 16.16
	height      uint32 // 16.16
	matrix      [36]byte
	extraBoxes  [][]byte // extra boxes appended inside sample entry (avcC, hvcC, dvcC, dvvC, colr, pasp, btrt, esds, dec3, etc.)
	elst        []parsedElstEntry
	fragmented  bool
	fragSize    int // samples per fragment when fragmented
	firstTFDT   uint64
	samples     []syntheticSample
}

type syntheticSample struct {
	data     []byte
	duration uint32
	cts      int64
	isSync   bool
}

func makeTestBox(typ string, payload []byte) []byte {
	return makeRawMP4Box(typ, payload)
}

func makeSyntheticSampleEntry(spec syntheticTrackSpec) []byte {
	var body []byte
	if spec.handlerType == "vide" {
		// VisualSampleEntry: 6 reserved + 2 data_ref_idx + 16 pre_def/reserved + 2 width + 2 height +
		// 4 horiz_res + 4 vert_res + 4 reserved + 2 frame_count + 32 compressor + 2 depth + 2 pre_def = 78 bytes
		body = make([]byte, 78)
		binary.BigEndian.PutUint16(body[6:8], 1)
		binary.BigEndian.PutUint16(body[24:26], uint16(spec.width>>16))
		binary.BigEndian.PutUint16(body[26:28], uint16(spec.height>>16))
		binary.BigEndian.PutUint32(body[28:32], 0x00480000)
		binary.BigEndian.PutUint32(body[32:36], 0x00480000)
		binary.BigEndian.PutUint16(body[40:42], 1)
		binary.BigEndian.PutUint16(body[74:76], 0x0018)
		binary.BigEndian.PutUint16(body[76:78], 0xFFFF)
	} else {
		// AudioSampleEntry: 6 reserved + 2 data_ref_idx + 8 reserved + 2 ch + 2 sample_size + 4 reserved + 4 sample_rate = 28 bytes
		body = make([]byte, 28)
		binary.BigEndian.PutUint16(body[6:8], 1)
		binary.BigEndian.PutUint16(body[16:18], 2)
		binary.BigEndian.PutUint16(body[18:20], 16)
		binary.BigEndian.PutUint32(body[24:28], spec.timescale<<16)
	}
	for _, extra := range spec.extraBoxes {
		body = append(body, extra...)
	}
	return makeTestBox(spec.codec, body)
}

func makeSyntheticStsd(spec syntheticTrackSpec) []byte {
	entry := makeSyntheticSampleEntry(spec)
	payload := make([]byte, 8+len(entry))
	binary.BigEndian.PutUint32(payload[4:8], 1) // entry_count = 1
	copy(payload[8:], entry)
	return makeTestBox("stsd", payload)
}

func makeSyntheticHdlr(handlerType string) []byte {
	payload := make([]byte, 25)
	copy(payload[8:12], handlerType)
	return makeTestBox("hdlr", payload)
}

func buildSyntheticTrackMP4(t *testing.T, spec syntheticTrackSpec) []byte {
	t.Helper()
	if spec.movieTS == 0 {
		spec.movieTS = 1000
	}
	ftyp := makeTestBox("ftyp", []byte("isom\x00\x00\x00\x00isomiso2mp42"))

	var totalDur uint64
	for _, s := range spec.samples {
		totalDur += uint64(s.duration)
	}

	stsd := makeSyntheticStsd(spec)
	hdlr := makeSyntheticHdlr(spec.handlerType)
	isVideo := spec.handlerType == "vide"

	tkhdIn := parsedTkhd{
		TrackID: 1,
		Matrix:  spec.matrix,
		Width:   spec.width,
		Height:  spec.height,
	}
	if !isVideo {
		tkhdIn.Volume = 0x0100
	}

	if !spec.fragmented {
		// Progressive MP4
		var mdatPayload bytes.Buffer
		mediaSamples := make([]mediaSample, len(spec.samples))
		hasCtts := false
		allSync := true
		for i, s := range spec.samples {
			mediaSamples[i] = mediaSample{
				Offset:    int64(mdatPayload.Len()),
				Size:      uint32(len(s.data)),
				Duration:  s.duration,
				CTS:       s.cts,
				DescIndex: 1,
				IsSync:    s.isSync,
			}
			if s.cts != 0 {
				hasCtts = true
			}
			if !s.isSync {
				allSync = false
			}
			mdatPayload.Write(s.data)
		}

		// Build progressive moov with single chunk.
		tkhdDur := mulDivRound(totalDur, uint64(spec.movieTS), uint64(spec.timescale))
		mvhd := encodeMvhdBox(spec.movieTS, tkhdDur, 2)
		tkhd := encodeTkhdBox(tkhdIn, 1, tkhdDur, isVideo)
		var edts []byte
		if len(spec.elst) > 0 {
			edts = encodeEdtsBox(spec.elst)
		}
		mdhd := encodeMdhdBox(parsedMdhd{Timescale: spec.timescale}, totalDur)
		stts := encodeSttsBox(mediaSamples)
		var ctts, stss []byte
		if hasCtts {
			var err error
			ctts, err = encodeCttsBox(mediaSamples)
			if err != nil {
				t.Fatalf("encodeCttsBox: %v", err)
			}
		}
		if !allSync {
			stss = encodeStssBox(mediaSamples)
		}
		stsc := encodeStscBox([]uint32{uint32(len(mediaSamples))}, []uint32{1})
		stsz := encodeStszBox(mediaSamples)

		// Compute mdat data offset (two-pass since stco size is fixed 20 bytes).
		buildMoov := func(mdatDataPos uint64) []byte {
			stco := encodeStcoBox([]uint64{0}, mdatDataPos)
			stblChildren := [][]byte{stsd, stts}
			if len(ctts) > 0 {
				stblChildren = append(stblChildren, ctts)
			}
			if len(stss) > 0 {
				stblChildren = append(stblChildren, stss)
			}
			stblChildren = append(stblChildren, stsc, stsz, stco)
			stbl, _ := encodeContainerBox("stbl", stblChildren...)
			var mediaHdr []byte
			if isVideo {
				mediaHdr = encodeDefaultVmhdBox()
			} else {
				mediaHdr = encodeDefaultSmhdBox()
			}
			minf, _ := encodeContainerBox("minf", mediaHdr, encodeDefaultDinfBox(), stbl)
			mdia, _ := encodeContainerBox("mdia", mdhd, hdlr, minf)
			trakChildren := [][]byte{tkhd}
			if len(edts) > 0 {
				trakChildren = append(trakChildren, edts)
			}
			trakChildren = append(trakChildren, mdia)
			trak, _ := encodeContainerBox("trak", trakChildren...)
			moov, _ := encodeContainerBox("moov", mvhd, trak)
			return moov
		}

		moov0 := buildMoov(0)
		mdatDataPos := uint64(len(ftyp)) + uint64(len(moov0)) + 8
		moov := buildMoov(mdatDataPos)
		mdat := makeTestBox("mdat", mdatPayload.Bytes())

		var out bytes.Buffer
		out.Write(ftyp)
		out.Write(moov)
		out.Write(mdat)
		return out.Bytes()
	}

	// Fragmented fMP4
	mvhd := encodeMvhdBox(spec.movieTS, 0, 2)
	tkhd := encodeTkhdBox(tkhdIn, 1, 0, isVideo)
	var edts []byte
	if len(spec.elst) > 0 {
		edts = encodeEdtsBox(spec.elst)
	}
	mdhd := encodeMdhdBox(parsedMdhd{Timescale: spec.timescale}, 0)
	emptyStts := makeTestBox("stts", make([]byte, 8))
	emptyStsc := makeTestBox("stsc", make([]byte, 8))
	emptyStsz := makeTestBox("stsz", make([]byte, 12))
	emptyStco := makeTestBox("stco", make([]byte, 8))
	stbl, _ := encodeContainerBox("stbl", stsd, emptyStts, emptyStsc, emptyStsz, emptyStco)
	var mediaHdr []byte
	if isVideo {
		mediaHdr = encodeDefaultVmhdBox()
	} else {
		mediaHdr = encodeDefaultSmhdBox()
	}
	minf, _ := encodeContainerBox("minf", mediaHdr, encodeDefaultDinfBox(), stbl)
	mdia, _ := encodeContainerBox("mdia", mdhd, hdlr, minf)
	trakChildren := [][]byte{tkhd}
	if len(edts) > 0 {
		trakChildren = append(trakChildren, edts)
	}
	trakChildren = append(trakChildren, mdia)
	trak, _ := encodeContainerBox("trak", trakChildren...)

	// mvex/trex
	trexPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(trexPayload[4:8], 1)  // track_id = 1
	binary.BigEndian.PutUint32(trexPayload[8:12], 1) // default_sample_description_index = 1
	mvex, _ := encodeContainerBox("mvex", makeTestBox("trex", trexPayload))
	moov, _ := encodeContainerBox("moov", mvhd, trak, mvex)

	var out bytes.Buffer
	out.Write(ftyp)
	out.Write(moov)

	fragSize := spec.fragSize
	if fragSize <= 0 {
		fragSize = 4
	}
	decodeTime := spec.firstTFDT
	seqNum := uint32(1)
	for start := 0; start < len(spec.samples); start += fragSize {
		end := min(start+fragSize, len(spec.samples))
		chunk := spec.samples[start:end]

		var mdatPayload bytes.Buffer
		hasNegCTS := false
		hasAnyCTS := false
		for _, s := range chunk {
			mdatPayload.Write(s.data)
			if s.cts != 0 {
				hasAnyCTS = true
			}
			if s.cts < 0 {
				hasNegCTS = true
			}
		}

		// mfhd
		mfhdPayload := make([]byte, 8)
		binary.BigEndian.PutUint32(mfhdPayload[4:8], seqNum)
		mfhd := makeTestBox("mfhd", mfhdPayload)

		// tfhd (default-base-is-moof = 0x020000)
		tfhdPayload := make([]byte, 8)
		tfhdPayload[1] = 0x02 // flags = 0x020000
		binary.BigEndian.PutUint32(tfhdPayload[4:8], 1)
		tfhd := makeTestBox("tfhd", tfhdPayload)

		// tfdt v1
		tfdtPayload := make([]byte, 12)
		tfdtPayload[0] = 1
		binary.BigEndian.PutUint64(tfdtPayload[4:12], decodeTime)
		tfdt := makeTestBox("tfdt", tfdtPayload)

		// trun: data_offset(0x1) | duration(0x100) | size(0x200) | flags(0x400) | optional cts(0x800)
		trunFlags := uint32(0x000701)
		perSampleBytes := 12
		if hasAnyCTS {
			trunFlags |= 0x000800
			perSampleBytes = 16
		}
		trunPayload := make([]byte, 12+len(chunk)*perSampleBytes)
		if hasNegCTS {
			trunPayload[0] = 1
		}
		trunPayload[1] = byte(trunFlags >> 16)
		trunPayload[2] = byte(trunFlags >> 8)
		trunPayload[3] = byte(trunFlags)
		binary.BigEndian.PutUint32(trunPayload[4:8], uint32(len(chunk)))

		buildMoof := func(dataOffset int32) []byte {
			binary.BigEndian.PutUint32(trunPayload[8:12], uint32(dataOffset))
			off := 12
			for _, s := range chunk {
				binary.BigEndian.PutUint32(trunPayload[off:off+4], s.duration)
				binary.BigEndian.PutUint32(trunPayload[off+4:off+8], uint32(len(s.data)))
				var flags uint32
				if s.isSync {
					flags = 0x02000000 // sample_depends_on = 2 (I-frame)
				} else {
					flags = 0x01010000 // sample_depends_on = 1 | sample_is_non_sync_sample = 1
				}
				binary.BigEndian.PutUint32(trunPayload[off+8:off+12], flags)
				off += 12
				if hasAnyCTS {
					if hasNegCTS {
						binary.BigEndian.PutUint32(trunPayload[off:off+4], uint32(int32(s.cts)))
					} else {
						binary.BigEndian.PutUint32(trunPayload[off:off+4], uint32(s.cts))
					}
					off += 4
				}
			}
			trun := makeTestBox("trun", trunPayload)
			traf, _ := encodeContainerBox("traf", tfhd, tfdt, trun)
			moof, _ := encodeContainerBox("moof", mfhd, traf)
			return moof
		}

		moof0 := buildMoof(0)
		moof := buildMoof(int32(len(moof0) + 8))
		mdat := makeTestBox("mdat", mdatPayload.Bytes())
		out.Write(moof)
		out.Write(mdat)

		for _, s := range chunk {
			decodeTime += uint64(s.duration)
		}
		seqNum++
	}

	return out.Bytes()
}

func makeDeterministicSamples(count int, baseSize int, dur uint32, tag byte, cttsPattern []int64, syncEvery int) []syntheticSample {
	out := make([]syntheticSample, count)
	for i := range count {
		sz := baseSize + (i%5)*7
		data := make([]byte, sz)
		for j := range data {
			data[j] = byte(int(tag) + i + j)
		}
		var cts int64
		if len(cttsPattern) > 0 {
			cts = cttsPattern[i%len(cttsPattern)]
		}
		isSync := syncEvery <= 1 || i%syncEvery == 0
		out[i] = syntheticSample{
			data:     data,
			duration: dur,
			cts:      cts,
			isSync:   isSync,
		}
	}
	return out
}

func TestMuxInterleavedMP4_SyntheticMatrix(t *testing.T) {
	// Custom rotation matrix (90 degrees clockwise) to verify tkhd matrix preservation.
	var rot90Matrix [36]byte
	binary.BigEndian.PutUint32(rot90Matrix[4:8], 0x00010000)
	binary.BigEndian.PutUint32(rot90Matrix[12:16], 0xFFFF0000)
	binary.BigEndian.PutUint32(rot90Matrix[32:36], 0x40000000)

	// Realistic codec/HDR/Dolby Vision extension boxes to verify verbatim byte preservation.
	avcCBox := makeTestBox("avcC", []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE})
	hvcCBox := makeTestBox("hvcC", []byte{1, 0x02, 0x20, 0x00, 0x00, 0x00, 0x90, 0x00, 0x00, 0x00, 0x00, 0x00, 0x99, 0xF0, 0x00, 0xFC, 0xFD, 0xFA, 0xFA, 0x00, 0x00, 0x0F, 0x00})
	dvcCBox := makeTestBox("dvcC", []byte{0x01, 0x00, 0x0A, 0x0E, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	dvvCBox := makeTestBox("dvvC", []byte{0x01, 0x00, 0x10, 0x44, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	colrBox := makeTestBox("colr", []byte{'n', 'c', 'l', 'x', 0x00, 0x09, 0x00, 0x10, 0x00, 0x09, 0x00})
	paspBox := makeTestBox("pasp", []byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01})
	btrtBox := makeTestBox("btrt", []byte{0x00, 0x01, 0x00, 0x00, 0x00, 0x80, 0x00, 0x00, 0x00, 0x40, 0x00, 0x00})
	esdsBox := makeTestBox("esds", []byte{0, 0, 0, 0, 0x03, 0x19, 0x00, 0x00, 0x00, 0x04, 0x11, 0x40, 0x15, 0x00, 0x00, 0x00, 0x00, 0x01, 0xF4, 0x00, 0x00, 0x01, 0xF4, 0x00, 0x05, 0x02, 0x11, 0x90, 0x06, 0x01, 0x02})
	dec3Box := makeTestBox("dec3", []byte{0x0C, 0x00, 0x20, 0x0F, 0x00})

	cases := []struct {
		name      string
		videoSpec syntheticTrackSpec
		audioSpec syntheticTrackSpec
		opts      InterleavedMuxOptions
		wantBoxes [][]byte
	}{
		{
			name: "H264_AAC_fMP4_fMP4_cttsV0_rotation",
			videoSpec: syntheticTrackSpec{
				handlerType: "vide",
				codec:       "avc1",
				timescale:   90000,
				width:       1920 << 16,
				height:      1080 << 16,
				matrix:      rot90Matrix,
				extraBoxes:  [][]byte{avcCBox, colrBox, paspBox, btrtBox},
				fragmented:  true,
				fragSize:    15,
				samples:     makeDeterministicSamples(60, 120, 3000, 0x10, []int64{6000, 3000, 0, 3000}, 15),
			},
			audioSpec: syntheticTrackSpec{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   48000,
				extraBoxes:  [][]byte{esdsBox},
				elst:        []parsedElstEntry{{SegmentDuration: 0, MediaTime: 2112, MediaRateInteger: 1}},
				fragmented:  true,
				fragSize:    24,
				samples:     makeDeterministicSamples(94, 48, 1024, 0xA0, nil, 1),
			},
			opts:      InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond},
			wantBoxes: [][]byte{avcCBox, colrBox, paspBox, btrtBox, esdsBox},
		},
		{
			name: "HEVC_DV_EC3_MP4_MP4_cttsV1",
			videoSpec: syntheticTrackSpec{
				handlerType: "vide",
				codec:       "dvh1",
				timescale:   24000,
				width:       3840 << 16,
				height:      2160 << 16,
				matrix:      identityMatrix36,
				extraBoxes:  [][]byte{hvcCBox, dvcCBox, dvvCBox, colrBox, paspBox, btrtBox},
				fragmented:  false,
				samples:     makeDeterministicSamples(48, 200, 1001, 0x30, []int64{2002, -1001, 0, 1001}, 12),
			},
			audioSpec: syntheticTrackSpec{
				handlerType: "soun",
				codec:       "ec-3",
				timescale:   48000,
				extraBoxes:  [][]byte{dec3Box},
				fragmented:  false,
				samples:     makeDeterministicSamples(63, 80, 1536, 0xC0, nil, 1),
			},
			opts:      InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond, MajorBrand: "M4V "},
			wantBoxes: [][]byte{hvcCBox, dvcCBox, dvvCBox, colrBox, paspBox, btrtBox, dec3Box},
		},
		{
			name: "Mixed_fMP4_Video_Progressive_Audio",
			videoSpec: syntheticTrackSpec{
				handlerType: "vide",
				codec:       "avc1",
				timescale:   30000,
				width:       1280 << 16,
				height:      720 << 16,
				matrix:      identityMatrix36,
				extraBoxes:  [][]byte{avcCBox, paspBox},
				fragmented:  true,
				fragSize:    10,
				samples:     makeDeterministicSamples(60, 100, 1000, 0x50, nil, 10),
			},
			audioSpec: syntheticTrackSpec{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   44100,
				extraBoxes:  [][]byte{esdsBox},
				fragmented:  false,
				samples:     makeDeterministicSamples(86, 40, 1024, 0xD0, nil, 1),
			},
			opts:      InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond},
			wantBoxes: [][]byte{avcCBox, paspBox, esdsBox},
		},
		{
			name: "Mixed_Progressive_Video_fMP4_Audio",
			videoSpec: syntheticTrackSpec{
				handlerType: "vide",
				codec:       "avc1",
				timescale:   30000,
				width:       1280 << 16,
				height:      720 << 16,
				matrix:      identityMatrix36,
				extraBoxes:  [][]byte{avcCBox},
				fragmented:  false,
				samples:     makeDeterministicSamples(45, 90, 1000, 0x60, nil, 15),
			},
			audioSpec: syntheticTrackSpec{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   48000,
				extraBoxes:  [][]byte{esdsBox},
				fragmented:  true,
				fragSize:    16,
				samples:     makeDeterministicSamples(70, 50, 1024, 0xE0, nil, 1),
			},
			opts:      InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond},
			wantBoxes: [][]byte{avcCBox, esdsBox},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vBytes := buildSyntheticTrackMP4(t, tc.videoSpec)
			aBytes := buildSyntheticTrackMP4(t, tc.audioSpec)

			var out bytes.Buffer
			var lastWritten, lastTotal uint64
			opts := tc.opts
			opts.OnProgress = func(w, tot uint64) {
				lastWritten = w
				lastTotal = tot
			}

			res, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vBytes), bytes.NewReader(aBytes), &out, opts)
			if err != nil {
				t.Fatalf("MuxInterleavedMP4 failed: %v", err)
			}

			muxed := out.Bytes()
			if uint64(len(muxed)) != res.TotalBytes {
				t.Fatalf("output size %d != res.TotalBytes %d", len(muxed), res.TotalBytes)
			}
			if lastWritten != res.MdatBytes || lastTotal != res.MdatBytes {
				t.Fatalf("progress mismatch: got (%d, %d), want (%d, %d)", lastWritten, lastTotal, res.MdatBytes, res.MdatBytes)
			}

			// Verify faststart top-level box order (moov before mdat) and VerifyMP4Layout.
			boxes, err := readTopLevelMP4Boxes(bytes.NewReader(muxed), int64(len(muxed)))
			if err != nil {
				t.Fatalf("readTopLevelMP4Boxes: %v", err)
			}
			if len(boxes) < 3 || boxes[0].typ != "ftyp" || boxes[1].typ != "moov" || boxes[len(boxes)-1].typ != "mdat" {
				t.Fatalf("unexpected top-level layout: %+v", boxes)
			}
			if err := VerifyMP4Layout(context.Background(), bytes.NewReader(muxed), int64(len(muxed))); err != nil {
				t.Fatalf("VerifyMP4Layout failed: %v", err)
			}

			// Verify codec / HDR / Dolby Vision extension boxes are preserved verbatim.
			moovRaw := muxed[boxes[1].start : boxes[1].start+boxes[1].size]
			for _, wantBox := range tc.wantBoxes {
				if !bytes.Contains(moovRaw, wantBox) {
					t.Fatalf("moov missing verbatim extension box %q", string(wantBox[4:8]))
				}
			}

			// Parse output tracks back and verify every sample payload, timing, and matrix.
			outVideo, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
			if err != nil {
				t.Fatalf("read back video track: %v", err)
			}
			outAudio, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "soun")
			if err != nil {
				t.Fatalf("read back audio track: %v", err)
			}

			if outVideo.Tkhd.Matrix != tc.videoSpec.matrix {
				t.Fatalf("video tkhd matrix mismatch")
			}
			if outVideo.Tkhd.Width != tc.videoSpec.width || outVideo.Tkhd.Height != tc.videoSpec.height {
				t.Fatalf("video dimensions mismatch: got %dx%d, want %dx%d",
					outVideo.Tkhd.Width>>16, outVideo.Tkhd.Height>>16,
					tc.videoSpec.width>>16, tc.videoSpec.height>>16)
			}
			if len(outVideo.Samples) != len(tc.videoSpec.samples) {
				t.Fatalf("video sample count %d != %d", len(outVideo.Samples), len(tc.videoSpec.samples))
			}
			for i, got := range outVideo.Samples {
				want := tc.videoSpec.samples[i]
				if got.Duration != want.duration || got.CTS != want.cts || got.IsSync != want.isSync {
					t.Fatalf("video sample %d metadata mismatch: got %+v, want dur=%d cts=%d sync=%v",
						i, got, want.duration, want.cts, want.isSync)
				}
				payload := muxed[got.Offset : got.Offset+int64(got.Size)]
				if !bytes.Equal(payload, want.data) {
					t.Fatalf("video sample %d payload mismatch", i)
				}
			}

			if len(outAudio.Samples) != len(tc.audioSpec.samples) {
				t.Fatalf("audio sample count %d != %d", len(outAudio.Samples), len(tc.audioSpec.samples))
			}
			for i, got := range outAudio.Samples {
				want := tc.audioSpec.samples[i]
				if got.Duration != want.duration {
					t.Fatalf("audio sample %d duration %d != %d", i, got.Duration, want.duration)
				}
				payload := muxed[got.Offset : got.Offset+int64(got.Size)]
				if !bytes.Equal(payload, want.data) {
					t.Fatalf("audio sample %d payload mismatch", i)
				}
			}

			// Verify chunks are truly interleaved ([V][A][V][A]...) in mdat.
			if res.Video.ChunkCount < 3 || res.Audio.ChunkCount < 3 {
				t.Fatalf("expected >= 3 chunks per track for 500ms window, got V=%d A=%d", res.Video.ChunkCount, res.Audio.ChunkCount)
			}
			if outVideo.Samples[0].Offset >= outAudio.Samples[0].Offset {
				t.Fatalf("expected first video chunk before first audio chunk")
			}
			if outAudio.Samples[0].Offset >= outVideo.Samples[len(outVideo.Samples)-1].Offset {
				t.Fatalf("expected interleaved chunks, but all video preceded audio")
			}
		})
	}
}

func TestMuxInterleavedMP4_Co64AndExtendedMdat(t *testing.T) {
	vSpec := syntheticTrackSpec{
		handlerType: "vide",
		codec:       "avc1",
		timescale:   30000,
		width:       640 << 16,
		height:      360 << 16,
		matrix:      identityMatrix36,
		extraBoxes:  [][]byte{makeTestBox("avcC", []byte{1, 0x64, 0, 0x1F, 0xFF})},
		samples:     makeDeterministicSamples(30, 80, 1000, 0x20, nil, 10),
	}
	aSpec := syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{makeTestBox("esds", []byte{0, 0, 0, 0, 3, 2, 0, 0})},
		samples:     makeDeterministicSamples(47, 40, 1024, 0x90, nil, 1),
	}
	vBytes := buildSyntheticTrackMP4(t, vSpec)
	aBytes := buildSyntheticTrackMP4(t, aSpec)

	// 1. ForceCo64 on real output file.
	var out bytes.Buffer
	res, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vBytes), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{
		ForceCo64: true,
	})
	if err != nil {
		t.Fatalf("MuxInterleavedMP4(ForceCo64): %v", err)
	}
	if !res.Video.UsesCo64 || !res.Audio.UsesCo64 {
		t.Fatalf("expected both tracks to use co64 when ForceCo64=true, got V=%v A=%v", res.Video.UsesCo64, res.Audio.UsesCo64)
	}
	muxed := out.Bytes()
	if !bytes.Contains(muxed, []byte("co64")) {
		t.Fatal("expected co64 box in ForceCo64 output")
	}
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(muxed), int64(len(muxed))); err != nil {
		t.Fatalf("VerifyMP4Layout(ForceCo64): %v", err)
	}

	// 2. Synthetic >4 GiB layout fixed-point test (no 4 GiB disk I/O needed).
	vt, err := readSourceTrack(context.Background(), bytes.NewReader(vBytes), "vide")
	if err != nil {
		t.Fatalf("readSourceTrack(vide): %v", err)
	}
	at, err := readSourceTrack(context.Background(), bytes.NewReader(aBytes), "soun")
	if err != nil {
		t.Fatalf("readSourceTrack(soun): %v", err)
	}
	hugePlan := interleavePlan{
		videoTable: trackChunkTable{
			relOffsets: []uint64{0, uint64(math.MaxUint32) + 1024},
			sampleCnts: []uint32{15, 15},
			descIdxs:   []uint32{1, 1},
			maxRelOff:  uint64(math.MaxUint32) + 1024,
		},
		audioTable: trackChunkTable{
			relOffsets: []uint64{512, uint64(math.MaxUint32) + 2048},
			sampleCnts: []uint32{23, 24},
			descIdxs:   []uint32{1, 1},
			maxRelOff:  uint64(math.MaxUint32) + 2048,
		},
		totalMdatBytes: uint64(math.MaxUint32) + 4096,
	}
	solved, err := solveFaststartLayout(vt, at, nil, hugePlan, 28, 0, false)
	if err != nil {
		t.Fatalf("solveFaststartLayout(>4GiB): %v", err)
	}
	if !solved.extendedMdat || !solved.videoCo64 || !solved.audioCo64 {
		t.Fatalf("expected extendedMdat=true videoCo64=true audioCo64=true, got %+v", solved)
	}
	wantMdatPos := uint64(28) + uint64(len(solved.moovBytes)) + 16
	if solved.mdatDataPos != wantMdatPos {
		t.Fatalf("mdatDataPos %d != %d", solved.mdatDataPos, wantMdatPos)
	}
	if !bytes.Contains(solved.moovBytes, []byte("co64")) {
		t.Fatal("expected co64 in >4GiB moov")
	}

	// 3. Edge case right below 4 GiB where stco->co64 promotion pushes offsets past 4 GiB.
	edgeRel := uint64(math.MaxUint32) - 200
	edgePlan := interleavePlan{
		videoTable: trackChunkTable{
			relOffsets: []uint64{0, edgeRel},
			sampleCnts: []uint32{15, 15},
			descIdxs:   []uint32{1, 1},
			maxRelOff:  edgeRel,
		},
		audioTable: trackChunkTable{
			relOffsets: []uint64{100, edgeRel + 50},
			sampleCnts: []uint32{23, 24},
			descIdxs:   []uint32{1, 1},
			maxRelOff:  edgeRel + 50,
		},
		totalMdatBytes: edgeRel + 100,
	}
	edgeSolved, err := solveFaststartLayout(vt, at, nil, edgePlan, 28, 0, false)
	if err != nil {
		t.Fatalf("solveFaststartLayout(edge): %v", err)
	}
	if !edgeSolved.videoCo64 || !edgeSolved.audioCo64 {
		t.Fatalf("expected co64 promotion at 4GiB boundary, got V=%v A=%v", edgeSolved.videoCo64, edgeSolved.audioCo64)
	}
}

func TestMuxInterleavedMP4_RejectsEncryptedInput(t *testing.T) {
	vEnc := buildSyntheticTrackMP4(t, syntheticTrackSpec{
		handlerType: "vide",
		codec:       "encv",
		timescale:   30000,
		width:       640 << 16,
		height:      360 << 16,
		matrix:      identityMatrix36,
		extraBoxes:  [][]byte{makeTestBox("sinf", []byte{0, 0, 0, 0})},
		samples:     makeDeterministicSamples(5, 64, 1000, 0x11, nil, 1),
	})
	aClear := buildSyntheticTrackMP4(t, syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{makeTestBox("esds", []byte{0, 0, 0, 0})},
		samples:     makeDeterministicSamples(5, 32, 1024, 0x22, nil, 1),
	})
	var out bytes.Buffer
	if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{}); err == nil {
		t.Fatal("expected error for encrypted video input (encv/sinf), got nil")
	}
}

func TestMuxInterleavedMP4_WriteTagsRoundtrip(t *testing.T) {
	dvcCBox := makeTestBox("dvcC", []byte{0x01, 0x00, 0x0A, 0x0E, 0, 0, 0, 0, 0, 0, 0, 0})
	colrBox := makeTestBox("colr", []byte{'n', 'c', 'l', 'x', 0, 9, 0, 16, 0, 9, 0})
	vSpec := syntheticTrackSpec{
		handlerType: "vide",
		codec:       "dvh1",
		timescale:   24000,
		width:       1920 << 16,
		height:      1080 << 16,
		matrix:      identityMatrix36,
		extraBoxes:  [][]byte{makeTestBox("hvcC", []byte{1, 2, 3, 4}), dvcCBox, colrBox},
		fragmented:  true,
		fragSize:    12,
		samples:     makeDeterministicSamples(36, 128, 1001, 0x41, []int64{2002, 0, -1001}, 12),
	}
	aSpec := syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{makeTestBox("esds", []byte{0, 0, 0, 0, 3, 2, 0, 0})},
		fragmented:  true,
		fragSize:    20,
		samples:     makeDeterministicSamples(70, 48, 1024, 0x71, nil, 1),
	}

	dir := t.TempDir()
	vPath := filepath.Join(dir, "video.m4v")
	aPath := filepath.Join(dir, "audio.m4a")
	if err := os.WriteFile(vPath, buildSyntheticTrackMP4(t, vSpec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, buildSyntheticTrackMP4(t, aSpec), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake minimal PNG cover.
	fakePNG := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0xAB}, 512)...)
	tags := TrackTags{
		Title:    "Dolby Vision Music Video",
		Artist:   "SyngUp Test Artist",
		Album:    "Interleaved Test Album",
		Date:     "2026-12-18",
		Pictures: []TrackPicture{{Format: ImagePNG, Data: fakePNG}},
	}

	for _, tc := range []struct {
		name        string
		headPadding uint64
		wantInPlace bool
	}{
		{name: "InPlaceHeadSlot", headPadding: 64 << 10, wantInPlace: true},
		{name: "StreamingFaststartRemux", headPadding: 0, wantInPlace: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outPath := filepath.Join(dir, tc.name+".m4v")
			if _, err := MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, InterleavedMuxOptions{
				HeadPadding: tc.headPadding,
				MajorBrand:  "M4V ",
			}); err != nil {
				t.Fatalf("MuxInterleavedMP4File: %v", err)
			}

			stBefore, err := ProbeFaststart(outPath)
			if err != nil || !stBefore.Compliant() {
				t.Fatalf("ProbeFaststart before WriteTags: status=%+v err=%v", stBefore, err)
			}
			sizeBefore := stBefore.FileSize

			mode, err := writeTagsWithMode(context.Background(), outPath, tags, TagWriteOptions{})
			if err != nil {
				t.Fatalf("writeTagsWithMode: %v", err)
			}
			if tc.wantInPlace && mode != tagWriteModeInPlaceHead {
				t.Fatalf("expected in-place head slot write, got mode %v", mode)
			}
			if !tc.wantInPlace && mode != tagWriteModeStreamFaststart {
				t.Fatalf("expected streaming faststart remux, got mode %v", mode)
			}

			stAfter, err := ProbeFaststart(outPath)
			if err != nil || !stAfter.Compliant() {
				t.Fatalf("ProbeFaststart after WriteTags: status=%+v err=%v", stAfter, err)
			}
			if tc.wantInPlace && stAfter.FileSize != sizeBefore {
				t.Fatalf("in-place WriteTags changed file size from %d to %d", sizeBefore, stAfter.FileSize)
			}
			if err := VerifyMP4FileLayout(context.Background(), outPath); err != nil {
				t.Fatalf("VerifyMP4FileLayout after WriteTags: %v", err)
			}

			rawAfter, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatal(err)
			}
			gotTags, err := ReadTags(bytes.NewReader(rawAfter), int64(len(rawAfter)))
			if err != nil {
				t.Fatalf("ReadTags: %v", err)
			}
			if gotTags.Title != tags.Title || gotTags.Artist != tags.Artist || gotTags.Album != tags.Album {
				t.Fatalf("tags roundtrip mismatch: got %+v", gotTags)
			}
			if len(gotTags.Pictures) != 1 || !bytes.Equal(gotTags.Pictures[0].Data, fakePNG) {
				t.Fatalf("cover picture roundtrip mismatch")
			}

			// Verify HDR/DV extension boxes and every video/audio sample payload survived untouched.
			if !bytes.Contains(rawAfter, dvcCBox) || !bytes.Contains(rawAfter, colrBox) {
				t.Fatal("WriteTags stripped dvcC or colr box")
			}
			outVideo, err := readSourceTrack(context.Background(), bytes.NewReader(rawAfter), "vide")
			if err != nil {
				t.Fatalf("read back video after WriteTags: %v", err)
			}
			outAudio, err := readSourceTrack(context.Background(), bytes.NewReader(rawAfter), "soun")
			if err != nil {
				t.Fatalf("read back audio after WriteTags: %v", err)
			}
			for i, s := range outVideo.Samples {
				if !bytes.Equal(rawAfter[s.Offset:s.Offset+int64(s.Size)], vSpec.samples[i].data) {
					t.Fatalf("video sample %d corrupted after WriteTags", i)
				}
			}
			for i, s := range outAudio.Samples {
				if !bytes.Equal(rawAfter[s.Offset:s.Offset+int64(s.Size)], aSpec.samples[i].data) {
					t.Fatalf("audio sample %d corrupted after WriteTags", i)
				}
			}
		})
	}
}

type ffprobeOutput struct {
	Streams []struct {
		CodecType      string `json:"codec_type"`
		CodecName      string `json:"codec_name"`
		CodecTagString string `json:"codec_tag_string"`
		Width          int    `json:"width"`
		Height         int    `json:"height"`
		SampleRate     string `json:"sample_rate"`
		Channels       int    `json:"channels"`
		Duration       string `json:"duration"`
		ColorPrimaries string `json:"color_primaries"`
		ColorTransfer  string `json:"color_transfer"`
		ColorSpace     string `json:"color_space"`
	} `json:"streams"`
	Format struct {
		Duration string            `json:"duration"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
}

func runFFprobeJSON(t *testing.T, path string) ffprobeOutput {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-show_streams", "-show_format", "-of", "json", path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s failed: %v\n%s", path, err, string(out))
	}
	var parsed ffprobeOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal ffprobe output: %v\n%s", err, string(out))
	}
	return parsed
}

func verifyFFmpegNullDecode(t *testing.T, path string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-v", "error", "-i", path, "-f", "null", "-")
	out, err := cmd.CombinedOutput()
	if err != nil || len(bytes.TrimSpace(out)) > 0 {
		t.Fatalf("ffmpeg full decode verification failed for %s: err=%v stderr=%q", path, err, string(out))
	}
}

func verifyFFprobeInterleavedPackets(t *testing.T, path string) {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=codec_type,pos", "-of", "csv=p=0", path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe packets %s failed: %v\n%s", path, err, string(out))
	}
	type pktPos struct {
		typ string
		pos int64
	}
	var pkts []pktPos
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 2 {
			continue
		}
		pos, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil {
			continue
		}
		pkts = append(pkts, pktPos{typ: strings.TrimSpace(parts[0]), pos: pos})
	}
	// Sort by physical file offset to inspect actual mdat layout.
	for i := 1; i < len(pkts); i++ {
		for j := i; j > 0 && pkts[j].pos < pkts[j-1].pos; j-- {
			pkts[j], pkts[j-1] = pkts[j-1], pkts[j]
		}
	}
	switches := 0
	for i := 1; i < len(pkts); i++ {
		if pkts[i].typ != pkts[i-1].typ {
			switches++
		}
	}
	// For a 2-3s stream with 500ms window, expect at least 4 physical V<->A transitions in mdat.
	if switches < 4 {
		t.Fatalf("expected interleaved V/A transitions >= 4 in mdat, got %d (packets=%d)", switches, len(pkts))
	}
}

func TestMuxInterleavedMP4_FFmpegRealCodecs(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 128, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	realPNG := pngBuf.Bytes()

	cases := []struct {
		name       string
		videoArgs  []string
		audioArgs  []string
		wantVCodec string
		wantACodec string
		wantHDR    bool
		opts       InterleavedMuxOptions
	}{
		{
			name: "H264_BFrames_AAC_fMP4_fMP4",
			videoArgs: []string{
				"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=3",
				"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "30",
				"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			},
			audioArgs: []string{
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
				"-c:a", "aac", "-b:a", "128k",
				"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			},
			wantVCodec: "h264",
			wantACodec: "aac",
			opts:       InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond, HeadPadding: 64 << 10, MajorBrand: "M4V "},
		},
		{
			name: "H264_BFrames_AAC_Progressive_Progressive",
			videoArgs: []string{
				"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=3",
				"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "24",
			},
			audioArgs: []string{
				"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=3",
				"-c:a", "aac", "-b:a", "128k",
			},
			wantVCodec: "h264",
			wantACodec: "aac",
			opts:       InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond},
		},
		{
			name: "HEVC_HDR_EC3_fMP4_fMP4",
			videoArgs: []string{
				"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=3",
				"-c:v", "libx265", "-tag:v", "hvc1", "-pix_fmt", "yuv420p10le",
				"-x265-params", "log-level=error:keyint=24:bframes=2:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
				"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc",
				"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			},
			audioArgs: []string{
				"-f", "lavfi", "-i", "sine=frequency=528:sample_rate=48000:duration=3",
				"-ac", "2", "-c:a", "eac3", "-b:a", "192k", "-f", "mp4",
				"-movflags", "frag_keyframe+empty_moov+delay_moov+default_base_moof",
			},
			wantVCodec: "hevc",
			wantACodec: "eac3",
			wantHDR:    true,
			opts:       InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond, HeadPadding: 64 << 10},
		},
		{
			name: "H264_fMP4_AAC_Progressive_ForceCo64",
			videoArgs: []string{
				"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=2",
				"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "1", "-g", "30",
				"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			},
			audioArgs: []string{
				"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=44100:duration=2",
				"-c:a", "aac", "-b:a", "128k",
			},
			wantVCodec: "h264",
			wantACodec: "aac",
			opts:       InterleavedMuxOptions{InterleaveWindow: 500 * time.Millisecond, ForceCo64: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vPath := filepath.Join(dir, tc.name+"_video.mp4")
			aPath := filepath.Join(dir, tc.name+"_audio.m4a")
			outPath := filepath.Join(dir, tc.name+"_muxed.m4v")

			vCmd := exec.Command("ffmpeg", append(append([]string{"-y", "-v", "error"}, tc.videoArgs...), vPath)...)
			if out, err := vCmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg generate video: %v\n%s", err, string(out))
			}
			aCmd := exec.Command("ffmpeg", append(append([]string{"-y", "-v", "error"}, tc.audioArgs...), aPath)...)
			if out, err := aCmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg generate audio: %v\n%s", err, string(out))
			}

			res, err := MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, tc.opts)
			if err != nil {
				t.Fatalf("MuxInterleavedMP4File: %v", err)
			}
			if res.Video.ChunkCount < 3 || res.Audio.ChunkCount < 3 {
				t.Fatalf("expected interleaved chunks >= 3, got V=%d A=%d", res.Video.ChunkCount, res.Audio.ChunkCount)
			}

			// 1. ProbeFaststart + VerifyMP4FileLayout.
			fs, err := ProbeFaststart(outPath)
			if err != nil || !fs.Compliant() {
				t.Fatalf("ProbeFaststart: status=%+v err=%v", fs, err)
			}
			if err := VerifyMP4FileLayout(context.Background(), outPath); err != nil {
				t.Fatalf("VerifyMP4FileLayout: %v", err)
			}

			// 2. Full decode verification with ffmpeg -v error -f null -.
			verifyFFmpegNullDecode(t, outPath)

			// 2b. Verify physical mdat chunk interleaving via ffprobe packet positions.
			verifyFFprobeInterleavedPackets(t, outPath)

			// 3. ffprobe stream & sync verification.
			probe := runFFprobeJSON(t, outPath)
			if len(probe.Streams) != 2 {
				t.Fatalf("expected 2 streams, got %d", len(probe.Streams))
			}
			vStream, aStream := probe.Streams[0], probe.Streams[1]
			if vStream.CodecType != "video" || vStream.CodecName != tc.wantVCodec {
				t.Fatalf("video stream mismatch: %+v", vStream)
			}
			if aStream.CodecType != "audio" || aStream.CodecName != tc.wantACodec {
				t.Fatalf("audio stream mismatch: %+v", aStream)
			}
			vDur, err := strconv.ParseFloat(vStream.Duration, 64)
			if err != nil {
				t.Fatalf("parse video duration %q: %v", vStream.Duration, err)
			}
			aDur, err := strconv.ParseFloat(aStream.Duration, 64)
			if err != nil {
				t.Fatalf("parse audio duration %q: %v", aStream.Duration, err)
			}
			if math.Abs(vDur-aDur) > 0.06 {
				t.Fatalf("A/V duration drift too large: video=%.6fs audio=%.6fs", vDur, aDur)
			}
			if tc.wantHDR {
				if vStream.ColorPrimaries != "bt2020" || vStream.ColorTransfer != "smpte2084" || !strings.HasPrefix(vStream.ColorSpace, "bt2020") {
					t.Fatalf("HDR color metadata not preserved: primaries=%q transfer=%q space=%q",
						vStream.ColorPrimaries, vStream.ColorTransfer, vStream.ColorSpace)
				}
			}

			// 4. WriteTags roundtrip + re-verify with ffprobe & ffmpeg full decode.
			if err := WriteTags(context.Background(), outPath, TrackTags{
				Title:    "Mux Test " + tc.name,
				Artist:   "Test Artist",
				Album:    "Test Album",
				Pictures: []TrackPicture{{Format: ImagePNG, Data: realPNG}},
			}, TagWriteOptions{}); err != nil {
				t.Fatalf("WriteTags: %v", err)
			}

			fsAfter, err := ProbeFaststart(outPath)
			if err != nil || !fsAfter.Compliant() {
				t.Fatalf("ProbeFaststart after WriteTags: status=%+v err=%v", fsAfter, err)
			}
			if err := VerifyMP4FileLayout(context.Background(), outPath); err != nil {
				t.Fatalf("VerifyMP4FileLayout after WriteTags: %v", err)
			}
			verifyFFmpegNullDecode(t, outPath)

			probeAfter := runFFprobeJSON(t, outPath)
			if probeAfter.Format.Tags["title"] != "Mux Test "+tc.name || probeAfter.Format.Tags["artist"] != "Test Artist" {
				t.Fatalf("ffprobe did not read back written tags: %+v", probeAfter.Format.Tags)
			}
			if tc.wantHDR {
				vs := probeAfter.Streams[0]
				if vs.ColorPrimaries != "bt2020" || vs.ColorTransfer != "smpte2084" {
					t.Fatalf("WriteTags dropped HDR metadata: primaries=%q transfer=%q", vs.ColorPrimaries, vs.ColorTransfer)
				}
			}
		})
	}
}

func TestMuxInterleavedMP4_AstraRegressions(t *testing.T) {
	baseVideoSpec := syntheticTrackSpec{
		handlerType: "vide",
		codec:       "avc1",
		timescale:   30000,
		width:       320 << 16,
		height:      180 << 16,
		matrix:      identityMatrix36,
		extraBoxes:  [][]byte{makeTestBox("avcC", []byte{1, 0x64, 0, 0x1F, 0xFF})},
		samples:     makeDeterministicSamples(12, 64, 1000, 0x10, nil, 4),
	}
	baseAudioSpec := syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{makeTestBox("esds", []byte{0, 0, 0, 0, 3, 2, 0, 0})},
		samples:     makeDeterministicSamples(20, 32, 1024, 0x80, nil, 1),
	}

	t.Run("P1_3_NonContiguousTFDTRejected", func(t *testing.T) {
		vSpec := baseVideoSpec
		vSpec.fragmented = true
		vSpec.fragSize = 6
		vBytes := buildSyntheticTrackMP4(t, vSpec)
		// Patch second moof's tfdt to introduce a 1-second gap (+30000 ticks).
		idx1 := bytes.Index(vBytes, []byte("tfdt"))
		idx2 := bytes.Index(vBytes[idx1+4:], []byte("tfdt"))
		if idx1 < 0 || idx2 < 0 {
			t.Fatal("failed to locate two tfdt boxes")
		}
		pos2 := idx1 + 4 + idx2 + 8 // skip "tfdt" + ver/flags(4) -> v1 64-bit baseMediaDecodeTime
		oldTFDT := binary.BigEndian.Uint64(vBytes[pos2 : pos2+8])
		binary.BigEndian.PutUint64(vBytes[pos2:pos2+8], oldTFDT+30000)

		aBytes := buildSyntheticTrackMP4(t, baseAudioSpec)
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vBytes), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{}); err == nil {
			t.Fatal("expected error for non-contiguous tfdt gap, got nil")
		}
	})

	t.Run("P1_4_MalformedStscNoPanic", func(t *testing.T) {
		// Craft an stsc with two entries: first_chunk=1 and first_chunk=3 when only 1 chunk exists.
		stscPayload := make([]byte, 8+24)
		binary.BigEndian.PutUint32(stscPayload[4:8], 2)
		binary.BigEndian.PutUint32(stscPayload[8:12], 1)
		binary.BigEndian.PutUint32(stscPayload[12:16], 1)
		binary.BigEndian.PutUint32(stscPayload[16:20], 1)
		binary.BigEndian.PutUint32(stscPayload[20:24], 3) // out of bounds for 1 chunk
		binary.BigEndian.PutUint32(stscPayload[24:28], 1)
		binary.BigEndian.PutUint32(stscPayload[28:32], 1)
		badStsc := makeTestBox("stsc", stscPayload)

		stsd := makeSyntheticStsd(baseVideoSpec)
		stts := encodeSttsBox([]mediaSample{{Duration: 1000}, {Duration: 1000}})
		stsz := encodeStszBox([]mediaSample{{Size: 16}, {Size: 16}})
		stco := encodeStcoBox([]uint64{0}, 100)
		stbl, _ := encodeContainerBox("stbl", stsd, stts, badStsc, stsz, stco)
		tr := &parsedTrack{HandlerType: "vide"}
		if err := parseStblBox(stbl, tr, 1024); err == nil {
			t.Fatal("expected error for out-of-range stsc first_chunk, got nil")
		}
	})

	t.Run("P1_5_CheckedMulDivOverflowNoPanic", func(t *testing.T) {
		if _, err := checkedMulDivRound(math.MaxUint64-10, 48000, 1000); err == nil {
			t.Fatal("expected overflow error from checkedMulDivRound, got nil")
		}
		// Verify huge v1 tfdt does not panic in resolveTrackElst.
		vt := &parsedTrack{HandlerType: "vide", Mdhd: parsedMdhd{Timescale: 1000}, TotalDuration: 1000, HasTFDT: true, FirstTFDT: math.MaxUint64 - 10}
		at := &parsedTrack{HandlerType: "soun", Mdhd: parsedMdhd{Timescale: 48000}, TotalDuration: 48000, HasTFDT: true, FirstTFDT: 0}
		if _, _, err := resolveTrackElst(vt, at, 48000, true); err == nil {
			t.Fatal("expected overflow error for huge tfdt, got nil")
		}
	})

	t.Run("P1_6_SampleOutsideMdatAndBadDescIndex", func(t *testing.T) {
		vBytes := buildSyntheticTrackMP4(t, baseVideoSpec)
		aBytes := buildSyntheticTrackMP4(t, baseAudioSpec)

		// Patch video stco chunk offset to 0 (points into ftyp, outside mdat).
		badOffset := bytes.Clone(vBytes)
		stcoPos := bytes.Index(badOffset, []byte("stco"))
		if stcoPos < 0 {
			t.Fatal("stco not found")
		}
		binary.BigEndian.PutUint32(badOffset[stcoPos+12:stcoPos+16], 0)
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(badOffset), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{}); err == nil {
			t.Fatal("expected error when stco points outside mdat, got nil")
		}

		// Patch video stsc sample_description_index to 2 when stsd only has 1 entry.
		badDesc := bytes.Clone(vBytes)
		stscPos := bytes.Index(badDesc, []byte("stsc"))
		if stscPos < 0 {
			t.Fatal("stsc not found")
		}
		binary.BigEndian.PutUint32(badDesc[stscPos+20:stscPos+24], 2)
		out.Reset()
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(badDesc), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{}); err == nil {
			t.Fatal("expected error for out-of-range sample_description_index, got nil")
		}
	})

	t.Run("P2_1_MixedCTTSOverflowRejected", func(t *testing.T) {
		samples := []mediaSample{
			{CTS: int64(math.MaxInt32) + 1}, // requires unsigned v0
			{CTS: -1},                       // requires signed v1
		}
		if _, err := encodeCttsBox(samples); err == nil {
			t.Fatal("expected error when track mixes >MaxInt32 and negative CTS, got nil")
		}
	})

	t.Run("P2_2_AudioStssPreservedWhenNonSync", func(t *testing.T) {
		aSpec := baseAudioSpec
		aSpec.samples = makeDeterministicSamples(20, 32, 1024, 0x80, nil, 5) // only every 5th sample is sync
		vBytes := buildSyntheticTrackMP4(t, baseVideoSpec)
		aBytes := buildSyntheticTrackMP4(t, aSpec)

		var out bytes.Buffer
		res, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vBytes), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{})
		if err != nil {
			t.Fatalf("MuxInterleavedMP4: %v", err)
		}
		if !res.Audio.HasStss {
			t.Fatal("expected Audio.HasStss=true for non-all-sync audio track")
		}
		gotAudio, err := readSourceTrack(context.Background(), bytes.NewReader(out.Bytes()), "soun")
		if err != nil {
			t.Fatalf("read back audio: %v", err)
		}
		for i, s := range gotAudio.Samples {
			wantSync := i%5 == 0
			if s.IsSync != wantSync {
				t.Fatalf("audio sample %d IsSync=%v, want %v", i, s.IsSync, wantSync)
			}
		}
	})

	t.Run("P2_4_CancelOnFinalProgressDoesNotOverwriteFile", func(t *testing.T) {
		dir := t.TempDir()
		vPath := filepath.Join(dir, "v.mp4")
		aPath := filepath.Join(dir, "a.m4a")
		outPath := filepath.Join(dir, "existing.m4v")
		if err := os.WriteFile(vPath, buildSyntheticTrackMP4(t, baseVideoSpec), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(aPath, buildSyntheticTrackMP4(t, baseAudioSpec), 0o600); err != nil {
			t.Fatal(err)
		}
		sentinel := []byte("ORIGINAL_DO_NOT_OVERWRITE")
		if err := os.WriteFile(outPath, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		_, err := MuxInterleavedMP4File(ctx, vPath, aPath, outPath, InterleavedMuxOptions{
			OnProgress: func(written, total uint64) {
				if written == total {
					cancel()
				}
			},
		})
		if err == nil {
			t.Fatal("expected context.Canceled error, got nil")
		}
		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("canceled mux overwrote existing file")
		}
	})

	t.Run("Nit_1_NonPrintableBrandRejected", func(t *testing.T) {
		vBytes := buildSyntheticTrackMP4(t, baseVideoSpec)
		aBytes := buildSyntheticTrackMP4(t, baseAudioSpec)
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vBytes), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{
			MajorBrand: "mp\x004",
		}); err == nil {
			t.Fatal("expected error for non-printable MajorBrand, got nil")
		}
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vBytes), bytes.NewReader(aBytes), &out, InterleavedMuxOptions{
			CompatibleBrands: []string{"bad"},
		}); err == nil {
			t.Fatal("expected error for invalid CompatibleBrand, got nil")
		}
	})

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return
	}

	t.Run("P1_1_FFmpeg_DelayMoov_BFrames_NoTailTruncation", func(t *testing.T) {
		dir := t.TempDir()
		vPath := filepath.Join(dir, "v_delay_moov.mp4")
		aPath := filepath.Join(dir, "a.m4a")
		outPath := filepath.Join(dir, "out.m4v")

		cmdV := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=3",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "30",
			"-movflags", "frag_keyframe+delay_moov+default_base_moof", vPath)
		if out, err := cmdV.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg video: %v\n%s", err, string(out))
		}
		cmdA := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
			"-c:a", "aac", "-b:a", "128k",
			"-movflags", "frag_keyframe+empty_moov+default_base_moof", aPath)
		if out, err := cmdA.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg audio: %v\n%s", err, string(out))
		}

		if _, err := MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, InterleavedMuxOptions{}); err != nil {
			t.Fatalf("MuxInterleavedMP4File: %v", err)
		}
		verifyFFmpegNullDecode(t, outPath)

		// Count decoded video frames via ffprobe -count_frames.
		cmdCnt := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
			"-count_frames", "-show_entries", "stream=nb_read_frames,duration", "-of", "csv=p=0", outPath)
		cntOut, err := cmdCnt.CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe count_frames: %v\n%s", err, string(cntOut))
		}
		fields := strings.Split(strings.TrimSpace(string(cntOut)), ",")
		if len(fields) < 2 {
			t.Fatalf("unexpected ffprobe output: %q", string(cntOut))
		}
		dur, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
		if err != nil {
			t.Fatalf("parse duration %q: %v", fields[0], err)
		}
		frames, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err != nil {
			t.Fatalf("parse frames %q: %v", fields[1], err)
		}
		if frames != 90 || math.Abs(dur-3.0) > 0.01 {
			t.Fatalf("B-frame delay_moov tail truncated: got %d frames, %.6fs (want 90 frames, 3.000s)", frames, dur)
		}
	})

	t.Run("P1_2_FFmpeg_MultiTraf_OmitTfhdOffset", func(t *testing.T) {
		dir := t.TempDir()
		dualPath := filepath.Join(dir, "dual_omit_tfhd.mp4")
		outPath := filepath.Join(dir, "out_dual.mp4")

		cmd := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "24",
			"-c:a", "aac", "-b:a", "128k",
			"-movflags", "frag_keyframe+empty_moov+omit_tfhd_offset", dualPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg dual fMP4: %v\n%s", err, string(out))
		}

		// Pass the dual-track fMP4 as both videoSrc and audioSrc to exercise
		// multi-traf implicit base_data_offset tracking across non-target trafs.
		if _, err := MuxInterleavedMP4File(context.Background(), dualPath, dualPath, outPath, InterleavedMuxOptions{}); err != nil {
			t.Fatalf("MuxInterleavedMP4File(omit_tfhd_offset): %v", err)
		}
		verifyFFmpegNullDecode(t, outPath)
		verifyFFprobeInterleavedPackets(t, outPath)
	})
}

// shiftVideoTFDTInFMP4 walks top-level moof boxes in raw and adds deltaTicks to
// the tfdt of every traf whose tfhd.track_id == targetTrackID.
func shiftVideoTFDTInFMP4(t *testing.T, raw []byte, targetTrackID uint32, deltaTicks uint64) []byte {
	t.Helper()
	out := bytes.Clone(raw)
	for off := 0; off < len(out); {
		typ, end, hdr, err := nextMP4Box(out, off, len(out))
		if err != nil {
			t.Fatalf("walk top-level box: %v", err)
		}
		if typ == "moof" {
			for mOff := off + hdr; mOff < end; {
				mTyp, mEnd, mHdr, err := nextMP4Box(out, mOff, end)
				if err != nil {
					t.Fatalf("walk moof: %v", err)
				}
				if mTyp == "traf" {
					var tid uint32
					var tfdtOff, tfdtEnd, tfdtHdr int
					for tOff := mOff + mHdr; tOff < mEnd; {
						tTyp, tEnd, tHdr, err := nextMP4Box(out, tOff, mEnd)
						if err != nil {
							t.Fatalf("walk traf: %v", err)
						}
						switch tTyp {
						case "tfhd":
							tid = binary.BigEndian.Uint32(out[tOff+tHdr+4 : tOff+tHdr+8])
						case "tfdt":
							tfdtOff, tfdtEnd, tfdtHdr = tOff, tEnd, tHdr
						}
						tOff = tEnd
					}
					if tid == targetTrackID && tfdtOff > 0 {
						ver := out[tfdtOff+tfdtHdr]
						if ver == 1 && tfdtOff+tfdtHdr+12 <= tfdtEnd {
							cur := binary.BigEndian.Uint64(out[tfdtOff+tfdtHdr+4 : tfdtOff+tfdtHdr+12])
							binary.BigEndian.PutUint64(out[tfdtOff+tfdtHdr+4:tfdtOff+tfdtHdr+12], cur+deltaTicks)
						} else if ver == 0 && tfdtOff+tfdtHdr+8 <= tfdtEnd {
							cur := uint64(binary.BigEndian.Uint32(out[tfdtOff+tfdtHdr+4 : tfdtOff+tfdtHdr+8]))
							binary.BigEndian.PutUint32(out[tfdtOff+tfdtHdr+4:tfdtOff+tfdtHdr+8], uint32(cur+deltaTicks))
						}
					}
				}
				mOff = mEnd
			}
		}
		off = end
	}
	return out
}

func TestMuxInterleavedMP4_AstraRound2Regressions(t *testing.T) {
	t.Run("P2_3_TinyInterleaveWindowDoesNotDrift", func(t *testing.T) {
		vt := &parsedTrack{
			HandlerType: "vide",
			Mdhd:        parsedMdhd{Timescale: 90000},
			Samples:     make([]mediaSample, 100),
		}
		for i := range vt.Samples {
			vt.Samples[i] = mediaSample{Size: 100, Duration: 3000, DescIndex: 1, IsSync: true}
		}
		at := &parsedTrack{
			HandlerType: "soun",
			Mdhd:        parsedMdhd{Timescale: 48000},
			Samples:     make([]mediaSample, 100),
		}
		for i := range at.Samples {
			at.Samples[i] = mediaSample{Size: 50, Duration: 1024, DescIndex: 1, IsSync: true}
		}
		for _, win := range []time.Duration{time.Nanosecond, time.Microsecond, 10 * time.Microsecond} {
			plan, err := planInterleavedChunks(context.Background(), vt, at, win)
			if err != nil {
				t.Fatalf("planInterleavedChunks(%v): %v", win, err)
			}
			// Track last video and audio DTS as chunks appear physically in mdat;
			// while both tracks remain active, adjacent V/A chunks must stay within
			// one video frame (~33.3ms) + one audio frame (~21.3ms) < 60ms.
			var vDTS, aDTS uint64
			var lastVSec, lastASec float64
			var haveV, haveA bool
			vDone, aDone := 0, 0
			for _, ch := range plan.chunks {
				if ch.isVideo {
					lastVSec = float64(vDTS) / 90000.0
					haveV = true
					for i := ch.startIdx; i < ch.endIdx; i++ {
						vDTS += uint64(vt.Samples[i].Duration)
						vDone++
					}
				} else {
					lastASec = float64(aDTS) / 48000.0
					haveA = true
					for i := ch.startIdx; i < ch.endIdx; i++ {
						aDTS += uint64(at.Samples[i].Duration)
						aDone++
					}
				}
				if haveV && haveA && vDone < len(vt.Samples) && aDone < len(at.Samples) {
					if diff := math.Abs(lastVSec - lastASec); diff > 0.06 {
						t.Fatalf("win=%v drifted: video=%.4fs audio=%.4fs diff=%.4fs", win, lastVSec, lastASec, diff)
					}
				}
			}
		}
	})

	t.Run("P2_4_SubTickEmptyEditDroppedAndOverlongFiniteEditRejected", func(t *testing.T) {
		vt := &parsedTrack{
			HandlerType:     "vide",
			MovieTimescale:  1_000_000,
			Mdhd:            parsedMdhd{Timescale: 90000},
			TotalDuration:   90000,
			PresentationEnd: 90000,
			HasElst:         true,
			Elst: []parsedElstEntry{
				{SegmentDuration: 1, MediaTime: -1, MediaRateInteger: 1},        // rounds to 0 at 48kHz -> dropped
				{SegmentDuration: 1_000_000, MediaTime: 0, MediaRateInteger: 1}, // 1s media
			},
		}
		at := &parsedTrack{HandlerType: "soun", Mdhd: parsedMdhd{Timescale: 48000}, TotalDuration: 48000}
		entries, _, err := resolveTrackElst(vt, at, 48000, false)
		if err != nil {
			t.Fatalf("resolveTrackElst(sub-tick empty): %v", err)
		}
		for _, e := range entries {
			if e.MediaTime == -1 && e.SegmentDuration == 0 {
				t.Fatalf("emitted illegal zero-duration empty edit: %+v", entries)
			}
		}

		// Overlong finite edit: 1s media with 60s finite edit must be rejected.
		vtBad := *vt
		vtBad.MovieTimescale = 1000
		vtBad.Elst = []parsedElstEntry{{SegmentDuration: 60000, MediaTime: 89999, MediaRateInteger: 1}}
		if _, _, err := resolveTrackElst(&vtBad, at, 48000, false); err == nil {
			t.Fatal("expected error for 60s finite edit on 1s media, got nil")
		}

		// Sub-tick finite media edit (1us @ 1MHz -> 0 @ 48kHz) must be rejected
		// instead of emitting segment_duration=0 (which reads back as indefinite).
		vtSubTick := *vt
		vtSubTick.Elst = []parsedElstEntry{{SegmentDuration: 1, MediaTime: 0, MediaRateInteger: 1}}
		if _, _, err := resolveTrackElst(&vtSubTick, at, 48000, false); err == nil {
			t.Fatal("expected error when finite media edit rounds down to zero, got nil")
		}
	})

	t.Run("P2_5_TrexZeroSampleDescIndexRejected", func(t *testing.T) {
		vSpec := syntheticTrackSpec{
			handlerType: "vide",
			codec:       "avc1",
			timescale:   30000,
			width:       320 << 16,
			height:      180 << 16,
			matrix:      identityMatrix36,
			extraBoxes:  [][]byte{makeTestBox("avcC", []byte{1, 0x64, 0, 0x1F, 0xFF})},
			fragmented:  true,
			fragSize:    4,
			samples:     makeDeterministicSamples(4, 32, 1000, 0x11, nil, 1),
		}
		vBytes := buildSyntheticTrackMP4(t, vSpec)
		// Patch trex.default_sample_description_index to 0.
		trexPos := bytes.Index(vBytes, []byte("trex"))
		if trexPos < 0 {
			t.Fatal("trex not found")
		}
		binary.BigEndian.PutUint32(vBytes[trexPos+12:trexPos+16], 0)
		if _, err := readSourceTrack(context.Background(), bytes.NewReader(vBytes), "vide"); err == nil {
			t.Fatal("expected error for trex default_sample_description_index=0, got nil")
		}
	})

	t.Run("P2_6_UniformStszExceedingFileSizeRejected", func(t *testing.T) {
		payload := make([]byte, 12)
		binary.BigEndian.PutUint32(payload[4:8], 1024)       // uniform sample_size = 1024
		binary.BigEndian.PutUint32(payload[8:12], 1_000_000) // 1 GB declared in a 4 KiB file
		stsz := makeTestBox("stsz", payload)
		if _, err := parseStszBox(stsz, 4096); err == nil {
			t.Fatal("expected error when uniform stsz total bytes exceed file size")
		}
	})

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return
	}

	probeVideoStartAndFrames := func(t *testing.T, path string) (float64, int) {
		t.Helper()
		cmd := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
			"-count_frames", "-show_entries", "stream=start_time,nb_read_frames", "-of", "csv=p=0", path)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe %s: %v\n%s", path, err, string(out))
		}
		parts := strings.Split(strings.TrimSpace(string(out)), ",")
		if len(parts) < 2 {
			t.Fatalf("unexpected ffprobe output: %q", string(out))
		}
		startSec, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		if err != nil {
			t.Fatalf("parse start_time %q: %v", parts[0], err)
		}
		frames, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			t.Fatalf("parse nb_read_frames %q: %v", parts[1], err)
		}
		return startSec, frames
	}

	t.Run("P1_1_and_P1_2_FFmpeg_BFrames_ShiftedTFDT", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			movflags string
		}{
			{name: "EmptyMoov_NoElst", movflags: "frag_keyframe+empty_moov+default_base_moof"},
			{name: "DelayMoov_WithElst", movflags: "frag_keyframe+delay_moov+default_base_moof"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				origPath := filepath.Join(dir, "orig.mp4")
				shiftedPath := filepath.Join(dir, "shifted.mp4")
				outPath := filepath.Join(dir, "muxed.mp4")

				cmd := exec.Command("ffmpeg", "-y", "-v", "error",
					"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=3",
					"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
					"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "30",
					"-c:a", "aac", "-b:a", "128k",
					"-movflags", tc.movflags, origPath)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("ffmpeg generate: %v\n%s", err, string(out))
				}

				raw, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				vt, err := readSourceTrack(context.Background(), bytes.NewReader(raw), "vide")
				if err != nil {
					t.Fatalf("readSourceTrack(vide): %v", err)
				}
				// Shift all video tfdt by +1 second (video timescale ticks).
				shifted := shiftVideoTFDTInFMP4(t, raw, vt.Tkhd.TrackID, uint64(vt.Mdhd.Timescale))
				if err := os.WriteFile(shiftedPath, shifted, 0o600); err != nil {
					t.Fatal(err)
				}

				wantStart, wantFrames := probeVideoStartAndFrames(t, shiftedPath)
				if wantFrames != 90 {
					t.Fatalf("unexpected input frame count %d (want 90)", wantFrames)
				}

				if _, err := MuxInterleavedMP4File(context.Background(), shiftedPath, shiftedPath, outPath, InterleavedMuxOptions{}); err != nil {
					t.Fatalf("MuxInterleavedMP4File: %v", err)
				}
				verifyFFmpegNullDecode(t, outPath)

				gotStart, gotFrames := probeVideoStartAndFrames(t, outPath)
				if gotFrames != wantFrames {
					t.Fatalf("%s frame count mismatch: got %d, want %d", tc.name, gotFrames, wantFrames)
				}
				if math.Abs(gotStart-wantStart) > 0.005 {
					t.Fatalf("%s video start_time mismatch: got %.6fs, want %.6fs", tc.name, gotStart, wantStart)
				}
			})
		}
	})

	t.Run("P2_1_FFmpeg_QuickTime_ALAC_v1_v2", func(t *testing.T) {
		dir := t.TempDir()
		vPath := filepath.Join(dir, "v.mp4")
		cmdV := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=1",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", vPath)
		if out, err := cmdV.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg video: %v\n%s", err, string(out))
		}

		for _, rate := range []string{"48000", "96000"} {
			t.Run("MOV_ALAC_"+rate, func(t *testing.T) {
				aPath := filepath.Join(dir, "alac_"+rate+".mov")
				outPath := filepath.Join(dir, "out_alac_"+rate+".mov")
				cmdA := exec.Command("ffmpeg", "-y", "-v", "error",
					"-f", "lavfi", "-i", "sine=frequency=440:sample_rate="+rate+":duration=1",
					"-c:a", "alac", aPath)
				if out, err := cmdA.CombinedOutput(); err != nil {
					t.Fatalf("ffmpeg alac mov %s: %v\n%s", rate, err, string(out))
				}
				if _, err := MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, InterleavedMuxOptions{}); err != nil {
					t.Fatalf("MuxInterleavedMP4File(ALAC %s MOV): %v", rate, err)
				}
				verifyFFmpegNullDecode(t, outPath)
			})
		}
	})

	t.Run("P1_FFmpeg_LowMovieTimescale24_32Frames", func(t *testing.T) {
		dir := t.TempDir()
		vPath := filepath.Join(dir, "v_ts24.mp4")
		aPath := filepath.Join(dir, "a.m4a")
		outPath := filepath.Join(dir, "out_ts24.mp4")

		cmdV := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30",
			"-frames:v", "32", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2",
			"-movie_timescale", "24", vPath)
		if out, err := cmdV.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg video ts24: %v\n%s", err, string(out))
		}
		cmdA := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1.1",
			"-c:a", "aac", "-b:a", "128k", aPath)
		if out, err := cmdA.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg audio: %v\n%s", err, string(out))
		}
		if _, err := MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, InterleavedMuxOptions{}); err != nil {
			t.Fatalf("MuxInterleavedMP4File(movie_timescale=24): %v", err)
		}
		verifyFFmpegNullDecode(t, outPath)
		_, gotFrames := probeVideoStartAndFrames(t, outPath)
		if gotFrames != 32 {
			t.Fatalf("got %d frames, want 32", gotFrames)
		}
	})
}

func TestMuxInterleavedMP4_SampleGroupEdgeCases(t *testing.T) {
	t.Run("FragmentSgpdV2DefaultIndexNotOutOfBounds", func(t *testing.T) {
		var groups trackSampleGroups
		traf := &mp4ff.TrafBox{}
		traf.AddChild(&mp4ff.SgpdBox{
			Version:                      2,
			GroupingType:                 "roll",
			DefaultLength:                2,
			DefaultGroupDescriptionIndex: 2, // points to 2nd local entry
			SampleGroupEntries: []mp4ff.SampleGroupEntry{
				&mp4ff.RollSampleGroupEntry{RollDistance: -1},
				&mp4ff.RollSampleGroupEntry{RollDistance: -2},
			},
		})
		if err := mergeTrackFragmentSampleGroups(&groups, traf, 0, 4); err != nil {
			t.Fatalf("mergeTrackFragmentSampleGroups: %v", err)
		}
		dt := groups.sgpdByType["roll"]
		if dt == nil {
			t.Fatal("missing roll sgpd")
		}
		sgpd := dt.buildSgpd()
		if sgpd == nil || len(sgpd.SampleGroupEntries) != 1 {
			t.Fatalf("expected 1 interned sgpd entry, got %+v", sgpd)
		}
		if int(sgpd.DefaultGroupDescriptionIndex) > len(sgpd.SampleGroupEntries) {
			t.Fatalf("sgpd default_group_description_index %d exceeds entry count %d",
				sgpd.DefaultGroupDescriptionIndex, len(sgpd.SampleGroupEntries))
		}
		mt := groups.sbgpByKey[sampleGroupKey{groupingType: "roll", param: 0}]
		if mt == nil || len(mt.sampleCounts) != 1 || mt.sampleCounts[0] != 4 || mt.groupIndices[0] != 1 {
			t.Fatalf("unexpected sbgp mapping: %+v", mt)
		}
	})

	t.Run("CrossParamZeroPaddingPreserved", func(t *testing.T) {
		var groups trackSampleGroups
		makeTraf := func(param uint32, dist int16) *mp4ff.TrafBox {
			traf := &mp4ff.TrafBox{}
			traf.AddChild(&mp4ff.SgpdBox{
				Version:            1,
				GroupingType:       "roll",
				DefaultLength:      2,
				SampleGroupEntries: []mp4ff.SampleGroupEntry{&mp4ff.RollSampleGroupEntry{RollDistance: dist}},
			})
			traf.AddChild(&mp4ff.SbgpBox{
				Version:                 1,
				GroupingType:            "roll",
				GroupingTypeParameter:   param,
				SampleCounts:            []uint32{2},
				GroupDescriptionIndices: []uint32{sbgpFragmentIndexBase + 1},
			})
			return traf
		}
		// 3 fragments x 2 samples with params 0 -> 7 -> 0.
		if err := mergeTrackFragmentSampleGroups(&groups, makeTraf(0, -1), 0, 2); err != nil {
			t.Fatalf("frag 0: %v", err)
		}
		if err := mergeTrackFragmentSampleGroups(&groups, makeTraf(7, -2), 2, 2); err != nil {
			t.Fatalf("frag 1: %v", err)
		}
		if err := mergeTrackFragmentSampleGroups(&groups, makeTraf(0, -3), 4, 2); err != nil {
			t.Fatalf("frag 2: %v", err)
		}

		expand := func(mt *sampleGroupMapTable) []uint32 {
			var out []uint32
			for i, c := range mt.sampleCounts {
				for range c {
					out = append(out, mt.groupIndices[i])
				}
			}
			return out
		}
		got0 := expand(groups.sbgpByKey[sampleGroupKey{groupingType: "roll", param: 0}])
		got7 := expand(groups.sbgpByKey[sampleGroupKey{groupingType: "roll", param: 7}])
		want0 := []uint32{1, 1, 0, 0, 3, 3}
		want7 := []uint32{0, 0, 2, 2, 0, 0}
		if len(got0) != len(want0) || len(got7) != len(want7) {
			t.Fatalf("length mismatch: got0=%v got7=%v", got0, got7)
		}
		for i := range want0 {
			if got0[i] != want0[i] || got7[i] != want7[i] {
				t.Fatalf("mapping mismatch: got0=%v (want %v), got7=%v (want %v)", got0, want0, got7, want7)
			}
		}
	})
}
