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
	"path/filepath"
	"time"
)

const (
	// DefaultInterleaveWindow is the default media time window used to
	// alternate video and audio chunks inside mdat.
	DefaultInterleaveWindow = 500 * time.Millisecond

	interleavedCopyBufSize = 256 << 10
)

var identityMatrix36 = [36]byte{
	0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
	0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
	0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
}

func isPrintableFourCC(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := range 4 {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
}

// InterleavedTrackDecrypt configures inline decryption for one encrypted
// input track in [MuxInterleavedMP4] and [MuxInterleavedMP4File].
//
// Individual encrypted samples are capped at 64 MiB (matching
// [DecryptStream]'s refragment sample limit); Pass 2 decrypts chunks in
// bounded pooled slabs (up to 16 MiB) and uses ephemeral one-shot buffers for
// any single sample between 16 MiB and 64 MiB.
type InterleavedTrackDecrypt struct {
	// KeyOf resolves the 1-based stsd [SampleDecrypter] (same contract as
	// [DecryptStream]). If nil, the source track must be unencrypted.
	KeyOf KeySource

	// Check optionally validates the first decrypted batch per sample
	// description index (same contract as [StreamOptions.Check]). If Check
	// returns false, the ciphertext is restored, KeyOf(descIndex, true) is
	// called to fetch a fresh key, the batch is re-decrypted, and muxing fails
	// with [ErrPlausibilityFailed] if Check still returns false.
	Check func(samples [][]byte) bool
}

// InterleavedMuxOptions configures [MuxInterleavedMP4] and
// [MuxInterleavedMP4File].
type InterleavedMuxOptions struct {
	// InterleaveWindow sets the target media time window for alternating video
	// and audio chunks in mdat. Values <= 0 default to [DefaultInterleaveWindow]
	// (500ms).
	InterleaveWindow time.Duration

	// MajorBrand overrides the output ftyp major brand (default "mp42").
	// When non-empty, it must be 4 printable ASCII bytes (e.g. "M4V " or "mp42").
	MajorBrand string

	// CompatibleBrands appends extra 4-byte printable ASCII compatible brands
	// to the output ftyp box alongside the automatically inferred brands.
	CompatibleBrands []string

	// HeadPadding, when > 0, inserts a top-level free box of exactly
	// HeadPadding bytes between moov and mdat so a subsequent [WriteTags] call
	// can embed metadata and artwork in place without copying mdat.
	// When > 0, HeadPadding must be at least 8 bytes (and at most 64 MiB).
	HeadPadding uint64

	// ForceCo64 forces 64-bit co64 chunk offset tables even when all chunk
	// offsets fit in 32 bits.
	ForceCo64 bool

	// OnProgress, when non-nil, is called periodically while streaming media
	// payloads into mdat with (writtenBytes, totalMdatPayloadBytes).
	OnProgress func(written, total uint64)

	// Subtitles optionally appends one or more 3GPP/QuickTime soft-subtitle
	// (sbtl / tx3g) tracks alongside video and audio inside the muxed MP4.
	Subtitles []SubtitleTrackInput

	// VideoDecrypt optionally enables streaming decryption for an encrypted
	// video source track (CBCS, CBC1, CBC2, or CENC). When nil (or KeyOf == nil),
	// encrypted video sources are rejected. When non-nil on an unencrypted video
	// source, the source passes through via the zero-copy fast path without
	// invoking KeyOf.
	VideoDecrypt *InterleavedTrackDecrypt

	// AudioDecrypt optionally enables streaming decryption for an encrypted
	// audio source track (CBCS, CBC1, CBC2, or CENC). When nil (or KeyOf == nil),
	// encrypted audio sources are rejected. When non-nil on an unencrypted audio
	// source, the source passes through via the zero-copy fast path without
	// invoking KeyOf.
	AudioDecrypt *InterleavedTrackDecrypt

	// DecryptWorkers bounds parallel sample decryption per chunk when
	// VideoDecrypt or AudioDecrypt is active. Values <= 0 default to
	// min(runtime.NumCPU(), 4).
	DecryptWorkers int
}

// InterleavedTrackSummary summarizes one muxed track in [InterleavedMuxResult].
type InterleavedTrackSummary struct {
	TrackID   uint32
	Codec     string
	Timescale uint32
	// Duration is the sum of media sample decode durations in Timescale units
	// (mdhd.duration).
	Duration    uint64
	SampleCount int
	ChunkCount  int
	UsesCo64    bool
	HasCtts     bool
	HasStss     bool
	HasElst     bool
}

// InterleavedMuxResult summarizes a completed progressive interleaved MP4 mux.
type InterleavedMuxResult struct {
	Video     InterleavedTrackSummary
	Audio     InterleavedTrackSummary
	Subtitles []InterleavedTrackSummary
	MoovBytes uint64
	// MdatBytes is the total media payload byte count inside mdat, excluding
	// the 8-byte or 16-byte mdat box header.
	MdatBytes    uint64
	TotalBytes   uint64
	ExtendedMdat bool
}

type plannedChunk struct {
	isVideo   bool
	startIdx  int    // inclusive index into track.Samples
	endIdx    int    // exclusive index into track.Samples
	descIndex uint32 // uniform sample_description_index for all samples in this chunk
	relOffset uint64 // byte offset relative to mdat payload start
	byteSize  uint64 // sum of sample sizes in this chunk
}

type trackChunkTable struct {
	relOffsets []uint64
	sampleCnts []uint32
	descIdxs   []uint32
	maxRelOff  uint64
}

type interleavePlan struct {
	chunks         []plannedChunk
	videoTable     trackChunkTable
	audioTable     trackChunkTable
	totalMdatBytes uint64
}

// MuxInterleavedMP4 muxes separate video and audio MP4/fMP4 sources into a
// single progressive faststart MP4 (ftyp -> moov -> [free] -> mdat) written
// sequentially to dst.
//
// Both videoSrc and audioSrc may be either standard progressive MP4 or
// fragmented MP4 (fMP4) streams in any combination. When [InterleavedMuxOptions.VideoDecrypt]
// or [InterleavedMuxOptions.AudioDecrypt] is configured with a non-nil KeyOf,
// encrypted CBCS/CBC1/CBC2/CENC fragmented MP4 inputs are decrypted inline
// per interleaved chunk in Pass 2 without writing intermediate plaintext files;
// unencrypted inputs always stay on the zero-copy Seek+CopyN fast path. If a
// source contains multiple tracks, the first track matching "vide" (for
// videoSrc) or "soun" (for audioSrc) is selected. Track-level udta boxes (such
// as loudness metadata) are preserved, while source movie-level iTunes
// metadata is not inherited; callers should write album/track metadata via
// [WriteTags].
//
// Pass 1 reads only container headers and sample indexes (skipping mdat
// payloads via Seek); Pass 2 writes the finalized faststart moov upfront and
// streams interleaved [V][A][V][A]... chunks directly from the source readers
// into mdat with low, bounded memory usage.
func MuxInterleavedMP4(ctx context.Context, videoSrc, audioSrc io.ReadSeeker, dst io.Writer, opts InterleavedMuxOptions) (*InterleavedMuxResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if videoSrc == nil {
		return nil, errors.New("mp4: nil video source")
	}
	if audioSrc == nil {
		return nil, errors.New("mp4: nil audio source")
	}
	if dst == nil {
		return nil, errors.New("mp4: nil destination writer")
	}
	if opts.MajorBrand != "" && !isPrintableFourCC(opts.MajorBrand) {
		return nil, fmt.Errorf("mp4: invalid MajorBrand %q (must be 4 printable ASCII bytes)", opts.MajorBrand)
	}
	for _, b := range opts.CompatibleBrands {
		if !isPrintableFourCC(b) {
			return nil, fmt.Errorf("mp4: invalid CompatibleBrand %q (must be 4 printable ASCII bytes)", b)
		}
	}
	if opts.HeadPadding > 0 && (opts.HeadPadding < minMP4FreeBoxBytes || opts.HeadPadding > maxHeadReserveBytes) {
		return nil, fmt.Errorf("mp4: HeadPadding %d must be 0 or in [%d, %d]", opts.HeadPadding, minMP4FreeBoxBytes, maxHeadReserveBytes)
	}
	if err := validateSubtitleTrackInputs(opts.Subtitles); err != nil {
		return nil, err
	}

	window := opts.InterleaveWindow
	if window <= 0 {
		window = DefaultInterleaveWindow
	}

	// Pass 1: parse headers and index sample offsets without buffering media payloads.
	videoTrack, err := readSourceTrackWithDecrypt(ctx, videoSrc, "vide", opts.VideoDecrypt)
	if err != nil {
		return nil, fmt.Errorf("mp4: read video track: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	audioTrack, err := readSourceTrackWithDecrypt(ctx, audioSrc, "soun", opts.AudioDecrypt)
	if err != nil {
		return nil, fmt.Errorf("mp4: read audio track: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Plan time-window interleaved chunks.
	plan, err := planInterleavedChunks(ctx, videoTrack, audioTrack, window)
	if err != nil {
		return nil, err
	}

	// Append optional tx3g soft-subtitle tracks to mdat payload.
	builtSubs, finalMdatBytes := buildSubtitleTracks(opts.Subtitles, videoTrack, plan.totalMdatBytes)
	plan.totalMdatBytes = finalMdatBytes

	// Build ftyp box.
	ftypBytes := buildInterleavedFtyp(videoTrack, audioTrack, opts)

	// Solve faststart moov layout to a fixed point (handles stco -> co64 promotion
	// and extended 64-bit mdat header automatically).
	layout, err := solveFaststartLayout(videoTrack, audioTrack, builtSubs, plan, uint64(len(ftypBytes)), opts.HeadPadding, opts.ForceCo64)
	if err != nil {
		return nil, err
	}

	// Pass 2: sequential write of ftyp -> moov -> [free] -> mdat(header + interleaved chunks).
	bw := acquireMuxBufWriter(dst)
	defer releaseMuxBufWriter(bw)

	if _, err := bw.Write(ftypBytes); err != nil {
		return nil, fmt.Errorf("mp4: write ftyp: %w", err)
	}
	if _, err := bw.Write(layout.moovBytes); err != nil {
		return nil, fmt.Errorf("mp4: write moov: %w", err)
	}
	if opts.HeadPadding > 0 {
		var freeHdr [8]byte
		binary.BigEndian.PutUint32(freeHdr[0:4], uint32(opts.HeadPadding))
		copy(freeHdr[4:8], "free")
		if _, err := bw.Write(freeHdr[:]); err != nil {
			return nil, fmt.Errorf("mp4: write head free header: %w", err)
		}
		if err := writeZeroBytes(bw, int64(opts.HeadPadding-8)); err != nil {
			return nil, fmt.Errorf("mp4: write head free body: %w", err)
		}
	}

	// Write mdat header (8-byte normal or 16-byte extended for >4 GiB).
	if layout.extendedMdat {
		var hdr [16]byte
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "mdat")
		binary.BigEndian.PutUint64(hdr[8:16], plan.totalMdatBytes+16)
		if _, err := bw.Write(hdr[:]); err != nil {
			return nil, fmt.Errorf("mp4: write extended mdat header: %w", err)
		}
	} else {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(plan.totalMdatBytes+8))
		copy(hdr[4:8], "mdat")
		if _, err := bw.Write(hdr[:]); err != nil {
			return nil, fmt.Errorf("mp4: write mdat header: %w", err)
		}
	}

	// Stream interleaved chunks directly from source files, coalescing adjacent
	// sample byte ranges into single Seek+CopyN runs (for unencrypted tracks) or
	// bounded pooled in-place decryption batches (for encrypted tracks).
	var (
		copyBuf       []byte
		decBuf        interleavedDecryptBuf
		videoDecState *streamDecryptState
		audioDecState *streamDecryptState
		videoRunCur   int
		audioRunCur   int
	)
	if videoTrack.Enc == nil || audioTrack.Enc == nil {
		copyBuf = make([]byte, interleavedCopyBufSize)
	}
	if videoTrack.Enc != nil {
		videoDecState = &streamDecryptState{
			keyOf:   opts.VideoDecrypt.KeyOf,
			check:   opts.VideoDecrypt.Check,
			workers: opts.DecryptWorkers,
			decs:    make(map[int]SampleDecrypter, 2),
			checked: make(map[int]bool, 2),
		}
	}
	if audioTrack.Enc != nil {
		audioDecState = &streamDecryptState{
			keyOf:   opts.AudioDecrypt.KeyOf,
			check:   opts.AudioDecrypt.Check,
			workers: opts.DecryptWorkers,
			decs:    make(map[int]SampleDecrypter, 2),
			checked: make(map[int]bool, 2),
		}
	}
	defer decBuf.release()

	var written uint64
	for _, ch := range plan.chunks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ch.isVideo {
			if videoTrack.Enc != nil {
				n, err := streamDecryptedChunkSamples(
					ctx, videoSrc, bw, videoTrack, ch.startIdx, ch.endIdx,
					&videoRunCur, videoDecState, &decBuf, &copyBuf,
				)
				if err != nil {
					return nil, fmt.Errorf("mp4: decrypt video chunk: %w", err)
				}
				if n != ch.byteSize {
					return nil, fmt.Errorf("mp4: video chunk byte count mismatch (%d != %d)", n, ch.byteSize)
				}
			} else {
				if err := streamChunkSamples(ctx, videoSrc, bw, videoTrack.Samples[ch.startIdx:ch.endIdx], copyBuf); err != nil {
					return nil, fmt.Errorf("mp4: stream chunk payload: %w", err)
				}
			}
		} else {
			if audioTrack.Enc != nil {
				n, err := streamDecryptedChunkSamples(
					ctx, audioSrc, bw, audioTrack, ch.startIdx, ch.endIdx,
					&audioRunCur, audioDecState, &decBuf, &copyBuf,
				)
				if err != nil {
					return nil, fmt.Errorf("mp4: decrypt audio chunk: %w", err)
				}
				if n != ch.byteSize {
					return nil, fmt.Errorf("mp4: audio chunk byte count mismatch (%d != %d)", n, ch.byteSize)
				}
			} else {
				if err := streamChunkSamples(ctx, audioSrc, bw, audioTrack.Samples[ch.startIdx:ch.endIdx], copyBuf); err != nil {
					return nil, fmt.Errorf("mp4: stream chunk payload: %w", err)
				}
			}
		}
		written += ch.byteSize
		if opts.OnProgress != nil {
			opts.OnProgress(written, plan.totalMdatBytes)
		}
	}
	for _, sub := range builtSubs {
		if len(sub.payload) == 0 {
			continue
		}
		if _, err := bw.Write(sub.payload); err != nil {
			return nil, fmt.Errorf("mp4: write subtitle payload: %w", err)
		}
		written += uint64(len(sub.payload))
	}
	if written != plan.totalMdatBytes {
		return nil, fmt.Errorf("mp4: mdat payload byte count mismatch (%d != %d)", written, plan.totalMdatBytes)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		return nil, fmt.Errorf("mp4: flush output: %w", err)
	}

	mdatHdrSize := uint64(8)
	if layout.extendedMdat {
		mdatHdrSize = 16
	}
	totalBytes := uint64(len(ftypBytes)) + uint64(len(layout.moovBytes)) + opts.HeadPadding + mdatHdrSize + plan.totalMdatBytes

	var subSummaries []InterleavedTrackSummary
	for _, sub := range builtSubs {
		subSummaries = append(subSummaries, SubtitleInputSummary(sub))
	}

	return &InterleavedMuxResult{
		Video: InterleavedTrackSummary{
			TrackID:     1,
			Codec:       videoTrack.Codec,
			Timescale:   videoTrack.Mdhd.Timescale,
			Duration:    videoTrack.TotalDuration,
			SampleCount: len(videoTrack.Samples),
			ChunkCount:  len(plan.videoTable.relOffsets),
			UsesCo64:    layout.videoCo64,
			HasCtts:     videoTrack.HasCtts,
			HasStss:     !videoTrack.AllSync,
			HasElst:     layout.videoHasElst,
		},
		Audio: InterleavedTrackSummary{
			TrackID:     2,
			Codec:       audioTrack.Codec,
			Timescale:   audioTrack.Mdhd.Timescale,
			Duration:    audioTrack.TotalDuration,
			SampleCount: len(audioTrack.Samples),
			ChunkCount:  len(plan.audioTable.relOffsets),
			UsesCo64:    layout.audioCo64,
			HasCtts:     audioTrack.HasCtts,
			HasStss:     !audioTrack.AllSync,
			HasElst:     layout.audioHasElst,
		},
		Subtitles:    subSummaries,
		MoovBytes:    uint64(len(layout.moovBytes)),
		MdatBytes:    plan.totalMdatBytes,
		TotalBytes:   totalBytes,
		ExtendedMdat: layout.extendedMdat,
	}, nil
}

// MuxInterleavedMP4File opens videoPath and audioPath, muxes them into a
// temporary file in outPath's directory via [MuxInterleavedMP4], fsyncs it,
// and atomically renames it to outPath while holding the per-path lock shared
// with [WriteTags] and [MigrateFileToFaststart].
func MuxInterleavedMP4File(ctx context.Context, videoPath, audioPath, outPath string, opts InterleavedMuxOptions) (*InterleavedMuxResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unlock, err := lockPathContext(ctx, outPath)
	if err != nil {
		return nil, err
	}
	defer unlock()

	vf, err := os.Open(videoPath)
	if err != nil {
		return nil, fmt.Errorf("mp4: open video %q: %w", videoPath, err)
	}
	defer func() { _ = vf.Close() }()

	af, err := os.Open(audioPath)
	if err != nil {
		return nil, fmt.Errorf("mp4: open audio %q: %w", audioPath, err)
	}
	defer func() { _ = af.Close() }()

	dir := filepath.Dir(outPath)
	tmp, err := os.CreateTemp(dir, stagingTempPattern(outPath))
	if err != nil {
		return nil, fmt.Errorf("mp4: create temp output: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	res, err := MuxInterleavedMP4(ctx, vf, af, tmp, opts)
	if err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("mp4: sync output: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("mp4: close temp output: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return nil, fmt.Errorf("mp4: rename output: %w", err)
	}
	cleanup = false
	return res, nil
}

func streamChunkSamples(ctx context.Context, src io.ReadSeeker, dst io.Writer, samples []mediaSample, buf []byte) error {
	for i := 0; i < len(samples); {
		if samples[i].Size == 0 {
			i++
			continue
		}
		runStart := samples[i].Offset
		runEnd := runStart + int64(samples[i].Size)
		j := i + 1
		for j < len(samples) {
			if samples[j].Size == 0 {
				j++
				continue
			}
			if samples[j].Offset != runEnd {
				break
			}
			runEnd += int64(samples[j].Size)
			j++
		}
		if _, err := src.Seek(runStart, io.SeekStart); err != nil {
			return err
		}
		want := runEnd - runStart
		n, err := copyWithContext(ctx, dst, io.LimitReader(src, want), buf)
		if err != nil {
			return err
		}
		if n != want {
			return io.ErrUnexpectedEOF
		}
		i = j
	}
	return nil
}

func planInterleavedChunks(ctx context.Context, video, audio *parsedTrack, window time.Duration) (interleavePlan, error) {
	winNS := uint64(window.Nanoseconds())
	if winNS == 0 {
		winNS = 1
	}
	vTS := uint64(video.Mdhd.Timescale)
	aTS := uint64(audio.Mdhd.Timescale)

	var (
		plan   interleavePlan
		vi, ai int
		vDTS   uint64
		aDTS   uint64
		slot   uint64 = 1
		relOff uint64
	)

	appendTrackChunks := func(isVideo bool, samples []mediaSample, startIdx, endIdx int) {
		for cur := startIdx; cur < endIdx; {
			desc := samples[cur].DescIndex
			var chunkBytes uint64
			end := cur
			for end < endIdx && samples[end].DescIndex == desc {
				chunkBytes += uint64(samples[end].Size)
				end++
			}
			ch := plannedChunk{
				isVideo:   isVideo,
				startIdx:  cur,
				endIdx:    end,
				descIndex: desc,
				relOffset: relOff,
				byteSize:  chunkBytes,
			}
			plan.chunks = append(plan.chunks, ch)
			if isVideo {
				plan.videoTable.relOffsets = append(plan.videoTable.relOffsets, relOff)
				plan.videoTable.sampleCnts = append(plan.videoTable.sampleCnts, uint32(end-cur))
				plan.videoTable.descIdxs = append(plan.videoTable.descIdxs, desc)
				plan.videoTable.maxRelOff = relOff
			} else {
				plan.audioTable.relOffsets = append(plan.audioTable.relOffsets, relOff)
				plan.audioTable.sampleCnts = append(plan.audioTable.sampleCnts, uint32(end-cur))
				plan.audioTable.descIdxs = append(plan.audioTable.descIdxs, desc)
				plan.audioTable.maxRelOff = relOff
			}
			relOff += chunkBytes
			cur = end
		}
	}

	// slotCutoff computes ceil(slot * winNS * ts / 1e9) without cumulative rounding drift.
	slotCutoff := func(s, ts uint64) uint64 {
		hi, lo := bits.Mul64(s, winNS)
		if hi != 0 {
			return math.MaxUint64
		}
		c, err := checkedMulDivCeil(lo, ts, 1_000_000_000)
		if err != nil {
			return math.MaxUint64
		}
		if c == 0 {
			c = 1
		}
		return c
	}

	// nextSlotFor computes the smallest slot whose cutoff > dts so huge sample
	// durations or tiny windows never spin through empty slots.
	nextSlotFor := func(dts, ts uint64) uint64 {
		hi, lo := bits.Mul64(dts, 1_000_000_000)
		if hi >= ts {
			return math.MaxUint64
		}
		ns, _ := bits.Div64(hi, lo, ts)
		s := ns/winNS + 1
		if s < 1 {
			s = 1
		}
		return s
	}

	// videoIsEarlier compares vDTS/vTS <= aDTS/aTS exactly in 128-bit arithmetic.
	videoIsEarlier := func() bool {
		vHi, vLo := bits.Mul64(vDTS, aTS)
		aHi, aLo := bits.Mul64(aDTS, vTS)
		if vHi != aHi {
			return vHi < aHi
		}
		return vLo <= aLo
	}

	for vi < len(video.Samples) || ai < len(audio.Samples) {
		if err := ctx.Err(); err != nil {
			return interleavePlan{}, err
		}

		// Jump slot directly to the earliest track's next sample if both tracks
		// are already past the current slot cutoff.
		minNext := uint64(math.MaxUint64)
		if vi < len(video.Samples) {
			if s := nextSlotFor(vDTS, vTS); s < minNext {
				minNext = s
			}
		}
		if ai < len(audio.Samples) {
			if s := nextSlotFor(aDTS, aTS); s < minNext {
				minNext = s
			}
		}
		if minNext > slot && minNext < math.MaxUint64 {
			slot = minNext
		}

		vCutoff := slotCutoff(slot, vTS)
		aCutoff := slotCutoff(slot, aTS)

		progressed := false
		if vi < len(video.Samples) {
			vStart := vi
			for vi < len(video.Samples) && vDTS < vCutoff {
				vDTS += uint64(video.Samples[vi].Duration)
				vi++
			}
			if vi > vStart {
				appendTrackChunks(true, video.Samples, vStart, vi)
				progressed = true
			}
		}

		if ai < len(audio.Samples) {
			aStart := ai
			for ai < len(audio.Samples) && aDTS < aCutoff {
				aDTS += uint64(audio.Samples[ai].Duration)
				ai++
			}
			if ai > aStart {
				appendTrackChunks(false, audio.Samples, aStart, ai)
				progressed = true
			}
		}

		// Safety guard for sub-tick rounding edge: advance ONLY the chronologically
		// earlier track so tiny windows never degenerate into 1:1 sample-index pairing.
		if !progressed {
			if vi < len(video.Samples) && (ai >= len(audio.Samples) || videoIsEarlier()) {
				vDTS += uint64(video.Samples[vi].Duration)
				appendTrackChunks(true, video.Samples, vi, vi+1)
				vi++
			} else if ai < len(audio.Samples) {
				aDTS += uint64(audio.Samples[ai].Duration)
				appendTrackChunks(false, audio.Samples, ai, ai+1)
				ai++
			}
		}

		if slot < math.MaxUint64 {
			slot++
		}
	}

	plan.totalMdatBytes = relOff
	return plan, nil
}

type solvedFaststartLayout struct {
	moovBytes    []byte
	mdatDataPos  uint64
	extendedMdat bool
	videoCo64    bool
	audioCo64    bool
	videoHasElst bool
	audioHasElst bool
}

func solveFaststartLayout(
	video, audio *parsedTrack,
	subs []builtSubtitleTrack,
	plan interleavePlan,
	ftypSize uint64,
	headPadding uint64,
	forceCo64 bool,
) (solvedFaststartLayout, error) {
	extendedMdat := plan.totalMdatBytes+8 > math.MaxUint32
	mdatHdrSize := uint64(8)
	if extendedMdat {
		mdatHdrSize = 16
	}

	// Pick movie timescale: prefer audio timescale when >= 1000 so audio
	// priming edits stay sample-accurate while video frame rates remain
	// sub-millisecond precise.
	movieTimescale := audio.Mdhd.Timescale
	if movieTimescale < 1000 {
		movieTimescale = 1000
	}

	// Align relative fMP4 tfdt start offsets whenever both tracks carry tfdt,
	// preserving any existing per-track edit list (such as AAC priming or
	// B-frame composition delay) and prepending the relative empty edit if needed.
	allowTFDTAlign := video.HasTFDT && audio.HasTFDT

	videoElst, videoTkhdDur, err := resolveTrackElst(video, audio, movieTimescale, allowTFDTAlign)
	if err != nil {
		return solvedFaststartLayout{}, fmt.Errorf("mp4: resolve video edit list: %w", err)
	}
	audioElst, audioTkhdDur, err := resolveTrackElst(audio, video, movieTimescale, allowTFDTAlign)
	if err != nil {
		return solvedFaststartLayout{}, fmt.Errorf("mp4: resolve audio edit list: %w", err)
	}
	movieDuration := max(videoTkhdDur, audioTkhdDur)

	// Pre-encode invariant per-track boxes once (everything except stco/co64).
	videoStatic, err := buildStaticTrackTables(video, plan.videoTable)
	if err != nil {
		return solvedFaststartLayout{}, fmt.Errorf("mp4: build video sample tables: %w", err)
	}
	audioStatic, err := buildStaticTrackTables(audio, plan.audioTable)
	if err != nil {
		return solvedFaststartLayout{}, fmt.Errorf("mp4: build audio sample tables: %w", err)
	}

	// Start with optimistic 32-bit stco unless forced; iterate to fixed point.
	videoCo64 := forceCo64
	audioCo64 := forceCo64
	subCo64 := forceCo64

	var assumedMoovLen uint64
	for iter := 0; iter < 6; iter++ {
		mdatDataPos := ftypSize + assumedMoovLen + headPadding + mdatHdrSize
		needVideoCo64 := forceCo64 || (len(plan.videoTable.relOffsets) > 0 && mdatDataPos+plan.videoTable.maxRelOff > math.MaxUint32)
		needAudioCo64 := forceCo64 || (len(plan.audioTable.relOffsets) > 0 && mdatDataPos+plan.audioTable.maxRelOff > math.MaxUint32)
		needSubCo64 := forceCo64
		for _, sub := range subs {
			if mdatDataPos+sub.relOffset > math.MaxUint32 {
				needSubCo64 = true
				break
			}
		}
		if needVideoCo64 {
			videoCo64 = true
		}
		if needAudioCo64 {
			audioCo64 = true
		}
		if needSubCo64 {
			subCo64 = true
		}

		moovBytes, err := assembleInterleavedMoov(
			video, audio, subs,
			movieTimescale, movieDuration,
			videoElst, videoTkhdDur, videoStatic, plan.videoTable.relOffsets, videoCo64,
			audioElst, audioTkhdDur, audioStatic, plan.audioTable.relOffsets, audioCo64,
			subCo64,
			mdatDataPos,
		)
		if err != nil {
			return solvedFaststartLayout{}, err
		}
		if uint64(len(moovBytes)) == assumedMoovLen && videoCo64 == needVideoCo64 && audioCo64 == needAudioCo64 && subCo64 == needSubCo64 {
			return solvedFaststartLayout{
				moovBytes:    moovBytes,
				mdatDataPos:  mdatDataPos,
				extendedMdat: extendedMdat,
				videoCo64:    videoCo64,
				audioCo64:    audioCo64,
				videoHasElst: len(videoElst) > 0,
				audioHasElst: len(audioElst) > 0,
			}, nil
		}
		assumedMoovLen = uint64(len(moovBytes))
	}
	return solvedFaststartLayout{}, errors.New("mp4: faststart moov layout failed to converge")
}

func resolveTrackElst(track, peer *parsedTrack, movieTimescale uint32, allowTFDTAlign bool) ([]parsedElstEntry, uint64, error) {
	presEnd := track.PresentationEnd
	if presEnd == 0 {
		presEnd = track.TotalDuration
	}

	// Compute relative starting delay between track.FirstTFDT and peer.FirstTFDT
	// in movieTimescale units when both tracks carry fMP4 tfdt timestamps.
	var relDelay uint64
	if allowTFDTAlign && (track.FirstTFDT > 0 || peer.FirstTFDT > 0) {
		trackStart, err := checkedMulDivRound(track.FirstTFDT, uint64(movieTimescale), uint64(track.Mdhd.Timescale))
		if err != nil {
			return nil, 0, err
		}
		peerStart, err := checkedMulDivRound(peer.FirstTFDT, uint64(movieTimescale), uint64(peer.Mdhd.Timescale))
		if err != nil {
			return nil, 0, err
		}
		if trackStart > peerStart {
			relDelay = trackStart - peerStart
		}
	}

	if track.HasElst && len(track.Elst) > 0 {
		srcMovieTS := track.MovieTimescale
		if srcMovieTS == 0 {
			srcMovieTS = track.Mdhd.Timescale
		}
		out := make([]parsedElstEntry, 0, len(track.Elst)+1)
		var (
			totalEditDur uint64
			srcCumDur    uint64
			dstCumDur    uint64
		)
		if relDelay > 0 {
			out = append(out, parsedElstEntry{
				SegmentDuration:  relDelay,
				MediaTime:        -1,
				MediaRateInteger: 1,
			})
			totalEditDur = relDelay
		}
		for _, e := range track.Elst {
			if e.MediaTime < -1 {
				return nil, 0, fmt.Errorf("unsupported negative edit list media_time %d", e.MediaTime)
			}
			if e.MediaTime == -1 {
				if e.SegmentDuration == 0 {
					return nil, 0, errors.New("unsupported zero-duration empty edit list entry")
				}
			} else {
				if e.MediaRateInteger != 1 || e.MediaRateFraction != 0 {
					return nil, 0, fmt.Errorf("unsupported edit list media_rate %d.%d", e.MediaRateInteger, e.MediaRateFraction)
				}
				mt := uint64(e.MediaTime)
				if mt >= presEnd {
					return nil, 0, fmt.Errorf("edit list media_time %d >= presentation duration %d", mt, presEnd)
				}
				if e.SegmentDuration == 0 {
					// Indefinite edit: span from media_time through the end of the
					// composition timeline (presEnd accounts for positive B-frame CTS
					// while staying equal to TotalDuration for non-CTS audio priming).
					rem := presEnd - mt
					segDur, err := checkedMulDivRound(rem, uint64(movieTimescale), uint64(track.Mdhd.Timescale))
					if err != nil {
						return nil, 0, err
					}
					if segDur == 0 {
						return nil, 0, errors.New("edit list presentation duration rounds to zero")
					}
					e.SegmentDuration = segDur
					out = append(out, e)
					if totalEditDur > math.MaxUint64-e.SegmentDuration {
						return nil, 0, errors.New("edit list total duration overflow")
					}
					totalEditDur += e.SegmentDuration
					continue
				}
				// Validate that a finite media edit does not significantly exceed
				// the available presentation span. Allow at least one source movie
				// tick (since muxers such as FFmpeg round segment_duration up to
				// whole source movie ticks) plus 10ms / 2 ticks slack.
				reqMedia, err := checkedMulDivRound(e.SegmentDuration, uint64(track.Mdhd.Timescale), uint64(srcMovieTS))
				if err != nil {
					return nil, 0, err
				}
				srcTickMedia, err := checkedMulDivCeil(1, uint64(track.Mdhd.Timescale), uint64(srcMovieTS))
				if err != nil {
					return nil, 0, err
				}
				availMedia := presEnd - mt
				slack := max(uint64(track.Mdhd.Timescale)/100+2, srcTickMedia+2)
				if reqMedia > availMedia+slack {
					return nil, 0, fmt.Errorf("edit list segment duration (%d ticks) exceeds available media (%d ticks)", reqMedia, availMedia)
				}
			}

			if srcMovieTS != movieTimescale {
				if srcCumDur > math.MaxUint64-e.SegmentDuration {
					return nil, 0, errors.New("edit list source duration overflow")
				}
				srcCumDur += e.SegmentDuration
				newCum, err := checkedMulDivRound(srcCumDur, uint64(movieTimescale), uint64(srcMovieTS))
				if err != nil {
					return nil, 0, err
				}
				if newCum > dstCumDur {
					e.SegmentDuration = newCum - dstCumDur
				} else {
					e.SegmentDuration = 0
				}
				dstCumDur = newCum
			}
			// Drop sub-tick empty edits that rounded down to zero after timescale
			// conversion so we never emit an illegal {SegmentDuration:0, MediaTime:-1}.
			if e.MediaTime == -1 && e.SegmentDuration == 0 {
				continue
			}
			// Reject finite media edits that round down to zero so they are never
			// re-interpreted as indefinite edits (segment_duration == 0) on re-read.
			if e.MediaTime >= 0 && e.SegmentDuration == 0 {
				return nil, 0, errors.New("edit list finite segment duration rounds to zero")
			}
			// Merge consecutive leading empty edits (e.g. relDelay + existing empty edit).
			if e.MediaTime == -1 && len(out) > 0 && out[len(out)-1].MediaTime == -1 {
				if out[len(out)-1].SegmentDuration > math.MaxUint64-e.SegmentDuration ||
					totalEditDur > math.MaxUint64-e.SegmentDuration {
					return nil, 0, errors.New("edit list total duration overflow")
				}
				out[len(out)-1].SegmentDuration += e.SegmentDuration
				totalEditDur += e.SegmentDuration
				continue
			}
			out = append(out, e)
			if totalEditDur > math.MaxUint64-e.SegmentDuration {
				return nil, 0, errors.New("edit list total duration overflow")
			}
			totalEditDur += e.SegmentDuration
		}
		if len(out) == 0 {
			dur, err := checkedMulDivRound(track.TotalDuration, uint64(movieTimescale), uint64(track.Mdhd.Timescale))
			if err != nil {
				return nil, 0, err
			}
			return nil, dur, nil
		}
		return out, totalEditDur, nil
	}

	if relDelay > 0 {
		// Preserve exact composition start time and all trailing frames when a
		// B-frame track has positive MinPTS (e.g. empty_moov without elst):
		// place relDelay + MinPTS in the leading empty edit and start the media
		// edit at media_time = MinPTS spanning presEnd - MinPTS.
		var (
			emptyDur  = relDelay
			mediaTime int64
			mediaSpan = presEnd
		)
		if track.MinPTS > 0 && uint64(track.MinPTS) < presEnd {
			minPTSMovie, err := checkedMulDivRound(uint64(track.MinPTS), uint64(movieTimescale), uint64(track.Mdhd.Timescale))
			if err != nil {
				return nil, 0, err
			}
			if emptyDur > math.MaxUint64-minPTSMovie {
				return nil, 0, errors.New("tfdt alignment empty edit overflow")
			}
			emptyDur += minPTSMovie
			mediaTime = track.MinPTS
			mediaSpan = presEnd - uint64(track.MinPTS)
		}
		mediaDur, err := checkedMulDivRound(mediaSpan, uint64(movieTimescale), uint64(track.Mdhd.Timescale))
		if err != nil {
			return nil, 0, err
		}
		if mediaDur == 0 {
			return nil, 0, errors.New("tfdt alignment media duration rounds to zero")
		}
		if emptyDur > math.MaxUint64-mediaDur {
			return nil, 0, errors.New("tfdt alignment duration overflow")
		}
		entries := []parsedElstEntry{
			{SegmentDuration: emptyDur, MediaTime: -1, MediaRateInteger: 1},
			{SegmentDuration: mediaDur, MediaTime: mediaTime, MediaRateInteger: 1},
		}
		return entries, emptyDur + mediaDur, nil
	}

	dur, err := checkedMulDivRound(track.TotalDuration, uint64(movieTimescale), uint64(track.Mdhd.Timescale))
	if err != nil {
		return nil, 0, err
	}
	return nil, dur, nil
}

type staticTrackTables struct {
	stts []byte
	ctts []byte
	stss []byte
	stsc []byte
	stsz []byte
	sgs  [][]byte
}

func buildStaticTrackTables(track *parsedTrack, chunks trackChunkTable) (staticTrackTables, error) {
	var out staticTrackTables
	out.stts = encodeSttsBox(track.Samples)
	if track.HasCtts {
		ctts, err := encodeCttsBox(track.Samples)
		if err != nil {
			return staticTrackTables{}, err
		}
		out.ctts = ctts
	}
	if !track.AllSync {
		out.stss = encodeStssBox(track.Samples)
	}
	out.stsc = encodeStscBox(chunks.sampleCnts, chunks.descIdxs)
	out.stsz = encodeStszBox(track.Samples)
	for _, gt := range track.SampleGroups.sgpdOrder {
		if dt := track.SampleGroups.sgpdByType[gt]; dt != nil {
			if sgpd := dt.buildSgpd(); sgpd != nil {
				var buf bytes.Buffer
				if err := sgpd.Encode(&buf); err != nil {
					return staticTrackTables{}, fmt.Errorf("encode sgpd %q: %w", gt, err)
				}
				out.sgs = append(out.sgs, buf.Bytes())
			}
		}
	}
	for _, key := range track.SampleGroups.sbgpOrder {
		if mt := track.SampleGroups.sbgpByKey[key]; mt != nil {
			if sbgp := mt.buildSbgp(); sbgp != nil {
				var buf bytes.Buffer
				if err := sbgp.Encode(&buf); err != nil {
					return staticTrackTables{}, fmt.Errorf("encode sbgp %q: %w", key.groupingType, err)
				}
				out.sgs = append(out.sgs, buf.Bytes())
			}
		}
	}
	return out, nil
}

func assembleInterleavedMoov(
	video, audio *parsedTrack,
	subs []builtSubtitleTrack,
	movieTimescale uint32,
	movieDuration uint64,
	videoElst []parsedElstEntry, videoTkhdDur uint64, videoStatic staticTrackTables, videoRelOffs []uint64, videoCo64 bool,
	audioElst []parsedElstEntry, audioTkhdDur uint64, audioStatic staticTrackTables, audioRelOffs []uint64, audioCo64 bool,
	subCo64 bool,
	mdatDataPos uint64,
) ([]byte, error) {
	nextTrackID := uint32(3 + len(subs))
	mvhd := encodeMvhdBox(movieTimescale, movieDuration, nextTrackID)

	videoTrak, err := encodeTrakBox(video, 1, videoTkhdDur, videoElst, videoStatic, videoRelOffs, videoCo64, mdatDataPos, true)
	if err != nil {
		return nil, err
	}
	audioTrak, err := encodeTrakBox(audio, 2, audioTkhdDur, audioElst, audioStatic, audioRelOffs, audioCo64, mdatDataPos, false)
	if err != nil {
		return nil, err
	}
	subTraks := make([][]byte, 0, len(subs))
	var subTotal int64
	for _, sub := range subs {
		st, err := encodeSubtitleTrakBox(sub, movieTimescale, mdatDataPos, subCo64)
		if err != nil {
			return nil, err
		}
		subTraks = append(subTraks, st)
		subTotal += int64(len(st))
	}

	// Empty canonical iTunes metadata shell so WriteTags can edit metadata cleanly.
	udta := encodeEmptyMetadataUdtaBox()

	total := int64(8) + int64(len(mvhd)) + int64(len(videoTrak)) + int64(len(audioTrak)) + subTotal + int64(len(udta))
	if total > math.MaxUint32 {
		return nil, errors.New("mp4: assembled moov box exceeds 4 GiB")
	}
	out := make([]byte, 8, int(total))
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "moov")
	out = append(out, mvhd...)
	out = append(out, videoTrak...)
	out = append(out, audioTrak...)
	for _, st := range subTraks {
		out = append(out, st...)
	}
	out = append(out, udta...)
	return out, nil
}

func encodeTrakBox(
	track *parsedTrack,
	trackID uint32,
	tkhdDuration uint64,
	elstEntries []parsedElstEntry,
	static staticTrackTables,
	relOffs []uint64,
	useCo64 bool,
	mdatDataPos uint64,
	isVideo bool,
) ([]byte, error) {
	tkhd := encodeTkhdBox(track.Tkhd, trackID, tkhdDuration, isVideo)

	var edts []byte
	if len(elstEntries) > 0 {
		edts = encodeEdtsBox(elstEntries)
	}

	mdhd := encodeMdhdBox(track.Mdhd, track.TotalDuration)

	var chunkBox []byte
	if useCo64 {
		chunkBox = encodeCo64Box(relOffs, mdatDataPos)
	} else {
		chunkBox = encodeStcoBox(relOffs, mdatDataPos)
	}

	stblChildren := make([][]byte, 0, 8+len(static.sgs))
	stblChildren = append(stblChildren, track.StsdRaw, static.stts)
	if len(static.ctts) > 0 {
		stblChildren = append(stblChildren, static.ctts)
	}
	if len(static.stss) > 0 {
		stblChildren = append(stblChildren, static.stss)
	}
	stblChildren = append(stblChildren, static.stsc, static.stsz, chunkBox)
	stblChildren = append(stblChildren, static.sgs...)
	stbl, err := encodeContainerBox("stbl", stblChildren...)
	if err != nil {
		return nil, err
	}

	mediaHdr := track.MediaHdrRaw
	if len(mediaHdr) == 0 {
		if isVideo {
			mediaHdr = encodeDefaultVmhdBox()
		} else {
			mediaHdr = encodeDefaultSmhdBox()
		}
	}
	dinf := track.DinfRaw
	if len(dinf) == 0 {
		dinf = encodeDefaultDinfBox()
	}
	minf, err := encodeContainerBox("minf", mediaHdr, dinf, stbl)
	if err != nil {
		return nil, err
	}
	mdia, err := encodeContainerBox("mdia", mdhd, track.HdlrRaw, minf)
	if err != nil {
		return nil, err
	}

	trakChildren := make([][]byte, 0, 3+len(track.UdtaRaws))
	trakChildren = append(trakChildren, tkhd)
	if len(edts) > 0 {
		trakChildren = append(trakChildren, edts)
	}
	trakChildren = append(trakChildren, mdia)
	trakChildren = append(trakChildren, track.UdtaRaws...)
	return encodeContainerBox("trak", trakChildren...)
}

func encodeContainerBox(typ string, children ...[]byte) ([]byte, error) {
	total := int64(8)
	for _, c := range children {
		total += int64(len(c))
	}
	if total > math.MaxUint32 {
		return nil, fmt.Errorf("mp4: %s box exceeds 4 GiB", typ)
	}
	out := make([]byte, 8, int(total))
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], typ)
	for _, c := range children {
		out = append(out, c...)
	}
	return out, nil
}

func buildInterleavedFtyp(video, audio *parsedTrack, opts InterleavedMuxOptions) []byte {
	major := opts.MajorBrand
	if major == "" {
		major = "mp42"
	}

	seen := make(map[string]bool, 8)
	var brands []string
	addBrand := func(b string) {
		if len(b) != 4 || seen[b] {
			return
		}
		seen[b] = true
		brands = append(brands, b)
	}

	addBrand(major)
	addBrand("mp42")
	addBrand("isom")
	addBrand("iso2")

	switch video.Codec {
	case "avc1", "avc3":
		addBrand("avc1")
	case "hvc1", "hev1":
		addBrand("iso6")
		addBrand("mp41")
	case "dvh1", "dvhe":
		addBrand("dby1")
		addBrand("iso6")
	}
	if bytes.Contains(video.StsdRaw, []byte("dvcC")) || bytes.Contains(video.StsdRaw, []byte("dvvC")) {
		addBrand("dby1")
	}
	if audio.Codec == "ec-3" || audio.Codec == "ac-3" {
		addBrand("dby1")
	}
	for _, b := range opts.CompatibleBrands {
		addBrand(b)
	}

	size := 16 + len(brands)*4
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "ftyp")
	copy(out[8:12], major)
	for i, b := range brands {
		copy(out[16+i*4:20+i*4], b)
	}
	return out
}

func encodeMvhdBox(timescale uint32, duration uint64, nextTrackID uint32) []byte {
	useV1 := duration > math.MaxUint32
	if !useV1 {
		out := make([]byte, 108)
		binary.BigEndian.PutUint32(out[0:4], 108)
		copy(out[4:8], "mvhd")
		binary.BigEndian.PutUint32(out[20:24], timescale)
		binary.BigEndian.PutUint32(out[24:28], uint32(duration))
		binary.BigEndian.PutUint32(out[28:32], 0x00010000) // rate 1.0
		binary.BigEndian.PutUint16(out[32:34], 0x0100)     // volume 1.0
		copy(out[44:80], identityMatrix36[:])
		binary.BigEndian.PutUint32(out[104:108], nextTrackID)
		return out
	}
	out := make([]byte, 120)
	binary.BigEndian.PutUint32(out[0:4], 120)
	copy(out[4:8], "mvhd")
	out[8] = 1 // version 1
	binary.BigEndian.PutUint32(out[28:32], timescale)
	binary.BigEndian.PutUint64(out[32:40], duration)
	binary.BigEndian.PutUint32(out[40:44], 0x00010000) // rate 1.0
	binary.BigEndian.PutUint16(out[44:46], 0x0100)     // volume 1.0
	copy(out[56:92], identityMatrix36[:])
	binary.BigEndian.PutUint32(out[116:120], nextTrackID)
	return out
}

func encodeTkhdBox(in parsedTkhd, trackID uint32, duration uint64, isVideo bool) []byte {
	useV1 := duration > math.MaxUint32 || in.CreationTime > math.MaxUint32 || in.ModificationTime > math.MaxUint32

	vol := in.Volume
	width := in.Width
	height := in.Height
	if isVideo {
		vol = 0
	} else {
		if vol == 0 {
			vol = 0x0100
		}
		width = 0
		height = 0
	}

	matrix := in.Matrix
	allZero := true
	for _, b := range matrix {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		matrix = identityMatrix36
	}

	var out []byte
	var off int
	if !useV1 {
		out = make([]byte, 92)
		binary.BigEndian.PutUint32(out[0:4], 92)
		copy(out[4:8], "tkhd")
		out[8] = 0
		out[11] = 0x03 // track_enabled | track_in_movie
		binary.BigEndian.PutUint32(out[12:16], uint32(in.CreationTime))
		binary.BigEndian.PutUint32(out[16:20], uint32(in.ModificationTime))
		binary.BigEndian.PutUint32(out[20:24], trackID)
		binary.BigEndian.PutUint32(out[28:32], uint32(duration))
		off = 32
	} else {
		out = make([]byte, 104)
		binary.BigEndian.PutUint32(out[0:4], 104)
		copy(out[4:8], "tkhd")
		out[8] = 1
		out[11] = 0x03 // track_enabled | track_in_movie
		binary.BigEndian.PutUint64(out[12:20], in.CreationTime)
		binary.BigEndian.PutUint64(out[20:28], in.ModificationTime)
		binary.BigEndian.PutUint32(out[28:32], trackID)
		binary.BigEndian.PutUint64(out[36:44], duration)
		off = 44
	}
	binary.BigEndian.PutUint16(out[off+8:off+10], uint16(in.Layer))
	binary.BigEndian.PutUint16(out[off+10:off+12], uint16(in.AlternateGroup))
	binary.BigEndian.PutUint16(out[off+12:off+14], vol)
	copy(out[off+16:off+52], matrix[:])
	binary.BigEndian.PutUint32(out[off+52:off+56], width)
	binary.BigEndian.PutUint32(out[off+56:off+60], height)
	return out
}

func encodeEdtsBox(entries []parsedElstEntry) []byte {
	useV1 := false
	for _, e := range entries {
		if e.SegmentDuration > math.MaxUint32 || e.MediaTime > math.MaxInt32 || e.MediaTime < math.MinInt32 {
			useV1 = true
			break
		}
	}
	entrySize := 12
	if useV1 {
		entrySize = 20
	}
	elstSize := 16 + len(entries)*entrySize
	edtsSize := 8 + elstSize
	out := make([]byte, edtsSize)
	binary.BigEndian.PutUint32(out[0:4], uint32(edtsSize))
	copy(out[4:8], "edts")
	binary.BigEndian.PutUint32(out[8:12], uint32(elstSize))
	copy(out[12:16], "elst")
	if useV1 {
		out[16] = 1
	}
	binary.BigEndian.PutUint32(out[20:24], uint32(len(entries)))
	off := 24
	for _, e := range entries {
		if !useV1 {
			binary.BigEndian.PutUint32(out[off:off+4], uint32(e.SegmentDuration))
			binary.BigEndian.PutUint32(out[off+4:off+8], uint32(int32(e.MediaTime)))
			binary.BigEndian.PutUint16(out[off+8:off+10], uint16(e.MediaRateInteger))
			binary.BigEndian.PutUint16(out[off+10:off+12], uint16(e.MediaRateFraction))
			off += 12
		} else {
			binary.BigEndian.PutUint64(out[off:off+8], e.SegmentDuration)
			binary.BigEndian.PutUint64(out[off+8:off+16], uint64(e.MediaTime))
			binary.BigEndian.PutUint16(out[off+16:off+18], uint16(e.MediaRateInteger))
			binary.BigEndian.PutUint16(out[off+18:off+20], uint16(e.MediaRateFraction))
			off += 20
		}
	}
	return out
}

func encodeMdhdBox(in parsedMdhd, duration uint64) []byte {
	useV1 := duration > math.MaxUint32 || in.CreationTime > math.MaxUint32 || in.ModificationTime > math.MaxUint32
	lang := in.Language
	if lang == 0 {
		lang = 0x55C4 // "und"
	}
	if !useV1 {
		out := make([]byte, 32)
		binary.BigEndian.PutUint32(out[0:4], 32)
		copy(out[4:8], "mdhd")
		binary.BigEndian.PutUint32(out[12:16], uint32(in.CreationTime))
		binary.BigEndian.PutUint32(out[16:20], uint32(in.ModificationTime))
		binary.BigEndian.PutUint32(out[20:24], in.Timescale)
		binary.BigEndian.PutUint32(out[24:28], uint32(duration))
		binary.BigEndian.PutUint16(out[28:30], lang)
		return out
	}
	out := make([]byte, 44)
	binary.BigEndian.PutUint32(out[0:4], 44)
	copy(out[4:8], "mdhd")
	out[8] = 1
	binary.BigEndian.PutUint64(out[12:20], in.CreationTime)
	binary.BigEndian.PutUint64(out[20:28], in.ModificationTime)
	binary.BigEndian.PutUint32(out[28:32], in.Timescale)
	binary.BigEndian.PutUint64(out[32:40], duration)
	binary.BigEndian.PutUint16(out[40:42], lang)
	return out
}

func encodeDefaultVmhdBox() []byte {
	out := make([]byte, 20)
	binary.BigEndian.PutUint32(out[0:4], 20)
	copy(out[4:8], "vmhd")
	out[11] = 1 // flags = 1 per ISO/IEC 14496-12 12.1.2
	return out
}

func encodeDefaultSmhdBox() []byte {
	out := make([]byte, 16)
	binary.BigEndian.PutUint32(out[0:4], 16)
	copy(out[4:8], "smhd")
	return out
}

func encodeDefaultDinfBox() []byte {
	out := make([]byte, 36)
	binary.BigEndian.PutUint32(out[0:4], 36)
	copy(out[4:8], "dinf")
	binary.BigEndian.PutUint32(out[8:12], 28)
	copy(out[12:16], "dref")
	binary.BigEndian.PutUint32(out[20:24], 1) // entry_count = 1
	binary.BigEndian.PutUint32(out[24:28], 12)
	copy(out[28:32], "url ")
	out[35] = 1 // self-contained
	return out
}

func encodeSttsBox(samples []mediaSample) []byte {
	type run struct {
		count uint32
		delta uint32
	}
	var runs []run
	for _, s := range samples {
		if n := len(runs); n > 0 && runs[n-1].delta == s.Duration && runs[n-1].count < math.MaxUint32 {
			runs[n-1].count++
		} else {
			runs = append(runs, run{count: 1, delta: s.Duration})
		}
	}
	size := 16 + len(runs)*8
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "stts")
	binary.BigEndian.PutUint32(out[12:16], uint32(len(runs)))
	for i, r := range runs {
		binary.BigEndian.PutUint32(out[16+i*8:20+i*8], r.count)
		binary.BigEndian.PutUint32(out[20+i*8:24+i*8], r.delta)
	}
	return out
}

func encodeCttsBox(samples []mediaSample) ([]byte, error) {
	type run struct {
		count  uint32
		offset int64
	}
	var (
		runs   []run
		minCTS int64 = math.MaxInt64
		maxCTS int64 = math.MinInt64
	)
	for _, s := range samples {
		if s.CTS < minCTS {
			minCTS = s.CTS
		}
		if s.CTS > maxCTS {
			maxCTS = s.CTS
		}
		if n := len(runs); n > 0 && runs[n-1].offset == s.CTS && runs[n-1].count < math.MaxUint32 {
			runs[n-1].count++
		} else {
			runs = append(runs, run{count: 1, offset: s.CTS})
		}
	}
	useV1 := minCTS < 0
	if useV1 {
		if minCTS < math.MinInt32 || maxCTS > math.MaxInt32 {
			return nil, fmt.Errorf("mp4: ctts offsets [%d..%d] cannot be represented in ctts v1 (int32)", minCTS, maxCTS)
		}
	} else if maxCTS > math.MaxUint32 {
		return nil, fmt.Errorf("mp4: ctts offset %d exceeds ctts v0 (uint32)", maxCTS)
	}

	size := 16 + len(runs)*8
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "ctts")
	if useV1 {
		out[8] = 1
	}
	binary.BigEndian.PutUint32(out[12:16], uint32(len(runs)))
	for i, r := range runs {
		binary.BigEndian.PutUint32(out[16+i*8:20+i*8], r.count)
		if useV1 {
			binary.BigEndian.PutUint32(out[20+i*8:24+i*8], uint32(int32(r.offset)))
		} else {
			binary.BigEndian.PutUint32(out[20+i*8:24+i*8], uint32(r.offset))
		}
	}
	return out, nil
}

func encodeStssBox(samples []mediaSample) []byte {
	var syncs []uint32
	for i, s := range samples {
		if s.IsSync {
			syncs = append(syncs, uint32(i+1))
		}
	}
	size := 16 + len(syncs)*4
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "stss")
	binary.BigEndian.PutUint32(out[12:16], uint32(len(syncs)))
	for i, num := range syncs {
		binary.BigEndian.PutUint32(out[16+i*4:20+i*4], num)
	}
	return out
}

func encodeStscBox(sampleCnts, descIdxs []uint32) []byte {
	var entries []stscEntry
	for i := range sampleCnts {
		cnt := sampleCnts[i]
		desc := descIdxs[i]
		if i == 0 || cnt != entries[len(entries)-1].samplesPerChunk || desc != entries[len(entries)-1].sampleDescIndex {
			entries = append(entries, stscEntry{
				firstChunk:      uint32(i + 1),
				samplesPerChunk: cnt,
				sampleDescIndex: desc,
			})
		}
	}
	size := 16 + len(entries)*12
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "stsc")
	binary.BigEndian.PutUint32(out[12:16], uint32(len(entries)))
	for i, e := range entries {
		base := 16 + i*12
		binary.BigEndian.PutUint32(out[base:base+4], e.firstChunk)
		binary.BigEndian.PutUint32(out[base+4:base+8], e.samplesPerChunk)
		binary.BigEndian.PutUint32(out[base+8:base+12], e.sampleDescIndex)
	}
	return out
}

func encodeStszBox(samples []mediaSample) []byte {
	uniform := len(samples) > 0 && samples[0].Size > 0
	if uniform {
		first := samples[0].Size
		for _, s := range samples[1:] {
			if s.Size != first {
				uniform = false
				break
			}
		}
	}
	if uniform {
		out := make([]byte, 20)
		binary.BigEndian.PutUint32(out[0:4], 20)
		copy(out[4:8], "stsz")
		binary.BigEndian.PutUint32(out[12:16], samples[0].Size)
		binary.BigEndian.PutUint32(out[16:20], uint32(len(samples)))
		return out
	}
	size := 20 + len(samples)*4
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "stsz")
	binary.BigEndian.PutUint32(out[16:20], uint32(len(samples)))
	for i, s := range samples {
		binary.BigEndian.PutUint32(out[20+i*4:24+i*4], s.Size)
	}
	return out
}

func encodeStcoBox(relOffs []uint64, mdatDataPos uint64) []byte {
	size := 16 + len(relOffs)*4
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "stco")
	binary.BigEndian.PutUint32(out[12:16], uint32(len(relOffs)))
	for i, rel := range relOffs {
		binary.BigEndian.PutUint32(out[16+i*4:20+i*4], uint32(mdatDataPos+rel))
	}
	return out
}

func encodeCo64Box(relOffs []uint64, mdatDataPos uint64) []byte {
	size := 16 + len(relOffs)*8
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "co64")
	binary.BigEndian.PutUint32(out[12:16], uint32(len(relOffs)))
	for i, rel := range relOffs {
		binary.BigEndian.PutUint64(out[16+i*8:24+i*8], mdatDataPos+rel)
	}
	return out
}

func encodeEmptyMetadataUdtaBox() []byte {
	ilst := makeRawMP4Box("ilst", nil)
	meta := buildMetaBox(buildItunesHdlrBox(), ilst)
	return makeRawMP4Box("udta", meta)
}
