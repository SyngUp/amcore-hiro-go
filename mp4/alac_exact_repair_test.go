package mp4

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func buildTestTaggedALACMP4(t *testing.T, sampleBits, channels int, sampleRate uint32, frameLen, numFrames int, damaged map[int][]byte, tags *TrackTags) (mp4Bytes []byte, truthL, truthR [][]int32) {
	t.Helper()
	params := ALACParams{
		MaxSamplesPerFrame: uint32(frameLen),
		SampleSize:         uint8(sampleBits),
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           uint8(channels),
		SampleRate:         sampleRate,
	}
	packets := make([][]byte, numFrames)
	truthL = make([][]int32, numFrames)
	truthR = make([][]int32, numFrames)
	for i := 0; i < numFrames; i++ {
		l, r := makeSmoothWave(frameLen, sampleBits, i*frameLen)
		truthL[i] = l
		truthR[i] = r
		tail := damaged[i]
		packets[i] = buildTestEscapePacket(t, sampleBits, channels, l, r, tail)
	}
	raw := buildMinimalALACMP4(t, params, sampleRate, packets)
	if tags != nil {
		dir := t.TempDir()
		p := filepath.Join(dir, "tagged.m4a")
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatalf("write temp m4a: %v", err)
		}
		if err := WriteTags(context.Background(), p, *tags, TagWriteOptions{}); err != nil {
			t.Fatalf("WriteTags: %v", err)
		}
		var err error
		raw, err = os.ReadFile(p)
		if err != nil {
			t.Fatalf("read tagged m4a: %v", err)
		}
	}
	return raw, truthL, truthR
}

func computeIndependentProof(nonce []byte, pkt0, ctxLeft, ctxRight int, target int64, damaged map[int64]struct{}, fullL, fullR []int32, channels int) string {
	var hdr [12]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(pkt0))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(ctxLeft))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(ctxRight))

	h := sha256.New()
	h.Write(nonce)
	h.Write(hdr[:])
	var le4 [4]byte
	for rel := -ctxLeft; rel <= ctxRight; rel++ {
		s := target + int64(rel)
		if _, bad := damaged[s]; bad {
			continue
		}
		binary.LittleEndian.PutUint32(le4[:], uint32(fullL[s]))
		h.Write(le4[:])
		if channels == 2 {
			binary.LittleEndian.PutUint32(le4[:], uint32(fullR[s]))
			h.Write(le4[:])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestALACExactRepair16BitAdjacentFramesAndProofVerification(t *testing.T) {
	t.Parallel()

	const (
		frameLen  = 4096
		numFrames = 5
	)
	// Frames 1 and 2 are adjacent damaged escape frames (their +/-4096 contexts
	// overlap each other's damaged sample, exercising ctx_excluded_rel).
	damaged := map[int][]byte{
		1: {0x10, 0x40, 0x01, 0x00},
		2: {0x40, 0x40, 0x01, 0x00},
	}
	tags := &TrackTags{
		Title:  "Fragile Violet",
		Artist: "TOGENASHI TOGEARI",
		Custom: map[string]string{
			"ISRC":       "JPPO02501922",
			"AlacBroken": "result=damaged; noEnd=2; frames=5; escapes=5; format=16/44100; bad=#1@0.093:noEnd,#2@0.186:noEnd; endTagRepair=on; by=amdl",
		},
	}
	raw, truthL, truthR := buildTestTaggedALACMP4(t, 16, 2, 44100, frameLen, numFrames, damaged, tags)

	// Flatten ground-truth PCM across the whole track.
	var fullL, fullR []int32
	for i := 0; i < numFrames; i++ {
		fullL = append(fullL, truthL[i]...)
		fullR = append(fullR, truthR[i]...)
	}

	ctx := context.Background()
	ch, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(raw), int64(len(raw)), ALACDamageProbeOptions{})
	if err != nil {
		t.Fatalf("ExtractALACTrackChallenge: %v", err)
	}
	if !ch.HasDamage() || len(ch.Frames) != 2 {
		t.Fatalf("expected 2 damaged frames, got %d", len(ch.Frames))
	}
	if ch.Tags.Custom["ISRC"] != "JPPO02501922" {
		t.Fatalf("ISRC tag = %q, want JPPO02501922", ch.Tags.Custom["ISRC"])
	}
	if ch.Frames[0].Pkt0 != 1 || ch.Frames[1].Pkt0 != 2 {
		t.Fatalf("unexpected damaged pkt0s: %d, %d", ch.Frames[0].Pkt0, ch.Frames[1].Pkt0)
	}
	// Frame 1's right context (+4096) hits frame 2's damaged tail; frame 2's left
	// context (-4096) hits frame 1's damaged tail.
	if !slices.Equal(ch.Frames[0].CtxExcludedRel, []int{0, 4096}) {
		t.Fatalf("frame 1 CtxExcludedRel = %v, want [0 4096]", ch.Frames[0].CtxExcludedRel)
	}
	if !slices.Equal(ch.Frames[1].CtxExcludedRel, []int{-4096, 0}) {
		t.Fatalf("frame 2 CtxExcludedRel = %v, want [-4096 0]", ch.Frames[1].CtxExcludedRel)
	}
	if ch.Frames[0].IntactHighL != 9 || ch.Frames[0].IntactHighR != 0 {
		t.Fatalf("16-bit stereo intact bits = (%d, %d), want (9, 0)", ch.Frames[0].IntactHighL, ch.Frames[0].IntactHighR)
	}

	nonce := []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
	damagedSamples := map[int64]struct{}{
		int64(2*frameLen - 1): {},
		int64(3*frameLen - 1): {},
	}
	patches := make([]ALACSamplePatch, 2)
	for i, fc := range ch.Frames {
		proof := computeIndependentProof(nonce, fc.Pkt0, fc.CtxLeft, fc.CtxRight, fc.TargetSample, damagedSamples, fullL, fullR, 2)
		gotLocal, err := fc.ComputeProofSHA256(nonce)
		if err != nil {
			t.Fatalf("ComputeProofSHA256: %v", err)
		}
		if gotLocal != proof {
			t.Fatalf("frame %d proof mismatch:\n  got:  %s\n  want: %s", fc.Pkt0, gotLocal, proof)
		}
		patches[i] = ALACSamplePatch{
			Pkt0:         fc.Pkt0,
			TargetSample: fc.TargetSample,
			L:            truthL[fc.Pkt0][frameLen-1],
			R:            truthR[fc.Pkt0][frameLen-1],
			ProofSHA256:  proof,
		}
	}

	layoutBefore, err := InspectMP4Layout(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("InspectMP4Layout before: %v", err)
	}

	repaired, res, err := ApplyALACExactPatches(ctx, raw, ch, nonce, patches, ALACExactRepairOptions{ClearAlacBroken: true})
	if err != nil {
		t.Fatalf("ApplyALACExactPatches: %v", err)
	}
	if res.RepairedFrames != 2 || res.ModifiedBytes == 0 || !res.ClearedAlacBroken {
		t.Fatalf("unexpected repair result: %+v", res)
	}

	// Verify mdat start offset did not shift and AlacBroken was removed while ISRC remained.
	layoutAfter, err := InspectMP4Layout(bytes.NewReader(repaired), int64(len(repaired)))
	if err != nil {
		t.Fatalf("InspectMP4Layout after: %v", err)
	}
	if layoutAfter.Mdats[0].Start != layoutBefore.Mdats[0].Start {
		t.Fatalf("mdat shifted from %d to %d", layoutBefore.Mdats[0].Start, layoutAfter.Mdats[0].Start)
	}
	afterTags, err := ReadTags(bytes.NewReader(repaired), int64(len(repaired)))
	if err != nil {
		t.Fatalf("ReadTags after: %v", err)
	}
	if findAlacBrokenCustomTag(afterTags) != "" {
		t.Fatalf("AlacBroken tag still present: %q", findAlacBrokenCustomTag(afterTags))
	}
	if afterTags.Custom["ISRC"] != "JPPO02501922" || afterTags.Title != "Fragile Violet" {
		t.Fatalf("unrelated tags damaged after clear: %+v", afterTags)
	}

	// Re-extracting challenge on repaired file must find zero damage.
	chAfter, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(repaired), int64(len(repaired)), ALACDamageProbeOptions{})
	if err != nil {
		t.Fatalf("ExtractALACTrackChallenge after: %v", err)
	}
	if chAfter.HasDamage() {
		t.Fatalf("expected zero damage after exact repair, got %d frames", len(chAfter.Frames))
	}
}

func TestALACExactRepair24BitAndFourVerificationGates(t *testing.T) {
	t.Parallel()

	const (
		frameLen  = 4096
		numFrames = 3
	)
	damaged := map[int][]byte{
		1: {0x10, 0x60, 0x01, 0x00},
	}
	raw, truthL, truthR := buildTestTaggedALACMP4(t, 24, 2, 48000, frameLen, numFrames, damaged, nil)

	ctx := context.Background()
	ch, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(raw), int64(len(raw)), ALACDamageProbeOptions{})
	if err != nil {
		t.Fatalf("ExtractALACTrackChallenge: %v", err)
	}
	if len(ch.Frames) != 1 {
		t.Fatalf("expected 1 damaged frame, got %d", len(ch.Frames))
	}
	fc := ch.Frames[0]
	if fc.IntactHighL != 24 || fc.IntactHighR != 1 {
		t.Fatalf("24-bit stereo intact bits = (%d, %d), want (24, 1)", fc.IntactHighL, fc.IntactHighR)
	}

	nonce := bytes.Repeat([]byte{0x5a}, 16)
	validProof, err := fc.ComputeProofSHA256(nonce)
	if err != nil {
		t.Fatalf("ComputeProofSHA256: %v", err)
	}
	goodPatch := ALACSamplePatch{
		Pkt0:         1,
		TargetSample: fc.TargetSample,
		L:            truthL[1][frameLen-1],
		R:            truthR[1][frameLen-1],
		ProofSHA256:  validProof,
	}

	// Gate 1: out-of-range sample or unknown pkt0.
	badPkt := goodPatch
	badPkt.Pkt0 = 99
	if err := ch.VerifyPatch(nonce, badPkt); !errors.Is(err, ErrALACPatchInvalid) {
		t.Fatalf("expected ErrALACPatchInvalid for unknown pkt0, got %v", err)
	}
	badRange := goodPatch
	badRange.R = 1 << 23 // > 24-bit max
	if err := ch.VerifyPatch(nonce, badRange); !errors.Is(err, ErrALACPatchInvalid) {
		t.Fatalf("expected ErrALACPatchInvalid for out-of-range sample, got %v", err)
	}

	// Gate 2: tampered proof_sha256.
	badProof := goodPatch
	badProof.ProofSHA256 = "0000" + validProof[4:]
	if err := ch.VerifyPatch(nonce, badProof); !errors.Is(err, ErrALACProofMismatch) {
		t.Fatalf("expected ErrALACProofMismatch, got %v", err)
	}

	// Gate 3: 24-bit surviving high bits (L has all 24 bits intact; R has sign bit intact).
	badL := goodPatch
	badL.L ^= 1
	if err := ch.VerifyPatch(nonce, badL); !errors.Is(err, ErrALACHighBitsMismatch) {
		t.Fatalf("expected ErrALACHighBitsMismatch for 1 LSB L flip on 24-bit stereo, got %v", err)
	}
	badRSign := goodPatch
	if badRSign.R >= 0 {
		badRSign.R = -100
	} else {
		badRSign.R = 100
	}
	if err := ch.VerifyPatch(nonce, badRSign); !errors.Is(err, ErrALACHighBitsMismatch) {
		t.Fatalf("expected ErrALACHighBitsMismatch for flipped R sign bit on 24-bit stereo, got %v", err)
	}

	// Gate 4: quiet-passage impulse outlier rejected even if proof + high bits pass.
	quietParams := ALACParams{
		MaxSamplesPerFrame: frameLen,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	zeroL := make([]int32, frameLen)
	zeroR := make([]int32, frameLen)
	quietPkts := [][]byte{
		buildTestEscapePacket(t, 16, 2, zeroL, zeroR, nil),
		buildTestEscapePacket(t, 16, 2, zeroL, zeroR, []byte{0x00, 0x40, 0x01, 0x00}),
		buildTestEscapePacket(t, 16, 2, zeroL, zeroR, nil),
	}
	quietRaw := buildMinimalALACMP4(t, quietParams, 44100, quietPkts)
	quietCh, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(quietRaw), int64(len(quietRaw)), ALACDamageProbeOptions{})
	if err != nil {
		t.Fatalf("quiet ExtractALACTrackChallenge: %v", err)
	}
	if len(quietCh.Frames) != 1 {
		t.Fatalf("expected 1 quiet damaged frame, got %d", len(quietCh.Frames))
	}
	quietProof, err := quietCh.Frames[0].ComputeProofSHA256(nonce)
	if err != nil {
		t.Fatalf("quiet ComputeProofSHA256: %v", err)
	}
	outlierPatch := ALACSamplePatch{
		Pkt0:        1,
		L:           0,
		R:           25000, // huge spike in silence (> 25% full scale)
		ProofSHA256: quietProof,
	}
	if err := quietCh.VerifyPatch(nonce, outlierPatch); !errors.Is(err, ErrALACResidualOutlier) {
		t.Fatalf("expected ErrALACResidualOutlier on silence spike, got %v", err)
	}

	// File-level atomic replacement + mtime preservation test on the 24-bit file.
	dir := t.TempDir()
	path := filepath.Join(dir, "track24.m4a")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	origTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, origTime, origTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	res, err := ApplyALACExactPatchesFile(ctx, path, ch, nonce, []ALACSamplePatch{goodPatch}, ALACExactRepairOptions{
		ClearAlacBroken: true,
		PreserveModTime: true,
	})
	if err != nil {
		t.Fatalf("ApplyALACExactPatchesFile: %v", err)
	}
	if res.RepairedFrames != 1 || res.ModifiedBytes == 0 {
		t.Fatalf("unexpected file repair result: %+v", res)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat repaired file: %v", err)
	}
	if !st.ModTime().Equal(origTime) {
		t.Fatalf("mtime changed: got %v, want %v", st.ModTime(), origTime)
	}
}

func TestALACExactRepairEdgeBoundsConcealedRecoveryAndFFmpegInterop(t *testing.T) {
	t.Parallel()

	const (
		frameLen  = 4096
		numFrames = 2
	)
	// Frame 0 (first packet) and Frame 1 (last packet): tests left/right clamping
	// at track boundaries (ctxLeft=4095 on pkt0, ctxRight=0 on pkt1).
	damaged := map[int][]byte{
		0: {0x10, 0x40, 0x01, 0x00},
		1: {0x40, 0x40, 0x01, 0x00},
	}
	tags := &TrackTags{
		Title: "Boundary Track",
		Custom: map[string]string{
			"ISRC":       "JPTEST260001",
			"AlacBroken": "result=damaged; noEnd=2; frames=2; escapes=2; format=16/44100; bad=#0@0.000:noEnd,#1@0.093:noEnd; endTagRepair=conceal; concealed=1; by=amdl",
		},
	}
	raw, truthL, truthR := buildTestTaggedALACMP4(t, 16, 2, 44100, frameLen, numFrames, damaged, tags)

	// Simulate prior lossy VAR concealment on disk (terminators cleaned + lossy samples).
	concealedRaw, _, err := RepairALACWithOptions(raw, ALACRepairOptions{ConcealEscapeSamples: true})
	if err != nil {
		t.Fatalf("RepairALACWithOptions(conceal): %v", err)
	}

	ctx := context.Background()
	ch, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(concealedRaw), int64(len(concealedRaw)), ALACDamageProbeOptions{})
	if err != nil {
		t.Fatalf("ExtractALACTrackChallenge: %v", err)
	}
	if !ch.Concealed {
		t.Fatalf("expected Concealed=true from AlacBroken tag")
	}
	if len(ch.Frames) != 2 {
		t.Fatalf("expected 2 damaged frames via AlacBroken tag, got %d", len(ch.Frames))
	}
	if ch.Frames[0].CtxLeft != frameLen-1 || ch.Frames[0].CtxRight != frameLen {
		t.Fatalf("pkt0 clamped ctx = (%d, %d), want (%d, %d)", ch.Frames[0].CtxLeft, ch.Frames[0].CtxRight, frameLen-1, frameLen)
	}
	if ch.Frames[1].CtxLeft != frameLen || ch.Frames[1].CtxRight != 0 {
		t.Fatalf("pkt1 clamped ctx = (%d, %d), want (%d, 0)", ch.Frames[1].CtxLeft, ch.Frames[1].CtxRight, frameLen)
	}

	nonce := []byte("0123456789abcdef")
	patches := make([]ALACSamplePatch, 2)
	for i, fc := range ch.Frames {
		proof, err := fc.ComputeProofSHA256(nonce)
		if err != nil {
			t.Fatalf("ComputeProofSHA256: %v", err)
		}
		patches[i] = ALACSamplePatch{
			Pkt0:         fc.Pkt0,
			TargetSample: fc.TargetSample,
			L:            truthL[fc.Pkt0][frameLen-1],
			R:            truthR[fc.Pkt0][frameLen-1],
			ProofSHA256:  proof,
		}
	}

	dir := t.TempDir()
	outPath := filepath.Join(dir, "concealed.m4a")
	if err := os.WriteFile(outPath, concealedRaw, 0o644); err != nil {
		t.Fatalf("write concealed file: %v", err)
	}
	res, err := ApplyALACExactPatchesFile(ctx, outPath, ch, nonce, patches, ALACExactRepairOptions{
		ClearAlacBroken: true,
		PreserveModTime: true,
	})
	if err != nil {
		t.Fatalf("ApplyALACExactPatchesFile: %v", err)
	}
	if !res.ClearedAlacBroken || res.RepairedFrames != 2 {
		t.Fatalf("unexpected repair result: %+v", res)
	}

	// Verify bit-exact full-track PCM matches ground truth.
	f, err := os.Open(outPath)
	if err != nil {
		t.Fatalf("open repaired: %v", err)
	}
	defer func() { _ = f.Close() }()
	info, _ := f.Stat()
	layout, err := InspectMP4Layout(f, info.Size())
	if err != nil {
		t.Fatalf("InspectMP4Layout: %v", err)
	}
	dec, err := NewALACDecoder(*layout.Tracks[0].ALAC)
	if err != nil {
		t.Fatalf("NewALACDecoder: %v", err)
	}
	for i, loc := range layout.Tracks[0].Samples {
		buf := make([]byte, loc.Size)
		if _, err := f.ReadAt(buf, loc.Offset); err != nil {
			t.Fatalf("read pkt %d: %v", i, err)
		}
		chs, n, err := dec.DecodePacket(buf)
		if err != nil || n != frameLen {
			t.Fatalf("decode pkt %d: n=%d err=%v", i, n, err)
		}
		if !slices.Equal(chs[0][:n], truthL[i]) || !slices.Equal(chs[1][:n], truthR[i]) {
			t.Fatalf("pkt %d decoded PCM does not match ground truth bit-for-bit", i)
		}
	}

	// Third-party FFmpeg/ffprobe interop check when installed.
	ffmpegPath, errFF := exec.LookPath("ffmpeg")
	ffprobePath, errFP := exec.LookPath("ffprobe")
	if errFF == nil && errFP == nil {
		cmd := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-err_detect", "explode", "-i", outPath, "-f", "null", "-")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg strict decode failed: %v\n%s", err, out)
		}
		probeOut, err := exec.CommandContext(ctx, ffprobePath, "-v", "error", "-show_entries", "format_tags", "-of", "default=nw=1", outPath).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe failed: %v\n%s", err, probeOut)
		}
		text := string(probeOut)
		if strings.Contains(strings.ToLower(text), "alacbroken") {
			t.Fatalf("ffprobe still sees AlacBroken after clear:\n%s", text)
		}
		if !strings.Contains(text, "JPTEST260001") {
			t.Fatalf("ffprobe lost ISRC tag:\n%s", text)
		}
	}
}

func TestALACExactRepairReviewHardening(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(0xA0 + i)
	}

	// 1. Truncated AlacBroken ("…") must never be cleared, even when listed frames are patched.
	t.Run("truncated_alac_broken_preserved", func(t *testing.T) {
		t.Parallel()
		raw, truthL, truthR := buildTestTaggedALACMP4(t, 16, 2, 44100, 4096, 3, map[int][]byte{
			1: {0x10, 0x40, 0x01, 0x00},
		}, &TrackTags{
			Custom: map[string]string{
				"AlacBroken": "v=1;bad=#1@0.09s,…;endTagRepair=conceal",
			},
		})
		ch, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(raw), int64(len(raw)), ALACDamageProbeOptions{})
		if err != nil {
			t.Fatalf("ExtractALACTrackChallenge: %v", err)
		}
		if !ch.AlacBrokenTruncated || ch.CanClearAlacBroken() || ch.CanMarkAllRepaired() {
			t.Fatalf("expected truncated AlacBroken to block clearing: truncated=%v canClear=%v canMark=%v",
				ch.AlacBrokenTruncated, ch.CanClearAlacBroken(), ch.CanMarkAllRepaired())
		}
		proof, err := ch.Frames[0].ComputeProofSHA256(nonce)
		if err != nil {
			t.Fatalf("ComputeProofSHA256: %v", err)
		}
		patch := ALACSamplePatch{
			Pkt0:        1,
			L:           truthL[1][4095],
			R:           truthR[1][4095],
			ProofSHA256: proof,
		}
		repaired, res, err := ApplyALACExactPatches(ctx, raw, ch, nonce, []ALACSamplePatch{patch}, ALACExactRepairOptions{
			ClearAlacBroken:    true,
			SetAlacRepairedTag: "v=2;repaired=1/3",
		})
		if err != nil {
			t.Fatalf("ApplyALACExactPatches: %v", err)
		}
		if res.ClearedAlacBroken || res.WroteAlacRepaired {
			t.Fatalf("truncated AlacBroken should not clear or write AlacRepaired: %+v", res)
		}
		tags, err := ReadTags(bytes.NewReader(repaired), int64(len(repaired)))
		if err != nil {
			t.Fatalf("ReadTags: %v", err)
		}
		if findAlacBrokenCustomTag(tags) == "" {
			t.Fatal("truncated AlacBroken tag was erroneously removed")
		}
	})

	// 2. SetAlacRepairedTag writes AlacRepaired while clearing AlacBroken on complete coverage.
	t.Run("write_alac_repaired_tag_and_symlink", func(t *testing.T) {
		t.Parallel()
		raw, truthL, truthR := buildTestTaggedALACMP4(t, 16, 2, 44100, 4096, 3, map[int][]byte{
			1: {0x10, 0x40, 0x01, 0x00},
		}, &TrackTags{
			Title: "Mark Test",
			Custom: map[string]string{
				"ISRC":       "JPMARK260001",
				"AlacBroken": "v=1;bad=#1@0.09s;endTagRepair=end_only",
			},
		})
		dir := t.TempDir()
		realPath := filepath.Join(dir, "real.m4a")
		linkPath := filepath.Join(dir, "link.m4a")
		if err := os.WriteFile(realPath, raw, 0o644); err != nil {
			t.Fatalf("write real: %v", err)
		}
		if err := os.Symlink(realPath, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		ch, err := ExtractALACTrackChallengeFile(ctx, linkPath, ALACDamageProbeOptions{})
		if err != nil {
			t.Fatalf("ExtractALACTrackChallengeFile: %v", err)
		}
		if !ch.CanClearAlacBroken() || !ch.CanMarkAllRepaired() {
			t.Fatalf("expected CanClearAlacBroken && CanMarkAllRepaired")
		}
		proof, err := ch.Frames[0].ComputeProofSHA256(nonce)
		if err != nil {
			t.Fatalf("ComputeProofSHA256: %v", err)
		}
		patch := ALACSamplePatch{
			Pkt0:        1,
			L:           truthL[1][4095],
			R:           truthR[1][4095],
			ProofSHA256: proof,
		}
		// Negative TargetSample must be rejected.
		negPatch := patch
		negPatch.TargetSample = -5
		if err := ch.VerifyPatch(nonce, negPatch); !errors.Is(err, ErrALACPatchInvalid) {
			t.Fatalf("expected ErrALACPatchInvalid on negative TargetSample, got %v", err)
		}

		res, err := ApplyALACExactPatchesFile(ctx, linkPath, ch, nonce, []ALACSamplePatch{patch}, ALACExactRepairOptions{
			ClearAlacBroken:    true,
			SetAlacRepairedTag: "v=2;repaired=1/3;frames=#1@0.09s;verified=proof_sha256",
			PreserveModTime:    true,
		})
		if err != nil {
			t.Fatalf("ApplyALACExactPatchesFile: %v", err)
		}
		if !res.ClearedAlacBroken || !res.WroteAlacRepaired {
			t.Fatalf("expected ClearedAlacBroken && WroteAlacRepaired, got %+v", res)
		}
		// Symlink must still be a symlink pointing to realPath.
		ls, err := os.Lstat(linkPath)
		if err != nil || ls.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlink to remain intact: mode=%v err=%v", ls.Mode(), err)
		}
		f, err := os.Open(realPath)
		if err != nil {
			t.Fatalf("open realPath: %v", err)
		}
		defer func() { _ = f.Close() }()
		st, _ := f.Stat()
		tags, err := ReadTags(f, st.Size())
		if err != nil {
			t.Fatalf("ReadTags: %v", err)
		}
		if findAlacBrokenCustomTag(tags) != "" {
			t.Fatalf("expected AlacBroken cleared, got %q", findAlacBrokenCustomTag(tags))
		}
		if got := tags.Custom["AlacRepaired"]; !strings.Contains(got, "verified=proof_sha256") {
			t.Fatalf("AlacRepaired tag = %q, want verified=proof_sha256", got)
		}
	})

	// 3. Stale challenge TOCTOU check rejects modified input bytes before writing.
	t.Run("stale_challenge_rejected", func(t *testing.T) {
		t.Parallel()
		raw, truthL, truthR := buildTestTaggedALACMP4(t, 16, 2, 44100, 4096, 3, map[int][]byte{
			1: {0x10, 0x40, 0x01, 0x00},
		}, nil)
		ch, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(raw), int64(len(raw)), ALACDamageProbeOptions{})
		if err != nil {
			t.Fatalf("ExtractALACTrackChallenge: %v", err)
		}
		proof, _ := ch.Frames[0].ComputeProofSHA256(nonce)
		patch := ALACSamplePatch{Pkt0: 1, L: truthL[1][4095], R: truthR[1][4095], ProofSHA256: proof}

		// Mutate an intact prefix byte of packet 1.
		tampered := append([]byte(nil), raw...)
		tampered[ch.Frames[0].pktOffset+32] ^= 0xFF
		if _, _, err := ApplyALACExactPatches(ctx, tampered, ch, nonce, []ALACSamplePatch{patch}, ALACExactRepairOptions{}); !errors.Is(err, ErrALACPatchInvalid) {
			t.Fatalf("expected ErrALACPatchInvalid on tampered prefix, got %v", err)
		}
		// Different size also rejected.
		grown := append(append([]byte(nil), raw...), 0, 0, 0, 0)
		if _, _, err := ApplyALACExactPatches(ctx, grown, ch, nonce, []ALACSamplePatch{patch}, ALACExactRepairOptions{}); !errors.Is(err, ErrALACPatchInvalid) {
			t.Fatalf("expected ErrALACPatchInvalid on changed size, got %v", err)
		}
	})

	// 4. Mono 16-bit damaged escape frame is surfaced in UnsupportedFrames (not silently dropped).
	t.Run("mono_16bit_reported_unsupported", func(t *testing.T) {
		t.Parallel()
		const frameLen = 4096
		samps := make([]int32, frameLen)
		for i := range samps {
			samps[i] = int32(math.Round(10000 * math.Sin(2*math.Pi*440*float64(i)/44100)))
		}
		pkts := [][]byte{
			buildTestEscapePacket(t, 16, 1, samps, nil, nil),
			buildTestEscapePacket(t, 16, 1, samps, nil, []byte{0x10, 0x20, 0x01, 0x00}),
			buildTestEscapePacket(t, 16, 1, samps, nil, nil),
		}
		params := ALACParams{MaxSamplesPerFrame: frameLen, SampleSize: 16, Channels: 1, SampleRate: 44100}
		raw := buildMinimalALACMP4(t, params, 44100, pkts)
		ch, err := ExtractALACTrackChallenge(ctx, bytes.NewReader(raw), int64(len(raw)), ALACDamageProbeOptions{})
		if err != nil {
			t.Fatalf("ExtractALACTrackChallenge mono: %v", err)
		}
		if len(ch.Frames) != 0 {
			t.Fatalf("expected 0 repairable single-sample frames for mono 16-bit, got %d", len(ch.Frames))
		}
		if len(ch.UnsupportedFrames) != 1 || ch.UnsupportedFrames[0] != 1 {
			t.Fatalf("expected UnsupportedFrames=[1], got %v", ch.UnsupportedFrames)
		}
		if ch.CanClearAlacBroken() || ch.CanMarkAllRepaired() {
			t.Fatal("unsupported mono frame must block CanClearAlacBroken / CanMarkAllRepaired")
		}
	})
}
