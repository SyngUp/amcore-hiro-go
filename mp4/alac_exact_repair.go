package mp4

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	defaultALACAnchorLen     = 64
	defaultALACContextRadius = 4096
	alacAnchorSearchRadius   = 3500
	alacAnchorSearchMargin   = 16
	alacChallengeNonceBytes  = 16
)

// Sentinel errors returned by ALAC exact-repair challenge verification and patching.
var (
	ErrALACNotFound         = errors.New("mp4: no ALAC sound track found")
	ErrALACPatchInvalid     = errors.New("mp4: invalid ALAC exact repair patch")
	ErrALACProofMismatch    = errors.New("mp4: ALAC context proof_sha256 mismatch")
	ErrALACHighBitsMismatch = errors.New("mp4: ALAC patch violates surviving high bits")
	ErrALACResidualOutlier  = errors.New("mp4: ALAC patch failed local acoustic sanity guardrail")
)

// ALACDamageProbeOptions configures local damage detection and v2 challenge
// fingerprint extraction for an ALAC MP4 track.
type ALACDamageProbeOptions struct {
	// DamagedPackets optionally supplies known 0-based damaged ALAC packet
	// indices (for example from inline decrypt verification). When provided,
	// these indices are unioned with any packets discovered from the bitstream
	// and an embedded AlacBroken tag.
	DamagedPackets []int
	// IncludeAllEscapes includes all uncompressed ALAC escape frames even when
	// they have clean terminators and no AlacBroken tag.
	IncludeAllEscapes bool
	// AnchorLen sets the alignment anchor length in sample frames (defaults to 64).
	AnchorLen int
	// ContextRadius sets the intact verification window radius on each side of
	// a damaged sample (defaults to 4096).
	ContextRadius int
}

// ALACFrameChallenge holds the local fingerprint and verification context for
// one upstream-damaged ALAC escape frame.
type ALACFrameChallenge struct {
	// Pkt0 is the 0-based MP4 packet index of the damaged escape frame.
	Pkt0 int
	// TargetSample is the 0-based PCM sample frame index of the damaged sample
	// (the final sample of Pkt0).
	TargetSample int64
	// FrameSamples is the number of PCM sample frames in Pkt0.
	FrameSamples int
	// OrigL and OrigR hold the current signed sample values stored in the file
	// for the final sample of Pkt0 (OrigR is 0 for mono tracks).
	OrigL int32
	OrigR int32
	// AnchorOffset is the offset from TargetSample to the start of AnchorPCM
	// (negative when preceding TargetSample).
	AnchorOffset int
	// AnchorLen is the number of sample frames in AnchorPCM.
	AnchorLen int
	// AnchorPCM stores interleaved signed int32 PCM samples of length AnchorLen*Channels.
	AnchorPCM []int32
	// CtxLeft and CtxRight are the clamped intact context lengths left and right
	// of TargetSample, guaranteed not to cross [0, TotalSamples).
	CtxLeft  int
	CtxRight int
	// CtxExcludedRel lists sorted relative offsets from TargetSample excluded
	// from the proof hash (always includes 0, plus any nearby damaged samples).
	CtxExcludedRel []int
	// IntactHighL and IntactHighR record how many MSBs of L and R precede the
	// 16-byte CBCS clear-tail boundary and therefore remain physically intact.
	IntactHighL int
	IntactHighR int

	bodyEndBit         int
	pktOffset          int64
	pktSize            int
	clearTailStartByte int
	prefixSHA256       [32]byte
	intactPCMLE        []byte
	varLeft            []int32
	varRight           []int32
	varCenter          int
}

// AnchorPCMLEBytes encodes AnchorPCM as little-endian signed int32 bytes ready
// for base64 encoding in a v2 repair request.
func (f *ALACFrameChallenge) AnchorPCMLEBytes() []byte {
	if f == nil || len(f.AnchorPCM) == 0 {
		return nil
	}
	out := make([]byte, len(f.AnchorPCM)*4)
	for i, s := range f.AnchorPCM {
		binary.LittleEndian.PutUint32(out[i*4:], uint32(s))
	}
	return out
}

// ComputeProofSHA256 computes the expected v2 challenge proof digest:
//
//	SHA-256( raw_nonce_16B || uint32_le(pkt0) || uint32_le(ctx_left) || uint32_le(ctx_right) || intact_pcm_le )
//
// returning a 64-character lowercase hex string.
func (f *ALACFrameChallenge) ComputeProofSHA256(nonce []byte) (string, error) {
	if f == nil {
		return "", fmt.Errorf("%w: nil frame challenge", ErrALACPatchInvalid)
	}
	if len(nonce) != alacChallengeNonceBytes {
		return "", fmt.Errorf("%w: challenge nonce must be %d bytes, got %d", ErrALACPatchInvalid, alacChallengeNonceBytes, len(nonce))
	}
	var hdr [12]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(f.Pkt0))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(f.CtxLeft))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(f.CtxRight))

	h := sha256.New()
	h.Write(nonce)
	h.Write(hdr[:])
	h.Write(f.intactPCMLE)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ALACTrackChallenge summarizes all damaged escape frames found in an ALAC
// track and retains the local intact-context state needed to zero-trust verify
// external exact-repair patches.
type ALACTrackChallenge struct {
	Params              ALACParams
	TotalSamples        int64
	DurationMS          int64
	Concealed           bool
	AlacBrokenTag       string
	AlacBrokenTruncated bool
	Tags                TrackTags
	Frames              []ALACFrameChallenge
	// UnsupportedFrames lists 0-based damaged escape packet indices whose
	// corruption geometry cannot be represented by a single tail-sample patch
	// (e.g., mono 16-bit where 23 clobbered bits span 2 samples, short trailing
	// packets with an 8/12-byte clear tail, or escape packets with trailing
	// auxiliary elements). Their affected samples are excluded from neighboring
	// frames' proof contexts and anchors, and AlacBroken is never cleared while
	// any unsupported frame remains.
	UnsupportedFrames []int

	byPkt             map[int]int
	layout            MP4Layout
	sourceSize        int64
	tagPkt0s          []int
	callerPkt0s       []int
	hasOutOfRangeHint bool
}

// HasDamage reports whether any repairable damaged escape frames were extracted.
func (c *ALACTrackChallenge) HasDamage() bool {
	return c != nil && len(c.Frames) > 0
}

// CanMarkAllRepaired reports whether all known damaged frames on the track are
// provably covered by c.Frames (no AlacBroken truncation, no unsupported
// damaged escape frames, no out-of-range hints, and every tag/caller hint is in
// c.byPkt). This allows writing AlacRepaired even when the file did not carry
// an existing AlacBroken tag (e.g. a freshly staged download).
func (c *ALACTrackChallenge) CanMarkAllRepaired() bool {
	if c == nil || c.AlacBrokenTruncated || len(c.UnsupportedFrames) > 0 || c.hasOutOfRangeHint || len(c.Frames) == 0 {
		return false
	}
	for _, p := range c.tagPkt0s {
		if _, ok := c.byPkt[p]; !ok {
			return false
		}
	}
	for _, p := range c.callerPkt0s {
		if _, ok := c.byPkt[p]; !ok {
			return false
		}
	}
	return true
}

// CanClearAlacBroken reports whether removing an embedded AlacBroken tag is
// provably complete: the tag is non-empty and CanMarkAllRepaired() holds.
func (c *ALACTrackChallenge) CanClearAlacBroken() bool {
	return c != nil && c.AlacBrokenTag != "" && c.CanMarkAllRepaired()
}

// ALACSamplePatch represents one exact-repair sample patch returned by an
// external v2 repair service.
type ALACSamplePatch struct {
	Pkt0         int
	TargetSample int64
	L            int32
	R            int32
	ProofSHA256  string
}

// ALACExactRepairOptions controls how verified exact patches are written back.
type ALACExactRepairOptions struct {
	// ClearAlacBroken removes any embedded AlacBroken / ALACBROKEN iTunes
	// freeform atom while preserving mdat offsets via standard meta padding
	// (only when challenge.CanClearAlacBroken() proves complete coverage).
	ClearAlacBroken bool
	// SetAlacRepairedTag optionally writes an iTunes freeform "AlacRepaired"
	// custom tag (in the same tag-write pass as ClearAlacBroken) when all
	// damaged frames are provably covered. Leave empty to omit the tag.
	SetAlacRepairedTag string
	// PreserveModTime restores the original file mtime in ApplyALACExactPatchesFile.
	PreserveModTime bool
}

// ALACExactRepairResult summarizes an applied exact-repair operation.
type ALACExactRepairResult struct {
	RepairedFrames    int
	ModifiedBytes     int
	ClearedAlacBroken bool
	WroteAlacRepaired bool
}

// ExtractALACTrackChallengeFile opens path and extracts a v2 ALAC challenge
// using local-neighborhood pure-Go decoding (never decoding the full track).
func ExtractALACTrackChallengeFile(ctx context.Context, path string, opts ALACDamageProbeOptions) (*ALACTrackChallenge, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return ExtractALACTrackChallenge(ctx, f, info.Size(), opts)
}

// ExtractALACTrackChallenge inspects the MP4 ALAC track in r of length size,
// locates upstream-damaged escape frames, and decodes only their local packet
// neighborhoods in pure Go to build v2 anchors and proof contexts.
func ExtractALACTrackChallenge(ctx context.Context, r io.ReaderAt, size int64, opts ALACDamageProbeOptions) (*ALACTrackChallenge, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	anchorLen := opts.AnchorLen
	if anchorLen <= 0 {
		anchorLen = defaultALACAnchorLen
	}
	ctxRadius := opts.ContextRadius
	if ctxRadius <= 0 {
		ctxRadius = defaultALACContextRadius
	}

	layout, err := InspectMP4Layout(r, size)
	if err != nil {
		return nil, err
	}

	trackIdx := -1
	for i, tr := range layout.Tracks {
		if tr.Format == "alac" && tr.ALAC != nil && len(tr.Samples) > 0 {
			trackIdx = i
			break
		}
	}
	if trackIdx < 0 {
		return nil, ErrALACNotFound
	}
	track := layout.Tracks[trackIdx]
	params := *track.ALAC
	sampleBits := int(params.SampleSize)
	channels := int(params.Channels)
	if (sampleBits != 16 && sampleBits != 24) || (channels != 1 && channels != 2) {
		return nil, fmt.Errorf("mp4: unsupported ALAC format %d-bit %dch", sampleBits, channels)
	}

	// Read moov once to extract stts per-packet durations and ilst metadata.
	moovLen := layout.Moov.End - layout.Moov.Start
	moovBytes := make([]byte, moovLen)
	if _, err := r.ReadAt(moovBytes, layout.Moov.Start); err != nil {
		return nil, fmt.Errorf("mp4: read moov: %w", err)
	}
	tags, err := ReadTags(r, size)
	if err != nil {
		return nil, fmt.Errorf("mp4: read tags: %w", err)
	}
	alacBroken := findAlacBrokenCustomTag(tags)
	tagPkt0s, tagTruncated, concealed := parseAlacBrokenTag(alacBroken)

	durations, err := extractALACSampleDurations(moovBytes, trackIdx, len(track.Samples), params.MaxSamplesPerFrame)
	if err != nil {
		return nil, err
	}
	starts := make([]int64, len(track.Samples))
	var totalSamples int64
	for i, d := range durations {
		starts[i] = totalSamples
		totalSamples += int64(d)
	}
	var durationMS int64
	if params.SampleRate > 0 {
		durationMS = int64(math.Round(float64(totalSamples) * 1000.0 / float64(params.SampleRate)))
	}

	// Discover candidate damaged escape frames from caller hints, AlacBroken tag,
	// and a fast bitstream scan over all packets.
	candSet := make(map[int]struct{}, len(opts.DamagedPackets)+len(tagPkt0s))
	hasOutOfRangeHint := false
	for _, p := range opts.DamagedPackets {
		if p >= 0 && p < len(track.Samples) {
			candSet[p] = struct{}{}
		} else {
			hasOutOfRangeHint = true
		}
	}
	for _, p := range tagPkt0s {
		if p >= 0 && p < len(track.Samples) {
			candSet[p] = struct{}{}
		} else {
			hasOutOfRangeHint = true
		}
	}

	win := &sampleWindow{r: r, size: size}
	for i, loc := range track.Samples {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		pkt, err := win.read(loc)
		if err != nil {
			return nil, fmt.Errorf("mp4: read ALAC packet %d: %w", i, err)
		}
		st := inspectALACPacket(pkt, &params)
		if !st.Valid() || !st.IsEscape {
			continue
		}
		if opts.IncludeAllEscapes || st.DamagedEscape() || st.NeedsRepair() {
			candSet[i] = struct{}{}
		}
	}

	challenge := &ALACTrackChallenge{
		Params:              params,
		TotalSamples:        totalSamples,
		DurationMS:          durationMS,
		Concealed:           concealed,
		AlacBrokenTag:       alacBroken,
		AlacBrokenTruncated: tagTruncated,
		Tags:                tags,
		byPkt:               make(map[int]int),
		layout:              layout,
		sourceSize:          size,
		tagPkt0s:            append([]int(nil), tagPkt0s...),
		callerPkt0s:         append([]int(nil), opts.DamagedPackets...),
		hasOutOfRangeHint:   hasOutOfRangeHint,
	}
	if len(candSet) == 0 {
		return challenge, nil
	}

	// Validate each candidate packet as a true CBCS-tail-affected escape frame.
	type validCand struct {
		pkt0               int
		loc                SampleLocation
		st                 ALACPacketInspection
		intactHighL        int
		intactHighR        int
		origL              int32
		origR              int32
		target             int64
		frameSamps         int
		clearTailStartByte int
		prefixSHA256       [32]byte
	}
	sortedCands := make([]int, 0, len(candSet))
	for p := range candSet {
		sortedCands = append(sortedCands, p)
	}
	slices.Sort(sortedCands)

	validCands := make([]validCand, 0, len(sortedCands))
	damagedSamples := make(map[int64]struct{}, len(sortedCands))
	markUnsupported := func(p0 int, pkt []byte, st ALACPacketInspection) {
		challenge.UnsupportedFrames = append(challenge.UnsupportedFrames, p0)
		frameSamps := int(durations[p0])
		if frameSamps <= 0 {
			return
		}
		// Mark every sample intersecting the CBCS clear tail as damaged so
		// neighboring frames never treat corrupted samples as intact context.
		firstBadSample := frameSamps - 1
		clearTailStartBit := (len(pkt) / 16) * 16 * 8
		if st.Valid() && st.IsEscape {
			br := fastALACBitReader{buf: pkt, totalBits: len(pkt) * 8}
			if h, err := br.readElement(&params, nil); err == nil && h.escape && h.channels == channels {
				if clearTailStartBit <= br.pos {
					firstBadSample = 0
				} else {
					firstBadSample = (clearTailStartBit - br.pos) / (channels * sampleBits)
					if firstBadSample < 0 {
						firstBadSample = 0
					}
					if firstBadSample >= frameSamps {
						firstBadSample = frameSamps - 1
					}
				}
			}
		}
		for s := firstBadSample; s < frameSamps; s++ {
			damagedSamples[starts[p0]+int64(s)] = struct{}{}
		}
	}

	for _, p0 := range sortedCands {
		loc := track.Samples[p0]
		pkt, err := win.read(loc)
		if err != nil {
			return nil, fmt.Errorf("mp4: read ALAC packet %d: %w", p0, err)
		}
		st := inspectALACPacket(pkt, &params)
		if !st.Valid() || !st.IsEscape {
			continue
		}
		// Ensure the escape element's PCM payload ends strictly at BodyEndBit
		// (no trailing DSE/FIL auxiliary elements after the escape PCM, matching
		// alac_conceal.go's safety invariant).
		escL, _, escCh, bodyStartBit, escErr := readALACEscapePCM(pkt, &params)
		if escErr != nil || escCh != channels || len(escL) != int(durations[p0]) || bodyStartBit+len(escL)*channels*sampleBits != st.BodyEndBit {
			markUnsupported(p0, pkt, st)
			continue
		}
		clearTailStartByte := (len(pkt) / 16) * 16
		clearTailStartBit := clearTailStartByte * 8
		lastSampleStartBit := st.BodyEndBit - channels*sampleBits
		if lastSampleStartBit < 0 || clearTailStartBit < lastSampleStartBit || clearTailStartBit >= st.BodyEndBit {
			if st.DamagedEscape() || st.NeedsRepair() || slices.Contains(tagPkt0s, p0) || slices.Contains(opts.DamagedPackets, p0) {
				markUnsupported(p0, pkt, st)
			}
			continue
		}
		intactHighL := clampInt(clearTailStartBit-lastSampleStartBit, 0, sampleBits)
		intactHighR := 0
		if channels == 2 {
			rStartBit := st.BodyEndBit - sampleBits
			intactHighR = clampInt(clearTailStartBit-rStartBit, 0, sampleBits)
		}
		if intactHighL >= sampleBits && (channels == 1 || intactHighR >= sampleBits) {
			if st.DamagedEscape() || st.NeedsRepair() {
				markUnsupported(p0, pkt, st)
			}
			continue
		}

		origL := alacSignExtend(int32(readALACBits(pkt, lastSampleStartBit, sampleBits)), sampleBits)
		var origR int32
		if channels == 2 {
			origR = alacSignExtend(int32(readALACBits(pkt, st.BodyEndBit-sampleBits, sampleBits)), sampleBits)
		}

		frameSamps := int(durations[p0])
		target := starts[p0] + int64(frameSamps) - 1
		validCands = append(validCands, validCand{
			pkt0:               p0,
			loc:                loc,
			st:                 st,
			intactHighL:        intactHighL,
			intactHighR:        intactHighR,
			origL:              origL,
			origR:              origR,
			target:             target,
			frameSamps:         frameSamps,
			clearTailStartByte: clearTailStartByte,
			prefixSHA256:       sha256.Sum256(pkt[:clearTailStartByte]),
		})
		damagedSamples[target] = struct{}{}
	}
	if len(validCands) == 0 {
		return challenge, nil
	}

	// Decode only the local packet neighborhoods needed for anchor, context, and
	// VAR(16) residual guardrails.
	dec, err := NewALACDecoder(params)
	if err != nil {
		return nil, err
	}
	decodedCache := make(map[int][][]int32, len(validCands)*4)
	decodePkt := func(q int) ([][]int32, error) {
		if chs, ok := decodedCache[q]; ok {
			return chs, nil
		}
		raw, err := win.read(track.Samples[q])
		if err != nil {
			return nil, fmt.Errorf("mp4: read packet %d: %w", q, err)
		}
		pkt := raw
		if st := inspectALACPacket(pkt, &params); st.Valid() && !st.CleanTerminator() {
			pkt = append([]byte(nil), raw...)
			patchALACTerminator(pkt, 0, len(pkt), st.BodyEndBit)
		}
		chs, n, err := dec.DecodePacket(pkt)
		if err != nil {
			return nil, fmt.Errorf("mp4: decode ALAC packet %d: %w", q, err)
		}
		if n != int(durations[q]) {
			return nil, fmt.Errorf("mp4: ALAC packet %d decoded %d samples, stts expects %d", q, n, durations[q])
		}
		// Copy out of decoder's reusable buffers before caching.
		copied := make([][]int32, channels)
		for c := 0; c < channels; c++ {
			copied[c] = append([]int32(nil), chs[c][:n]...)
		}
		decodedCache[q] = copied
		return copied, nil
	}

	// Helper to fetch decoded samples across a contiguous sample index range [lo, hi].
	readSampleSpan := func(lo, hi int64) (left, right []int32, err error) {
		if hi < lo {
			return nil, nil, nil
		}
		span := int(hi - lo + 1)
		left = make([]int32, span)
		if channels == 2 {
			right = make([]int32, span)
		}
		// Binary search first packet covering lo.
		firstPkt := findPacketForSample(starts, durations, lo)
		for q := firstPkt; q < len(track.Samples); q++ {
			qStart := starts[q]
			if qStart > hi {
				break
			}
			qEnd := qStart + int64(durations[q]) - 1
			if qEnd < lo {
				continue
			}
			chs, err := decodePkt(q)
			if err != nil {
				return nil, nil, err
			}
			copyLo := max(lo, qStart)
			copyHi := min(hi, qEnd)
			srcOff := int(copyLo - qStart)
			dstOff := int(copyLo - lo)
			n := int(copyHi - copyLo + 1)
			copy(left[dstOff:dstOff+n], chs[0][srcOff:srcOff+n])
			if channels == 2 {
				copy(right[dstOff:dstOff+n], chs[1][srcOff:srcOff+n])
			}
		}
		return left, right, nil
	}

	varRadius := concealVARHalfWin + concealVAROrder + 8
	needRadius := max(ctxRadius, max(alacAnchorSearchRadius+anchorLen+alacAnchorSearchMargin, varRadius))

	challenge.Frames = make([]ALACFrameChallenge, 0, len(validCands))
	for _, vc := range validCands {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		winLo := max(int64(0), vc.target-int64(needRadius))
		winHi := min(totalSamples-1, vc.target+int64(needRadius))
		spanL, spanR, err := readSampleSpan(winLo, winHi)
		if err != nil {
			return nil, err
		}

		// 1. Pick highest-energy intact alignment anchor before target.
		anchorStart, anchorPCM, err := pickIntactAnchor(spanL, spanR, channels, winLo, vc.target, damagedSamples, anchorLen)
		if err != nil {
			return nil, fmt.Errorf("mp4: packet %d anchor: %w", vc.pkt0, err)
		}

		// 2. Build clamped intact context byte stream and excluded relative offsets.
		ctxLeft := int(min(int64(ctxRadius), vc.target))
		ctxRight := int(min(int64(ctxRadius), totalSamples-1-vc.target))
		excludedRel := make([]int, 0, 4)
		intactBuf := make([]byte, 0, (ctxLeft+ctxRight)*channels*4)
		var le4 [4]byte
		for rel := -ctxLeft; rel <= ctxRight; rel++ {
			s := vc.target + int64(rel)
			if _, damaged := damagedSamples[s]; damaged {
				excludedRel = append(excludedRel, rel)
				continue
			}
			idx := int(s - winLo)
			binary.LittleEndian.PutUint32(le4[:], uint32(spanL[idx]))
			intactBuf = append(intactBuf, le4[:]...)
			if channels == 2 {
				binary.LittleEndian.PutUint32(le4[:], uint32(spanR[idx]))
				intactBuf = append(intactBuf, le4[:]...)
			}
		}

		// 3. Slice local VAR(16) window centered at target for acoustic guardrail.
		vLo := max(winLo, vc.target-int64(varRadius))
		vHi := min(winHi, vc.target+int64(varRadius))
		vStart := int(vLo - winLo)
		vEnd := int(vHi - winLo + 1)
		varL := append([]int32(nil), spanL[vStart:vEnd]...)
		var varR []int32
		if channels == 2 {
			varR = append([]int32(nil), spanR[vStart:vEnd]...)
		}

		fc := ALACFrameChallenge{
			Pkt0:               vc.pkt0,
			TargetSample:       vc.target,
			FrameSamples:       vc.frameSamps,
			OrigL:              vc.origL,
			OrigR:              vc.origR,
			AnchorOffset:       int(anchorStart - vc.target),
			AnchorLen:          anchorLen,
			AnchorPCM:          anchorPCM,
			CtxLeft:            ctxLeft,
			CtxRight:           ctxRight,
			CtxExcludedRel:     excludedRel,
			IntactHighL:        vc.intactHighL,
			IntactHighR:        vc.intactHighR,
			bodyEndBit:         vc.st.BodyEndBit,
			pktOffset:          vc.loc.Offset,
			pktSize:            vc.loc.Size,
			clearTailStartByte: vc.clearTailStartByte,
			prefixSHA256:       vc.prefixSHA256,
			intactPCMLE:        intactBuf,
			varLeft:            varL,
			varRight:           varR,
			varCenter:          int(vc.target - vLo),
		}
		challenge.byPkt[vc.pkt0] = len(challenge.Frames)
		challenge.Frames = append(challenge.Frames, fc)
	}

	return challenge, nil
}

// VerifyPatch runs all four zero-trust local verification gates on one patch:
//  1. Packet membership and signed bit-depth range check.
//  2. Independent cryptographic proof_sha256 recomputation over intact context.
//  3. Physical surviving high-bit mask check before the 16-byte CBCS boundary.
//  4. Local bilateral VAR(16) / AR(24) acoustic sanity guardrail.
func (c *ALACTrackChallenge) VerifyPatch(nonce []byte, patch ALACSamplePatch) error {
	if c == nil || len(c.Frames) == 0 {
		return fmt.Errorf("%w: empty track challenge", ErrALACPatchInvalid)
	}
	if len(nonce) != alacChallengeNonceBytes {
		return fmt.Errorf("%w: nonce must be %d bytes", ErrALACPatchInvalid, alacChallengeNonceBytes)
	}
	idx, ok := c.byPkt[patch.Pkt0]
	if !ok || idx < 0 || idx >= len(c.Frames) || c.Frames[idx].Pkt0 != patch.Pkt0 {
		return fmt.Errorf("%w: unexpected pkt0 %d", ErrALACPatchInvalid, patch.Pkt0)
	}
	fc := &c.Frames[idx]
	if patch.TargetSample != 0 && patch.TargetSample != fc.TargetSample {
		return fmt.Errorf("%w: pkt0 %d target_sample %d != expected %d", ErrALACPatchInvalid, patch.Pkt0, patch.TargetSample, fc.TargetSample)
	}

	// Gate 1: Bit-depth signed range.
	sampleBits := int(c.Params.SampleSize)
	channels := int(c.Params.Channels)
	minVal := -(int32(1) << uint(sampleBits-1))
	maxVal := (int32(1) << uint(sampleBits-1)) - 1
	if patch.L < minVal || patch.L > maxVal {
		return fmt.Errorf("%w: pkt0 %d L=%d out of %d-bit signed range", ErrALACPatchInvalid, patch.Pkt0, patch.L, sampleBits)
	}
	if channels == 2 && (patch.R < minVal || patch.R > maxVal) {
		return fmt.Errorf("%w: pkt0 %d R=%d out of %d-bit signed range", ErrALACPatchInvalid, patch.Pkt0, patch.R, sampleBits)
	}

	// Gate 2: Cryptographic proof_sha256 recomputation.
	wantProof, err := fc.ComputeProofSHA256(nonce)
	if err != nil {
		return err
	}
	gotProof := strings.ToLower(strings.TrimSpace(patch.ProofSHA256))
	if len(gotProof) != len(wantProof) || subtle.ConstantTimeCompare([]byte(gotProof), []byte(wantProof)) != 1 {
		return fmt.Errorf("%w: pkt0 %d", ErrALACProofMismatch, patch.Pkt0)
	}

	// Gate 3: Surviving high-bit physical mask (holds even after prior VAR concealment).
	loL, hiL := concealIntactRange(fc.OrigL, sampleBits, fc.IntactHighL)
	if patch.L < loL || patch.L > hiL {
		return fmt.Errorf("%w: pkt0 %d L=%d outside surviving range [%d, %d]", ErrALACHighBitsMismatch, patch.Pkt0, patch.L, loL, hiL)
	}
	if channels == 2 {
		loR, hiR := concealIntactRange(fc.OrigR, sampleBits, fc.IntactHighR)
		if patch.R < loR || patch.R > hiR {
			return fmt.Errorf("%w: pkt0 %d R=%d outside surviving range [%d, %d]", ErrALACHighBitsMismatch, patch.Pkt0, patch.R, loR, hiR)
		}
	}

	// Gate 4: Local acoustic sanity guardrail.
	if err := checkAcousticSanity(fc, patch.L, patch.R, channels, sampleBits); err != nil {
		return fmt.Errorf("%w: pkt0 %d: %v", ErrALACResidualOutlier, patch.Pkt0, err)
	}
	return nil
}

// VerifyPatches verifies that patches cover every damaged frame in c exactly
// once and pass all four zero-trust verification gates.
func (c *ALACTrackChallenge) VerifyPatches(nonce []byte, patches []ALACSamplePatch) error {
	if c == nil || len(c.Frames) == 0 {
		return fmt.Errorf("%w: empty track challenge", ErrALACPatchInvalid)
	}
	if len(patches) != len(c.Frames) {
		return fmt.Errorf("%w: got %d patches for %d damaged frames", ErrALACPatchInvalid, len(patches), len(c.Frames))
	}
	seen := make(map[int]struct{}, len(patches))
	for _, p := range patches {
		if _, dup := seen[p.Pkt0]; dup {
			return fmt.Errorf("%w: duplicate patch for pkt0 %d", ErrALACPatchInvalid, p.Pkt0)
		}
		if err := c.VerifyPatch(nonce, p); err != nil {
			return err
		}
		seen[p.Pkt0] = struct{}{}
	}
	return nil
}

// ApplyALACExactPatches verifies every patch against challenge + nonce, applies
// bit-exact sample edits and canonical ALAC terminators in memory, optionally
// clears AlacBroken without shifting mdat offsets, and runs full bitstream and
// neighborhood post-verification.
func ApplyALACExactPatches(
	ctx context.Context,
	song []byte,
	challenge *ALACTrackChallenge,
	nonce []byte,
	patches []ALACSamplePatch,
	opts ALACExactRepairOptions,
) ([]byte, ALACExactRepairResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, ALACExactRepairResult{}, err
	}
	if err := challenge.VerifyPatches(nonce, patches); err != nil {
		return nil, ALACExactRepairResult{}, err
	}

	if challenge.sourceSize > 0 && int64(len(song)) != challenge.sourceSize {
		return nil, ALACExactRepairResult{}, fmt.Errorf("%w: stale challenge (size %d != expected %d)", ErrALACPatchInvalid, len(song), challenge.sourceSize)
	}

	out := append([]byte(nil), song...)
	sampleBits := int(challenge.Params.SampleSize)
	channels := int(challenge.Params.Channels)
	mask := uint32((1 << uint(sampleBits)) - 1)
	patchByPkt := make(map[int]ALACSamplePatch, len(patches))
	modifiedBytes := 0

	for _, p := range patches {
		patchByPkt[p.Pkt0] = p
		fc := &challenge.Frames[challenge.byPkt[p.Pkt0]]
		if fc.pktOffset < 0 || fc.pktOffset+int64(fc.pktSize) > int64(len(out)) {
			return nil, ALACExactRepairResult{}, fmt.Errorf("%w: packet %d offset out of bounds", ErrALACPatchInvalid, p.Pkt0)
		}
		pktSlice := out[fc.pktOffset : fc.pktOffset+int64(fc.pktSize)]
		if err := verifyPacketMatchesChallenge(pktSlice, fc, &challenge.Params); err != nil {
			return nil, ALACExactRepairResult{}, err
		}
		before := append([]byte(nil), pktSlice...)

		lastSampleStartBit := fc.bodyEndBit - channels*sampleBits
		writeALACBits(pktSlice, lastSampleStartBit, uint32(p.L)&mask, sampleBits)
		if channels == 2 {
			writeALACBits(pktSlice, fc.bodyEndBit-sampleBits, uint32(p.R)&mask, sampleBits)
		}
		if !patchALACTerminator(pktSlice, 0, len(pktSlice), fc.bodyEndBit) {
			return nil, ALACExactRepairResult{}, fmt.Errorf("mp4: patch terminator failed for pkt0 %d", p.Pkt0)
		}
		for i := range before {
			if before[i] != pktSlice[i] {
				modifiedBytes++
			}
		}
	}

	clearedBroken := false
	wroteRepaired := false
	wantClear := opts.ClearAlacBroken && challenge.CanClearAlacBroken()
	wantMark := strings.TrimSpace(opts.SetAlacRepairedTag) != "" && challenge.CanMarkAllRepaired()
	if wantClear || wantMark {
		moovStart := challenge.layout.Moov.Start
		moovEnd := challenge.layout.Moov.End
		if moovStart >= 0 && moovEnd <= int64(len(out)) {
			oldMoov := out[moovStart:moovEnd]
			var tt TrackTags
			var twOpts TagWriteOptions
			if wantClear {
				twOpts.ReplaceCustomKeys = append(twOpts.ReplaceCustomKeys, "AlacBroken")
			}
			if wantMark {
				twOpts.ReplaceCustomKeys = append(twOpts.ReplaceCustomKeys, "AlacRepaired")
				tt.Custom = map[string]string{"AlacRepaired": strings.TrimSpace(opts.SetAlacRepairedTag)}
			}
			newMoov, err := ReplaceMoovMeta(oldMoov, tt, twOpts)
			if err != nil {
				return nil, ALACExactRepairResult{}, fmt.Errorf("mp4: update repair tags: %w", err)
			}
			if len(newMoov) == len(oldMoov) {
				copy(out[moovStart:moovEnd], newMoov)
				clearedBroken = wantClear
				wroteRepaired = wantMark
			} else if len(challenge.layout.Mdats) > 0 && moovStart > challenge.layout.Mdats[len(challenge.layout.Mdats)-1].Start {
				// Trailing moov (after mdat): safe to replace directly without shifting mdat.
				replaced := make([]byte, 0, len(out)-len(oldMoov)+len(newMoov))
				replaced = append(replaced, out[:moovStart]...)
				replaced = append(replaced, newMoov...)
				replaced = append(replaced, out[moovEnd:]...)
				out = replaced
				clearedBroken = wantClear
				wroteRepaired = wantMark
			} else {
				return nil, ALACExactRepairResult{}, fmt.Errorf("mp4: cannot update repair tags in-place without shifting mdat (moov %d -> %d bytes)", len(oldMoov), len(newMoov))
			}
		}
	}

	// Post-verification: re-decode every patched packet and verify exact target
	// sample values, untouched intact neighbors, and full MP4/ALAC bitstream layout.
	if err := postVerifyExactRepair(ctx, bytes.NewReader(out), int64(len(out)), challenge, patchByPkt); err != nil {
		return nil, ALACExactRepairResult{}, err
	}

	return out, ALACExactRepairResult{
		RepairedFrames:    len(patches),
		ModifiedBytes:     modifiedBytes,
		ClearedAlacBroken: clearedBroken,
		WroteAlacRepaired: wroteRepaired,
	}, nil
}

// ApplyALACExactPatchesFile atomically applies verified exact patches to path:
// writes to a temp file in the same directory, clears AlacBroken (when requested)
// via WriteTags with zero mdat shift, runs full post-verification, restores
// original mtime when PreserveModTime is set, and atomically replaces path.
func ApplyALACExactPatchesFile(
	ctx context.Context,
	path string,
	challenge *ALACTrackChallenge,
	nonce []byte,
	patches []ALACSamplePatch,
	opts ALACExactRepairOptions,
) (ALACExactRepairResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ALACExactRepairResult{}, err
	}
	if err := challenge.VerifyPatches(nonce, patches); err != nil {
		return ALACExactRepairResult{}, err
	}

	lstat, err := os.Lstat(path)
	if err != nil {
		return ALACExactRepairResult{}, err
	}
	targetPath := path
	if lstat.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return ALACExactRepairResult{}, fmt.Errorf("mp4: resolve symlink %s: %w", path, err)
		}
		targetPath = resolved
	}
	unlock, err := lockPathContext(ctx, targetPath)
	if err != nil {
		return ALACExactRepairResult{}, err
	}
	defer unlock()

	info, err := os.Stat(targetPath)
	if err != nil {
		return ALACExactRepairResult{}, err
	}
	if challenge.sourceSize > 0 && info.Size() != challenge.sourceSize {
		return ALACExactRepairResult{}, fmt.Errorf("%w: stale challenge (file size %d != expected %d)", ErrALACPatchInvalid, info.Size(), challenge.sourceSize)
	}
	origModTime := info.ModTime()
	origPerm := info.Mode().Perm()
	if origPerm == 0 {
		origPerm = 0o644
	}

	dir := filepath.Dir(targetPath)
	tmpFile, err := os.CreateTemp(dir, ".alac-repair-*.m4a")
	if err != nil {
		return ALACExactRepairResult{}, fmt.Errorf("mp4: create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	srcFile, err := os.Open(targetPath)
	if err != nil {
		_ = tmpFile.Close()
		return ALACExactRepairResult{}, err
	}
	if _, err := io.Copy(tmpFile, srcFile); err != nil {
		_ = srcFile.Close()
		_ = tmpFile.Close()
		return ALACExactRepairResult{}, fmt.Errorf("mp4: copy source for repair: %w", err)
	}
	if err := srcFile.Close(); err != nil {
		_ = tmpFile.Close()
		return ALACExactRepairResult{}, err
	}

	sampleBits := int(challenge.Params.SampleSize)
	channels := int(challenge.Params.Channels)
	mask := uint32((1 << uint(sampleBits)) - 1)
	patchByPkt := make(map[int]ALACSamplePatch, len(patches))
	modifiedBytes := 0

	for _, p := range patches {
		patchByPkt[p.Pkt0] = p
		fc := &challenge.Frames[challenge.byPkt[p.Pkt0]]
		buf := make([]byte, fc.pktSize)
		if _, err := tmpFile.ReadAt(buf, fc.pktOffset); err != nil {
			_ = tmpFile.Close()
			return ALACExactRepairResult{}, fmt.Errorf("mp4: read packet %d: %w", p.Pkt0, err)
		}
		if err := verifyPacketMatchesChallenge(buf, fc, &challenge.Params); err != nil {
			_ = tmpFile.Close()
			return ALACExactRepairResult{}, err
		}
		before := append([]byte(nil), buf...)
		lastSampleStartBit := fc.bodyEndBit - channels*sampleBits
		writeALACBits(buf, lastSampleStartBit, uint32(p.L)&mask, sampleBits)
		if channels == 2 {
			writeALACBits(buf, fc.bodyEndBit-sampleBits, uint32(p.R)&mask, sampleBits)
		}
		if !patchALACTerminator(buf, 0, len(buf), fc.bodyEndBit) {
			_ = tmpFile.Close()
			return ALACExactRepairResult{}, fmt.Errorf("mp4: patch terminator failed for pkt0 %d", p.Pkt0)
		}
		for i := range before {
			if before[i] != buf[i] {
				modifiedBytes++
			}
		}
		if _, err := tmpFile.WriteAt(buf, fc.pktOffset); err != nil {
			_ = tmpFile.Close()
			return ALACExactRepairResult{}, fmt.Errorf("mp4: write packet %d: %w", p.Pkt0, err)
		}
	}

	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return ALACExactRepairResult{}, fmt.Errorf("mp4: sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return ALACExactRepairResult{}, err
	}

	clearedBroken := false
	wroteRepaired := false
	wantClear := opts.ClearAlacBroken && challenge.CanClearAlacBroken()
	wantMark := strings.TrimSpace(opts.SetAlacRepairedTag) != "" && challenge.CanMarkAllRepaired()
	if wantClear || wantMark {
		var tt TrackTags
		var twOpts TagWriteOptions
		if wantClear {
			twOpts.ReplaceCustomKeys = append(twOpts.ReplaceCustomKeys, "AlacBroken")
		}
		if wantMark {
			twOpts.ReplaceCustomKeys = append(twOpts.ReplaceCustomKeys, "AlacRepaired")
			tt.Custom = map[string]string{"AlacRepaired": strings.TrimSpace(opts.SetAlacRepairedTag)}
		}
		if err := WriteTags(ctx, tmpPath, tt, twOpts); err != nil {
			return ALACExactRepairResult{}, fmt.Errorf("mp4: update repair tags: %w", err)
		}
		clearedBroken = wantClear
		wroteRepaired = wantMark
	}

	// Post-verify the staged file before touching the destination path.
	vf, err := os.Open(tmpPath)
	if err != nil {
		return ALACExactRepairResult{}, err
	}
	vInfo, err := vf.Stat()
	if err != nil {
		_ = vf.Close()
		return ALACExactRepairResult{}, err
	}
	verifyErr := postVerifyExactRepair(ctx, vf, vInfo.Size(), challenge, patchByPkt)
	_ = vf.Close()
	if verifyErr != nil {
		return ALACExactRepairResult{}, verifyErr
	}

	if err := os.Chmod(tmpPath, origPerm); err != nil {
		return ALACExactRepairResult{}, err
	}
	if opts.PreserveModTime {
		_ = os.Chtimes(tmpPath, origModTime, origModTime)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return ALACExactRepairResult{}, fmt.Errorf("mp4: atomic replace %s: %w", targetPath, err)
	}
	cleanupTmp = false
	if opts.PreserveModTime {
		_ = os.Chtimes(targetPath, origModTime, origModTime)
	}

	return ALACExactRepairResult{
		RepairedFrames:    len(patches),
		ModifiedBytes:     modifiedBytes,
		ClearedAlacBroken: clearedBroken,
		WroteAlacRepaired: wroteRepaired,
	}, nil
}

func postVerifyExactRepair(
	ctx context.Context,
	r io.ReaderAt,
	size int64,
	challenge *ALACTrackChallenge,
	patchByPkt map[int]ALACSamplePatch,
) error {
	if err := VerifyMP4Layout(ctx, r, size); err != nil {
		return fmt.Errorf("mp4: post-repair layout verify failed: %w", err)
	}
	layout, err := InspectMP4Layout(r, size)
	if err != nil {
		return fmt.Errorf("mp4: post-repair inspect failed: %w", err)
	}
	var track *SoundTrackInfo
	for i := range layout.Tracks {
		if layout.Tracks[i].Format == "alac" && layout.Tracks[i].ALAC != nil && len(layout.Tracks[i].Samples) > 0 {
			track = &layout.Tracks[i]
			break
		}
	}
	if track == nil {
		return ErrALACNotFound
	}
	dec, err := NewALACDecoder(*track.ALAC)
	if err != nil {
		return err
	}
	channels := int(track.ALAC.Channels)
	win := &sampleWindow{r: r, size: size}

	for _, fc := range challenge.Frames {
		p := patchByPkt[fc.Pkt0]
		if fc.Pkt0 >= len(track.Samples) {
			return fmt.Errorf("mp4: post-repair packet %d missing", fc.Pkt0)
		}
		pkt, err := win.read(track.Samples[fc.Pkt0])
		if err != nil {
			return fmt.Errorf("mp4: post-repair read pkt0 %d: %w", fc.Pkt0, err)
		}
		st := inspectALACPacket(pkt, track.ALAC)
		if !st.CleanTerminator() {
			return fmt.Errorf("mp4: post-repair pkt0 %d terminator not clean", fc.Pkt0)
		}
		chs, n, err := dec.DecodePacket(pkt)
		if err != nil {
			return fmt.Errorf("mp4: post-repair decode pkt0 %d: %w", fc.Pkt0, err)
		}
		if n != fc.FrameSamples || n == 0 {
			return fmt.Errorf("mp4: post-repair pkt0 %d sample count %d != %d", fc.Pkt0, n, fc.FrameSamples)
		}
		if chs[0][n-1] != p.L || (channels == 2 && chs[1][n-1] != p.R) {
			return fmt.Errorf("mp4: post-repair pkt0 %d decoded sample mismatch", fc.Pkt0)
		}
		// Verify preceding intact samples inside this packet were untouched.
		checkLen := min(n-1, fc.varCenter)
		for k := 1; k <= checkLen; k++ {
			if chs[0][n-1-k] != fc.varLeft[fc.varCenter-k] {
				return fmt.Errorf("mp4: post-repair pkt0 %d altered intact L sample -%d", fc.Pkt0, k)
			}
			if channels == 2 && chs[1][n-1-k] != fc.varRight[fc.varCenter-k] {
				return fmt.Errorf("mp4: post-repair pkt0 %d altered intact R sample -%d", fc.Pkt0, k)
			}
		}
	}
	return nil
}

func checkAcousticSanity(fc *ALACFrameChallenge, patchL, patchR int32, channels, sampleBits int) error {
	if len(fc.varLeft) < concealMinEscapeLen || fc.varCenter <= 4 || fc.varCenter >= len(fc.varLeft) {
		return nil
	}
	fullScale := float64(int32(1) << uint(sampleBits-1))
	loL, hiL := concealIntactRange(fc.OrigL, sampleBits, fc.IntactHighL)
	loR, hiR := concealIntactRange(fc.OrigR, sampleBits, fc.IntactHighR)

	// Estimate local signal peak and step-difference scale around target (excluding target).
	localPeak := 0.0
	var diffSqSum float64
	var diffCount int
	checkLo := max(1, fc.varCenter-128)
	checkHi := min(len(fc.varLeft)-1, fc.varCenter+128)
	for i := checkLo; i <= checkHi; i++ {
		if i == fc.varCenter {
			continue
		}
		al := math.Abs(float64(fc.varLeft[i]))
		if al > localPeak {
			localPeak = al
		}
		if i-1 != fc.varCenter {
			d := float64(fc.varLeft[i] - fc.varLeft[i-1])
			diffSqSum += d * d
			diffCount++
		}
		if channels == 2 {
			ar := math.Abs(float64(fc.varRight[i]))
			if ar > localPeak {
				localPeak = ar
			}
			if i-1 != fc.varCenter {
				d := float64(fc.varRight[i] - fc.varRight[i-1])
				diffSqSum += d * d
				diffCount++
			}
		}
	}

	localStepRMS := 0.0
	if diffCount > 0 {
		localStepRMS = math.Sqrt(diffSqSum / float64(diffCount))
	}

	var predL, predR float64
	if channels == 2 {
		if vl, vr, ok := solveBilateralVAR2Constrained(fc.varLeft, fc.varRight, fc.varCenter, loL, hiL, loR, hiR); ok {
			predL = float64(vl)
			predR = float64(vr)
		} else {
			rightAvail := len(fc.varLeft) - 1 - fc.varCenter
			predL = predictBoundarySample(fc.varLeft, fc.varCenter, rightAvail, nil, false)
			predR = predictBoundarySample(fc.varRight, fc.varCenter, rightAvail, fc.varLeft, fc.IntactHighL >= sampleBits)
		}
	} else {
		rightAvail := len(fc.varLeft) - 1 - fc.varCenter
		predL = predictBoundarySample(fc.varLeft, fc.varCenter, rightAvail, nil, false)
	}

	// Quiet-passage guardrail: in very quiet passages (< 2% full scale), reject
	// injected impulse clicks exceeding 25% full scale.
	if localPeak < 0.02*fullScale {
		quietLimit := 0.25 * fullScale
		if math.Abs(float64(patchL)-predL) > quietLimit {
			return fmt.Errorf("L residual %.0f exceeds quiet-passage limit %.0f", math.Abs(float64(patchL)-predL), quietLimit)
		}
		if channels == 2 && math.Abs(float64(patchR)-predR) > quietLimit {
			return fmt.Errorf("R residual %.0f exceeds quiet-passage limit %.0f", math.Abs(float64(patchR)-predR), quietLimit)
		}
		return nil
	}

	// General guardrail: allow wide real transients while rejecting gross
	// impulse corruption (max of 24*localStepRMS, 0.70*fullScale).
	limit := max(24.0*localStepRMS, 0.70*fullScale)
	if math.Abs(float64(patchL)-predL) > limit {
		return fmt.Errorf("L residual %.0f exceeds limit %.0f", math.Abs(float64(patchL)-predL), limit)
	}
	if channels == 2 && math.Abs(float64(patchR)-predR) > limit {
		return fmt.Errorf("R residual %.0f exceeds limit %.0f", math.Abs(float64(patchR)-predR), limit)
	}
	return nil
}

func pickIntactAnchor(
	spanL, spanR []int32,
	channels int,
	winLo, target int64,
	damaged map[int64]struct{},
	anchorLen int,
) (int64, []int32, error) {
	spanEnd := winLo + int64(len(spanL))
	searchEnd := max(winLo+int64(anchorLen), target-alacAnchorSearchMargin)
	if searchEnd > spanEnd {
		searchEnd = spanEnd
	}
	searchStart := max(winLo, target-alacAnchorSearchRadius)

	isClean := func(start int64) bool {
		if start < winLo || start+int64(anchorLen) > spanEnd {
			return false
		}
		for s := start; s < start+int64(anchorLen); s++ {
			if _, bad := damaged[s]; bad {
				return false
			}
		}
		return true
	}

	energyOf := func(start int64) int64 {
		var e int64
		off := int(start - winLo)
		for i := 0; i < anchorLen; i++ {
			v := int64(spanL[off+i])
			if v < 0 {
				v = -v
			}
			e += v
			if channels == 2 {
				r := int64(spanR[off+i])
				if r < 0 {
					r = -r
				}
				e += r
			}
		}
		return e
	}

	found := false
	var bestStart int64
	var bestEnergy int64 = -1

	// Primary scan: step 32 matching v1/v2 anchor selection.
	limit := max(searchStart+1, searchEnd-int64(anchorLen))
	for cand := searchStart; cand < limit; cand += 32 {
		if !isClean(cand) {
			continue
		}
		e := energyOf(cand)
		if !found || e > bestEnergy {
			found = true
			bestEnergy = e
			bestStart = cand
		}
	}

	// Fallback scan: step 1 anywhere inside the local window (handles very short tracks).
	if !found {
		for cand := winLo; cand+int64(anchorLen) <= spanEnd; cand++ {
			if !isClean(cand) {
				continue
			}
			e := energyOf(cand)
			if !found || e > bestEnergy {
				found = true
				bestEnergy = e
				bestStart = cand
			}
		}
	}
	if !found {
		return 0, nil, errors.New("no intact anchor window available")
	}

	out := make([]int32, anchorLen*channels)
	off := int(bestStart - winLo)
	for i := 0; i < anchorLen; i++ {
		if channels == 2 {
			out[i*2] = spanL[off+i]
			out[i*2+1] = spanR[off+i]
		} else {
			out[i] = spanL[off+i]
		}
	}
	return bestStart, out, nil
}

func verifyPacketMatchesChallenge(pkt []byte, fc *ALACFrameChallenge, params *ALACParams) error {
	if fc.clearTailStartByte <= 0 || fc.clearTailStartByte > len(pkt) {
		return fmt.Errorf("%w: stale challenge packet %d length mismatch", ErrALACPatchInvalid, fc.Pkt0)
	}
	if sha256.Sum256(pkt[:fc.clearTailStartByte]) != fc.prefixSHA256 {
		return fmt.Errorf("%w: stale challenge: packet %d prefix changed since extraction", ErrALACPatchInvalid, fc.Pkt0)
	}
	st := inspectALACPacket(pkt, params)
	if !st.Valid() || !st.IsEscape || st.BodyEndBit != fc.bodyEndBit {
		return fmt.Errorf("%w: stale challenge: packet %d bitstream structure changed since extraction", ErrALACPatchInvalid, fc.Pkt0)
	}
	return nil
}

func extractALACSampleDurations(moovBytes []byte, soundTrackIdx, wantSamples int, fallback uint32) ([]uint32, error) {
	tracks, err := findSoundTracks(moovBytes)
	if err != nil {
		return nil, fmt.Errorf("mp4: locate ALAC stbl for durations: %w", err)
	}
	if soundTrackIdx < 0 || soundTrackIdx >= len(tracks) {
		return nil, fmt.Errorf("mp4: ALAC sound track index %d out of range (%d)", soundTrackIdx, len(tracks))
	}
	stbl := tracks[soundTrackIdx].stbl
	if stts, ok := findMP4Child(moovBytes, stbl.bodyOff, stbl.endOff, "stts"); ok {
		if durs, ok := parseSttsPayload(moovBytes[stts.bodyOff:stts.endOff], wantSamples); ok {
			return durs, nil
		}
	}
	if fallback == 0 {
		fallback = 4096
	}
	durs := make([]uint32, wantSamples)
	for i := range durs {
		durs[i] = fallback
	}
	return durs, nil
}

func parseSttsPayload(body []byte, wantSamples int) ([]uint32, bool) {
	if len(body) < 8 || wantSamples <= 0 {
		return nil, false
	}
	entryCountU32 := binary.BigEndian.Uint32(body[4:8])
	if uint64(entryCountU32)*8 > uint64(len(body)-8) {
		return nil, false
	}
	entryCount := int(entryCountU32)
	durs := make([]uint32, 0, wantSamples)
	for i := 0; i < entryCount; i++ {
		off := 8 + i*8
		countU32 := binary.BigEndian.Uint32(body[off : off+4])
		delta := binary.BigEndian.Uint32(body[off+4 : off+8])
		if uint64(countU32) > uint64(wantSamples-len(durs)) {
			return nil, false
		}
		count := int(countU32)
		for j := 0; j < count; j++ {
			durs = append(durs, delta)
		}
	}
	return durs, len(durs) == wantSamples
}

func findPacketForSample(starts []int64, durations []uint32, sample int64) int {
	lo, hi := 0, len(starts)-1
	for lo < hi {
		mid := lo + (hi-lo)/2
		if starts[mid]+int64(durations[mid]) <= sample {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func findAlacBrokenCustomTag(tags TrackTags) string {
	for k, v := range tags.Custom {
		if strings.EqualFold(k, "AlacBroken") && strings.TrimSpace(v) != "" {
			return v
		}
	}
	for k, vals := range tags.MultiCustom {
		if strings.EqualFold(k, "AlacBroken") {
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return v
				}
			}
		}
	}
	return ""
}

// parseAlacBrokenTag extracts 0-based damaged packet indices (from bad=#996@...),
// truncation flag (when bad= ends with an ellipsis token like "…" or "..."),
// and concealed status from an am-hook/AMDL AlacBroken tag value.
func parseAlacBrokenTag(raw string) (pkt0s []int, truncated bool, concealed bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, false, false
	}
	for _, part := range strings.Split(raw, ";") {
		kv := strings.TrimSpace(part)
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "concealed":
			concealed = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
		case "endTagRepair":
			if strings.EqualFold(v, "conceal") {
				concealed = true
			}
		case "bad":
			for _, tok := range strings.Split(v, ",") {
				tok = strings.TrimSpace(tok)
				if tok == "…" || tok == "..." || strings.HasSuffix(tok, "…") || strings.HasSuffix(tok, "...") {
					truncated = true
					continue
				}
				if !strings.HasPrefix(tok, "#") {
					continue
				}
				numPart := tok[1:]
				if at := strings.IndexAny(numPart, "@:"); at >= 0 {
					numPart = numPart[:at]
				}
				if idx, err := strconv.Atoi(numPart); err == nil && idx >= 0 {
					pkt0s = append(pkt0s, idx)
				}
			}
		}
	}
	return pkt0s, truncated, concealed
}

func readALACBits(buf []byte, bitPos, n int) uint32 {
	var out uint32
	for i := 0; i < n; i++ {
		p := bitPos + i
		byteIdx := p >> 3
		bitIdx := uint(7 - (p & 7))
		var bit uint32
		if byteIdx >= 0 && byteIdx < len(buf) {
			bit = uint32((buf[byteIdx] >> bitIdx) & 1)
		}
		out = (out << 1) | bit
	}
	return out
}
