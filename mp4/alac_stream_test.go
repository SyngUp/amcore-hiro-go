package mp4

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"slices"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func encryptFairPlaySample(t *testing.T, keyBytes, ivBytes, plain []byte) []byte {
	t.Helper()
	out := bytes.Clone(plain)
	n := len(out) &^ (aes.BlockSize - 1)
	if n > 0 {
		blk, err := aes.NewCipher(keyBytes)
		if err != nil {
			t.Fatal(err)
		}
		cipher.NewCBCEncrypter(blk, ivBytes).CryptBlocks(out[:n], out[:n])
	}
	return out
}

func buildEncryptedALACStream(t *testing.T, params ALACParams, sampleRate uint32, keyBytes, ivBytes []byte, packets [][]byte) []byte {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(sampleRate, "audio", "und")

	entry := makeEncryptedAudioEntry("alac", "cbcs", make([]byte, 16), 0, make([]byte, 16), 1, 0)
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
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		t.Fatal(err)
	}

	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	var dt uint64
	for _, pkt := range packets {
		ct := encryptFairPlaySample(t, keyBytes, ivBytes, pkt)
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, params.MaxSamplesPerFrame, uint32(len(ct)), 0),
			DecodeTime: dt,
			Data:       ct,
		})
		dt += uint64(params.MaxSamplesPerFrame)
	}
	if err := frag.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decodeStreamSamples(t *testing.T, fmp4 []byte) (samples [][]byte, decodeTimes []uint64) {
	t.Helper()
	f, err := mp4ff.DecodeFile(bytes.NewReader(fmp4))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	var trex *mp4ff.TrexBox
	if f.Init != nil && f.Init.Moov != nil && f.Init.Moov.Mvex != nil && len(f.Init.Moov.Mvex.Trexs) > 0 {
		trex = f.Init.Moov.Mvex.Trexs[0]
	}
	for i, seg := range f.Segments {
		for j, frag := range seg.Fragments {
			full, err := frag.GetFullSamples(trex)
			if err != nil {
				t.Fatalf("seg %d frag %d GetFullSamples: %v", i, j, err)
			}
			for _, s := range full {
				samples = append(samples, s.Data)
				decodeTimes = append(decodeTimes, s.DecodeTime)
			}
		}
	}
	return samples, decodeTimes
}

func TestDecryptStreamRefragmentALACConcealCrossChunkAndEOF(t *testing.T) {
	t.Parallel()
	const fl = 4096
	const rate = 44100
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	l0, r0 := makeSmoothWave(fl, 16, 0)
	l1, r1 := makeSmoothWave(fl, 16, fl)
	l2, r2 := makeSmoothWave(fl, 16, 2*fl)
	l3, r3 := makeSmoothWave(fl, 16, 3*fl)

	// Packet 0: clean escape.
	// Packet 1: visible damaged escape placed at chunk 1 boundary (two-sided lookahead into Packet 2).
	// Packet 2: clean escape (right-side lookahead for Packet 1).
	// Packet 3: invisible damaged escape (TYPE_END=111, dirty pad) at EOF (causal AR fallback).
	pkt0 := buildTestEscapePacket(t, 16, 2, l0, r0, nil)
	pkt1 := buildTestEscapePacket(t, 16, 2, l1, r1, []byte{0x10, 0x40, 0x00, 0x00})
	pkt2 := buildTestEscapePacket(t, 16, 2, l2, r2, nil)
	pkt3 := buildTestEscapePacket(t, 16, 2, l3, r3, []byte{0x10, 0x40, 0x01, 0xc1})
	if !InspectALACPacket(pkt3, params).InvisibleDamagedEscape() {
		t.Fatalf("expected pkt3 to be invisible damaged escape, got %+v", InspectALACPacket(pkt3, params))
	}

	// Reference expectations.
	wantP1TwoSided := bytes.Clone(pkt1)
	if !ConcealALACEscapePacket(wantP1TwoSided, pkt2, params) {
		t.Fatalf("reference two-sided concealment failed for pkt1")
	}
	wantP1Causal := bytes.Clone(pkt1)
	if !ConcealALACEscapePacket(wantP1Causal, nil, params) {
		t.Fatalf("reference causal concealment failed for pkt1")
	}
	wantP3EOF := bytes.Clone(pkt3)
	if !ConcealALACEscapePacket(wantP3EOF, nil, params) {
		t.Fatalf("reference EOF concealment failed for pkt3")
	}

	keyBytes := bytes.Repeat([]byte{0x42}, 16)
	ivBytes := bytes.Repeat([]byte{0x24}, 16)
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	fpDec, err := NewFairPlayDecrypter(fpKey)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(int, bool) (SampleDecrypter, error) { return fpDec, nil }

	raw := buildEncryptedALACStream(t, params, rate, keyBytes, ivBytes, [][]byte{pkt0, pkt1, pkt2, pkt3})

	// 180ms at 44.1 kHz = ~7938 samples -> chunk 1 gets exactly 2 packets (0, 1) so pkt1 sits on the boundary!
	var out bytes.Buffer
	var gotReport ALACRepairReport
	reportCalled := false
	err = DecryptStream(context.Background(), bytes.NewReader(raw), &out, keyOf, StreamOptions{
		Mode:             OutputRefragment,
		FragmentDuration: 180 * time.Millisecond,
		ALACRepair:       ALACRepairConceal,
		OnALACRepair: func(r ALACRepairReport) {
			gotReport = r
			reportCalled = true
		},
	})
	if err != nil {
		t.Fatalf("DecryptStream(ALACRepairConceal): %v", err)
	}
	if !reportCalled {
		t.Fatalf("expected OnALACRepair callback to fire")
	}
	if gotReport.TotalPackets != 4 ||
		gotReport.DamagedEscapeFrames != 2 ||
		gotReport.InvisibleDamagedFrames != 1 ||
		gotReport.ConcealedEscapeFrames != 2 ||
		gotReport.PatchedPackets != 2 ||
		gotReport.SamplesPerFrame != fl ||
		!slices.Equal(gotReport.DamagedFrameIndices, []int{2, 4}) {
		t.Fatalf("unexpected report: %+v", gotReport)
	}

	gotSamples, gotTimes := decodeStreamSamples(t, out.Bytes())
	if len(gotSamples) != 4 {
		t.Fatalf("decoded %d samples, want 4", len(gotSamples))
	}
	wantTimes := []uint64{0, fl, 2 * fl, 3 * fl}
	if !slices.Equal(gotTimes, wantTimes) {
		t.Fatalf("decodeTimes = %v, want %v", gotTimes, wantTimes)
	}
	if !bytes.Equal(gotSamples[0], pkt0) {
		t.Fatalf("clean pkt0 modified")
	}
	if !bytes.Equal(gotSamples[1], wantP1TwoSided) {
		t.Fatalf("pkt1 did not match two-sided cross-chunk concealment (matchedCausal=%v)", bytes.Equal(gotSamples[1], wantP1Causal))
	}
	if !bytes.Equal(gotSamples[2], pkt2) {
		t.Fatalf("clean pkt2 modified")
	}
	if !bytes.Equal(gotSamples[3], wantP3EOF) {
		t.Fatalf("pkt3 did not match EOF causal concealment")
	}
	for i, s := range gotSamples {
		st := InspectALACPacket(s, params)
		if !st.CleanTerminator() || st.DamagedEscape() {
			t.Fatalf("output sample %d not clean: %+v", i, st)
		}
	}

	// Verify ALACRepairTerminatorsOnly patches terminators without altering PCM bits.
	var termOut bytes.Buffer
	var termReport ALACRepairReport
	err = DecryptStream(context.Background(), bytes.NewReader(raw), &termOut, keyOf, StreamOptions{
		Mode:             OutputRefragment,
		FragmentDuration: 180 * time.Millisecond,
		ALACRepair:       ALACRepairTerminatorsOnly,
		OnALACRepair:     func(r ALACRepairReport) { termReport = r },
	})
	if err != nil {
		t.Fatalf("DecryptStream(ALACRepairTerminatorsOnly): %v", err)
	}
	if termReport.ConcealedEscapeFrames != 0 || termReport.PatchedPackets != 2 || termReport.DamagedEscapeFrames != 2 {
		t.Fatalf("unexpected terminator-only report: %+v", termReport)
	}
	termSamples, _ := decodeStreamSamples(t, termOut.Bytes())
	if bytes.Equal(termSamples[1], wantP1TwoSided) {
		t.Fatalf("ALACRepairTerminatorsOnly unexpectedly concealed PCM samples")
	}
	if !InspectALACPacket(termSamples[1], params).CleanTerminator() {
		t.Fatalf("ALACRepairTerminatorsOnly did not restore clean terminator on pkt1")
	}

	// Verify ALACRepairNone leaves damaged packets untouched.
	var noneOut bytes.Buffer
	err = DecryptStream(context.Background(), bytes.NewReader(raw), &noneOut, keyOf, StreamOptions{
		Mode:             OutputRefragment,
		FragmentDuration: 180 * time.Millisecond,
		ALACRepair:       ALACRepairNone,
	})
	if err != nil {
		t.Fatalf("DecryptStream(ALACRepairNone): %v", err)
	}
	noneSamples, _ := decodeStreamSamples(t, noneOut.Bytes())
	if !bytes.Equal(noneSamples[1], pkt1) || !bytes.Equal(noneSamples[3], pkt3) {
		t.Fatalf("ALACRepairNone modified packets")
	}
}

func TestDecryptStreamALACConcealEdgeCases(t *testing.T) {
	t.Parallel()
	const fl = 4096
	const rate = 44100
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	l0, r0 := makeSmoothWave(fl, 16, 0)
	l1, r1 := makeSmoothWave(fl, 16, fl)
	pkt0 := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
	pkt1 := buildTestEscapePacket(t, 16, 2, l1, r1, []byte{0x10, 0x40, 0x00, 0x00})

	keyBytes := bytes.Repeat([]byte{0x51}, 16)
	ivBytes := bytes.Repeat([]byte{0x15}, 16)
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	fpDec, err := NewFairPlayDecrypter(fpKey)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(int, bool) (SampleDecrypter, error) { return fpDec, nil }

	// Case 1: Single-sample stream whose sole sample is a damaged escape frame.
	singleRaw := buildEncryptedALACStream(t, params, rate, keyBytes, ivBytes, [][]byte{pkt0})
	var singleOut bytes.Buffer
	var singleRep ALACRepairReport
	err = DecryptStream(context.Background(), bytes.NewReader(singleRaw), &singleOut, keyOf, StreamOptions{
		Mode:             OutputRefragment,
		FragmentDuration: 50 * time.Millisecond,
		ALACRepair:       ALACRepairConceal,
		OnALACRepair:     func(r ALACRepairReport) { singleRep = r },
	})
	if err != nil {
		t.Fatalf("single damaged escape stream failed: %v", err)
	}
	singleSamples, singleTimes := decodeStreamSamples(t, singleOut.Bytes())
	if len(singleSamples) != 1 || singleTimes[0] != 0 || singleRep.ConcealedEscapeFrames != 1 {
		t.Fatalf("single sample = (len=%d times=%v rep=%+v)", len(singleSamples), singleTimes, singleRep)
	}
	if !InspectALACPacket(singleSamples[0], params).CleanTerminator() {
		t.Fatalf("single sample not cleanly terminated")
	}

	// Case 2: Consecutive damaged escape frames each in its own 1-sample chunk.
	pairRaw := buildEncryptedALACStream(t, params, rate, keyBytes, ivBytes, [][]byte{pkt0, pkt1})
	var pairOut bytes.Buffer
	var pairRep ALACRepairReport
	err = DecryptStream(context.Background(), bytes.NewReader(pairRaw), &pairOut, keyOf, StreamOptions{
		Mode:             OutputRefragment,
		FragmentDuration: 50 * time.Millisecond,
		ALACRepair:       ALACRepairConceal,
		OnALACRepair:     func(r ALACRepairReport) { pairRep = r },
	})
	if err != nil {
		t.Fatalf("consecutive damaged escape stream failed: %v", err)
	}
	pairSamples, pairTimes := decodeStreamSamples(t, pairOut.Bytes())
	if len(pairSamples) != 2 || !slices.Equal(pairTimes, []uint64{0, fl}) || pairRep.ConcealedEscapeFrames != 2 {
		t.Fatalf("pair = (len=%d times=%v rep=%+v)", len(pairSamples), pairTimes, pairRep)
	}
	wantP0 := bytes.Clone(pkt0)
	ConcealALACEscapePacket(wantP0, pkt1, params)
	wantP1 := bytes.Clone(pkt1)
	ConcealALACEscapePacket(wantP1, nil, params)
	if !bytes.Equal(pairSamples[0], wantP0) || !bytes.Equal(pairSamples[1], wantP1) {
		t.Fatalf("consecutive damaged escape concealment mismatch")
	}

	// Case 3: OutputPassthrough mode conceals in place without altering fragment boundaries.
	var passOut bytes.Buffer
	var passRep ALACRepairReport
	err = DecryptStream(context.Background(), bytes.NewReader(pairRaw), &passOut, keyOf, StreamOptions{
		Mode:         OutputPassthrough,
		ALACRepair:   ALACRepairConceal,
		OnALACRepair: func(r ALACRepairReport) { passRep = r },
	})
	if err != nil {
		t.Fatalf("passthrough ALACRepairConceal failed: %v", err)
	}
	passSamples, _ := decodeStreamSamples(t, passOut.Bytes())
	if len(passSamples) != 2 || passRep.ConcealedEscapeFrames != 2 ||
		!bytes.Equal(passSamples[0], wantP0) || !bytes.Equal(passSamples[1], wantP1) {
		t.Fatalf("passthrough concealment mismatch: len=%d rep=%+v", len(passSamples), passRep)
	}
}
