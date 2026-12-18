package classic

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func TestFMP4SegmenterEncryptedAndSeek(t *testing.T) {
	t.Parallel()

	vKey := bytes.Repeat([]byte{0x12}, 16)
	vIV := bytes.Repeat([]byte{0x34}, 16)
	aKey := bytes.Repeat([]byte{0x56}, 16)
	aIV := bytes.Repeat([]byte{0x78}, 16)
	keys := map[string]TrackKey{
		"video": {Key: vKey, IV: vIV},
		"audio": {Key: aKey, IV: aIV},
	}

	enc, clearVideo, clearAudio := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)
	src := &countingRangeSource{data: enc}

	// TargetSegmentDur of 100ms splits on both keyframes (sample 0 and sample 4, each 4*3000/90000 = 133.3ms).
	seg, err := OpenFMP4Segmenter(context.Background(), src, int64(len(enc)), keys, FMP4Options{
		TargetSegmentDur: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("OpenFMP4Segmenter: %v", err)
	}

	if got, want := seg.VideoMIMEType(), `video/mp4; codecs="avc1.640028"`; got != want {
		t.Fatalf("VideoMIMEType() = %q, want %q", got, want)
	}
	if got, want := seg.AudioMIMEType(), `audio/mp4; codecs="mp4a.40.2"`; got != want {
		t.Fatalf("AudioMIMEType() = %q, want %q", got, want)
	}
	if seg.Width() != 1920 || seg.Height() != 1080 {
		t.Fatalf("size = %dx%d, want 1920x1080", seg.Width(), seg.Height())
	}
	if !seg.HasAudio() {
		t.Fatalf("HasAudio() = false, want true")
	}
	if seg.SegmentCount() != 2 {
		t.Fatalf("SegmentCount() = %d, want 2 (keyframes at 0 and 4)", seg.SegmentCount())
	}
	if idx := seg.SegmentIndexForTime(0); idx != 0 {
		t.Fatalf("SegmentIndexForTime(0) = %d, want 0", idx)
	}
	if idx := seg.SegmentIndexForTime(150 * time.Millisecond); idx != 1 {
		t.Fatalf("SegmentIndexForTime(150ms) = %d, want 1", idx)
	}
	if idx := seg.SegmentIndexForTime(10 * time.Second); idx != 1 {
		t.Fatalf("SegmentIndexForTime(10s) = %d, want 1", idx)
	}

	// Verify VideoInit + all VideoSegments parse cleanly via mp4ff and match cleartext samples.
	vStream := bytes.NewBuffer(seg.VideoInit())
	aStream := bytes.NewBuffer(seg.AudioInit())
	reqsBefore := src.reqs.Load()
	for i := 0; i < seg.SegmentCount(); i++ {
		vf, af, err := seg.ReadSegmentPair(context.Background(), i, uint32(i+1))
		if err != nil {
			t.Fatalf("ReadSegmentPair(%d): %v", i, err)
		}
		vStream.Write(vf)
		aStream.Write(af)
	}
	// Interleaved tracks should coalesce each segment pair into 1 Range request (2 total).
	if gotReqs := src.reqs.Load() - reqsBefore; gotReqs != 2 {
		t.Fatalf("ReadSegmentPair issued %d Range requests for 2 interleaved segments, want 2", gotReqs)
	}

	vFile, err := mp4ff.DecodeFile(bytes.NewReader(vStream.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile video fMP4: %v", err)
	}
	for _, issue := range vFile.CheckBrands() {
		if issue.Severity == mp4ff.BrandError {
			t.Fatalf("video fMP4 CheckBrands error: %v", issue)
		}
	}
	if vFile.Init == nil || vFile.Init.Moov == nil || vFile.Init.Moov.Mvex == nil {
		t.Fatalf("video fMP4 missing init/moov/mvex")
	}
	// Verify elst is preserved with fragmented open-ended SegmentDuration == 0.
	vTrak := vFile.Init.Moov.Trak
	if vTrak.Edts == nil || len(vTrak.Edts.Elst) == 0 || len(vTrak.Edts.Elst[0].Entries) == 0 {
		t.Fatalf("video fMP4 init missing edts/elst")
	}
	if got := vTrak.Edts.Elst[0].Entries[0].SegmentDuration; got != 0 {
		t.Fatalf("video fMP4 elst SegmentDuration = %d, want 0", got)
	}
	if got := vTrak.Edts.Elst[0].Entries[0].MediaTime; got != 3000 {
		t.Fatalf("video fMP4 elst MediaTime = %d, want 3000", got)
	}
	// Verify no sinf or free box leaked into stsd.
	for _, ch := range vTrak.Mdia.Minf.Stbl.Stsd.Children[0].(*mp4ff.VisualSampleEntryBox).Children {
		if ch.Type() == "sinf" || ch.Type() == "free" {
			t.Fatalf("unexpected %q box in video fMP4 init stsd", ch.Type())
		}
	}

	trexV := vFile.Init.Moov.Mvex.Trex
	var gotVideoSamples []mp4ff.FullSample
	for _, frag := range vFile.Segments[0].Fragments {
		fs, ferr := frag.GetFullSamples(trexV)
		if ferr != nil {
			t.Fatalf("video GetFullSamples: %v", ferr)
		}
		if len(fs) == 0 || !fs[0].IsSync() {
			t.Fatalf("video fragment does not start with a sync sample")
		}
		gotVideoSamples = append(gotVideoSamples, fs...)
	}
	if len(gotVideoSamples) != len(clearVideo) {
		t.Fatalf("video sample count = %d, want %d", len(gotVideoSamples), len(clearVideo))
	}
	wantCTOs := []int32{3000, 0, 6000, -3000, 3000, 0, 6000, -3000}
	for i, fs := range gotVideoSamples {
		if !bytes.Equal(fs.Data, clearVideo[i]) {
			t.Fatalf("video sample %d decrypted payload mismatch", i)
		}
		if fs.DecodeTime != uint64(i)*3000 {
			t.Fatalf("video sample %d DecodeTime = %d, want %d", i, fs.DecodeTime, uint64(i)*3000)
		}
		if fs.CompositionTimeOffset != wantCTOs[i] {
			t.Fatalf("video sample %d CTO = %d, want %d", i, fs.CompositionTimeOffset, wantCTOs[i])
		}
		wantSync := i == 0 || i == 4
		if fs.IsSync() != wantSync {
			t.Fatalf("video sample %d IsSync = %v, want %v", i, fs.IsSync(), wantSync)
		}
	}

	aFile, err := mp4ff.DecodeFile(bytes.NewReader(aStream.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile audio fMP4: %v", err)
	}
	for _, issue := range aFile.CheckBrands() {
		if issue.Severity == mp4ff.BrandError {
			t.Fatalf("audio fMP4 CheckBrands error: %v", issue)
		}
	}
	trexA := aFile.Init.Moov.Mvex.Trex
	var gotAudioSamples []mp4ff.FullSample
	for _, frag := range aFile.Segments[0].Fragments {
		fs, ferr := frag.GetFullSamples(trexA)
		if ferr != nil {
			t.Fatalf("audio GetFullSamples: %v", ferr)
		}
		gotAudioSamples = append(gotAudioSamples, fs...)
	}
	if len(gotAudioSamples) != len(clearAudio) {
		t.Fatalf("audio sample count = %d, want %d", len(gotAudioSamples), len(clearAudio))
	}
	for i, fs := range gotAudioSamples {
		if !bytes.Equal(fs.Data, clearAudio[i]) {
			t.Fatalf("audio sample %d decrypted payload mismatch", i)
		}
		if fs.DecodeTime != uint64(i)*1024 {
			t.Fatalf("audio sample %d DecodeTime = %d, want %d", i, fs.DecodeTime, uint64(i)*1024)
		}
	}
}

func TestFMP4SegmenterMissingKeyAndConcurrentReads(t *testing.T) {
	t.Parallel()

	vKey := bytes.Repeat([]byte{0x21}, 16)
	vIV := bytes.Repeat([]byte{0x43}, 16)
	aKey := bytes.Repeat([]byte{0x65}, 16)
	aIV := bytes.Repeat([]byte{0x87}, 16)
	enc, _, _ := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)

	// Missing video key must fail cleanly.
	if _, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), map[string]TrackKey{
		"audio": {Key: aKey, IV: aIV},
	}, FMP4Options{}); err == nil {
		t.Fatalf("expected error when encrypted video key is missing")
	}

	seg, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), map[string]TrackKey{
		"video": {Key: vKey, IV: vIV},
		"audio": {Key: aKey, IV: aIV},
	}, FMP4Options{TargetSegmentDur: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("OpenFMP4Segmenter: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			idx := id % seg.SegmentCount()
			if _, err := seg.ReadVideoSegment(context.Background(), idx, uint32(id+1)); err != nil {
				t.Errorf("ReadVideoSegment(%d): %v", idx, err)
			}
			if _, err := seg.ReadAudioSegment(context.Background(), idx, uint32(id+1)); err != nil {
				t.Errorf("ReadAudioSegment(%d): %v", idx, err)
			}
		}(g)
	}
	wg.Wait()
}

func TestFMP4SegmenterReviewRegressions(t *testing.T) {
	t.Parallel()

	vKey := bytes.Repeat([]byte{0x12}, 16)
	vIV := bytes.Repeat([]byte{0x34}, 16)
	aKey := bytes.Repeat([]byte{0x56}, 16)
	aIV := bytes.Repeat([]byte{0x78}, 16)
	keys := map[string]TrackKey{
		"video": {Key: vKey, IV: vIV},
		"audio": {Key: aKey, IV: aIV},
	}

	// 1. MaxSegmentBytes bounds segment fetch and payload memory.
	t.Run("max_segment_bytes", func(t *testing.T) {
		t.Parallel()
		enc, _, _ := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)
		seg, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, FMP4Options{
			TargetSegmentDur: 100 * time.Millisecond,
			MaxSegmentBytes:  1024,
		})
		if err != nil {
			t.Fatalf("OpenFMP4Segmenter: %v", err)
		}
		if _, _, err := seg.ReadSegmentPair(context.Background(), 0, 1); err == nil {
			t.Fatalf("expected error when segment exceeds MaxSegmentBytes")
		}
	})

	// 2. HEVC constraint flags MIME formatting (no hardcoded .B0).
	t.Run("hevc_mime_constraints", func(t *testing.T) {
		t.Parallel()
		vse := mp4ff.NewVisualSampleEntryBox("hvc1")
		hvcc := &mp4ff.HvcCBox{}
		hvcc.GeneralProfileIDC = 1
		hvcc.GeneralProfileCompatibilityFlags = 0x60000000
		hvcc.GeneralLevelIDC = 30
		hvcc.GeneralConstraintIndicatorFlags = 0x900000000000
		vse.AddChild(hvcc)
		got, err := visualMIMEType(vse)
		if err != nil {
			t.Fatalf("visualMIMEType: %v", err)
		}
		if want := `video/mp4; codecs="hvc1.1.6.L30.90"`; got != want {
			t.Fatalf("HEVC MIME = %q, want %q", got, want)
		}
	})

	// 3. Non-MPEG-4 Audio OTI (e.g. MP3 0x6B) emits mp4a.6B without .2 suffix.
	t.Run("mp4a_non_mpeg4_oti", func(t *testing.T) {
		t.Parallel()
		ase := mp4ff.NewAudioSampleEntryBox("mp4a")
		esds := &mp4ff.EsdsBox{
			ESDescriptor: mp4ff.ESDescriptor{
				DecConfigDescriptor: &mp4ff.DecoderConfigDescriptor{
					ObjectType: 0x6B,
				},
			},
		}
		ase.AddChild(esds)
		got, err := audioMIMEType(ase)
		if err != nil {
			t.Fatalf("audioMIMEType: %v", err)
		}
		if want := `audio/mp4; codecs="mp4a.6B"`; got != want {
			t.Fatalf("audio MIME = %q, want %q", got, want)
		}
	})

	// 4. Tail moov with size==0 and extended 64-bit size==1 decodes cleanly.
	t.Run("tail_moov_open_and_ext64", func(t *testing.T) {
		t.Parallel()
		enc, _, _ := buildSyntheticClassicAVContainer(t, true, vKey, vIV, aKey, aIV)
		moovBox, ok := findRawBox(enc, 0, len(enc), "moov")
		if !ok {
			t.Fatalf("missing moov")
		}
		// Variant A: size=0 open-ended tail moov.
		openMoov := append([]byte(nil), enc...)
		openMoov[moovBox.start+0] = 0
		openMoov[moovBox.start+1] = 0
		openMoov[moovBox.start+2] = 0
		openMoov[moovBox.start+3] = 0
		if _, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(openMoov)), int64(len(openMoov)), keys, FMP4Options{}); err != nil {
			t.Fatalf("OpenFMP4Segmenter(size=0 tail moov): %v", err)
		}

		// Variant B: size=1 64-bit extended header tail moov (mdat offsets unchanged because moov is at tail).
		extMoov := make([]byte, 0, len(enc)+8)
		extMoov = append(extMoov, enc[:moovBox.start]...)
		var hdr16 [16]byte
		hdr16[3] = 1
		copy(hdr16[4:8], "moov")
		extSize := uint64(moovBox.end - moovBox.start + 8)
		hdr16[8] = byte(extSize >> 56)
		hdr16[9] = byte(extSize >> 48)
		hdr16[10] = byte(extSize >> 40)
		hdr16[11] = byte(extSize >> 32)
		hdr16[12] = byte(extSize >> 24)
		hdr16[13] = byte(extSize >> 16)
		hdr16[14] = byte(extSize >> 8)
		hdr16[15] = byte(extSize)
		extMoov = append(extMoov, hdr16[:]...)
		extMoov = append(extMoov, enc[moovBox.payload:moovBox.end]...)
		if _, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(extMoov)), int64(len(extMoov)), keys, FMP4Options{}); err != nil {
			t.Fatalf("OpenFMP4Segmenter(ext64 tail moov): %v", err)
		}
	})

	// 5. Reject first video sample non-sync (stss omits sample 1).
	t.Run("reject_non_sync_first_sample", func(t *testing.T) {
		t.Parallel()
		enc, _, _ := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)
		// Mutate first stss entry from 1 to 2.
		idx := bytes.Index(enc, []byte("stss"))
		if idx < 0 {
			t.Fatalf("missing stss")
		}
		// stss payload: 4B ver/flags, 4B count, 4B sample#1.
		enc[idx+4+4+4+3] = 2
		if _, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, FMP4Options{}); err == nil {
			t.Fatalf("expected error when first video sample is not sync")
		}
	})

	// 6. Reject out-of-bounds stco in RandomAccessReader and FMP4Segmenter.
	t.Run("reject_oob_stco", func(t *testing.T) {
		t.Parallel()
		enc, _, _ := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)
		idx := bytes.Index(enc, []byte("stco"))
		if idx < 0 {
			t.Fatalf("missing stco")
		}
		// Overwrite first chunk offset with 0x7fffffff (way past fileSize).
		offPos := idx + 4 + 4 + 4
		enc[offPos+0] = 0x7f
		enc[offPos+1] = 0xff
		enc[offPos+2] = 0xff
		enc[offPos+3] = 0xff
		if _, err := OpenRandomAccess(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, RandomAccessOptions{}); err == nil {
			t.Fatalf("expected RandomAccessReader error on out-of-bounds stco")
		}
		if _, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, FMP4Options{}); err == nil {
			t.Fatalf("expected FMP4Segmenter error on out-of-bounds stco")
		}
	})

	// 7. PTS-based seeking with B-frame CTO + elst edit list.
	t.Run("pts_seek_with_elst", func(t *testing.T) {
		t.Parallel()
		// Video timescale 90000, elst media_time=3000, frame 0: dts=0 cto=3000 -> pts=0;
		// frame 4 (2nd keyframe): dts=12000 cto=3000 -> pts=12000 (133.33ms).
		// Add CTO=6000 on frame 4? Here frame 4 already has pts=12000 (133.33ms).
		// Check that 130ms selects segment 0, 134ms selects segment 1!
		enc, _, _ := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)
		seg, err := OpenFMP4Segmenter(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, FMP4Options{
			TargetSegmentDur: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("OpenFMP4Segmenter: %v", err)
		}
		if got := seg.SegmentIndexForTime(130 * time.Millisecond); got != 0 {
			t.Fatalf("SegmentIndexForTime(130ms) = %d, want 0", got)
		}
		if got := seg.SegmentIndexForTime(134 * time.Millisecond); got != 1 {
			t.Fatalf("SegmentIndexForTime(134ms) = %d, want 1", got)
		}
	})
}
