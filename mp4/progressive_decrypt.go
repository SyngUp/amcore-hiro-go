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
)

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

func (m *ProgressiveMuxer) concealOrPatchALACPacket(pkt, nextPkt []byte, sampleNum int) {
	st := InspectALACPacket(pkt, m.alacParams)
	if st.NeedsRepair() {
		if ConcealALACEscapePacket(pkt, nextPkt, m.alacParams) {
			m.concealedEscapeFrames++
			m.repairedPackets++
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
}

func (m *ProgressiveMuxer) flushPendingEscape(ctx context.Context, nextPkt []byte) error {
	pe := m.pendingEscape
	m.pendingEscape = nil
	if pe == nil {
		return nil
	}
	m.concealOrPatchALACPacket(pe.pkt, nextPkt, pe.sampleNum)

	if m.sampleHandler != nil {
		if len(pe.pkt) > 0 {
			if err := m.sampleHandler.OnSamples(ctx, [][]byte{pe.pkt}, pe.sampleNum-1); err != nil {
				return err
			}
		}
		m.sampleCount++
		return nil
	}
	if m.opts.SampleObserver != nil && len(pe.pkt) > 0 {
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
			if !st.Valid() {
				if res.parseErrSample == 0 {
					res.parseErrSample = sampleNum
				}
				continue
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
					res.damagedLocalIndices = append(res.damagedLocalIndices, i)
					continue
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
				st = InspectALACPacket(pkt, alacParams)
			}
			if st.CleanTerminator() || (repairMode == ALACRepairNone && st.NeedsRepair()) {
				continue
			}
			if res.unterminated == 0 {
				res.firstUnterminated = sampleNum
			}
			res.unterminated++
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
