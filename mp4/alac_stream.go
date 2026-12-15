package mp4

import (
	"bytes"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// ALACRepairMode selects optional inline repair of upstream-damaged Apple
// Music ALAC uncompressed escape frames during [DecryptStream].
type ALACRepairMode int

const (
	// ALACRepairNone leaves decrypted ALAC packets unmodified (default).
	ALACRepairNone ALACRepairMode = iota
	// ALACRepairTerminatorsOnly restores missing TYPE_END (0b111) elements and
	// zeroes dirty trailing pad bits without modifying PCM sample bits.
	ALACRepairTerminatorsOnly
	// ALACRepairConceal conceals the overwritten final sample of damaged
	// uncompressed escape frames via [ConcealALACEscapePacket] (bilateral 2x2
	// VAR(16) on stereo frames, two-sided AR(24) on mono/fallback, with
	// cross-chunk lookahead in [OutputRefragment] mode) before normalizing
	// TYPE_END and zero padding.
	ALACRepairConceal
)

type pendingALACSample struct {
	span        sampleSpan
	pkt         []byte
	sampleN     int
	bodyEnd     int
	needsRepair bool
	verdict     ALACFrameVerdict
}

type streamALACRepairer struct {
	mode    ALACRepairMode
	params  ALACParams
	report  ALACRepairReport
	pending *pendingALACSample
}

func newStreamALACRepairer(init *mp4ff.InitSegment, trackID uint32, mode ALACRepairMode) *streamALACRepairer {
	if mode == ALACRepairNone {
		return nil
	}
	params, ok := extractALACParamsFromInit(init, trackID)
	if !ok {
		return nil
	}
	pkg := extractPackageInfoFromMoov(init.Moov)
	return &streamALACRepairer{
		mode:   mode,
		params: params,
		report: ALACRepairReport{
			SamplesPerFrame: params.MaxSamplesPerFrame,
			BitDepth:        int(params.SampleSize),
			SampleRate:      int(params.SampleRate),
			PackagedAt:      pkg.PackagedAt,
			Packager:        pkg.Packager,
		},
	}
}

func extractALACParamsFromInit(init *mp4ff.InitSegment, trackID uint32) (ALACParams, bool) {
	if init == nil || init.Moov == nil {
		return ALACParams{}, false
	}
	for _, trak := range init.Moov.Traks {
		if trackID != 0 && trak.Tkhd != nil && trak.Tkhd.TrackID != trackID {
			continue
		}
		if trak.Mdia == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
			continue
		}
		for _, child := range trak.Mdia.Minf.Stbl.Stsd.Children {
			if child.Type() != "alac" {
				continue
			}
			var buf bytes.Buffer
			if err := child.Encode(&buf); err != nil {
				return ALACParams{}, false
			}
			raw := buf.Bytes()
			if len(raw) < 36 {
				return ALACParams{}, false
			}
			params, err := extractALACParams(raw, mp4Atom{bodyOff: 8, endOff: len(raw)})
			if err != nil {
				return ALACParams{}, false
			}
			return params, true
		}
	}
	return ALACParams{}, false
}

// finishPending completes concealment/terminator repair on the held-over
// trailing damaged escape sample from the previous chunk using nextPkt as
// right-side lookahead (or nil at EOF for causal AR fallback).
func (r *streamALACRepairer) finishPending(nextPkt []byte) *pendingALACSample {
	if r == nil || r.pending == nil {
		return nil
	}
	pe := r.pending
	r.pending = nil

	if ConcealALACEscapePacket(pe.pkt, nextPkt, r.params) {
		r.report.ConcealedEscapeFrames++
		r.report.PatchedPackets++
	} else if pe.needsRepair && PatchALACPacketTerminator(pe.pkt, pe.bodyEnd) {
		r.report.PatchedPackets++
	}
	r.report.DamagedFrameIndices = append(r.report.DamagedFrameIndices, pe.sampleN)
	r.report.DamagedFrames = append(r.report.DamagedFrames, ALACDamagedFrame{Index: pe.sampleN, Verdict: pe.verdict})
	return pe
}

// processBatch inspects and repairs samples in place. When allowDefer is true
// (OutputRefragment mode with ALACRepairConceal) and the final sample in
// samples is a damaged escape frame, it clones that sample into r.pending for
// two-sided concealment against the next chunk's first sample and returns true.
func (r *streamALACRepairer) processBatch(samples [][]byte, spans []sampleSpan, allowDefer bool) (deferLast bool) {
	if r == nil || len(samples) == 0 {
		return false
	}
	for i, pkt := range samples {
		r.report.TotalPackets++
		sampleNum := r.report.TotalPackets
		st := inspectALACPacket(pkt, &r.params)
		if !st.Valid() {
			continue
		}
		if st.IsEscape {
			r.report.EscapeFrames++
		}
		verdict := alacPacketVerdict(pkt, st, r.params)
		damagedEscape := st.DamagedEscape()
		if damagedEscape {
			r.report.DamagedEscapeFrames++
			if st.InvisibleDamagedEscape() {
				r.report.InvisibleDamagedFrames++
			}
		}
		patched := false
		if damagedEscape && r.mode == ALACRepairConceal {
			if allowDefer && i == len(samples)-1 && len(spans) == len(samples) {
				r.pending = &pendingALACSample{
					span:        spans[i],
					pkt:         bytes.Clone(pkt),
					sampleN:     sampleNum,
					bodyEnd:     st.BodyEndBit,
					needsRepair: st.NeedsRepair(),
					verdict:     verdict,
				}
				deferLast = true
				continue
			}
			var nextPkt []byte
			if i+1 < len(samples) {
				nextPkt = samples[i+1]
			}
			if ConcealALACEscapePacket(pkt, nextPkt, r.params) {
				r.report.ConcealedEscapeFrames++
				r.report.PatchedPackets++
				patched = true
			}
		}
		if !patched && st.NeedsRepair() {
			if PatchALACPacketTerminator(pkt, st.BodyEndBit) {
				r.report.PatchedPackets++
				patched = true
			}
		}
		if !damagedEscape && patched && verdict == ALACVerdictOversize {
			r.report.OversizeFrames++
		}
		if damagedEscape || patched {
			r.report.DamagedFrameIndices = append(r.report.DamagedFrameIndices, sampleNum)
			r.report.DamagedFrames = append(r.report.DamagedFrames, ALACDamagedFrame{Index: sampleNum, Verdict: verdict})
		}
	}
	return deferLast
}
