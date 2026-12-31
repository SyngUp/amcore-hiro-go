package mp4

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const (
	alacMinPacketsPerWorker  = 6
	dolbyMinPacketsPerWorker = 32
	aacMinPacketsPerWorker   = 64
	fastDecryptParallelBytes = 1 << 20
	alacFusedBatchMaxBytes   = 2 << 20
	alacFusedBatchMaxInts    = alacFusedBatchMaxBytes / 4
)

var (
	alacFusedDecoderPool sync.Pool // *ALACDecoder with 2ch x 4096-sample scratch
	alacFusedSlabPool    sync.Pool // *[]int32 with cap <= alacFusedBatchMaxInts
)

func acquirePooledALACDecoder(params ALACParams) (*ALACDecoder, error) {
	if params.MaxSamplesPerFrame <= 4096 && params.Channels <= 2 {
		if err := params.validate(); err != nil {
			return nil, err
		}
		if v := alacFusedDecoderPool.Get(); v != nil {
			d := v.(*ALACDecoder)
			d.params = params
			d.views = d.views[:int(params.Channels)]
			return d, nil
		}
		d, err := NewALACDecoder(ALACParams{
			MaxSamplesPerFrame: 4096,
			SampleSize:         params.SampleSize,
			RiceHistoryMult:    params.RiceHistoryMult,
			RiceInitialHistory: params.RiceInitialHistory,
			RiceLimit:          params.RiceLimit,
			Channels:           2,
			SampleRate:         params.SampleRate,
		})
		if err != nil {
			return nil, err
		}
		d.params = params
		d.views = d.views[:int(params.Channels)]
		return d, nil
	}
	return NewALACDecoder(params)
}

func releasePooledALACDecoder(d *ALACDecoder) {
	if d == nil {
		return
	}
	if len(d.res[0]) == 4096 && len(d.out) == 2 && cap(d.views) == 2 {
		d.views = d.views[:2]
		alacFusedDecoderPool.Put(d)
	}
}

func acquireALACSlab(need int) []int32 {
	if need <= alacFusedBatchMaxInts {
		if v := alacFusedSlabPool.Get(); v != nil {
			s := *v.(*[]int32)
			if cap(s) >= need {
				return s[:need]
			}
			alacFusedSlabPool.Put(v)
		}
	}
	return make([]int32, need)
}

func releaseALACSlab(s []int32) {
	if cap(s) > 0 && cap(s) <= alacFusedBatchMaxInts {
		s = s[:0]
		alacFusedSlabPool.Put(&s)
	}
}

func (m *ProgressiveMuxer) releaseALACResources() {
	for i, d := range m.alacDecoders {
		releasePooledALACDecoder(d)
		m.alacDecoders[i] = nil
	}
	m.alacDecoders = nil
	releaseALACSlab(m.alacSlab)
	m.alacSlab = nil
	m.alacDecodedCounts = nil
	m.alacBatchViews = nil
}

// activeDirectCompute tracks goroutines actively executing fragment CPU
// decrypt+verify work (not I/O-waiting streams) so concurrent streams share
// CPU cores without oversubscription or stalling behind I/O-blocked tracks.
var activeDirectCompute atomic.Int32

// writeDirectChunked writes p through bw in progressiveMuxWriteBufSize chunks
// so large contiguous fragments (e.g. 1.7-3.5 MiB Hi-Res ALAC) stay aligned
// with 256 KiB buffered writes rather than issuing multi-megabyte burst writes.
func writeDirectChunked(bw *bufio.Writer, p []byte) error {
	for len(p) > 0 {
		step := min(len(p), progressiveMuxWriteBufSize)
		if _, err := bw.Write(p[:step]); err != nil {
			return err
		}
		p = p[step:]
	}
	return nil
}

// ProgressiveDecryptOptions configures [DecryptToProgressiveM4A].
type ProgressiveDecryptOptions struct {
	// DurationSeconds, when > 0, patches mdhd/mvhd/tkhd durations in the init
	// segment before muxing.
	DurationSeconds float64
	// PrimingSamples, when > 0, adds an edts/elst box skipping leading priming
	// samples (e.g. [AACPrimingSamples]).
	PrimingSamples uint64
	// MaxMdatBytes caps the maximum single fragment mdat payload size. Values
	// <= 0 default to 512 MiB.
	MaxMdatBytes uint64
	// VerifyInline enables cache-hot pure-Go bitstream verification (ALAC,
	// AC-3/E-AC-3 CRC-16, and AAC raw_data_block syntax) fused with decryption.
	VerifyInline bool
	// ALACRepair selects how upstream-damaged Apple Music ALAC escape frames
	// are repaired inline during progressive muxing.
	ALACRepair ALACRepairMode
	// ForceCo64 forces 64-bit co64 chunk offset tables in the output M4A.
	ForceCo64 bool
	// HeadReserve explicitly sets the leading faststart reservation slot in
	// bytes (overrides HeadReserveHint when > 0).
	HeadReserve uint64
	// HeadReserveHint sizes the leading faststart reservation slot dynamically
	// when HeadReserve == 0.
	HeadReserveHint *HeadReserveHint
	// DisableHeadReserve omits the leading faststart slot and writes moov at EOF.
	DisableHeadReserve bool
	// Workers bounds parallel decrypt+verify workers per fragment. Values <= 0
	// default to GOMAXPROCS(0).
	Workers int
	// OnProgress is invoked with the cumulative input byte offset after each
	// processed input fragment.
	OnProgress func(consumed uint64)
	// AfterInput is called after all input fragments have been consumed and
	// before [ProgressiveMuxer.Finalize] patches the container headers.
	AfterInput func()
	// SampleObserver, when non-nil in [DecryptToProgressiveM4A], receives
	// decrypted, inline-verified, and optionally repaired/concealed sample
	// batches in chronological order while sample bytes remain hot in cache.
	// Sample slices passed to OnSamples remain valid only for the duration of
	// the call.
	SampleObserver SampleStreamHandler
}

// ProgressiveDecryptResult summarizes the progressive M4A written by
// [DecryptToProgressiveM4A].
type ProgressiveDecryptResult struct {
	Codec         string
	Encryption    InitEncryption
	SampleCount   int
	MdatBytes     uint64
	HeadFaststart bool
	InlineVerify  InlineVerifyResult
	// Loudness carries ISO/IEC 14496-12 loudness metadata (moov/trak/udta/ludt)
	// extracted from the init segment when present, or nil when absent.
	Loudness *Loudness
}

type fragmentVerifyResult struct {
	parseErrSample         int
	unterminated           int
	firstUnterminated      int
	repairedPackets        int
	damagedEscapeFrames    int
	invisibleDamagedFrames int
	escapeFrames           int
	oversizeFrames         int
	damagedFrameIndices    []int
	damagedFrames          []ALACDamagedFrame
	damagedLocalIndices    []int
	packetErrSample        int
	packetErr              error
	decryptErr             error
}

// DecryptToProgressiveM4A streams an encrypted (or clear) fragmented MP4 from r
// through [DecryptFragments], fusing in-place sample decryption with adaptive
// multi-core inline bitstream verification while sample bytes stay hot in L1/L2
// cache, and writes a progressive faststart M4A directly to w without
// intermediate fMP4 re-encoding or external tools.
func DecryptToProgressiveM4A(
	ctx context.Context,
	r io.Reader,
	w io.WriteSeeker,
	keyOf KeySource,
	opts ProgressiveDecryptOptions,
) (*ProgressiveDecryptResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if keyOf == nil {
		return nil, errors.New("mp4: nil KeySource")
	}
	if w == nil {
		return nil, errors.New("mp4: nil output writer")
	}

	mux := NewProgressiveMuxer(w, ProgressiveMuxOptions{
		VerifyInline:       opts.VerifyInline,
		ALACRepair:         opts.ALACRepair,
		ForceCo64:          opts.ForceCo64,
		HeadReserve:        opts.HeadReserve,
		HeadReserveHint:    opts.HeadReserveHint,
		DisableHeadReserve: opts.DisableHeadReserve,
		Workers:            opts.Workers,
		SampleObserver:     opts.SampleObserver,
	})
	defer func() { _ = mux.Close() }()

	var encInfo InitEncryption
	streamErr := DecryptFragments(ctx, r, keyOf, FragmentOptions{
		DurationSeconds: opts.DurationSeconds,
		PrimingSamples:  opts.PrimingSamples,
		MaxMdatBytes:    opts.MaxMdatBytes,
		Workers:         opts.Workers,
		OnInit: func(initSeg *mp4ff.InitSegment, enc InitEncryption) (InitDecision, error) {
			encInfo = enc
			mux.initEnc = enc
			if err := mux.Init(initSeg); err != nil {
				return InitDecision{}, err
			}
			return InitDecision{Check: mux.PlausibilityCheck}, nil
		},
		OnFragment: func(fragCtx context.Context, frag *FragmentInput) error {
			return mux.WriteFragment(fragCtx, frag)
		},
		OnProgress: opts.OnProgress,
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if opts.AfterInput != nil {
		opts.AfterInput()
	}
	muxRes, err := mux.finalizeWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return &ProgressiveDecryptResult{
		Codec:         muxRes.Codec,
		Encryption:    encInfo,
		SampleCount:   muxRes.SampleCount,
		MdatBytes:     muxRes.MdatBytes,
		HeadFaststart: muxRes.HeadFaststart,
		InlineVerify:  muxRes.InlineVerify,
		Loudness:      muxRes.Loudness,
	}, nil
}

// SampleStreamInfo describes the validated single-track audio stream parsed
// from a fragmented MP4 init segment for [DecryptAudioSamples].
type SampleStreamInfo struct {
	Codec          string // "alac", "mp4a", "ec-3", "ac-3"
	Encryption     InitEncryption
	Timescale      uint32
	ALAC           *ALACParams // non-nil when Codec == "alac"
	ALACSampleRate uint32      // sample rate from alac magic cookie (0 when omitted)
	Loudness       *Loudness   // non-nil when moov/trak/udta/ludt is present
}

// SampleStreamHandler receives validated, decrypted, inline-verified, and
// optionally ALAC-repaired/concealed sample batches directly from
// [DecryptAudioSamples] without writing an intermediate M4A container.
// Sample slices passed to OnSamples remain valid only for the duration of the
// call.
type SampleStreamHandler interface {
	OnInit(info SampleStreamInfo) error
	OnSamples(ctx context.Context, samples [][]byte, baseSampleIndex int) error
}

// DecodedALACSampleHandler is an optional extension of [SampleStreamHandler]
// for consumers (such as direct ALAC-to-FLAC transcoders or streaming
// ReplayGain analyzers) that decode every ALAC packet delivered by
// [DecryptAudioSamples] or [DecryptToProgressiveM4A] (via
// [ProgressiveDecryptOptions.SampleObserver]).
//
// When a handler implements DecodedALACSampleHandler and the input track is
// ALAC, [ProgressiveMuxer] fuses inline ALAC bitstream verification with PCM
// decoding into a single pass via [ALACDecoder.DecodeAndInspectPacket],
// eliminating the redundant bitstream inspection scan while preserving all
// [ALACRepairMode] semantics (including terminator patching and cross-fragment
// escape-frame concealment) and adaptive multi-core parallelism.
//
// For ALAC tracks, [ProgressiveMuxer] invokes OnDecodedALAC in chronological
// sample order instead of [SampleStreamHandler.OnSamples]. For non-ALAC tracks
// (AAC, AC-3, E-AC-3), [SampleStreamHandler.OnSamples] is called as usual.
//
// The channels slices passed to OnDecodedALAC alias internal decoder buffers
// and are valid only for the duration of the call.
type DecodedALACSampleHandler interface {
	SampleStreamHandler
	OnDecodedALAC(ctx context.Context, channels [][]int32, sampleCount int, sampleIndex int) error
}

// DecryptAudioSamples streams an encrypted (or clear) fragmented MP4 from r
// through [DecryptFragments], fusing in-place sample decryption with adaptive
// multi-core inline bitstream verification and ALAC escape repair/concealment
// (including cross-fragment lookahead), and delivers ready sample batches
// directly to handler without writing an intermediate M4A container.
func DecryptAudioSamples(
	ctx context.Context,
	r io.Reader,
	keyOf KeySource,
	opts ProgressiveDecryptOptions,
	handler SampleStreamHandler,
) (*ProgressiveDecryptResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if keyOf == nil {
		return nil, errors.New("mp4: nil KeySource")
	}
	if handler == nil {
		return nil, errors.New("mp4: nil SampleStreamHandler")
	}

	mux := &ProgressiveMuxer{
		sampleHandler: handler,
		opts: ProgressiveMuxOptions{
			VerifyInline: opts.VerifyInline,
			ALACRepair:   opts.ALACRepair,
			Workers:      opts.Workers,
		},
	}
	defer func() { _ = mux.Close() }()

	var encInfo InitEncryption
	streamErr := DecryptFragments(ctx, r, keyOf, FragmentOptions{
		DurationSeconds: opts.DurationSeconds,
		PrimingSamples:  opts.PrimingSamples,
		MaxMdatBytes:    opts.MaxMdatBytes,
		Workers:         opts.Workers,
		OnInit: func(initSeg *mp4ff.InitSegment, enc InitEncryption) (InitDecision, error) {
			encInfo = enc
			mux.initEnc = enc
			if err := mux.Init(initSeg); err != nil {
				return InitDecision{}, err
			}
			return InitDecision{Check: mux.PlausibilityCheck}, nil
		},
		OnFragment: func(fragCtx context.Context, frag *FragmentInput) error {
			return mux.WriteFragment(fragCtx, frag)
		},
		OnProgress: opts.OnProgress,
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if opts.AfterInput != nil {
		opts.AfterInput()
	}
	muxRes, err := mux.finalizeWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return &ProgressiveDecryptResult{
		Codec:        muxRes.Codec,
		Encryption:   encInfo,
		SampleCount:  muxRes.SampleCount,
		InlineVerify: muxRes.InlineVerify,
		Loudness:     muxRes.Loudness,
	}, nil
}

// WriteFragment decrypts (when frag.DecryptFrom < len(frag.Samples)), verifies,
// optionally repairs/conceals ALAC escape frames, merges fragment-local sample
// groups, and streams the resulting payload into the output M4A in 256 KiB
// chunks.
func (m *ProgressiveMuxer) WriteFragment(ctx context.Context, frag *FragmentInput) error {
	if !m.started || (m.sampleHandler == nil && m.outBuf == nil) {
		return errors.New("progressive mux: Init not called")
	}
	if frag == nil {
		return nil
	}
	samples := frag.Samples
	metas := frag.Metas
	n := len(samples)
	priorSamples := uint64(m.sampleCount)
	if m.pendingEscape != nil {
		priorSamples++
	}
	if m.sampleHandler == nil {
		if err := m.collectFragmentSampleGroups(frag.Traf, priorSamples, uint64(n)); err != nil {
			return err
		}
	}
	if n == 0 {
		return nil
	}
	if len(metas) != n {
		return fmt.Errorf("progressive mux: %d samples but %d sample metas", n, len(metas))
	}

	if m.decodedALACHandler != nil {
		return m.writeALACFragmentFused(ctx, frag, priorSamples)
	}

	m.damagedLocalIndices = m.damagedLocalIndices[:0]
	// Decrypt (for indices >= frag.DecryptFrom) and/or run inline bitstream
	// verification while sample bytes remain hot in CPU cache.
	if frag.DecryptFrom < n || m.shouldInspectSamples() {
		if err := m.processFragmentSamples(
			ctx, samples, int(priorSamples)+1, frag.TotalSampleBytes,
			frag.Decrypter, frag.Encs, frag.DecryptFrom, m.opts.Workers,
		); err != nil {
			return err
		}
	}

	// Conceal any damaged escape sample held over from the previous fragment now
	// that samples[0] is decrypted and available as right-side lookahead.
	if m.pendingEscape != nil {
		if err := m.flushPendingEscape(ctx, samples[0]); err != nil {
			return err
		}
	}

	// Conceal damaged escape frames within this fragment after all samples in
	// the fragment are decrypted; if the very last sample is a damaged escape
	// frame, hold it until the next fragment (or EOF) supplies lookahead.
	deferLast := false
	if m.opts.ALACRepair == ALACRepairConceal && m.codec == "alac" && len(m.damagedLocalIndices) > 0 {
		for _, localIdx := range m.damagedLocalIndices {
			sampleNum := int(priorSamples) + localIdx + 1
			if localIdx == n-1 {
				m.pendingEscape = &pendingEscapeSample{
					pkt:       append([]byte(nil), samples[localIdx]...),
					meta:      metas[localIdx],
					sampleNum: sampleNum,
				}
				deferLast = true
				continue
			}
			m.concealOrPatchALACPacket(samples[localIdx], samples[localIdx+1], sampleNum)
		}
	}

	writeCount := n
	if deferLast {
		writeCount = n - 1
	}
	if writeCount == 0 {
		return nil
	}

	if m.sampleHandler != nil {
		if err := m.sampleHandler.OnSamples(ctx, samples[:writeCount], m.sampleCount); err != nil {
			return err
		}
		m.sampleCount += writeCount
		return nil
	}
	if m.opts.SampleObserver != nil {
		if err := m.opts.SampleObserver.OnSamples(ctx, samples[:writeCount], m.sampleCount); err != nil {
			return err
		}
	}

	return m.writeProgressiveFragmentOutput(frag, writeCount, deferLast, priorSamples)
}

func (m *ProgressiveMuxer) writeProgressiveFragmentOutput(
	frag *FragmentInput,
	writeCount int,
	deferLast bool,
	priorSamples uint64,
) error {
	samples := frag.Samples
	metas := frag.Metas
	n := len(samples)

	// Record chunk metadata and write decrypted (and possibly repaired) payload.
	m.chunkOffsets = append(m.chunkOffsets, m.outMdatDataPos+m.outMdatWritten)
	m.chunkSampleCnts = append(m.chunkSampleCnts, uint32(writeCount))

	if frag.Contiguous {
		contigEnd := frag.ContigEnd
		if deferLast {
			contigEnd -= uint64(len(samples[n-1]))
		}
		if contigEnd > frag.ContigStart {
			if err := writeDirectChunked(m.outBuf, frag.MdatPayload[frag.ContigStart:contigEnd]); err != nil {
				return fmt.Errorf("progressive mux: write fragment samples: %w", err)
			}
		}
	} else {
		for i := range writeCount {
			pkt := samples[i]
			if len(pkt) > 0 {
				if err := writeDirectChunked(m.outBuf, pkt); err != nil {
					return fmt.Errorf("progressive mux: write sample %d: %w", int(priorSamples)+i+1, err)
				}
			}
		}
	}

	m.sampleSizes = slices.Grow(m.sampleSizes, writeCount)
	var written uint64
	var totalDur uint64
	for i := range writeCount {
		sz := uint32(len(samples[i]))
		written += uint64(sz)
		m.sampleSizes = append(m.sampleSizes, sz)
		m.recordSampleTiming(metas[i])
		totalDur += uint64(metas[i].Duration)
	}
	m.sampleCount += writeCount
	m.outMdatWritten += written
	m.totalDuration += totalDur
	return nil
}

func (m *ProgressiveMuxer) recordSampleTiming(meta SampleMeta) {
	dur := meta.Duration
	if l := len(m.sttsDeltas); l > 0 && m.sttsDeltas[l-1] == dur {
		m.sttsCounts[l-1]++
	} else {
		m.sttsCounts = append(m.sttsCounts, 1)
		m.sttsDeltas = append(m.sttsDeltas, dur)
	}
	cts := meta.CompositionTimeOffset
	if cts != 0 {
		m.hasCtts = true
	}
	if l := len(m.cttsOffsets); l > 0 && m.cttsOffsets[l-1] == cts {
		m.cttsCounts[l-1]++
	} else {
		m.cttsCounts = append(m.cttsCounts, 1)
		m.cttsOffsets = append(m.cttsOffsets, cts)
	}
}

func (m *ProgressiveMuxer) concealOrPatchALACPacket(pkt, nextPkt []byte, sampleNum int) (concealed bool) {
	st := InspectALACPacket(pkt, m.alacParams)
	if st.NeedsRepair() {
		if ConcealALACEscapePacket(pkt, nextPkt, m.alacParams) {
			m.concealedEscapeFrames++
			m.repairedPackets++
			concealed = true
		} else if PatchALACPacketTerminator(pkt, st.BodyEndBit) {
			m.repairedPackets++
		}
		st = InspectALACPacket(pkt, m.alacParams)
	}
	if !st.CleanTerminator() {
		if m.firstUnterminated == 0 || sampleNum < m.firstUnterminated {
			m.firstUnterminated = sampleNum
		}
		m.unterminated++
	}
	return concealed
}

func (m *ProgressiveMuxer) flushPendingEscape(ctx context.Context, nextPkt []byte) error {
	pe := m.pendingEscape
	m.pendingEscape = nil
	if pe == nil {
		return nil
	}
	m.concealOrPatchALACPacket(pe.pkt, nextPkt, pe.sampleNum)

	if m.decodedALACHandler != nil {
		if len(pe.pkt) > 0 {
			if err := m.ensureALACDecoders(1); err != nil {
				return err
			}
			ch, cnt, err := m.alacDecoders[0].DecodePacket(pe.pkt)
			if err != nil {
				return fmt.Errorf("mp4: decode ALAC packet %d: %w", pe.sampleNum, err)
			}
			if err := m.decodedALACHandler.OnDecodedALAC(ctx, ch, cnt, pe.sampleNum-1); err != nil {
				return err
			}
		}
		if m.sampleHandler != nil {
			m.sampleCount++
			return nil
		}
	} else if m.sampleHandler != nil {
		if len(pe.pkt) > 0 {
			if err := m.sampleHandler.OnSamples(ctx, [][]byte{pe.pkt}, pe.sampleNum-1); err != nil {
				return err
			}
		}
		m.sampleCount++
		return nil
	} else if m.opts.SampleObserver != nil && len(pe.pkt) > 0 {
		if err := m.opts.SampleObserver.OnSamples(ctx, [][]byte{pe.pkt}, pe.sampleNum-1); err != nil {
			return err
		}
	}

	m.chunkOffsets = append(m.chunkOffsets, m.outMdatDataPos+m.outMdatWritten)
	m.chunkSampleCnts = append(m.chunkSampleCnts, 1)
	if len(pe.pkt) > 0 {
		if err := writeDirectChunked(m.outBuf, pe.pkt); err != nil {
			return fmt.Errorf("progressive mux: write concealed sample %d: %w", pe.sampleNum, err)
		}
	}
	sz := uint32(len(pe.pkt))
	m.sampleSizes = append(m.sampleSizes, sz)
	m.sampleCount++
	m.recordSampleTiming(pe.meta)
	m.outMdatWritten += uint64(sz)
	m.totalDuration += uint64(pe.meta.Duration)
	return nil
}

func (m *ProgressiveMuxer) ensureALACDecoders(count int) error {
	if len(m.alacDecoders) >= count {
		return nil
	}
	for len(m.alacDecoders) < count {
		dec, err := acquirePooledALACDecoder(m.alacParams)
		if err != nil {
			return err
		}
		m.alacDecoders = append(m.alacDecoders, dec)
	}
	return nil
}

func decryptOneSample(dec SampleDecrypter, samples [][]byte, encs []SampleEncryption, i int) error {
	var enc SampleEncryption
	if len(encs) > 0 {
		enc = encs[i]
	}
	return dec.DecryptSample(samples[i], enc)
}

func (m *ProgressiveMuxer) writeALACFragmentFused(ctx context.Context, frag *FragmentInput, priorSamples uint64) error {
	samples := frag.Samples
	metas := frag.Metas
	n := len(samples)
	decryptFrom := frag.DecryptFrom

	if decryptFrom < n && len(frag.Encs) > 0 && len(frag.Encs) != n {
		return fmt.Errorf("mp4: %d samples but %d senc entries", n, len(frag.Encs))
	}

	// Conceal any damaged escape sample held over from the previous fragment now
	// that samples[0] can be decrypted as right-side lookahead.
	if m.pendingEscape != nil {
		if decryptFrom == 0 {
			if err := decryptOneSample(frag.Decrypter, samples, frag.Encs, 0); err != nil {
				return err
			}
			decryptFrom = 1
		}
		if err := m.flushPendingEscape(ctx, samples[0]); err != nil {
			return err
		}
	}

	active := int(activeDirectCompute.Add(1))
	defer activeDirectCompute.Add(-1)

	maxW := resolveProgressiveMaxWorkers(m.opts.Workers)
	numWorkers := 1
	if maxW > 1 && n >= alacMinPacketsPerWorker*2 {
		budget := maxW
		if active > 1 {
			budget = max(1, maxW/active)
		}
		numWorkers = min(budget, n/alacMinPacketsPerWorker)
		if numWorkers < 1 {
			numWorkers = 1
		}
	}

	shouldInspect := m.shouldInspectSamples()
	repairMode := m.opts.ALACRepair
	baseSampleNum := int(priorSamples) + 1
	deferLast := false

	if numWorkers <= 1 {
		if err := m.ensureALACDecoders(1); err != nil {
			return err
		}
		dec0 := m.alacDecoders[0]
		var res fragmentVerifyResult
		for i := 0; i < n; i++ {
			if i&63 == 0 && ctx != nil {
				if err := ctx.Err(); err != nil {
					m.mergeVerifyResult(res)
					return err
				}
			}
			if i >= decryptFrom {
				if err := decryptOneSample(frag.Decrypter, samples, frag.Encs, i); err != nil {
					m.mergeVerifyResult(res)
					return err
				}
				decryptFrom = i + 1
			}
			pkt := samples[i]
			sampleNum := baseSampleNum + i
			ch, cnt, st, err := dec0.DecodeAndInspectPacket(pkt)
			if err != nil {
				if res.parseErrSample == 0 {
					res.parseErrSample = sampleNum
				}
				m.mergeVerifyResult(res)
				return fmt.Errorf("mp4: decode ALAC packet %d: %w", sampleNum, err)
			}
			if shouldInspect {
				if recordALACInspection(&res, pkt, st, m.alacParams, repairMode, i, sampleNum) {
					if i == n-1 {
						m.pendingEscape = &pendingEscapeSample{
							pkt:       append([]byte(nil), pkt...),
							meta:      metas[i],
							sampleNum: sampleNum,
						}
						deferLast = true
						break
					}
					if i+1 >= decryptFrom {
						if err := decryptOneSample(frag.Decrypter, samples, frag.Encs, i+1); err != nil {
							m.mergeVerifyResult(res)
							return err
						}
						decryptFrom = i + 2
					}
					if m.concealOrPatchALACPacket(pkt, samples[i+1], sampleNum) {
						ch, cnt, err = dec0.DecodePacket(pkt)
						if err != nil {
							m.mergeVerifyResult(res)
							return fmt.Errorf("mp4: decode concealed ALAC packet %d: %w", sampleNum, err)
						}
					}
				}
			}
			if err := m.decodedALACHandler.OnDecodedALAC(ctx, ch, cnt, sampleNum-1); err != nil {
				m.mergeVerifyResult(res)
				return err
			}
		}
		res.damagedLocalIndices = nil
		m.mergeVerifyResult(res)
	} else {
		channels := int(m.alacParams.Channels)
		maxN := int(m.alacParams.MaxSamplesPerFrame)
		slotInts := channels * maxN
		batchCap := alacFusedBatchMaxInts / slotInts
		if batchCap < alacMinPacketsPerWorker*2 {
			batchCap = alacMinPacketsPerWorker * 2
		}
		if batchCap > n {
			batchCap = n
		}
		if maxBatchWorkers := batchCap / alacMinPacketsPerWorker; numWorkers > maxBatchWorkers {
			numWorkers = max(1, maxBatchWorkers)
		}
		numBatches := (n + batchCap - 1) / batchCap
		batchStep := (n + numBatches - 1) / numBatches

		if err := m.ensureALACDecoders(numWorkers); err != nil {
			return err
		}
		needSlab := batchStep * slotInts
		if cap(m.alacSlab) < needSlab {
			releaseALACSlab(m.alacSlab)
			m.alacSlab = acquireALACSlab(needSlab)
		} else {
			m.alacSlab = m.alacSlab[:needSlab]
		}
		if cap(m.alacDecodedCounts) < batchStep {
			m.alacDecodedCounts = make([]int, batchStep)
		} else {
			m.alacDecodedCounts = m.alacDecodedCounts[:batchStep]
		}
		if cap(m.alacBatchViews) < channels {
			m.alacBatchViews = make([][]int32, channels)
		} else {
			m.alacBatchViews = m.alacBatchViews[:channels]
		}

		for bStart := 0; bStart < n; bStart += batchStep {
			bEnd := min(bStart+batchStep, n)
			bLen := bEnd - bStart
			batchWorkers := min(numWorkers, max(1, bLen/alacMinPacketsPerWorker))

			if cap(m.verifyResults) < batchWorkers {
				m.verifyResults = make([]fragmentVerifyResult, batchWorkers)
			} else {
				m.verifyResults = m.verifyResults[:batchWorkers]
				clear(m.verifyResults)
			}
			results := m.verifyResults
			base := bLen / batchWorkers
			rem := bLen % batchWorkers

			var wg sync.WaitGroup
			wg.Add(batchWorkers - 1)
			for w := 1; w < batchWorkers; w++ {
				start := bStart + w*base + min(w, rem)
				end := start + base
				if w < rem {
					end++
				}
				go func(worker, start, end int) {
					defer wg.Done()
					results[worker] = m.processALACDecodeRange(
						ctx, samples, bStart, start, end, baseSampleNum,
						frag.Decrypter, frag.Encs, decryptFrom,
						m.alacDecoders[worker], m.alacSlab, m.alacDecodedCounts,
						channels, maxN, shouldInspect,
					)
				}(w, start, end)
			}

			end0 := bStart + base
			if rem > 0 {
				end0++
			}
			results[0] = m.processALACDecodeRange(
				ctx, samples, bStart, bStart, end0, baseSampleNum,
				frag.Decrypter, frag.Encs, decryptFrom,
				m.alacDecoders[0], m.alacSlab, m.alacDecodedCounts,
				channels, maxN, shouldInspect,
			)
			wg.Wait()

			for w := range batchWorkers {
				if results[w].decryptErr != nil {
					if ctx != nil && ctx.Err() != nil {
						return ctx.Err()
					}
					return results[w].decryptErr
				}
			}
			for w := range batchWorkers {
				if results[w].packetErr != nil {
					return results[w].packetErr
				}
			}

			m.damagedLocalIndices = m.damagedLocalIndices[:0]
			for w := range batchWorkers {
				m.mergeVerifyResult(results[w])
			}
			if bEnd > decryptFrom {
				decryptFrom = bEnd
			}

			if repairMode == ALACRepairConceal && len(m.damagedLocalIndices) > 0 {
				var slotDst [8][]int32
				dst := slotDst[:channels]
				for _, localIdx := range m.damagedLocalIndices {
					sampleNum := baseSampleNum + localIdx
					if localIdx == n-1 {
						m.pendingEscape = &pendingEscapeSample{
							pkt:       append([]byte(nil), samples[localIdx]...),
							meta:      metas[localIdx],
							sampleNum: sampleNum,
						}
						deferLast = true
						continue
					}
					if localIdx+1 >= decryptFrom {
						if err := decryptOneSample(frag.Decrypter, samples, frag.Encs, localIdx+1); err != nil {
							return err
						}
						decryptFrom = localIdx + 2
					}
					if m.concealOrPatchALACPacket(samples[localIdx], samples[localIdx+1], sampleNum) {
						slotBase := (localIdx - bStart) * slotInts
						for c := range channels {
							dst[c] = m.alacSlab[slotBase+c*maxN : slotBase+(c+1)*maxN]
						}
						cnt, _, err := m.alacDecoders[0].decodeAndInspectInto(samples[localIdx], dst)
						if err != nil {
							return fmt.Errorf("mp4: decode concealed ALAC packet %d: %w", sampleNum, err)
						}
						m.alacDecodedCounts[localIdx-bStart] = cnt
					}
				}
			}

			deliverEnd := bEnd
			if deferLast && deliverEnd == n {
				deliverEnd = n - 1
			}
			views := m.alacBatchViews
			for i := bStart; i < deliverEnd; i++ {
				slotBase := (i - bStart) * slotInts
				cnt := m.alacDecodedCounts[i-bStart]
				for c := range channels {
					end := slotBase + c*maxN + cnt
					views[c] = m.alacSlab[slotBase+c*maxN : end : end]
				}
				if err := m.decodedALACHandler.OnDecodedALAC(ctx, views, cnt, baseSampleNum+i-1); err != nil {
					return err
				}
			}
		}
	}

	writeCount := n
	if deferLast {
		writeCount = n - 1
	}
	if writeCount == 0 {
		return nil
	}
	if m.sampleHandler != nil {
		m.sampleCount += writeCount
		return nil
	}
	return m.writeProgressiveFragmentOutput(frag, writeCount, deferLast, priorSamples)
}

func (m *ProgressiveMuxer) processALACDecodeRange(
	ctx context.Context,
	samples [][]byte,
	batchStart, start, end int,
	baseSampleNum int,
	dec SampleDecrypter,
	encs []SampleEncryption,
	decryptFrom int,
	alacDec *ALACDecoder,
	slab []int32,
	decodedCounts []int,
	channels, maxN int,
	shouldInspect bool,
) fragmentVerifyResult {
	var res fragmentVerifyResult
	hasEncs := len(encs) > 0
	var zeroEnc SampleEncryption
	alacParams := m.alacParams
	repairMode := m.opts.ALACRepair
	slotInts := channels * maxN
	var slotDst [8][]int32
	dst := slotDst[:channels]

	for i := start; i < end; i++ {
		if (i-start)&63 == 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				res.decryptErr = err
				return res
			}
		}
		pkt := samples[i]
		if i >= decryptFrom {
			enc := zeroEnc
			if hasEncs {
				enc = encs[i]
			}
			if err := dec.DecryptSample(pkt, enc); err != nil {
				res.decryptErr = err
				return res
			}
		}

		sampleNum := baseSampleNum + i
		slotBase := (i - batchStart) * slotInts
		for c := range channels {
			dst[c] = slab[slotBase+c*maxN : slotBase+(c+1)*maxN]
		}
		cnt, st, err := alacDec.decodeAndInspectInto(pkt, dst)
		if err != nil {
			res.parseErrSample = sampleNum
			res.packetErrSample = sampleNum
			res.packetErr = fmt.Errorf("mp4: decode ALAC packet %d: %w", sampleNum, err)
			return res
		}
		decodedCounts[i-batchStart] = cnt
		if shouldInspect {
			recordALACInspection(&res, pkt, st, alacParams, repairMode, i, sampleNum)
		}
	}
	return res
}

// recordALACInspection applies inline verification accounting and in-place
// terminator patching (or flags damaged escape frames for concealment) for a
// single packet whose ALACPacketInspection has already been computed. It
// returns true when the packet is deferred for ALACRepairConceal.
func recordALACInspection(
	res *fragmentVerifyResult,
	pkt []byte,
	st ALACPacketInspection,
	alacParams ALACParams,
	repairMode ALACRepairMode,
	localIdx int,
	sampleNum int,
) bool {
	if !st.Valid() {
		if res.parseErrSample == 0 {
			res.parseErrSample = sampleNum
		}
		return false
	}
	if st.IsEscape {
		res.escapeFrames++
	}
	verdict := alacPacketVerdict(pkt, st, alacParams)
	damagedEscape := st.DamagedEscape()
	if damagedEscape {
		res.damagedEscapeFrames++
		if st.InvisibleDamagedEscape() {
			res.invisibleDamagedFrames++
		}
		if repairMode == ALACRepairConceal && st.NeedsRepair() {
			if len(res.damagedFrameIndices) < maxInlineALACDamageIndices {
				res.damagedFrameIndices = append(res.damagedFrameIndices, sampleNum)
				res.damagedFrames = append(res.damagedFrames, ALACDamagedFrame{Index: sampleNum, Verdict: verdict})
			}
			res.damagedLocalIndices = append(res.damagedLocalIndices, localIdx)
			return true
		}
	}
	patched := false
	if st.NeedsRepair() && repairMode != ALACRepairNone {
		if PatchALACPacketTerminator(pkt, st.BodyEndBit) {
			res.repairedPackets++
			patched = true
		}
	}
	if !damagedEscape && patched && verdict == ALACVerdictOversize {
		res.oversizeFrames++
	}
	if damagedEscape || patched {
		if len(res.damagedFrameIndices) < maxInlineALACDamageIndices {
			res.damagedFrameIndices = append(res.damagedFrameIndices, sampleNum)
			res.damagedFrames = append(res.damagedFrames, ALACDamagedFrame{Index: sampleNum, Verdict: verdict})
		}
	}
	if patched {
		st = inspectALACTail(pkt, st.BodyEndBit, st.IsEscape)
	}
	if st.CleanTerminator() || (repairMode == ALACRepairNone && st.NeedsRepair()) {
		return false
	}
	if res.unterminated == 0 {
		res.firstUnterminated = sampleNum
	}
	res.unterminated++
	return false
}

func (m *ProgressiveMuxer) processFragmentSamples(
	ctx context.Context,
	samples [][]byte,
	baseSampleNum int,
	totalSampleBytes int,
	dec SampleDecrypter,
	encs []SampleEncryption,
	decryptFrom int,
	requestedWorkers int,
) error {
	doDecrypt := decryptFrom < len(samples)
	if !m.shouldInspectSamples() {
		if !doDecrypt {
			return nil
		}
		workers := resolveProgressiveMaxWorkers(requestedWorkers)
		var remEncs []SampleEncryption
		if len(encs) > 0 {
			remEncs = encs[decryptFrom:]
		}
		return DecryptSamples(dec, samples[decryptFrom:], remEncs, workers)
	}

	if doDecrypt && len(encs) > 0 && len(encs) != len(samples) {
		return fmt.Errorf("mp4: %d samples but %d senc entries", len(samples), len(encs))
	}

	active := int(activeDirectCompute.Add(1))
	defer activeDirectCompute.Add(-1)

	maxW := resolveProgressiveMaxWorkers(requestedWorkers)
	minPerWorker, eligible := m.parallelVerifyThreshold(len(samples), totalSampleBytes, dec, doDecrypt)
	numWorkers := 1
	if maxW > 1 && eligible {
		budget := maxW
		if active > 1 {
			budget = max(1, maxW/active)
		}
		numWorkers = min(budget, len(samples)/minPerWorker)
		if numWorkers < 1 {
			numWorkers = 1
		}
	}

	if numWorkers <= 1 {
		res := m.processSampleRange(ctx, samples, 0, len(samples), baseSampleNum, dec, encs, decryptFrom)
		if res.decryptErr != nil {
			return res.decryptErr
		}
		m.mergeVerifyResult(res)
		return nil
	}

	if cap(m.verifyResults) < numWorkers {
		m.verifyResults = make([]fragmentVerifyResult, numWorkers)
	} else {
		m.verifyResults = m.verifyResults[:numWorkers]
		clear(m.verifyResults)
	}
	results := m.verifyResults
	base := len(samples) / numWorkers
	rem := len(samples) % numWorkers

	var wg sync.WaitGroup
	wg.Add(numWorkers - 1)
	for w := 1; w < numWorkers; w++ {
		start := w*base + min(w, rem)
		end := start + base
		if w < rem {
			end++
		}
		go func(worker, start, end int) {
			defer wg.Done()
			results[worker] = m.processSampleRange(ctx, samples, start, end, baseSampleNum, dec, encs, decryptFrom)
		}(w, start, end)
	}

	// Run chunk 0 on the caller goroutine to avoid spawning an extra worker.
	end0 := base
	if rem > 0 {
		end0++
	}
	results[0] = m.processSampleRange(ctx, samples, 0, end0, baseSampleNum, dec, encs, decryptFrom)
	wg.Wait()

	for i := range numWorkers {
		if results[i].decryptErr != nil {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return results[i].decryptErr
		}
	}
	for i := range numWorkers {
		m.mergeVerifyResult(results[i])
	}
	return nil
}

func resolveProgressiveMaxWorkers(requested int) int {
	procs := runtime.GOMAXPROCS(0)
	if procs < 1 {
		procs = 1
	}
	if requested > 0 && requested < procs {
		return requested
	}
	return procs
}

func (m *ProgressiveMuxer) parallelVerifyThreshold(
	sampleCount int,
	totalBytes int,
	dec SampleDecrypter,
	doDecrypt bool,
) (minPerWorker int, eligible bool) {
	switch m.codec {
	case "alac":
		return alacMinPacketsPerWorker, sampleCount >= alacMinPacketsPerWorker*2
	case "ec-3", "ac-3":
		return dolbyMinPacketsPerWorker, sampleCount >= dolbyMinPacketsPerWorker*2
	case "mp4a":
		if doDecrypt {
			fast := false
			if fp, ok := dec.(fastPathDecrypter); ok && fp.FastPath() {
				fast = true
			}
			if !fast || totalBytes >= fastDecryptParallelBytes {
				return aacMinPacketsPerWorker, sampleCount >= aacMinPacketsPerWorker*2
			}
		}
		return aacMinPacketsPerWorker, false
	default:
		return 0, false
	}
}

func (m *ProgressiveMuxer) processSampleRange(
	ctx context.Context,
	samples [][]byte,
	start, end int,
	baseSampleNum int,
	dec SampleDecrypter,
	encs []SampleEncryption,
	decryptFrom int,
) fragmentVerifyResult {
	var res fragmentVerifyResult
	hasEncs := len(encs) > 0
	var zeroEnc SampleEncryption
	codec := m.codec
	alacParams := m.alacParams
	aacCfg := m.aacConfig
	repairMode := m.opts.ALACRepair
	verifyInline := m.opts.VerifyInline

	for i := start; i < end; i++ {
		if (i-start)&63 == 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				res.decryptErr = err
				return res
			}
		}
		pkt := samples[i]
		if i >= decryptFrom {
			enc := zeroEnc
			if hasEncs {
				enc = encs[i]
			}
			if err := dec.DecryptSample(pkt, enc); err != nil {
				res.decryptErr = err
				return res
			}
		}

		sampleNum := baseSampleNum + i
		switch codec {
		case "alac":
			st := InspectALACPacket(pkt, alacParams)
			recordALACInspection(&res, pkt, st, alacParams, repairMode, i, sampleNum)
		case "ec-3", "ac-3":
			if verifyInline && res.packetErr == nil {
				if err := verifyDolbyPacket(codec, pkt); err != nil {
					res.packetErrSample = sampleNum
					res.packetErr = err
				}
			}
		case "mp4a":
			if verifyInline && aacCfg.IsAAC && res.packetErr == nil {
				if err := VerifyAACPacket(pkt, aacCfg); err != nil {
					res.packetErrSample = sampleNum
					res.packetErr = err
				}
			}
		}
	}
	return res
}

func (m *ProgressiveMuxer) mergeVerifyResult(r fragmentVerifyResult) {
	if m.parseErrSample == 0 && r.parseErrSample > 0 {
		m.parseErrSample = r.parseErrSample
	}
	if r.firstUnterminated > 0 && (m.firstUnterminated == 0 || r.firstUnterminated < m.firstUnterminated) {
		m.firstUnterminated = r.firstUnterminated
	}
	m.unterminated += r.unterminated
	m.repairedPackets += r.repairedPackets
	m.damagedEscapeFrames += r.damagedEscapeFrames
	m.invisibleDamagedFrames += r.invisibleDamagedFrames
	m.escapeFrames += r.escapeFrames
	m.oversizeFrames += r.oversizeFrames
	if len(r.damagedFrameIndices) > 0 && len(m.damagedFrameIndices) < maxInlineALACDamageIndices {
		rem := maxInlineALACDamageIndices - len(m.damagedFrameIndices)
		m.damagedFrameIndices = append(m.damagedFrameIndices, r.damagedFrameIndices[:min(rem, len(r.damagedFrameIndices))]...)
	}
	if len(r.damagedFrames) > 0 && len(m.damagedFrames) < maxInlineALACDamageIndices {
		rem := maxInlineALACDamageIndices - len(m.damagedFrames)
		m.damagedFrames = append(m.damagedFrames, r.damagedFrames[:min(rem, len(r.damagedFrames))]...)
	}
	if len(r.damagedLocalIndices) > 0 {
		m.damagedLocalIndices = append(m.damagedLocalIndices, r.damagedLocalIndices...)
	}
	if m.packetErr == nil && r.packetErr != nil {
		m.packetErrSample = r.packetErrSample
		m.packetErr = r.packetErr
	}
}
