package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"time"
	"unsafe"
)

// quickReadWindow bounds how much of an MP4 file [ScanALACPackets] buffers at
// once so full-track ALAC scans never load an entire track into RAM.
const quickReadWindow = 1 << 20

// maxStreamingALACPacketBytes caps a single ALAC sample buffered by streaming
// scan, lookahead, and layout verification paths so malformed sample tables
// cannot cause unbounded heap growth or 32-bit len(packet)*8 overflows. Even
// uncompressed 8-channel 32-bit 65536-sample ALAC escape frames are under 3 MiB.
const maxStreamingALACPacketBytes = 16 << 20

// ALACParams holds the ALAC Magic Cookie parameters required to parse ALAC
// bitstreams and locate each packet's body end bit.
type ALACParams struct {
	MaxSamplesPerFrame uint32
	SampleSize         uint8
	RiceHistoryMult    uint8
	RiceInitialHistory uint8
	RiceLimit          uint8
	Channels           uint8
	SampleRate         uint32
}

// SampleLocation identifies a single MP4 media sample's byte offset and size.
type SampleLocation struct {
	Offset int64
	Size   int
}

// BoxRange describes the byte boundaries of a top-level MP4 box: Start is the
// box header offset, Body is the payload start offset, and End is the
// exclusive end offset.
type BoxRange struct {
	Start int64
	Body  int64
	End   int64
}

// SoundTrackInfo describes one audio track discovered in an MP4 moov box.
type SoundTrackInfo struct {
	Format  string
	ALAC    *ALACParams
	Samples []SampleLocation
}

// MP4Layout summarizes the top-level moov/mdat layout and audio tracks of an
// MP4/M4A container.
type MP4Layout struct {
	Moov   BoxRange
	Mdats  []BoxRange
	Tracks []SoundTrackInfo
}

// InspectMP4Layout parses top-level boxes and every audio track's sample table
// (and ALAC magic cookie when present) from r of total byte length size.
func InspectMP4Layout(r io.ReaderAt, size int64) (MP4Layout, error) {
	layout, _, err := inspectMP4LayoutWithPackageInfo(r, size)
	return layout, err
}

func inspectMP4LayoutWithPackageInfo(r io.ReaderAt, size int64) (MP4Layout, PackageInfo, error) {
	moov, mdats, err := topLevelBoxes(r, size)
	if err != nil {
		return MP4Layout{}, PackageInfo{}, err
	}
	moovLen := moov.end - moov.start
	if moovLen < 8 || moovLen > maxHeadReserveBytes*4 {
		return MP4Layout{}, PackageInfo{}, fmt.Errorf("mp4: moov box size %d out of bounds", moovLen)
	}
	moovBytes := make([]byte, moovLen)
	if _, err := r.ReadAt(moovBytes, moov.start); err != nil {
		return MP4Layout{}, PackageInfo{}, fmt.Errorf("mp4: read moov box: %w", err)
	}
	tracks, err := findSoundTracks(moovBytes)
	if err != nil {
		return MP4Layout{}, PackageInfo{}, err
	}
	out := MP4Layout{
		Moov:  BoxRange{Start: moov.start, Body: moov.body, End: moov.end},
		Mdats: make([]BoxRange, len(mdats)),
	}
	for i, m := range mdats {
		out.Mdats[i] = BoxRange{Start: m.start, Body: m.body, End: m.end}
	}
	for _, tr := range tracks {
		locs, err := readSampleLocations(moovBytes, tr.stbl, size)
		if err != nil {
			return MP4Layout{}, PackageInfo{}, fmt.Errorf("mp4: %s sample table: %w", tr.format, err)
		}
		info := SoundTrackInfo{Format: tr.format, Samples: locs}
		if tr.format == "alac" {
			params, err := extractALACParams(moovBytes, tr.entry)
			if err != nil {
				return MP4Layout{}, PackageInfo{}, err
			}
			info.ALAC = &params
		}
		out.Tracks = append(out.Tracks, info)
	}
	return out, ExtractPackageInfo(moovBytes), nil
}

// ALACPacketInspection describes the parsed bitstream status of a single ALAC
// packet. It distinguishes ordinary compressed frames from uncompressed escape
// frames (notCompressed=1), which are susceptible to Apple Music's server-side
// 4-byte tail overwrite bug where the last 23 bits of PCM audio plus the 3-bit
// TYPE_END and 6 zero pad bits are clobbered by heap metadata.
type ALACPacketInspection struct {
	// BodyEndBit is the bit offset after all channel and auxiliary elements,
	// or -1 if the packet does not parse as valid ALAC.
	BodyEndBit int
	// IsEscape reports whether any channel element in the packet uses ALAC's
	// uncompressed PCM escape mode (notCompressed=1).
	IsEscape bool
	// HasEndTag reports whether a 3-bit TYPE_END (0b111) element starts at
	// BodyEndBit.
	HasEndTag bool
	// TrailingPadBits is the number of bits remaining after TYPE_END
	// (len(packet)*8 - (BodyEndBit + 3)), or -1 if BodyEndBit < 0 or fewer than
	// 3 bits remain.
	TrailingPadBits int
	// CleanPadding reports whether TrailingPadBits is within [0, 8] and every
	// trailing pad bit after TYPE_END is zero.
	CleanPadding bool
}

// Valid reports whether the packet parsed cleanly as ALAC.
func (s ALACPacketInspection) Valid() bool { return s.BodyEndBit >= 0 }

// DamagedEscape reports whether this is an uncompressed escape frame whose
// tail does not match canonical ALAC encoding (TYPE_END 0b111 followed solely
// by zero padding bits). This catches both missing END tags and "invisible"
// corruption where overwritten tail bytes happen to leave 0b111 in the END
// slot with non-zero trailing pad bits — frames that FFmpeg decodes silently
// even though their final PCM sample was overwritten upstream.
func (s ALACPacketInspection) DamagedEscape() bool {
	return s.BodyEndBit >= 0 && s.IsEscape && (!s.HasEndTag || !s.CleanPadding)
}

// InvisibleDamagedEscape reports whether this is a damaged escape frame whose
// TYPE_END bits still happen to read 0b111 (passing FFmpeg and naive END-tag
// checks) while its trailing pad bits are non-zero.
func (s ALACPacketInspection) InvisibleDamagedEscape() bool {
	return s.DamagedEscape() && s.HasEndTag
}

// NeedsRepair reports whether TYPE_END can be restored in its normal slot,
// or dirty padding on an escape frame can be cleared in place. Do not erase
// additional payload when a missing END cannot account for the whole tail.
func (s ALACPacketInspection) NeedsRepair() bool {
	if s.BodyEndBit < 0 || s.TrailingPadBits < 0 {
		return false
	}
	if !s.HasEndTag {
		return s.TrailingPadBits <= 7
	}
	return s.IsEscape && !s.CleanPadding && s.TrailingPadBits <= 8
}

// CleanTerminator reports whether the packet closes with a valid TYPE_END
// element within 8 trailing pad bits (and, for escape frames, all-zero
// trailing padding).
func (s ALACPacketInspection) CleanTerminator() bool {
	if s.BodyEndBit < 0 || !s.HasEndTag || s.TrailingPadBits < 0 || s.TrailingPadBits > 8 {
		return false
	}
	if s.IsEscape {
		return s.CleanPadding
	}
	return true
}

// ALACFrameVerdict classifies why an ALAC packet was flagged during integrity
// inspection, matching the cross-tool verdict vocabulary shared across
// am-hook, Hiro, and AMDL.
type ALACFrameVerdict string

const (
	// ALACVerdictNoEnd means the frame lacks a canonical TYPE_END (0b111) terminator.
	ALACVerdictNoEnd ALACFrameVerdict = "noEnd"
	// ALACVerdictHidden means an escape frame kept 0b111 in the TYPE_END slot
	// while trailing pad bits were overwritten with non-zero bytes.
	ALACVerdictHidden ALACFrameVerdict = "hidden"
	// ALACVerdictOversize means a non-escape packet exceeded one raw PCM frame
	// buffer and required tail normalization.
	ALACVerdictOversize ALACFrameVerdict = "oversize"
)

// ALACDamagedFrame records one damaged or patched ALAC packet in ascending
// stream order.
type ALACDamagedFrame struct {
	// Index is the 1-based packet index in the ALAC stream (subtract 1 for
	// 0-based external tag formats).
	Index int
	// Verdict classifies the tail defect ("noEnd", "hidden", or "oversize").
	Verdict ALACFrameVerdict
}

func alacRawPCMBytes(params ALACParams) int {
	if params.MaxSamplesPerFrame == 0 || params.Channels == 0 || params.SampleSize == 0 {
		return 0
	}
	return int(uint64(params.MaxSamplesPerFrame) * uint64(params.Channels) * uint64(params.SampleSize) / 8)
}

func alacPacketVerdict(pkt []byte, st ALACPacketInspection, params ALACParams) ALACFrameVerdict {
	if st.DamagedEscape() {
		if st.InvisibleDamagedEscape() {
			return ALACVerdictHidden
		}
		return ALACVerdictNoEnd
	}
	if pcm := alacRawPCMBytes(params); pcm > 0 && len(pkt) > pcm {
		return ALACVerdictOversize
	}
	return ALACVerdictNoEnd
}

// ALACRepairReport summarizes the ALAC packets inspected and patched by
// [RepairALAC], [RepairALACWithOptions], and [RepairALACFileInPlace].
//
// Patching TYPE_END and zeroing trailing pad bits restores decodability for
// strict decoders (such as FFmpeg and foobar2000), not the original PCM
// samples. On Apple Music's affected escape frames, the last 4 bytes
// (containing 23 bits of the final sample plus END/padding) were overwritten
// server-side before distribution and cannot be recovered from the delivered
// file.
type ALACRepairReport struct {
	// PatchedPackets is the total number of packets whose terminator or
	// trailing pad bits were rewritten.
	PatchedPackets int
	// DamagedEscapeFrames is the number of uncompressed escape frames that
	// exhibited tail corruption (missing TYPE_END or non-zero trailing padding).
	DamagedEscapeFrames int
	// InvisibleDamagedFrames is the subset of DamagedEscapeFrames whose
	// overwritten tail still left 0b111 in the TYPE_END slot with non-zero pad
	// bits.
	InvisibleDamagedFrames int
	// ConcealedEscapeFrames is the number of damaged uncompressed escape frames
	// whose overwritten final sample was smoothed via [ConcealALACEscapePacket]
	// (only populated when [ALACRepairOptions.ConcealEscapeSamples] is enabled).
	ConcealedEscapeFrames int
	// EscapeFrames is the total number of uncompressed ALAC escape frames
	// inspected (both undamaged and damaged).
	EscapeFrames int
	// OversizeFrames is the number of non-escape packets exceeding one raw PCM
	// frame buffer that required terminator normalization.
	OversizeFrames int
	// DamagedFrameIndices holds the 1-based packet indices of damaged escape
	// frames (or patched non-escape frames), in ascending order.
	DamagedFrameIndices []int
	// DamagedFrames holds the 1-based packet index and per-frame verdict for
	// each damaged or patched frame, in ascending order.
	DamagedFrames []ALACDamagedFrame
	// TotalPackets is the total number of ALAC packets inspected.
	TotalPackets int
	// SamplesPerFrame is MaxSamplesPerFrame from the ALAC magic cookie
	// (typically 4096), used with sample rate to estimate timestamps.
	SamplesPerFrame uint32
	// BitDepth is the ALAC sample bit depth from the magic cookie (e.g. 16 or 24).
	BitDepth int
	// SampleRate is the ALAC sample rate in Hz (e.g. 44100).
	SampleRate int
	// PackagedAt is the UTC creation timestamp from the source moov/mvhd box.
	PackagedAt time.Time
	// Packager is the software identifier from the source moov/udta/swre box.
	Packager string
}

// Timestamps returns up to limit human-readable track timestamps ("m:ss.d")
// pointing to the end of each damaged frame (where the overwritten last sample
// sits). When limit <= 0, all damaged frame indices are converted. Returns nil
// when sampleRate <= 0 or no frame indices are recorded.
func (r *ALACRepairReport) Timestamps(sampleRate, limit int) []string {
	if r == nil || sampleRate <= 0 || len(r.DamagedFrameIndices) == 0 {
		return nil
	}
	spf := int64(r.SamplesPerFrame)
	if spf <= 0 {
		spf = 4096
	}
	n := len(r.DamagedFrameIndices)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]string, 0, n)
	for _, idx := range r.DamagedFrameIndices[:n] {
		if idx <= 0 {
			continue
		}
		// Tenths of a second at the end of 1-based frame idx.
		tenths := (int64(idx)*spf*10 + int64(sampleRate)/2) / int64(sampleRate)
		mins := tenths / 600
		secs := (tenths % 600) / 10
		frac := tenths % 10
		out = append(out, fmt.Sprintf("%d:%02d.%d", mins, secs, frac))
	}
	return out
}

// InspectALACPacket parses packet according to params and classifies its
// bitstream terminator and escape-frame tail health with zero allocations.
func InspectALACPacket(packet []byte, params ALACParams) ALACPacketInspection {
	return inspectALACPacket(packet, &params)
}

// PatchALACPacketTerminator writes the 3-bit TYPE_END (0b111) element at
// bodyEndBit in packet and zeroes every trailing pad bit. It returns false if
// bodyEndBit is negative or fewer than 3 bits remain in packet.
//
// Patching TYPE_END restores decodability for strict decoders, not the
// original PCM samples when Apple's server-side escape-frame bug overwrote the
// final 4 bytes upstream.
func PatchALACPacketTerminator(packet []byte, bodyEndBit int) bool {
	return patchALACTerminator(packet, 0, len(packet), bodyEndBit)
}

// FindALACBodyEndBit parses packet according to params and returns the bit
// offset after all channel and auxiliary elements, or -1 if packet does not
// parse as valid ALAC.
func FindALACBodyEndBit(packet []byte, params ALACParams) int {
	bodyEnd, _ := findALACBodyEnd(packet, &params)
	return bodyEnd
}

// HasALACEndTag reports whether an ALAC TYPE_END element (0b111) starts at
// bodyEndBit in packet.
func HasALACEndTag(packet []byte, bodyEndBit int) bool {
	return alacEndTagAt(packet, bodyEndBit)
}

type alacBitReader struct {
	buf  []byte
	pos  int
	rice alacRiceMode
}

var errALACBitEOF = errors.New("mp4: alac bit reader EOF")

func newALACBitReader(buf []byte) *alacBitReader {
	return &alacBitReader{buf: buf}
}

func (r *alacBitReader) left() int {
	return len(r.buf)*8 - r.pos
}

// window returns the next bits left-aligned in a uint64 (at least 57 bits
// valid); bits past the end of buf read as zero.
func (r *alacBitReader) window() uint64 {
	i := r.pos >> 3
	var v uint64
	if i+8 <= len(r.buf) {
		v = binary.BigEndian.Uint64(r.buf[i:])
	} else {
		for j := 0; j < 8; j++ {
			v <<= 8
			if i+j < len(r.buf) {
				v |= uint64(r.buf[i+j])
			}
		}
	}
	return v << uint(r.pos&7)
}

func (r *alacBitReader) read(n int) (uint32, error) {
	out, err := r.show(n)
	if err == nil {
		r.pos += n
	}
	return out, err
}

func (r *alacBitReader) show(n int) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > 32 || r.pos+n > len(r.buf)*8 {
		return 0, errALACBitEOF
	}
	return uint32(r.window() >> uint(64-n)), nil
}

func (r *alacBitReader) skip(n int) error {
	if n < 0 || r.pos+n > len(r.buf)*8 {
		return errALACBitEOF
	}
	r.pos += n
	return nil
}

type mp4Atom struct {
	bodyOff int
	endOff  int
}

type alacTrackData struct {
	params ALACParams
	locs   []SampleLocation
}

// ALACRepairOptions configures [RepairALACWithOptions] and
// [RepairALACFileInPlace].
type ALACRepairOptions struct {
	// ConcealEscapeSamples enables perceptually lossless (lossy) single-sample
	// error concealment via [ConcealALACEscapePacket] (bilateral 2x2 VAR with
	// residual covariance on stereo frames, two-sided AR(24) on mono/fallback)
	// on damaged uncompressed escape frames before normalizing TYPE_END and zero
	// padding. Leave false (default) to patch terminators only without altering
	// PCM bits.
	ConcealEscapeSamples bool
}

// RepairALAC inspects every ALAC audio track in song (a complete flattened
// MP4/M4A), patches any packet lacking a trailing TYPE_END (0b111) element or
// any uncompressed escape frame with non-zero trailing pad bits, and returns a
// repaired copy along with a detailed [ALACRepairReport]. Non-ALAC MP4s are
// returned unchanged with an empty report.
//
// Patching restores decodability for strict decoders, not the original PCM
// samples on upstream-damaged Apple Music escape frames.
func RepairALAC(song []byte) ([]byte, ALACRepairReport, error) {
	return RepairALACWithOptions(song, ALACRepairOptions{})
}

type alacRepairStorage interface {
	readPacket(loc SampleLocation) ([]byte, error)
	mutablePacket(orig []byte) []byte
	readNextPacket(loc SampleLocation) ([]byte, error)
	commitPacket(loc SampleLocation, orig, modified []byte)
}

type inMemoryALACRepairStore struct {
	data []byte
}

func (s *inMemoryALACRepairStore) readPacket(loc SampleLocation) ([]byte, error) {
	return s.data[loc.Offset : loc.Offset+int64(loc.Size)], nil
}

func (s *inMemoryALACRepairStore) mutablePacket(orig []byte) []byte {
	return orig
}

func (s *inMemoryALACRepairStore) readNextPacket(loc SampleLocation) ([]byte, error) {
	return s.data[loc.Offset : loc.Offset+int64(loc.Size)], nil
}

func (s *inMemoryALACRepairStore) commitPacket(SampleLocation, []byte, []byte) {}

type alacBytePatch struct {
	offset  int64
	orig    []byte
	patched []byte
}

func minimalALACByteDiff(baseOffset int64, orig, patched []byte) (alacBytePatch, bool) {
	n := min(len(orig), len(patched))
	lo := 0
	for lo < n && orig[lo] == patched[lo] {
		lo++
	}
	if lo == n {
		return alacBytePatch{}, false
	}
	hi := n
	for hi > lo && orig[hi-1] == patched[hi-1] {
		hi--
	}
	return alacBytePatch{
		offset:  baseOffset + int64(lo),
		orig:    bytes.Clone(orig[lo:hi]),
		patched: bytes.Clone(patched[lo:hi]),
	}, true
}

type streamingALACRepairStore struct {
	r             io.ReaderAt
	win           sampleWindow
	origCopy      []byte
	pktCopy       []byte
	nextBuf       []byte
	patches       []alacBytePatch
	maxPatchedEnd int64
}

func (s *streamingALACRepairStore) overlapsPending(loc SampleLocation) bool {
	if len(s.patches) == 0 || loc.Offset >= s.maxPatchedEnd {
		return false
	}
	end := loc.Offset + int64(loc.Size)
	for _, p := range s.patches {
		if p.offset+int64(len(p.patched)) > loc.Offset && p.offset < end {
			return true
		}
	}
	return false
}

func (s *streamingALACRepairStore) applyPendingPatches(dst []byte, baseOffset int64) {
	end := baseOffset + int64(len(dst))
	for _, p := range s.patches {
		pEnd := p.offset + int64(len(p.patched))
		if pEnd <= baseOffset || p.offset >= end {
			continue
		}
		ovStart := max(baseOffset, p.offset)
		ovEnd := min(end, pEnd)
		copy(dst[ovStart-baseOffset:ovEnd-baseOffset], p.patched[ovStart-p.offset:ovEnd-p.offset])
	}
}

func (s *streamingALACRepairStore) readPacket(loc SampleLocation) ([]byte, error) {
	pkt, err := s.win.read(loc)
	if err != nil {
		return nil, err
	}
	if !s.overlapsPending(loc) {
		return pkt, nil
	}
	if cap(s.origCopy) < len(pkt) {
		s.origCopy = make([]byte, len(pkt))
	}
	s.origCopy = s.origCopy[:len(pkt)]
	copy(s.origCopy, pkt)
	s.applyPendingPatches(s.origCopy, loc.Offset)
	return s.origCopy, nil
}

func (s *streamingALACRepairStore) mutablePacket(orig []byte) []byte {
	if cap(s.pktCopy) < len(orig) {
		s.pktCopy = make([]byte, len(orig))
	}
	s.pktCopy = s.pktCopy[:len(orig)]
	copy(s.pktCopy, orig)
	return s.pktCopy
}

func (s *streamingALACRepairStore) readNextPacket(loc SampleLocation) ([]byte, error) {
	if loc.Size > maxStreamingALACPacketBytes || loc.Size > math.MaxInt/8 {
		return nil, fmt.Errorf("mp4: ALAC packet size %d exceeds streaming limit %d", loc.Size, maxStreamingALACPacketBytes)
	}
	end := loc.Offset + int64(loc.Size)
	var pkt []byte
	if loc.Offset >= s.win.start && end <= s.win.start+int64(len(s.win.buf)) {
		pkt = s.win.buf[loc.Offset-s.win.start : end-s.win.start]
	} else {
		if cap(s.nextBuf) < loc.Size {
			s.nextBuf = make([]byte, loc.Size)
		}
		s.nextBuf = s.nextBuf[:loc.Size]
		if _, err := s.r.ReadAt(s.nextBuf, loc.Offset); err != nil {
			return nil, err
		}
		pkt = s.nextBuf
	}
	if s.overlapsPending(loc) {
		if cap(s.nextBuf) < len(pkt) {
			s.nextBuf = make([]byte, len(pkt))
		}
		s.nextBuf = s.nextBuf[:len(pkt)]
		copy(s.nextBuf, pkt)
		s.applyPendingPatches(s.nextBuf, loc.Offset)
		return s.nextBuf, nil
	}
	return pkt, nil
}

func (s *streamingALACRepairStore) commitPacket(loc SampleLocation, orig, modified []byte) {
	if diff, changed := minimalALACByteDiff(loc.Offset, orig, modified); changed {
		s.patches = append(s.patches, diff)
		if end := diff.offset + int64(len(diff.patched)); end > s.maxPatchedEnd {
			s.maxPatchedEnd = end
		}
	}
}

// repairALACTracks is the single source of truth for ALAC packet inspection,
// verdict classification, escape-frame concealment, terminator patching, and
// report aggregation shared by [RepairALACWithOptions] and
// [RepairALACFileInPlace].
func repairALACTracks(
	ctx context.Context,
	tracks []alacTrackData,
	totalSize int64,
	pkg PackageInfo,
	opts ALACRepairOptions,
	store alacRepairStorage,
) (ALACRepairReport, error) {
	report := ALACRepairReport{
		PackagedAt: pkg.PackagedAt,
		Packager:   pkg.Packager,
	}
	for _, track := range tracks {
		if report.SamplesPerFrame == 0 {
			report.SamplesPerFrame = track.params.MaxSamplesPerFrame
		}
		if report.BitDepth == 0 {
			report.BitDepth = int(track.params.SampleSize)
		}
		if report.SampleRate == 0 {
			report.SampleRate = int(track.params.SampleRate)
		}
		packetBase := report.TotalPackets
		report.TotalPackets += len(track.locs)
		for i, loc := range track.locs {
			if ctx != nil && i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return ALACRepairReport{}, err
				}
			}
			if loc.Size <= 0 || loc.Offset < 0 || loc.Offset > totalSize || int64(loc.Size) > totalSize-loc.Offset {
				continue
			}
			packet, err := store.readPacket(loc)
			if err != nil {
				return ALACRepairReport{}, fmt.Errorf("mp4: read ALAC packet %d: %w", packetBase+i+1, err)
			}
			st := inspectALACPacket(packet, &track.params)
			if !st.Valid() {
				continue
			}
			if st.IsEscape {
				report.EscapeFrames++
			}
			verdict := alacPacketVerdict(packet, st, track.params)
			damagedEscape := st.DamagedEscape()
			if damagedEscape {
				report.DamagedEscapeFrames++
				if st.InvisibleDamagedEscape() {
					report.InvisibleDamagedFrames++
				}
			}
			patched := false
			if st.NeedsRepair() {
				work := store.mutablePacket(packet)
				if damagedEscape && opts.ConcealEscapeSamples {
					var nextPkt []byte
					if i+1 < len(track.locs) {
						nloc := track.locs[i+1]
						if nloc.Size > 0 && nloc.Offset >= 0 && nloc.Offset <= totalSize && int64(nloc.Size) <= totalSize-nloc.Offset {
							nextPkt, err = store.readNextPacket(nloc)
							if err != nil {
								return ALACRepairReport{}, fmt.Errorf("mp4: read next ALAC packet %d: %w", packetBase+i+2, err)
							}
						}
					}
					if ConcealALACEscapePacket(work, nextPkt, track.params) {
						report.ConcealedEscapeFrames++
						report.PatchedPackets++
						patched = true
					}
				}
				if !patched {
					if patchALACTerminator(work, 0, len(work), st.BodyEndBit) {
						report.PatchedPackets++
						patched = true
					}
				}
				if patched {
					store.commitPacket(loc, packet, work)
				}
			}
			if !damagedEscape && patched && verdict == ALACVerdictOversize {
				report.OversizeFrames++
			}
			if damagedEscape || patched {
				idx := packetBase + i + 1
				report.DamagedFrameIndices = append(report.DamagedFrameIndices, idx)
				report.DamagedFrames = append(report.DamagedFrames, ALACDamagedFrame{Index: idx, Verdict: verdict})
			}
		}
	}
	return report, nil
}

// RepairALACWithOptions behaves like [RepairALAC] while honoring opts (such as
// opt-in single-sample error concealment on damaged escape frames).
func RepairALACWithOptions(song []byte, opts ALACRepairOptions) ([]byte, ALACRepairReport, error) {
	tracks, err := findALACRepairTracks(song)
	if err != nil {
		return nil, ALACRepairReport{}, err
	}
	if len(tracks) == 0 {
		return append([]byte(nil), song...), ALACRepairReport{}, nil
	}

	repaired := append([]byte(nil), song...)
	pkg := extractPackageInfoFromMP4(song)
	store := inMemoryALACRepairStore{data: repaired}
	report, err := repairALACTracks(nil, tracks, int64(len(repaired)), pkg, opts, &store)
	if err != nil {
		return nil, ALACRepairReport{}, err
	}
	return repaired, report, nil
}

type alacReadAtCloser interface {
	io.ReaderAt
	io.Closer
}

type alacReadWriteAtCloser interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
}

type alacFileRepairHooks struct {
	openRO       func(path string) (alacReadAtCloser, os.FileInfo, error)
	beforeOpenRW func()
	openRW       func(path string) (alacReadWriteAtCloser, os.FileInfo, error)
	verifyLayout func(ctx context.Context, r io.ReaderAt, size int64) error
}

// RepairALACFileInPlace scans an M4A/MP4 file's ALAC track using a bounded
// sliding window and patches damaged packet terminators / escape frames in place
// with minimal byte diffs, avoiding loading the full file into memory.
//
// When no repair is required (or the file has no ALAC track), the file is never
// opened for writing and its mtime is preserved.
//
// Symlinks are rejected. If applying patches or post-repair verification fails,
// all applied patches are rolled back in reverse order; any rollback or close
// error is joined with the primary error via errors.Join.
func RepairALACFileInPlace(ctx context.Context, path string, opts ALACRepairOptions) (ALACRepairReport, error) {
	return repairALACFileInPlace(ctx, path, opts, alacFileRepairHooks{})
}

func repairALACFileInPlace(ctx context.Context, path string, opts ALACRepairOptions, hooks alacFileRepairHooks) (report ALACRepairReport, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ALACRepairReport{}, err
	}

	linfo, err := os.Lstat(path)
	if err != nil {
		return ALACRepairReport{}, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return ALACRepairReport{}, fmt.Errorf("mp4: refusing to repair symlink %q", path)
	}
	if !linfo.Mode().IsRegular() {
		return ALACRepairReport{}, fmt.Errorf("mp4: refusing to repair non-regular file %q (mode %s)", path, linfo.Mode())
	}

	var (
		rf     alacReadAtCloser
		roStat os.FileInfo
	)
	if hooks.openRO != nil {
		rf, roStat, err = hooks.openRO(path)
	} else {
		var f *os.File
		f, err = os.Open(path)
		if err == nil {
			roStat, err = f.Stat()
			if err != nil {
				closeErr := f.Close()
				return ALACRepairReport{}, errors.Join(err, closeErr)
			}
			rf = f
		}
	}
	if err != nil {
		return ALACRepairReport{}, err
	}
	rfClosed := false
	closeRead := func() error {
		if rfClosed {
			return nil
		}
		rfClosed = true
		return rf.Close()
	}
	defer func() {
		if closeErr := closeRead(); closeErr != nil {
			report = ALACRepairReport{}
			retErr = errors.Join(retErr, fmt.Errorf("mp4: close read handle: %w", closeErr))
		}
	}()

	if roStat == nil || !roStat.Mode().IsRegular() || !os.SameFile(linfo, roStat) {
		return ALACRepairReport{}, fmt.Errorf("mp4: file %q changed between stat and open", path)
	}

	fileSize := roStat.Size()
	layout, pkg, err := inspectMP4LayoutWithPackageInfo(rf, fileSize)
	if err != nil {
		return ALACRepairReport{}, err
	}

	var tracks []alacTrackData
	for _, tr := range layout.Tracks {
		if tr.Format == "alac" && tr.ALAC != nil {
			tracks = append(tracks, alacTrackData{params: *tr.ALAC, locs: tr.Samples})
		}
	}
	if len(tracks) == 0 {
		return ALACRepairReport{}, nil
	}

	store := streamingALACRepairStore{
		r:   rf,
		win: sampleWindow{r: rf, size: fileSize},
	}
	report, err = repairALACTracks(ctx, tracks, fileSize, pkg, opts, &store)
	if err != nil {
		return ALACRepairReport{}, err
	}
	if len(store.patches) == 0 {
		return report, nil
	}

	if hooks.beforeOpenRW != nil {
		hooks.beforeOpenRW()
	}
	if err := ctx.Err(); err != nil {
		return ALACRepairReport{}, err
	}

	linfo2, err := os.Lstat(path)
	if err != nil {
		return ALACRepairReport{}, err
	}
	if linfo2.Mode()&os.ModeSymlink != 0 {
		return ALACRepairReport{}, fmt.Errorf("mp4: refusing to repair symlink %q", path)
	}
	if !linfo2.Mode().IsRegular() || !os.SameFile(roStat, linfo2) {
		return ALACRepairReport{}, fmt.Errorf("mp4: file %q changed before write open", path)
	}

	var (
		wf     alacReadWriteAtCloser
		rwStat os.FileInfo
	)
	if hooks.openRW != nil {
		wf, rwStat, err = hooks.openRW(path)
	} else {
		var f *os.File
		f, err = os.OpenFile(path, os.O_RDWR, 0)
		if err == nil {
			rwStat, err = f.Stat()
			if err != nil {
				closeErr := f.Close()
				return ALACRepairReport{}, errors.Join(err, closeErr)
			}
			wf = f
		}
	}
	if err != nil {
		return ALACRepairReport{}, err
	}
	wfClosed := false
	closeWrite := func() error {
		if wfClosed {
			return nil
		}
		wfClosed = true
		return wf.Close()
	}

	if rwStat == nil || !rwStat.Mode().IsRegular() || !os.SameFile(roStat, rwStat) || rwStat.Size() != fileSize {
		closeErr := closeWrite()
		return ALACRepairReport{}, errors.Join(
			fmt.Errorf("mp4: file %q identity or size changed on write open", path),
			closeErr,
		)
	}

	// Keep rf open until os.SameFile succeeded so the original inode cannot be
	// recycled before identity verification; release rf before writing.
	if err := closeRead(); err != nil {
		closeWriteErr := closeWrite()
		return ALACRepairReport{}, errors.Join(
			fmt.Errorf("mp4: close read handle before write: %w", err),
			closeWriteErr,
		)
	}

	failWithRollback := func(applied []alacBytePatch, primaryErr error) (ALACRepairReport, error) {
		errs := []error{primaryErr}
		for i := len(applied) - 1; i >= 0; i-- {
			p := applied[i]
			n, rbErr := wf.WriteAt(p.orig, p.offset)
			if rbErr == nil && n != len(p.orig) {
				rbErr = io.ErrShortWrite
			}
			if rbErr != nil {
				errs = append(errs, fmt.Errorf("mp4: rollback ALAC patch %d at offset %d: %w", i+1, p.offset, rbErr))
			}
		}
		if closeErr := closeWrite(); closeErr != nil {
			errs = append(errs, fmt.Errorf("mp4: close file after rollback: %w", closeErr))
		}
		return ALACRepairReport{}, errors.Join(errs...)
	}

	var checkBuf []byte
	for i, p := range store.patches {
		if err := ctx.Err(); err != nil {
			return failWithRollback(store.patches[:i], fmt.Errorf("mp4: canceled before ALAC patch %d of %d: %w", i+1, len(store.patches), err))
		}
		if cap(checkBuf) < len(p.orig) {
			checkBuf = make([]byte, len(p.orig))
		}
		checkBuf = checkBuf[:len(p.orig)]
		n, rErr := wf.ReadAt(checkBuf, p.offset)
		if rErr != nil || n != len(p.orig) {
			if rErr == nil {
				rErr = io.ErrUnexpectedEOF
			}
			return failWithRollback(store.patches[:i], fmt.Errorf("mp4: verify original bytes before ALAC patch %d of %d at offset %d: %w", i+1, len(store.patches), p.offset, rErr))
		}
		if !bytes.Equal(checkBuf, p.orig) {
			return failWithRollback(store.patches[:i], fmt.Errorf("mp4: file %q modified concurrently before ALAC patch %d of %d at offset %d", path, i+1, len(store.patches), p.offset))
		}
		n, wErr := wf.WriteAt(p.patched, p.offset)
		if wErr == nil && n != len(p.patched) {
			wErr = io.ErrShortWrite
		}
		if wErr != nil {
			return failWithRollback(store.patches[:i+1], fmt.Errorf("mp4: write ALAC patch %d of %d at offset %d: %w", i+1, len(store.patches), p.offset, wErr))
		}
	}

	if err := ctx.Err(); err != nil {
		return failWithRollback(store.patches, fmt.Errorf("mp4: canceled before post-repair verification: %w", err))
	}

	var verifyErr error
	if hooks.verifyLayout != nil {
		verifyErr = hooks.verifyLayout(ctx, wf, fileSize)
	} else {
		store.win.r = wf
		store.win.buf = store.win.buf[:0]
		store.win.start = 0
		verifyErr = verifyMP4LayoutWithWindow(ctx, wf, fileSize, &store.win)
	}
	if verifyErr != nil {
		return failWithRollback(store.patches, fmt.Errorf("mp4: post-repair verify: %w", verifyErr))
	}
	if err := ctx.Err(); err != nil {
		return failWithRollback(store.patches, fmt.Errorf("mp4: canceled during post-repair verification: %w", err))
	}

	if err := closeWrite(); err != nil {
		return ALACRepairReport{}, fmt.Errorf("mp4: close repaired file: %w", err)
	}
	return report, nil
}

// RepairALACTerminators inspects every ALAC audio track in song (a complete
// flattened MP4/M4A) and patches any ALAC packet lacking a trailing TYPE_END
// (0b111) element or escape frame with non-zero trailing pad bits, zeroing
// remaining pad bits. It returns a repaired copy of song and the number of
// patched packets. Non-ALAC MP4s are returned unchanged with patched == 0.
//
// Prefer [RepairALAC] when callers also need damaged escape-frame counts and
// packet indices.
func RepairALACTerminators(song []byte) ([]byte, int, error) {
	repaired, report, err := RepairALAC(song)
	if err != nil {
		return nil, 0, err
	}
	return repaired, report.PatchedPackets, nil
}

// ScanALACPackets reads every ALAC packet listed in locs from r using a
// sliding 1 MiB buffer and verifies that each packet parses cleanly and closes
// with a TYPE_END (tag 7) element followed by at most 8 padding bits.
func ScanALACPackets(ctx context.Context, r io.ReaderAt, fileSize int64, params ALACParams, locs []SampleLocation) error {
	if ctx == nil {
		ctx = context.Background()
	}
	window := &sampleWindow{r: r, size: fileSize}
	return scanALACPacketsWindow(ctx, window, &params, locs)
}

// VerifyMP4Layout performs a pure-Go structural and ALAC integrity check on
// an MP4/M4A accessible via r of total byte length size:
//
//   - Walks top-level boxes and ensures none are truncated or stray.
//   - Parses every audio track's sample table (stsz/stsc/stco|co64) and
//     verifies every listed sample lies within an mdat box.
//   - For ALAC tracks, scans every ALAC packet via [ScanALACPackets] to ensure
//     it parses and terminates with a clean END element.
func VerifyMP4Layout(ctx context.Context, r io.ReaderAt, size int64) error {
	return verifyMP4LayoutWithWindow(ctx, r, size, &sampleWindow{r: r, size: size})
}

func verifyMP4LayoutWithWindow(ctx context.Context, r io.ReaderAt, size int64, window *sampleWindow) error {
	if ctx == nil {
		ctx = context.Background()
	}
	moov, mdats, err := topLevelBoxes(r, size)
	if err != nil {
		return err
	}
	moovLen := moov.end - moov.start
	if moovLen < 8 || moovLen > maxHeadReserveBytes*4 {
		return fmt.Errorf("mp4: moov box size %d out of bounds", moovLen)
	}
	moovBytes := make([]byte, moovLen)
	if _, err := r.ReadAt(moovBytes, moov.start); err != nil {
		return fmt.Errorf("mp4: read moov box: %w", err)
	}
	tracks, err := findSoundTracks(moovBytes)
	if err != nil {
		return err
	}
	if len(tracks) == 0 {
		return errors.New("mp4: no audio track")
	}
	if window == nil {
		window = &sampleWindow{r: r, size: size}
	}
	for _, track := range tracks {
		locs, err := readSampleLocations(moovBytes, track.stbl, size)
		if err != nil {
			return fmt.Errorf("mp4: %s sample table: %w", track.format, err)
		}
		listed, err := stszSampleCount(moovBytes, track.stbl)
		if err != nil {
			return fmt.Errorf("mp4: %s sample table: %w", track.format, err)
		}
		if listed == 0 || len(locs) != listed {
			return fmt.Errorf("mp4: %s sample table lists %d samples but its chunks place %d", track.format, listed, len(locs))
		}
		for i, loc := range locs {
			if !insideBox(mdats, loc) {
				return fmt.Errorf("mp4: %s sample %d of %d (offset %d, %d bytes) lies outside the media data; the file is truncated or mis-offset",
					track.format, i+1, len(locs), loc.Offset, loc.Size)
			}
		}
		if track.format != "alac" {
			continue
		}
		params, err := extractALACParams(moovBytes, track.entry)
		if err != nil {
			return err
		}
		if err := scanALACPacketsWindow(ctx, window, &params, locs); err != nil {
			return err
		}
	}
	return nil
}

// VerifyMP4FileLayout opens path and runs [VerifyMP4Layout].
func VerifyMP4FileLayout(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return VerifyMP4Layout(ctx, f, info.Size())
}

func scanALACPacketsWindow(ctx context.Context, window *sampleWindow, params *ALACParams, locs []SampleLocation) error {
	unterminated, firstUnterminated := 0, 0
	for i, loc := range locs {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		packet, err := window.read(loc)
		if err != nil {
			return fmt.Errorf("mp4: read ALAC packet %d of %d: %w", i+1, len(locs), err)
		}
		st := inspectALACPacket(packet, params)
		if !st.Valid() {
			return fmt.Errorf("mp4: ALAC packet %d of %d does not parse", i+1, len(locs))
		}
		if st.CleanTerminator() {
			continue
		}
		if unterminated == 0 {
			firstUnterminated = i + 1
		}
		unterminated++
	}
	if unterminated > 0 {
		return fmt.Errorf("mp4: %d ALAC packets of %d lack a clean END element (first: packet %d)", unterminated, len(locs), firstUnterminated)
	}
	return nil
}

func inspectALACPacket(packet []byte, params *ALACParams) ALACPacketInspection {
	bodyEnd, isEscape := findALACBodyEnd(packet, params)
	return inspectALACTail(packet, bodyEnd, isEscape)
}

func inspectALACTail(packet []byte, bodyEnd int, isEscape bool) ALACPacketInspection {
	if bodyEnd < 0 || len(packet) > math.MaxInt/8 {
		return ALACPacketInspection{BodyEndBit: -1, TrailingPadBits: -1}
	}
	totalBits := len(packet) * 8
	padBits := -1
	hasEnd := false
	cleanPad := false
	if bodyEnd+3 <= totalBits {
		padBits = totalBits - (bodyEnd + 3)
		hasEnd = alacEndTagAt(packet, bodyEnd)
		if padBits <= 8 {
			cleanPad = alacPaddingZero(packet, bodyEnd+3)
		}
	}
	return ALACPacketInspection{
		BodyEndBit:      bodyEnd,
		IsEscape:        isEscape,
		HasEndTag:       hasEnd,
		TrailingPadBits: padBits,
		CleanPadding:    cleanPad,
	}
}

func alacPaddingZero(packet []byte, padStart int) bool {
	if len(packet) > math.MaxInt/8 {
		return false
	}
	totalBits := len(packet) * 8
	if padStart < 0 || padStart > totalBits {
		return false
	}
	byteIdx := padStart >> 3
	if bitInByte := padStart & 7; bitInByte != 0 {
		mask := byte(0xff >> uint(bitInByte))
		if packet[byteIdx]&mask != 0 {
			return false
		}
		byteIdx++
	}
	for i := byteIdx; i < len(packet); i++ {
		if packet[i] != 0 {
			return false
		}
	}
	return true
}

func alacEndTagAt(packet []byte, bodyEnd int) bool {
	if len(packet) > math.MaxInt/8 {
		return false
	}
	totalBits := len(packet) * 8
	if bodyEnd < 0 || bodyEnd+3 > totalBits {
		return false
	}
	byteIdx := bodyEnd >> 3
	v := uint16(packet[byteIdx]) << 8
	if byteIdx+1 < len(packet) {
		v |= uint16(packet[byteIdx+1])
	}
	return ((v << uint(bodyEnd&7)) >> 13) == 7
}

func findALACBodyEndBit(packet []byte, params *ALACParams) int {
	bodyEnd, _ := findALACBodyEnd(packet, params)
	return bodyEnd
}

func findALACBodyEnd(packet []byte, params *ALACParams) (int, bool) {
	return scanALACPacket(packet, params, riceAuto, false)
}

func scanALACPacket(packet []byte, params *ALACParams, mode alacRiceMode, slow bool) (int, bool) {
	if params.validate() != nil || len(packet) > math.MaxInt/8 {
		return -1, false
	}
	br := fastALACBitReader{buf: packet, totalBits: len(packet) * 8, rice: mode}
	_, escape, err := br.readPacket(params, nil, nil, slow)
	if err != nil {
		return -1, false
	}
	return br.pos, escape
}

type fastALACBitReader struct {
	buf       []byte
	totalBits int
	pos       int
	rice      alacRiceMode
}

func (r *fastALACBitReader) left() int {
	return r.totalBits - r.pos
}

func (r *fastALACBitReader) read(n int) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > 32 || r.pos+n > r.totalBits {
		return 0, errALACBitEOF
	}
	i := r.pos >> 3
	var v uint64
	if i+8 <= len(r.buf) {
		v = binary.BigEndian.Uint64(r.buf[i:])
	} else {
		rem := len(r.buf) - i
		for j := 0; j < rem; j++ {
			v |= uint64(r.buf[i+j]) << uint(56-j*8)
		}
	}
	out := uint32((v << (uint(r.pos&7) & 63)) >> (uint(64-n) & 63))
	r.pos += n
	return out, nil
}

func (r *fastALACBitReader) skip(n int) error {
	if n < 0 || r.pos+n > r.totalBits {
		return errALACBitEOF
	}
	r.pos += n
	return nil
}

func (br *fastALACBitReader) skipAudio(h *alacElement, params *ALACParams, slow bool) error {
	if h.escape {
		return br.skip(h.samples * h.channels * int(params.SampleSize))
	}
	if err := br.skip(h.samples * h.channels * h.extraBits); err != nil {
		return err
	}
	for ch := 0; ch < h.channels; ch++ {
		mult := h.pred[ch].riceMult
		if slow {
			r := alacBitReader{buf: br.buf, pos: br.pos, rice: br.rice}
			if err := skipALACRice(&r, h.samples, h.bps, mult, params); err != nil {
				return err
			}
			br.pos, br.rice = r.pos, r.rice
			continue
		}
		next, err := skipALACRiceFast(br, h.samples, h.bps, mult, params)
		if err != nil {
			return err
		}
		br.pos = next
	}
	return nil
}

// skipALACRiceHotPureGo is the pure-Go fallback (and reference oracle) for
// skipALACRiceHot. It is kept noinline with minimal live registers so Go's
// register allocator keeps loop state in GPRs. Caller guarantees
// signModifier == 0, fastBitLimit == (len(buf)-8)*8 >= 0, 1 <= limit < 32, and
// 1 <= bps <= 32, so every iteration has at least 57 readable bits (enough for
// the worst-case 9+32=41 bit escape scalar) without per-sample slice bounds
// checks.
//
//go:noinline
func skipALACRiceHotPureGo(
	basePtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	for rem > 0 && pos <= fastBitLimit {
		w := binary.BigEndian.Uint64((*(*[8]byte)(unsafe.Add(basePtr, uintptr(pos>>3))))[:]) << (uint(pos) & 7)

		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		decay := history - ((history * riceMult) >> 9)
		ones := bits.LeadingZeros64(^w)

		var x uint32
		if ones > 8 {
			x = uint32((w << 9) >> (uint(64-bps) & 63))
			pos += 9 + bps
		} else {
			prefix := ones + 1
			// Also exact for k == 1: suffix is 0 or 1 so suffix > 1 is false,
			// x = (ones<<1)-ones = ones, and pos += prefix + 1 - 1 = prefix.
			suffix := uint32((w << (uint(prefix) & 63)) >> (uint(64-k) & 63))
			x = (uint32(ones) << (uint(k) & 31)) - uint32(ones)
			if suffix > 1 {
				x += suffix - 1
				pos += prefix + k
			} else {
				pos += prefix + k - 1
			}
		}

		if x > 0xffff {
			history = 0xffff
		} else {
			history = decay + x*riceMult
		}
		if history < 128 && rem > 1 {
			return pos, rem, history, true
		}
		rem--
	}
	return pos, rem, history, false
}

type alacRiceMode uint8

const (
	riceAuto alacRiceMode = iota
	riceApple
	riceLegacyFFmpeg
)

// Only coded 0xffff after a zero run distinguishes Apple's ag_dec.c from
// older FFmpeg encoders. Resolve it once per packet, even for prefix reads.
// Forced scans never re-enter detection. Prefer Apple if both/neither fit.
func (mode *alacRiceMode) legacy(packet []byte, params *ALACParams) bool {
	if *mode == riceAuto {
		*mode = riceApple
		if !ricePacketCloses(packet, params, riceApple) && ricePacketCloses(packet, params, riceLegacyFFmpeg) {
			*mode = riceLegacyFFmpeg
		}
	}
	return *mode == riceLegacyFFmpeg
}

func ricePacketCloses(packet []byte, params *ALACParams, mode alacRiceMode) bool {
	end, _ := scanALACPacket(packet, params, mode, false)
	return end >= 0 && len(packet)*8-end <= 10 && alacEndTagAt(packet, end) && alacPaddingZero(packet, end+3)
}

func (mode *alacRiceMode) clamp(coded, modifier uint32, packet []byte, params *ALACParams) bool {
	return coded > 0xffff || (coded == 0xffff && modifier != 0 && mode.legacy(packet, params))
}

func alacRiceHistory(history, restored, mult uint32, clamp bool) uint32 {
	if clamp {
		return 0xffff
	}
	return history + restored*mult - ((history * mult) >> 9)
}

func skipALACRiceFast(reader *fastALACBitReader, samples, bps int, riceHistoryMultiplier uint32, params *ALACParams) (int, error) {
	buf, pos, totalBits := reader.buf, reader.pos, reader.totalBits
	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)
	fastBitLimit := (len(buf) - 8) * 8

	i := 0
	if fastBitLimit >= 0 && limit < 32 {
		basePtr := unsafe.Pointer(unsafe.SliceData(buf))
		for i < samples && pos <= fastBitLimit {
			var zeroRun bool
			if signModifier != 0 {
				// Peel the single sample with signModifier == 1 immediately
				// following a zero-run so skipALACRiceHot never carries it.
				k := bits.Len32((history>>9)+3) - 1
				if k > limit {
					k = limit
				}
				x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps, limit)
				if err != nil {
					return 0, err
				}
				pos = nextPos
				clamp := reader.rice.clamp(x, signModifier, buf, params)
				history = alacRiceHistory(history, x+signModifier, riceHistoryMultiplier, clamp)
				signModifier = 0
				zeroRun = history < 128 && i+1 < samples
				if !zeroRun {
					i++
					continue
				}
			} else {
				var rem int
				pos, rem, history, zeroRun = skipALACRiceHot(
					basePtr, pos, fastBitLimit, samples-i, bps, limit,
					history, riceHistoryMultiplier,
				)
				i = samples - rem
				if !zeroRun {
					break
				}
			}
			// Zero-run handling (history < 128 && i+1 < samples).
			run, next, modifier, err := decodeALACRun(buf, pos, totalBits, history, limit, samples-i-1)
			if err != nil {
				return 0, err
			}
			pos, signModifier = next, modifier
			i += run
			history = 0
			i++
		}
	}

	for i < samples {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps, limit)
		if err != nil {
			return 0, err
		}
		pos = nextPos
		clamp := reader.rice.clamp(x, signModifier, buf, params)
		history = alacRiceHistory(history, x+signModifier, riceHistoryMultiplier, clamp)
		signModifier = 0
		if history < 128 && i+1 < samples {
			run, next, modifier, err := decodeALACRun(buf, pos, totalBits, history, limit, samples-i-1)
			if err != nil {
				return 0, err
			}
			pos, signModifier = next, modifier
			i += run
			history = 0
		}
		i++
	}
	return pos, nil
}

// Apple's ag_dec.c uses clz(history)-24, including clz(0) == 32.
// The Rice limit caps the divisor, not the width of the run suffix.
func decodeALACRun(buf []byte, pos, totalBits int, history uint32, limit, remaining int) (run, next int, modifier uint32, err error) {
	k := 8 - bits.Len32(history) + int((history+16)>>6)
	n, next, err := decodeALACScalarExact(buf, pos, totalBits, k, 16, limit)
	if err != nil {
		return 0, pos, 0, err
	}
	if int(n) > remaining {
		return 0, pos, 0, errors.New("mp4: ALAC zero run exceeds frame")
	}
	if n < 0xffff {
		modifier = 1
	}
	return int(n), next, modifier, nil
}

func decodeALACScalarExact(buf []byte, pos, totalBits, k, bps, limit int) (uint32, int, error) {
	left := totalBits - pos
	byteIdx := pos >> 3
	var v uint64
	if byteIdx+8 <= len(buf) {
		v = binary.BigEndian.Uint64(buf[byteIdx:])
	} else {
		rem := len(buf) - byteIdx
		for j := 0; j < rem; j++ {
			v |= uint64(buf[byteIdx+j]) << uint(56-j*8)
		}
	}
	w := v << (uint(pos) & 7)
	ones := bits.LeadingZeros64(^w)
	if ones > 8 {
		if left < 9+bps {
			return 0, pos, errALACBitEOF
		}
		p2 := pos + 9
		i2 := p2 >> 3
		var v2 uint64
		if i2+8 <= len(buf) {
			v2 = binary.BigEndian.Uint64(buf[i2:])
		} else {
			rem := len(buf) - i2
			for j := 0; j < rem; j++ {
				v2 |= uint64(buf[i2+j]) << uint(56-j*8)
			}
		}
		val := uint32((v2 << (uint(p2) & 7)) >> (uint(64-bps) & 63))
		return val, p2 + bps, nil
	}
	prefix := ones + 1
	if prefix > left {
		return 0, pos, errALACBitEOF
	}
	x := uint32(ones)
	if k == 1 {
		return x, pos + prefix, nil
	}
	if k < 1 || k > 32 {
		return 0, pos, errALACBitEOF
	}
	// A zero remainder consumes k-1 bits. The optional lookahead bit may
	// belong to END and need not be present at the packet boundary.
	suffix := uint32((w << (uint(prefix) & 63)) >> (uint(64-k) & 63))
	x = (x << uint(min(k, limit))) - x
	consumed := prefix + k - 1
	if suffix > 1 {
		x += suffix - 1
		consumed++
	}
	if consumed > left {
		return 0, pos, errALACBitEOF
	}
	return x, pos + consumed, nil
}

func findALACBodyEndBitSlow(packet []byte, params *ALACParams) int {
	bodyEnd, _ := findALACBodyEndSlow(packet, params)
	return bodyEnd
}

func findALACBodyEndSlow(packet []byte, params *ALACParams) (int, bool) {
	return scanALACPacket(packet, params, riceAuto, true)
}

func skipALACRice(reader *alacBitReader, samples, bps int, riceHistoryMultiplier uint32, params *ALACParams) error {
	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)
	for i := 0; i < samples; {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, err := decodeALACScalar(reader, k, bps)
		if err != nil {
			return err
		}
		clamp := reader.rice.clamp(x, signModifier, reader.buf, params)
		history = alacRiceHistory(history, x+signModifier, riceHistoryMultiplier, clamp)
		signModifier = 0
		if history < 128 && i+1 < samples {
			run, next, modifier, err := decodeALACRun(reader.buf, reader.pos, len(reader.buf)*8, history, limit, samples-i-1)
			if err != nil {
				return err
			}
			reader.pos, signModifier = next, modifier
			i += run
			history = 0
		}
		i++
	}
	return nil
}

func decodeALACScalar(reader *alacBitReader, k int, bps int) (uint32, error) {
	w := reader.window()
	left := reader.left()
	ones := bits.LeadingZeros64(^w)
	if ones > 8 {
		if left < 9 {
			return 0, errALACBitEOF
		}
		reader.pos += 9
		return reader.read(bps)
	}
	prefix := ones + 1
	if prefix > left {
		return 0, errALACBitEOF
	}
	x := uint32(ones)
	if k == 1 {
		reader.pos += prefix
		return x, nil
	}
	if k < 1 || k > 32 {
		return 0, errALACBitEOF
	}
	suffix := uint32((w << uint(prefix)) >> uint(64-k))
	x = (x << uint(k)) - x
	consumed := prefix + k - 1
	if suffix > 1 {
		x += suffix - 1
		consumed++
	}
	if consumed > left {
		return 0, errALACBitEOF
	}
	reader.pos += consumed
	return x, nil
}

func patchALACTerminator(data []byte, offset int64, size int, bodyEndBit int) bool {
	if size < 0 || size > math.MaxInt/8 || offset < 0 || offset > int64(len(data)) || int64(size) > int64(len(data))-offset {
		return false
	}
	totalBits := size * 8
	if bodyEndBit < 0 || bodyEndBit+3 > totalBits {
		return false
	}
	for i := 0; i < 3; i++ {
		bitPosition := bodyEndBit + i
		byteIndex := offset + int64(bitPosition/8)
		data[byteIndex] |= 1 << uint(7-(bitPosition&7))
	}
	padStart := bodyEndBit + 3
	byteIndex := offset + int64(padStart/8)
	bitInByte := padStart & 7
	if bitInByte != 0 {
		data[byteIndex] &= byte(0xff << uint(8-bitInByte))
		byteIndex++
	}
	for i := byteIndex; i < offset+int64(size); i++ {
		data[i] = 0
	}
	return true
}

func findALACRepairTracks(data []byte) ([]alacTrackData, error) {
	sound, err := findSoundTracks(data)
	if err != nil {
		return nil, err
	}
	var tracks []alacTrackData
	for _, track := range sound {
		if track.format != "alac" {
			continue
		}
		params, err := extractALACParams(data, track.entry)
		if err != nil {
			return nil, err
		}
		locs, err := readSampleLocations(data, track.stbl, int64(len(data)))
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, alacTrackData{params: params, locs: locs})
	}
	return tracks, nil
}

type soundTrack struct {
	format string
	stbl   mp4Atom
	entry  mp4Atom
}

func findSoundTracks(data []byte) ([]soundTrack, error) {
	moov, ok := findMP4Child(data, 0, len(data), "moov")
	if !ok {
		return nil, errors.New("mp4: no moov atom")
	}
	var tracks []soundTrack
	for _, trak := range findMP4Children(data, moov.bodyOff, moov.endOff, "trak") {
		mdia, ok := findMP4Child(data, trak.bodyOff, trak.endOff, "mdia")
		if !ok {
			continue
		}
		hdlr, ok := findMP4Child(data, mdia.bodyOff, mdia.endOff, "hdlr")
		if !ok || hdlr.endOff-hdlr.bodyOff < 12 || string(data[hdlr.bodyOff+8:hdlr.bodyOff+12]) != "soun" {
			continue
		}
		minf, ok := findMP4Child(data, mdia.bodyOff, mdia.endOff, "minf")
		if !ok {
			continue
		}
		stbl, ok := findMP4Child(data, minf.bodyOff, minf.endOff, "stbl")
		if !ok {
			continue
		}
		stsd, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsd")
		if !ok || stsd.endOff-stsd.bodyOff < 16 {
			continue
		}
		entryCount := binary.BigEndian.Uint32(data[stsd.bodyOff+4 : stsd.bodyOff+8])
		if entryCount == 0 {
			continue
		}
		entryStart := stsd.bodyOff + 8
		entrySize := int(binary.BigEndian.Uint32(data[entryStart : entryStart+4]))
		if entrySize < 8 || entryStart+entrySize > stsd.endOff {
			continue
		}
		tracks = append(tracks, soundTrack{
			format: string(data[entryStart+4 : entryStart+8]),
			stbl:   stbl,
			entry:  mp4Atom{bodyOff: entryStart + 8, endOff: entryStart + entrySize},
		})
	}
	return tracks, nil
}

func boxesFillExactly(data []byte, start, end int) bool {
	if start+8 > end {
		return false
	}
	offset := start
	count := 0
	for offset+8 <= end {
		size := int(binary.BigEndian.Uint32(data[offset : offset+4]))
		header := 8
		if size == 1 {
			if offset+16 > end {
				return false
			}
			size64 := binary.BigEndian.Uint64(data[offset+8 : offset+16])
			if size64 < 16 || size64 > uint64(end-offset) {
				return false
			}
			size = int(size64)
			header = 16
		} else if size == 0 {
			return false
		}
		if size < header || offset+size > end {
			return false
		}
		for i := 4; i < 8; i++ {
			b := data[offset+i]
			if b < 0x20 || b > 0x7e {
				return false
			}
		}
		count++
		offset += size
	}
	return offset == end && count > 0
}

// audioSampleEntryChildStart locates the start of child boxes inside an
// AudioSampleEntry, supporting ISO v0 (28B), QuickTime SoundDescription v1
// (44B) and v2 (64B), synthetic 8B fixtures, and a scan fallback (Hiro 83e7622).
func audioSampleEntryChildStart(data []byte, payload, end int) int {
	for _, skip := range []int{28, 44, 64, 8} {
		pos := payload + skip
		if pos+8 > end {
			continue
		}
		if boxesFillExactly(data, pos, end) {
			return pos
		}
	}
	for pos := payload + 8; pos+8 <= end; pos++ {
		if boxesFillExactly(data, pos, end) {
			return pos
		}
	}
	return payload + 28
}

func extractALACParams(data []byte, sampleEntry mp4Atom) (ALACParams, error) {
	childStart := audioSampleEntryChildStart(data, sampleEntry.bodyOff, sampleEntry.endOff)
	if childStart > sampleEntry.endOff {
		return ALACParams{}, errors.New("mp4: ALAC sample entry too short")
	}
	if cfg, ok := findMP4Child(data, childStart, sampleEntry.endOff, "alac"); ok {
		return parseALACCookie(data, cfg)
	}
	if wave, ok := findMP4Child(data, childStart, sampleEntry.endOff, "wave"); ok {
		if cfg, ok := findMP4Child(data, wave.bodyOff, wave.endOff, "alac"); ok {
			return parseALACCookie(data, cfg)
		}
	}
	return ALACParams{}, errors.New("mp4: missing ALAC config atom")
}

func parseALACCookie(data []byte, cfg mp4Atom) (ALACParams, error) {
	if cfg.endOff-cfg.bodyOff < 24 {
		return ALACParams{}, errors.New("mp4: ALAC config atom too short")
	}
	cookie := data[cfg.bodyOff:cfg.endOff]
	params := ALACParams{
		MaxSamplesPerFrame: binary.BigEndian.Uint32(cookie[4:8]),
		SampleSize:         cookie[9],
		RiceHistoryMult:    cookie[10],
		RiceInitialHistory: cookie[11],
		RiceLimit:          cookie[12],
		Channels:           cookie[13],
	}
	if len(cookie) >= 28 {
		params.SampleRate = binary.BigEndian.Uint32(cookie[24:28])
	}
	if params.MaxSamplesPerFrame == 0 || params.SampleSize == 0 || params.Channels == 0 {
		return ALACParams{}, errors.New("mp4: invalid ALAC config atom")
	}
	return params, nil
}

func readSampleLocations(data []byte, stbl mp4Atom, maxFileSize int64) ([]SampleLocation, error) {
	stsz, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsz")
	if !ok {
		return nil, errors.New("stsz atom missing")
	}
	stsc, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsc")
	if !ok {
		return nil, errors.New("stsc atom missing")
	}
	stco, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stco")
	is64 := false
	if !ok {
		stco, ok = findMP4Child(data, stbl.bodyOff, stbl.endOff, "co64")
		if !ok {
			return nil, errors.New("stco/co64 atom missing")
		}
		is64 = true
	}

	if stsz.endOff-stsz.bodyOff < 12 {
		return nil, errors.New("stsz atom too short")
	}
	defaultSize := binary.BigEndian.Uint32(data[stsz.bodyOff+4 : stsz.bodyOff+8])
	sampleCountU32 := binary.BigEndian.Uint32(data[stsz.bodyOff+8 : stsz.bodyOff+12])
	if sampleCountU32 > maxInterleavedSamples {
		return nil, fmt.Errorf("stsz sample count %d exceeds limit", sampleCountU32)
	}
	if defaultSize == 0 {
		if uint64(sampleCountU32)*4 > uint64(stsz.endOff-(stsz.bodyOff+12)) {
			return nil, errors.New("stsz sample table truncated")
		}
	} else if maxFileSize >= 0 && uint64(sampleCountU32)*uint64(defaultSize) > uint64(maxFileSize) {
		return nil, errors.New("stsz uniform sample payload exceeds file size")
	}
	sampleCount := int(sampleCountU32)

	if stco.endOff-stco.bodyOff < 8 {
		return nil, errors.New("chunk offset atom too short")
	}
	chunkCountU32 := binary.BigEndian.Uint32(data[stco.bodyOff+4 : stco.bodyOff+8])
	pos := stco.bodyOff + 8
	entrySize := 4
	if is64 {
		entrySize = 8
	}
	if uint64(chunkCountU32)*uint64(entrySize) > uint64(stco.endOff-pos) {
		return nil, errors.New("chunk offset table truncated")
	}
	chunkCount := int(chunkCountU32)
	chunkOffsets := make([]int64, chunkCount)
	for i := 0; i < chunkCount; i++ {
		if is64 {
			off := binary.BigEndian.Uint64(data[pos : pos+8])
			if off > math.MaxInt64 {
				return nil, fmt.Errorf("co64 chunk %d offset %d overflows int64", i+1, off)
			}
			chunkOffsets[i] = int64(off)
		} else {
			chunkOffsets[i] = int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		}
		pos += entrySize
	}

	if stsc.endOff-stsc.bodyOff < 8 {
		return nil, errors.New("stsc atom too short")
	}
	runCountU32 := binary.BigEndian.Uint32(data[stsc.bodyOff+4 : stsc.bodyOff+8])
	if uint64(runCountU32)*12 > uint64(stsc.endOff-(stsc.bodyOff+8)) {
		return nil, errors.New("stsc table truncated")
	}
	runCount := int(runCountU32)
	type stscRun struct {
		firstChunk      uint32
		samplesPerChunk uint32
	}
	runs := make([]stscRun, runCount)
	pos = stsc.bodyOff + 8
	for i := 0; i < runCount; i++ {
		runs[i] = stscRun{
			firstChunk:      binary.BigEndian.Uint32(data[pos : pos+4]),
			samplesPerChunk: binary.BigEndian.Uint32(data[pos+4 : pos+8]),
		}
		pos += 12
	}

	samplesPerChunk := make([]uint32, len(chunkOffsets))
	for i, run := range runs {
		nextFirstChunk := uint32(len(chunkOffsets)) + 1
		if i+1 < len(runs) {
			nextFirstChunk = runs[i+1].firstChunk
		}
		startChunk := max(uint32(1), run.firstChunk)
		for chunk := startChunk; chunk < nextFirstChunk && int(chunk-1) < len(samplesPerChunk); chunk++ {
			samplesPerChunk[chunk-1] = run.samplesPerChunk
		}
	}
	if len(runs) > 0 {
		for i := range samplesPerChunk {
			if samplesPerChunk[i] == 0 {
				samplesPerChunk[i] = runs[len(runs)-1].samplesPerChunk
			}
		}
	}

	var sizes []uint32
	if defaultSize == 0 {
		sizes = make([]uint32, sampleCount)
		for i := 0; i < sampleCount; i++ {
			sizes[i] = binary.BigEndian.Uint32(data[stsz.bodyOff+12+i*4 : stsz.bodyOff+16+i*4])
		}
	}

	locs := make([]SampleLocation, 0, min(sampleCount, 4096))
	sampleIndex := 0
	for chunkIndex, chunkOffset := range chunkOffsets {
		currentOffset := chunkOffset
		for i := uint32(0); i < samplesPerChunk[chunkIndex] && sampleIndex < sampleCount; i++ {
			sz := defaultSize
			if defaultSize == 0 {
				sz = sizes[sampleIndex]
			}
			if uint64(sz) > uint64(math.MaxInt) {
				return nil, fmt.Errorf("sample %d size %d overflows int", sampleIndex+1, sz)
			}
			sz64 := int64(sz)
			if currentOffset < 0 || sz64 > math.MaxInt64-currentOffset {
				return nil, fmt.Errorf("sample %d offset %d + size %d overflows int64", sampleIndex+1, currentOffset, sz)
			}
			if maxFileSize >= 0 && (currentOffset > maxFileSize || sz64 > maxFileSize-currentOffset) {
				return nil, fmt.Errorf("sample %d (offset %d, %d bytes) exceeds file size %d", sampleIndex+1, currentOffset, sz, maxFileSize)
			}
			size := int(sz)
			locs = append(locs, SampleLocation{Offset: currentOffset, Size: size})
			currentOffset += sz64
			sampleIndex++
		}
		if sampleIndex >= sampleCount {
			break
		}
	}
	return locs, nil
}

type boxRange struct {
	start, body, end int64
}

func topLevelBoxes(r io.ReaderAt, size int64) (boxRange, []boxRange, error) {
	var moov boxRange
	foundMoov := false
	var mdats []boxRange
	var header [16]byte
	for pos := int64(0); pos < size; {
		if size-pos < 8 {
			return moov, nil, fmt.Errorf("mp4: %d stray bytes at end of file", size-pos)
		}
		if _, err := r.ReadAt(header[:8], pos); err != nil {
			return moov, nil, fmt.Errorf("mp4: read box header at %d: %w", pos, err)
		}
		boxSize := int64(binary.BigEndian.Uint32(header[:4]))
		typ := string(header[4:8])
		headerSize := int64(8)
		switch boxSize {
		case 1:
			if size-pos < 16 {
				return moov, nil, fmt.Errorf("mp4: box %q at %d is cut short", typ, pos)
			}
			if _, err := r.ReadAt(header[8:16], pos+8); err != nil {
				return moov, nil, fmt.Errorf("mp4: read box header at %d: %w", pos, err)
			}
			large := binary.BigEndian.Uint64(header[8:16])
			if large > uint64(size) {
				return moov, nil, fmt.Errorf("mp4: box %q at %d runs past the end of the file", typ, pos)
			}
			boxSize, headerSize = int64(large), 16
		case 0:
			boxSize = size - pos
		}
		if boxSize < headerSize {
			return moov, nil, fmt.Errorf("mp4: box %q at %d has invalid size %d", typ, pos, boxSize)
		}
		if boxSize > size-pos {
			return moov, nil, fmt.Errorf("mp4: box %q at %d runs past the end of the file", typ, pos)
		}
		box := boxRange{start: pos, body: pos + headerSize, end: pos + boxSize}
		switch typ {
		case "moov":
			moov, foundMoov = box, true
		case "mdat":
			mdats = append(mdats, box)
		}
		pos += boxSize
	}
	if !foundMoov {
		return moov, nil, errors.New("mp4: no moov box")
	}
	return moov, mdats, nil
}

func insideBox(boxes []boxRange, loc SampleLocation) bool {
	if loc.Offset < 0 || loc.Size < 0 || int64(loc.Size) > math.MaxInt64-loc.Offset {
		return false
	}
	end := loc.Offset + int64(loc.Size)
	for _, box := range boxes {
		if loc.Offset >= box.body && end <= box.end {
			return true
		}
	}
	return false
}

func stszSampleCount(data []byte, stbl mp4Atom) (int, error) {
	stsz, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsz")
	if !ok || stsz.endOff-stsz.bodyOff < 12 {
		return 0, errors.New("stsz atom missing or too short")
	}
	return int(binary.BigEndian.Uint32(data[stsz.bodyOff+8 : stsz.bodyOff+12])), nil
}

type sampleWindow struct {
	r     io.ReaderAt
	size  int64
	buf   []byte
	start int64
}

func (w *sampleWindow) read(loc SampleLocation) ([]byte, error) {
	if loc.Offset < 0 || loc.Size < 0 || loc.Offset > w.size || int64(loc.Size) > w.size-loc.Offset {
		return nil, io.ErrUnexpectedEOF
	}
	if loc.Size > maxStreamingALACPacketBytes || loc.Size > math.MaxInt/8 {
		return nil, fmt.Errorf("mp4: ALAC packet size %d exceeds streaming limit %d", loc.Size, maxStreamingALACPacketBytes)
	}
	end := loc.Offset + int64(loc.Size)
	if loc.Offset >= w.start && end <= w.start+int64(len(w.buf)) {
		return w.buf[loc.Offset-w.start : end-w.start], nil
	}
	length := int64(max(quickReadWindow, loc.Size))
	length = min(length, w.size-loc.Offset)
	if length < int64(loc.Size) {
		return nil, io.ErrUnexpectedEOF
	}
	if int64(cap(w.buf)) < length {
		w.buf = make([]byte, length)
	}
	w.buf = w.buf[:length]
	if _, err := w.r.ReadAt(w.buf, loc.Offset); err != nil {
		w.buf = w.buf[:0]
		return nil, err
	}
	w.start = loc.Offset
	return w.buf[:loc.Size], nil
}

func findMP4Child(data []byte, start, end int, typ string) (mp4Atom, bool) {
	children := findMP4Children(data, start, end, typ)
	if len(children) == 0 {
		return mp4Atom{}, false
	}
	return children[0], true
}

func findMP4Children(data []byte, start, end int, typ string) []mp4Atom {
	if start < 0 || end > len(data) || start > end {
		return nil
	}
	var out []mp4Atom
	for pos := start; pos <= end-8; {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		headerSize := 8
		if size == 1 {
			if pos+16 > end {
				return out
			}
			size64 := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if size64 > uint64(int(^uint(0)>>1)) {
				return out
			}
			size = int(size64)
			headerSize = 16
		} else if size == 0 {
			size = end - pos
		}
		if size < headerSize || pos+size > end {
			return out
		}
		if string(data[pos+4:pos+8]) == typ {
			out = append(out, mp4Atom{bodyOff: pos + headerSize, endOff: pos + size})
		}
		pos += size
	}
	return out
}
