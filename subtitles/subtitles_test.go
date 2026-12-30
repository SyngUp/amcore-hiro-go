package subtitles_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/Eyevinn/mp4ff/avc"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"

	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/subtitles"
)

func TestCEA608PopOnRollUpAndPTSSorting(t *testing.T) {
	t.Parallel()
	// Pop-on caption with duplicate control codes, musical note (0x11 0x37),
	// and out-of-order PTS packets (simulating B-frame decode order).
	pkts := []subtitles.CEA608Packet{
		{PTS: 1000 * time.Millisecond, Seq: 1, B1: 0x14, B2: 0x20},  // RCL
		{PTS: 1000 * time.Millisecond, Seq: 2, B1: 0x14, B2: 0x20},  // duplicate RCL (ignored)
		{PTS: 1050 * time.Millisecond, Seq: 3, B1: 0x14, B2: 0x2E},  // ENM
		{PTS: 1100 * time.Millisecond, Seq: 4, B1: 0x14, B2: 0x70},  // PAC row 15
		{PTS: 1150 * time.Millisecond, Seq: 5, B1: 0x11, B2: 0x37},  // ♪
		{PTS: 1250 * time.Millisecond, Seq: 7, B1: 'l', B2: 'l'},    // out-of-order later PTS
		{PTS: 1200 * time.Millisecond, Seq: 6, B1: ' ', B2: 'H'},    // earlier PTS
		{PTS: 1220 * time.Millisecond, Seq: 8, B1: 'e', B2: 0x00},   // between H and ll
		{PTS: 1300 * time.Millisecond, Seq: 9, B1: 'o', B2: '!'},    // o!
		{PTS: 1500 * time.Millisecond, Seq: 10, B1: 0x14, B2: 0x2F}, // EOC -> displays at 1.5s
		{PTS: 4000 * time.Millisecond, Seq: 11, B1: 0x14, B2: 0x2C}, // EDM -> clears at 4.0s
	}
	cues := subtitles.DecodeCEA608(pkts)
	if len(cues) != 1 {
		t.Fatalf("cues = %+v, want 1", cues)
	}
	if cues[0].Start != 1500*time.Millisecond || cues[0].End != 4000*time.Millisecond || cues[0].Text != "♪ Hello!" {
		t.Fatalf("got cue = %+v, want 1.5s..4.0s %q", cues[0], "♪ Hello!")
	}
}

func TestSEIGa94AndClcpExtraction(t *testing.T) {
	t.Parallel()
	// Build a minimal ATSC A/53 GA94 T.35 payload with 1 valid Field-1 pair ('H','i')
	// and an emulation-prevention sequence inside an H.264 SEI NAL (type 6).
	t35 := []byte{
		0xB5, 0x00, 0x31, 'G', 'A', '9', '4', 0x03,
		0x41, // process_cc_data=1, cc_count=1
		0xFF,
		0xFC, 'H', 'i', // cc_valid=1 (0x04), cc_type=0 (NTSC field 1)
	}
	var sei []byte
	sei = append(sei, 0x06) // H.264 SEI NAL header
	sei = append(sei, 0x04) // payloadType = user_data_registered_itu_t_t35
	sei = append(sei, byte(len(t35)))
	sei = append(sei, t35...)
	sei = append(sei, 0x80)

	// Wrap in 4-byte length-prefixed MP4 sample.
	sample := make([]byte, 4+len(sei))
	binary.BigEndian.PutUint32(sample[0:4], uint32(len(sei)))
	copy(sample[4:], sei)

	pairs := subtitles.ExtractCC1FromSample(sample, 4, false)
	if len(pairs) != 1 || pairs[0] != [2]byte{'H', 'i'} {
		t.Fatalf("H.264 SEI pairs = %v, want [['H' 'i']]", pairs)
	}

	// HEVC PREFIX_SEI_NUT (39 => header byte 0 = 39<<1 = 78 = 0x4E, byte 1 = 0x01).
	hevcNAL := append([]byte{0x4E, 0x01}, sei[1:]...)
	hevcPairs := subtitles.ExtractCC1FromNALUnit(hevcNAL, true)
	if len(hevcPairs) != 1 || hevcPairs[0] != [2]byte{'H', 'i'} {
		t.Fatalf("HEVC SEI pairs = %v, want [['H' 'i']]", hevcPairs)
	}

	// Classic/Apple clcp cdat atom.
	cdat := []byte{0, 0, 0, 12, 'c', 'd', 'a', 't', 'O', 'K', 0, 0}
	clcpPairs := subtitles.ExtractCC1FromClcpSample(cdat)
	if len(clcpPairs) != 1 || clcpPairs[0] != [2]byte{'O', 'K'} {
		t.Fatalf("clcp pairs = %v, want [['O' 'K']]", clcpPairs)
	}
}

func TestWebVTTParseAndFormatRoundtrip(t *testing.T) {
	t.Parallel()
	seg1 := "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:00:01.250 --> 00:00:03.500 align:center\n<i>First</i> &amp; line\n\n"
	seg2 := "WEBVTT\n\n00:00:01.250 --> 00:00:03.500\nFirst & line\n\n00:00:04.000 --> 00:00:06.100\nSecond line\n"
	cues := subtitles.MergeWebVTTSegments([]string{seg1, seg2})
	if len(cues) != 2 {
		t.Fatalf("cues = %+v, want 2", cues)
	}
	if cues[0].Text != "First & line" || cues[1].Text != "Second line" {
		t.Fatalf("unexpected cue texts: %+v", cues)
	}
	srt := subtitles.FormatSRT(cues)
	if !strings.Contains(srt, "00:00:01,250 --> 00:00:03,500\nFirst & line") {
		t.Fatalf("unexpected SRT:\n%s", srt)
	}
	vtt := subtitles.FormatWebVTT(cues)
	reparsed := subtitles.ParseWebVTT(vtt)
	if len(reparsed) != 2 || reparsed[1].Start != 4*time.Second {
		t.Fatalf("WebVTT roundtrip failed: %+v", reparsed)
	}
}

func TestMuxTx3gSubtitlesRoundtripAndFFprobe(t *testing.T) {
	t.Parallel()
	videoMP4 := buildMinimalFMP4ForSubtitleTest(t, "vide", "avc1", 24000, 1920, 1080, []byte{0, 0, 0, 4, 0x65, 1, 2, 3})
	audioMP4 := buildMinimalFMP4ForSubtitleTest(t, "soun", "mp4a", 48000, 0, 0, []byte{0xDE, 0xAD, 0xBE, 0xEF})

	tmpDir := t.TempDir()
	outPath := filepath.Join(tmpDir, "muxed-sub.mp4")
	vPath := filepath.Join(tmpDir, "v.mp4")
	aPath := filepath.Join(tmpDir, "a.mp4")
	if err := os.WriteFile(vPath, videoMP4, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, audioMP4, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := ammp4.MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, ammp4.InterleavedMuxOptions{
		MajorBrand:  "mp42",
		HeadPadding: 32 << 10,
		Subtitles: []ammp4.SubtitleTrackInput{{
			Language: "en",
			Name:     "English",
			Cues: []ammp4.SubtitleCue{
				{Start: 500 * time.Millisecond, End: 2500 * time.Millisecond, Text: "♪ This ain't for the best"},
				{Start: 3000 * time.Millisecond, End: 5200 * time.Millisecond, Text: "My reputation's never been worse"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("MuxInterleavedMP4File: %v", err)
	}
	if len(res.Subtitles) != 1 || res.Subtitles[0].TrackID != 3 || res.Subtitles[0].Codec != "tx3g" {
		t.Fatalf("unexpected subtitle summary: %+v", res.Subtitles)
	}

	// Verify pure-Go ExtractFromMP4 reads back the exact tx3g track & cues.
	f, err := os.Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tracks, err := subtitles.ExtractFromMP4(f)
	if err != nil {
		t.Fatalf("ExtractFromMP4: %v", err)
	}
	if len(tracks) != 1 || tracks[0].Kind != subtitles.KindTx3g || tracks[0].Language != "en" || len(tracks[0].Cues) != 2 {
		t.Fatalf("ExtractFromMP4 = %+v", tracks)
	}
	if tracks[0].Cues[0].Text != "♪ This ain't for the best" || tracks[0].Cues[1].Start != 3*time.Second {
		t.Fatalf("unexpected extracted cues: %+v", tracks[0].Cues)
	}

	// Verify WriteTags in-place preserves the tx3g subtitle track cleanly.
	if err := ammp4.WriteTags(context.Background(), outPath, ammp4.TrackTags{
		MediaType: ammp4.MediaTypeMusicVideo,
		Title:     "Delicate",
		Artist:    "Taylor Swift",
	}, ammp4.TagWriteOptions{}); err != nil {
		t.Fatalf("WriteTags after tx3g mux: %v", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	tracksAfter, err := subtitles.ExtractFromMP4(f)
	if err != nil || len(tracksAfter) != 1 || len(tracksAfter[0].Cues) != 2 {
		t.Fatalf("ExtractFromMP4 after WriteTags = (%+v, %v)", tracksAfter, err)
	}

	// Bidirectional third-party verification with ffprobe & ffmpeg when installed.
	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		out, err := exec.Command(ffprobe, "-v", "error", "-show_streams", "-select_streams", "s", "-of", "compact", outPath).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe failed: %v\n%s", err, string(out))
		}
		s := string(out)
		if !strings.Contains(s, "codec_name=mov_text") || !strings.Contains(s, "codec_tag_string=tx3g") || !strings.Contains(s, "tag:language=eng") {
			t.Fatalf("ffprobe did not recognize tx3g track cleanly:\n%s", s)
		}
	}
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		srtOut := filepath.Join(tmpDir, "out.srt")
		out, err := exec.Command(ffmpeg, "-y", "-i", outPath, "-map", "0:s:0", srtOut).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg tx3g->srt failed: %v\n%s", err, string(out))
		}
		srt, err := os.ReadFile(srtOut)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(srt), "This ain't for the best") || !strings.Contains(string(srt), "never been worse") {
			t.Fatalf("ffmpeg extracted unexpected srt:\n%s", string(srt))
		}
	}
}

func buildMinimalFMP4ForSubtitleTest(t *testing.T, handler, codec string, ts uint32, w, h uint16, sample []byte) []byte {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	init.AddEmptyTrack(ts, handler, "eng")
	trak := init.Moov.Traks[0]
	switch codec {
	case "avc1":
		avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
		vse := mp4ff.CreateVisualSampleEntryBox("avc1", w, h, avcC)
		trak.Mdia.Minf.Stbl.Stsd.AddChild(vse)
		trak.Tkhd.Width = mp4ff.Fixed32(uint32(w) << 16)
		trak.Tkhd.Height = mp4ff.Fixed32(uint32(h) << 16)
	case "mp4a":
		esds := mp4ff.CreateEsdsBox([]byte{0x11, 0x90})
		ase := mp4ff.CreateAudioSampleEntryBox("mp4a", 2, 16, uint16(ts), esds)
		trak.Mdia.Minf.Stbl.Stsd.AddChild(ase)
	}
	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	frag.AddFullSample(mp4ff.FullSample{
		Sample: mp4ff.Sample{Flags: 0x02000000, Dur: ts, Size: uint32(len(sample))},
		Data:   sample,
	})
	if err := frag.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeCdatSample(pairs ...[2]byte) []byte {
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

func TestExtractFromMP4RebasesNonZeroTFDTAndFragmentOrigin(t *testing.T) {
	t.Parallel()
	// Simulate Apple Music HLS fMP4 where track 1 (vide, ts=24000) starts at
	// tfdt=240000 (10.000s) and track 2 (clcp, ts=30000) starts later at
	// tfdt=402000 (13.400s) with an EDM clear at 462000 (15.400s).
	init := mp4ff.CreateEmptyInit()
	init.AddEmptyTrack(24000, "vide", "eng")
	avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
	vse := mp4ff.CreateVisualSampleEntryBox("avc1", 1920, 1080, avcC)
	init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AddChild(vse)

	init.AddEmptyTrack(30000, "subt", "eng")
	init.Moov.Traks[1].Mdia.Hdlr.HandlerType = "clcp"
	c608Raw := []byte{0, 0, 0, 16, 'c', '6', '0', '8', 0, 0, 0, 0, 0, 0, 0, 1}
	c608, err := mp4ff.DecodeBox(0, bytes.NewReader(c608Raw))
	if err != nil {
		t.Fatal(err)
	}
	init.Moov.Traks[1].Mdia.Minf.Stbl.Stsd.AddChild(c608)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	// Video fragment starting at tfdt = 240000 (10.000s).
	vFrag, err := mp4ff.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	vFrag.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 1001, Size: 8},
		DecodeTime: 240000,
		Data:       []byte{0, 0, 0, 4, 0x65, 1, 2, 3},
	})

	// CLCP fragment 1 at 13.400s (402000 / 30000): RCL + ENM + PAC row 15 + "Hi" + EOC.
	cc1Data := makeCdatSample(
		[2]byte{0x14, 0x20}, // RCL
		[2]byte{0x14, 0x2E}, // ENM
		[2]byte{0x14, 0x70}, // PAC row 15
		[2]byte{'H', 'i'},
		[2]byte{0x14, 0x2F}, // EOC
	)
	cFrag1, err := mp4ff.CreateFragment(2, 2)
	if err != nil {
		t.Fatal(err)
	}
	cFrag1.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 30000, Size: uint32(len(cc1Data))},
		DecodeTime: 402000,
		Data:       cc1Data,
	})

	// CLCP fragment 2 at 15.400s (462000 / 30000): EDM.
	cc2Data := makeCdatSample([2]byte{0x14, 0x2C})
	cFrag2, err := mp4ff.CreateFragment(3, 2)
	if err != nil {
		t.Fatal(err)
	}
	cFrag2.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 30000, Size: uint32(len(cc2Data))},
		DecodeTime: 462000,
		Data:       cc2Data,
	})

	var segBuf bytes.Buffer
	for _, fr := range []*mp4ff.Fragment{vFrag, cFrag1, cFrag2} {
		if err := fr.Encode(&segBuf); err != nil {
			t.Fatal(err)
		}
	}

	// Verify FragmentMediaOrigin prefers vide track's 10.000s origin (not clcp's 13.400s).
	origin, ok := subtitles.FragmentMediaOrigin(init, segBuf.Bytes())
	if !ok || origin != 10*time.Second {
		t.Fatalf("FragmentMediaOrigin = (%v, %v), want (10s, true)", origin, ok)
	}

	// Verify ExtractFromMP4 rebases cues against the 10.000s video origin -> 3.400s..5.400s.
	full := append(initBuf.Bytes(), segBuf.Bytes()...)
	mp4Orig, ok := subtitles.MP4PresentationOrigin(bytes.NewReader(full))
	if !ok || mp4Orig != 10*time.Second {
		t.Fatalf("MP4PresentationOrigin = (%v, %v), want (10s, true)", mp4Orig, ok)
	}
	tracks, err := subtitles.ExtractFromMP4(bytes.NewReader(full))
	if err != nil {
		t.Fatalf("ExtractFromMP4: %v", err)
	}
	if len(tracks) != 1 || len(tracks[0].Cues) != 1 {
		t.Fatalf("tracks = %+v, want 1 track with 1 cue", tracks)
	}
	got := tracks[0].Cues[0]
	if got.Text != "Hi" || got.Start != 3400*time.Millisecond || got.End != 5400*time.Millisecond {
		t.Fatalf("got cue = %+v, want 3.4s..5.4s %q", got, "Hi")
	}
}

func TestWebVTTTimestampMapAndAppleBlankLine(t *testing.T) {
	t.Parallel()
	// Segment 0 starts at 10.000s (900000 @ 90kHz) with Apple's spurious blank
	// line between timing and text; segment 1 starts at 20.000s (1800000 @ 90kHz)
	// with LOCAL=00:00:00.000 so cue 00:00:02.500 maps to 12.500s on the 0-based
	// timeline, plus an empty cue immediately followed by a real cue.
	seg0 := "WEBVTT\nKind: captions\nLanguage: en\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n" +
		"00:00:03.400 --> 00:00:05.400\n\n" +
		"First line after blank\n\n" +
		"00:00:06.000 --> 00:00:07.000\n\n" +
		"00:00:07.500 --> 00:00:09.000\n" +
		"Second line\n"
	seg1 := "WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:1800000\n\n" +
		"00:00:02.500 --> 00:00:05.000\n" +
		"Third line\n"

	origin := 10 * time.Second
	cues := subtitles.MergeWebVTTSegmentsWithOptions([]string{seg0, seg1}, subtitles.WebVTTOptions{
		MediaOrigin: &origin,
		MaxDuration: 14 * time.Second,
	})
	if len(cues) != 3 {
		t.Fatalf("cues = %+v, want 3 cues", cues)
	}
	if cues[0].Text != "First line after blank" || cues[0].Start != 3400*time.Millisecond || cues[0].End != 5400*time.Millisecond {
		t.Fatalf("cue[0] = %+v", cues[0])
	}
	if cues[1].Text != "Second line" || cues[1].Start != 7500*time.Millisecond || cues[1].End != 9000*time.Millisecond {
		t.Fatalf("cue[1] = %+v", cues[1])
	}
	if cues[2].Text != "Third line" || cues[2].Start != 12500*time.Millisecond || cues[2].End != 14000*time.Millisecond {
		t.Fatalf("cue[2] = %+v (expected MaxDuration clamp to 14s)", cues[2])
	}

	// Verify 33-bit MPEG-TS wraparound (just below 2^33 wrapping past 0).
	const mpegtsMod = int64(1) << 33
	wrapTicks := float64(mpegtsMod - 90000)
	wrapOrigin := time.Duration(wrapTicks / 90000.0 * float64(time.Second))
	wrapSeg := "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:90000,LOCAL:00:00:00.000\n\n00:00:01.000 --> 00:00:03.000\nWrapped\n"
	wrapped := subtitles.ParseWebVTTWithOptions(wrapSeg, subtitles.WebVTTOptions{MediaOrigin: &wrapOrigin})
	if len(wrapped) != 1 || wrapped[0].Text != "Wrapped" ||
		wrapped[0].Start != 3000*time.Millisecond || wrapped[0].End != 5000*time.Millisecond {
		t.Fatalf("wrapped = %+v, want 3s..5s Wrapped", wrapped)
	}
}

type sparseSpan struct {
	start int64
	data  []byte
}

// trackingSparseReader serves a large synthetic MP4 without holding megabytes
// of dummy video payload in memory, while recording read buffer sizes, total
// bytes read, and buffer backing addresses for sample reads.
type trackingSparseReader struct {
	size        int64
	pos         int64
	spans       []sparseSpan
	fillerFrame []byte
	fillerStart int64
	fillerEnd   int64
	frameSize   int64

	maxReadLen     int
	totalBytesRead int64
	sampleBufPtrs  map[uintptr]struct{}
	sampleReads    int
}

func (r *trackingSparseReader) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case 0:
		next = offset
	case 1:
		next = r.pos + offset
	case 2:
		next = r.size + offset
	default:
		return 0, os.ErrInvalid
	}
	if next < 0 {
		return 0, os.ErrInvalid
	}
	r.pos = next
	return r.pos, nil
}

func (r *trackingSparseReader) Read(p []byte) (int, error) {
	if len(p) > r.maxReadLen {
		r.maxReadLen = len(p)
	}
	if r.pos >= r.size {
		return 0, io.EOF
	}
	avail := r.size - r.pos
	n := len(p)
	if int64(n) > avail {
		n = int(avail)
	}
	if r.frameSize > 0 && int64(n) == r.frameSize && r.pos >= r.fillerStart && r.pos < r.fillerEnd {
		if r.sampleBufPtrs == nil {
			r.sampleBufPtrs = make(map[uintptr]struct{})
		}
		r.sampleBufPtrs[uintptr(unsafe.Pointer(&p[0]))] = struct{}{}
		r.sampleReads++
	}
	out := p[:n]
	clear(out)
	if len(r.fillerFrame) > 0 && r.pos < r.fillerEnd && r.pos+int64(n) > r.fillerStart {
		lo := max(r.pos, r.fillerStart)
		hi := min(r.pos+int64(n), r.fillerEnd)
		for cur := lo; cur < hi; {
			rel := (cur - r.fillerStart) % int64(len(r.fillerFrame))
			chunk := min(hi-cur, int64(len(r.fillerFrame))-rel)
			copy(out[cur-r.pos:cur-r.pos+chunk], r.fillerFrame[rel:rel+chunk])
			cur += chunk
		}
	}
	for _, sp := range r.spans {
		spEnd := sp.start + int64(len(sp.data))
		if r.pos >= spEnd || r.pos+int64(n) <= sp.start {
			continue
		}
		lo := max(r.pos, sp.start)
		hi := min(r.pos+int64(n), spEnd)
		copy(out[lo-r.pos:hi-r.pos], sp.data[lo-sp.start:hi-sp.start])
	}
	r.pos += int64(n)
	r.totalBytesRead += int64(n)
	return n, nil
}

func makeAVCSEISample(padTo int, pairs ...[2]byte) []byte {
	var sample []byte
	if len(pairs) > 0 {
		t35 := []byte{
			0xB5, 0x00, 0x31, 'G', 'A', '9', '4', 0x03,
			byte(0x40 | len(pairs)), // process_cc_data=1, cc_count=len(pairs)
			0xFF,
		}
		for _, p := range pairs {
			t35 = append(t35, 0xFC, p[0], p[1])
		}
		var sei []byte
		sei = append(sei, 0x06) // H.264 SEI NAL
		sei = append(sei, 0x04) // user_data_registered_itu_t_t35
		sei = append(sei, byte(len(t35)))
		sei = append(sei, t35...)
		sei = append(sei, 0x80)
		sample = binary.BigEndian.AppendUint32(sample, uint32(len(sei)))
		sample = append(sample, sei...)
	}
	if len(sample)+5 <= padTo {
		rem := padTo - len(sample) - 4
		sample = binary.BigEndian.AppendUint32(sample, uint32(rem))
		sample = append(sample, 0x65) // non-SEI IDR slice NAL
		sample = append(sample, make([]byte, rem-1)...)
	}
	return sample
}

func makeTx3gSample(text string) []byte {
	out := make([]byte, 2+len(text))
	binary.BigEndian.PutUint16(out[0:2], uint16(len(text)))
	copy(out[2:], text)
	return out
}

func TestExtractFromMP4LazyMdatAndStreamingVideoSEI(t *testing.T) {
	t.Parallel()

	const (
		frameSize = 64 << 10 // 64 KiB per video frame
		ts        = uint32(1000)
		frameDur  = uint32(100) // 100 ms per frame
	)
	filler := makeAVCSEISample(frameSize)
	seiShow := makeAVCSEISample(frameSize,
		[2]byte{0x14, 0x20}, // RCL
		[2]byte{0x14, 0x2E}, // ENM
		[2]byte{0x14, 0x70}, // PAC row 15
		[2]byte{'H', 'i'},
		[2]byte{0x14, 0x2F}, // EOC
	)
	seiClear := makeAVCSEISample(frameSize, [2]byte{0x14, 0x2C}) // EDM

	t.Run("progressive_video_sei_streams_without_allocating_mdat", func(t *testing.T) {
		t.Parallel()
		const numFrames = 192 // 192 * 64 KiB = 12 MiB mdat
		mdatPayloadSize := uint64(numFrames) * frameSize

		ftyp := mp4ff.NewFtyp("mp42", 0, []string{"mp42", "isom"})
		var ftypBuf bytes.Buffer
		if err := ftyp.Encode(&ftypBuf); err != nil {
			t.Fatal(err)
		}

		buildMoov := func(chunkOff uint32) []byte {
			init := mp4ff.CreateEmptyInit()
			init.AddEmptyTrack(ts, "vide", "eng")
			trak := init.Moov.Traks[0]
			avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
			vse := mp4ff.CreateVisualSampleEntryBox("avc1", 1920, 1080, avcC)
			stbl := trak.Mdia.Minf.Stbl
			stbl.Stsd.AddChild(vse)
			stbl.Stts.SampleCount = []uint32{numFrames}
			stbl.Stts.SampleTimeDelta = []uint32{frameDur}
			_ = stbl.Stsc.AddEntry(1, numFrames, 1)
			stbl.Stsz.SampleNumber = numFrames
			stbl.Stsz.SampleUniformSize = frameSize
			stbl.Stco.ChunkOffset = []uint32{chunkOff}
			var buf bytes.Buffer
			if err := init.Moov.Encode(&buf); err != nil {
				t.Fatal(err)
			}
			return buf.Bytes()
		}

		probeMoov := buildMoov(0)
		mdatHeader := make([]byte, 8)
		binary.BigEndian.PutUint32(mdatHeader[0:4], uint32(8+mdatPayloadSize))
		copy(mdatHeader[4:8], "mdat")
		mdatPayloadStart := int64(ftypBuf.Len() + len(probeMoov) + len(mdatHeader))
		moovBytes := buildMoov(uint32(mdatPayloadStart))

		prefix := bytes.Join([][]byte{ftypBuf.Bytes(), moovBytes, mdatHeader}, nil)
		sr := &trackingSparseReader{
			size:        mdatPayloadStart + int64(mdatPayloadSize),
			fillerFrame: filler,
			fillerStart: mdatPayloadStart,
			fillerEnd:   mdatPayloadStart + int64(mdatPayloadSize),
			frameSize:   frameSize,
			spans: []sparseSpan{
				{start: 0, data: prefix},
				{start: mdatPayloadStart + 10*frameSize, data: seiShow},  // 1.0s
				{start: mdatPayloadStart + 30*frameSize, data: seiClear}, // 3.0s
			},
		}

		tracks, err := subtitles.ExtractFromMP4(sr)
		if err != nil {
			t.Fatalf("ExtractFromMP4: %v", err)
		}
		if len(tracks) != 1 || tracks[0].Kind != subtitles.KindCC || len(tracks[0].Cues) != 1 {
			t.Fatalf("tracks = %+v, want 1 KindCC track with 1 cue", tracks)
		}
		cue := tracks[0].Cues[0]
		if cue.Text != "Hi" || cue.Start != time.Second || cue.End != 3*time.Second {
			t.Fatalf("got cue = %+v, want 1s..3s Hi", cue)
		}
		if sr.maxReadLen > frameSize {
			t.Fatalf("max Read buffer = %d bytes, want <= %d (mdat was loaded eagerly)", sr.maxReadLen, frameSize)
		}
		if sr.sampleReads != numFrames {
			t.Fatalf("sampleReads = %d, want %d", sr.sampleReads, numFrames)
		}
		if len(sr.sampleBufPtrs) != 1 {
			t.Fatalf("allocated %d distinct sample buffers across %d frames, want 1 reusable scratch buffer", len(sr.sampleBufPtrs), numFrames)
		}
	})

	t.Run("fragmented_video_sei_streams_and_rebases_tfdt", func(t *testing.T) {
		t.Parallel()
		const (
			numFrags       = 4
			framesPerFrag  = 32 // 4 * 32 * 64 KiB = 8 MiB across 4 moof+mdat fragments
			originTicks    = uint64(10000)
			fragPayloadLen = framesPerFrag * frameSize
		)
		init := mp4ff.CreateEmptyInit()
		init.AddEmptyTrack(ts, "vide", "eng")
		avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
		vse := mp4ff.CreateVisualSampleEntryBox("avc1", 1920, 1080, avcC)
		init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AddChild(vse)
		var initBuf bytes.Buffer
		if err := init.Encode(&initBuf); err != nil {
			t.Fatal(err)
		}

		var spans []sparseSpan
		spans = append(spans, sparseSpan{start: 0, data: initBuf.Bytes()})
		pos := int64(initBuf.Len())
		firstMdatStart := int64(-1)
		for fi := range numFrags {
			moof := &mp4ff.MoofBox{}
			moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: uint32(fi + 1)})
			traf := &mp4ff.TrafBox{}
			traf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
			traf.AddChild(mp4ff.CreateTfdt(originTicks + uint64(fi*framesPerFrag)*uint64(frameDur)))
			trun := mp4ff.CreateTrun(1)
			trun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
			for range framesPerFrag {
				trun.Samples = append(trun.Samples, mp4ff.Sample{Dur: frameDur, Size: frameSize})
			}
			traf.AddChild(trun)
			moof.AddChild(traf)
			trun.DataOffset = int32(moof.Size() + 8)

			var moofBuf bytes.Buffer
			if err := moof.Encode(&moofBuf); err != nil {
				t.Fatal(err)
			}
			mdatHdr := make([]byte, 8)
			binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+fragPayloadLen))
			copy(mdatHdr[4:8], "mdat")
			hdr := append(moofBuf.Bytes(), mdatHdr...)
			spans = append(spans, sparseSpan{start: pos, data: hdr})
			payloadStart := pos + int64(len(hdr))
			if firstMdatStart < 0 {
				firstMdatStart = payloadStart
			}
			// Fragment 0 frame 10 -> 11.0s (rebased 1.0s): show "Hi".
			if fi == 0 {
				spans = append(spans, sparseSpan{start: payloadStart + 10*frameSize, data: seiShow})
			}
			// Fragment 2 frame 1 -> 16.5s (rebased 6.5s): clear.
			if fi == 2 {
				spans = append(spans, sparseSpan{start: payloadStart + frameSize, data: seiClear})
			}
			pos = payloadStart + fragPayloadLen
		}

		sr := &trackingSparseReader{
			size:        pos,
			fillerFrame: filler,
			fillerStart: firstMdatStart,
			fillerEnd:   pos,
			frameSize:   frameSize,
			spans:       spans,
		}
		tracks, err := subtitles.ExtractFromMP4(sr)
		if err != nil {
			t.Fatalf("ExtractFromMP4(fragmented): %v", err)
		}
		if len(tracks) != 1 || tracks[0].Kind != subtitles.KindCC || len(tracks[0].Cues) != 1 {
			t.Fatalf("tracks = %+v, want 1 KindCC track with 1 cue", tracks)
		}
		cue := tracks[0].Cues[0]
		if cue.Text != "Hi" || cue.Start != time.Second || cue.End != 6500*time.Millisecond {
			t.Fatalf("got cue = %+v, want 1s..6.5s Hi", cue)
		}
		if sr.maxReadLen > frameSize {
			t.Fatalf("max Read buffer = %d bytes, want <= %d (fragment mdat loaded eagerly)", sr.maxReadLen, frameSize)
		}
		if sr.sampleReads != numFrags*framesPerFrag {
			t.Fatalf("sampleReads = %d, want %d", sr.sampleReads, numFrags*framesPerFrag)
		}
		if len(sr.sampleBufPtrs) != 1 {
			t.Fatalf("allocated %d distinct sample buffers across fragmented video, want 1 reusable scratch buffer", len(sr.sampleBufPtrs))
		}
	})

	t.Run("tx3g_and_clcp_priority_skip_large_video_mdat", func(t *testing.T) {
		t.Parallel()
		const videoBytes = 12 << 20 // 12 MiB video payload inside mdat

		tx3gSample := makeTx3gSample("Timed text wins")
		clcpShow := makeCdatSample(
			[2]byte{0x14, 0x20},
			[2]byte{0x14, 0x2E},
			[2]byte{0x14, 0x70},
			[2]byte{'C', 'C'},
			[2]byte{0x14, 0x2F},
		)
		clcpClear := makeCdatSample([2]byte{0x14, 0x2C})

		for _, includeTx3g := range []bool{true, false} {
			name := "clcp_over_vide"
			if includeTx3g {
				name = "tx3g_over_clcp_and_vide"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				init := mp4ff.CreateEmptyInit()
				init.AddEmptyTrack(ts, "vide", "eng")
				avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
				init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AddChild(mp4ff.CreateVisualSampleEntryBox("avc1", 1920, 1080, avcC))

				init.AddEmptyTrack(ts, "subt", "eng")
				init.Moov.Traks[1].Mdia.Hdlr.HandlerType = "clcp"
				c608, err := mp4ff.DecodeBox(0, bytes.NewReader([]byte{0, 0, 0, 16, 'c', '6', '0', '8', 0, 0, 0, 0, 0, 0, 0, 1}))
				if err != nil {
					t.Fatal(err)
				}
				init.Moov.Traks[1].Mdia.Minf.Stbl.Stsd.AddChild(c608)

				if includeTx3g {
					init.AddEmptyTrack(ts, "sbtl", "eng")
					tx3gRaw := make([]byte, 46)
					binary.BigEndian.PutUint32(tx3gRaw[0:4], uint32(len(tx3gRaw)))
					copy(tx3gRaw[4:8], "tx3g")
					binary.BigEndian.PutUint16(tx3gRaw[14:16], 1)
					tx3gBox, err := mp4ff.DecodeBox(0, bytes.NewReader(tx3gRaw))
					if err != nil {
						t.Fatal(err)
					}
					init.Moov.Traks[2].Mdia.Minf.Stbl.Stsd.AddChild(tx3gBox)
				}

				var initBuf bytes.Buffer
				if err := init.Encode(&initBuf); err != nil {
					t.Fatal(err)
				}

				// Build a single fragmented moof+mdat with 12 MiB dummy video + small clcp (+ optional tx3g).
				moof := &mp4ff.MoofBox{}
				moof.AddChild(&mp4ff.MfhdBox{SequenceNumber: 1})

				vTraf := &mp4ff.TrafBox{}
				vTraf.AddChild(&mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
				vTraf.AddChild(mp4ff.CreateTfdt(0))
				vTrun := mp4ff.CreateTrun(1)
				vTrun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
				vTrun.Samples = []mp4ff.Sample{{Dur: 3000, Size: videoBytes}}
				vTraf.AddChild(vTrun)
				moof.AddChild(vTraf)

				cTraf := &mp4ff.TrafBox{}
				cTraf.AddChild(&mp4ff.TfhdBox{TrackID: 2, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
				cTraf.AddChild(mp4ff.CreateTfdt(1000))
				cTrun := mp4ff.CreateTrun(1)
				cTrun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
				cTrun.Samples = []mp4ff.Sample{
					{Dur: 2000, Size: uint32(len(clcpShow))},
					{Dur: 1000, Size: uint32(len(clcpClear))},
				}
				cTraf.AddChild(cTrun)
				moof.AddChild(cTraf)

				var tTrun *mp4ff.TrunBox
				if includeTx3g {
					tTraf := &mp4ff.TrafBox{}
					tTraf.AddChild(&mp4ff.TfhdBox{TrackID: 3, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag})
					tTraf.AddChild(mp4ff.CreateTfdt(500))
					tTrun = mp4ff.CreateTrun(1)
					tTrun.Flags = mp4ff.TrunDataOffsetPresentFlag | mp4ff.TrunSampleDurationPresentFlag | mp4ff.TrunSampleSizePresentFlag
					tTrun.Samples = []mp4ff.Sample{{Dur: 2000, Size: uint32(len(tx3gSample))}}
					tTraf.AddChild(tTrun)
					moof.AddChild(tTraf)
				}

				basePayloadOff := int32(moof.Size() + 8)
				vTrun.DataOffset = basePayloadOff
				cTrun.DataOffset = basePayloadOff + videoBytes
				extraBytes := len(clcpShow) + len(clcpClear)
				if includeTx3g {
					tTrun.DataOffset = basePayloadOff + videoBytes + int32(extraBytes)
					extraBytes += len(tx3gSample)
				}

				var moofBuf bytes.Buffer
				if err := moof.Encode(&moofBuf); err != nil {
					t.Fatal(err)
				}
				mdatPayloadLen := int64(videoBytes + extraBytes)
				mdatHdr := make([]byte, 8)
				binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+mdatPayloadLen))
				copy(mdatHdr[4:8], "mdat")

				prefix := bytes.Join([][]byte{initBuf.Bytes(), moofBuf.Bytes(), mdatHdr}, nil)
				payloadStart := int64(len(prefix))
				tail := append(append([]byte(nil), clcpShow...), clcpClear...)
				if includeTx3g {
					tail = append(tail, tx3gSample...)
				}

				sr := &trackingSparseReader{
					size: payloadStart + mdatPayloadLen,
					spans: []sparseSpan{
						{start: 0, data: prefix},
						{start: payloadStart + videoBytes, data: tail},
					},
				}

				tracks, err := subtitles.ExtractFromMP4(sr)
				if err != nil {
					t.Fatalf("ExtractFromMP4: %v", err)
				}
				if includeTx3g {
					if len(tracks) != 1 || tracks[0].Kind != subtitles.KindTx3g || len(tracks[0].Cues) != 1 || tracks[0].Cues[0].Text != "Timed text wins" {
						t.Fatalf("tracks = %+v, want tx3g cue", tracks)
					}
				} else {
					if len(tracks) != 1 || tracks[0].Kind != subtitles.KindCLCP || len(tracks[0].Cues) != 1 || tracks[0].Cues[0].Text != "CC" {
						t.Fatalf("tracks = %+v, want clcp cue", tracks)
					}
				}
				if sr.totalBytesRead >= 64<<10 {
					t.Fatalf("totalBytesRead = %d, want < 64 KiB (12 MiB video mdat should be skipped lazily)", sr.totalBytesRead)
				}
			})
		}
	})
}
