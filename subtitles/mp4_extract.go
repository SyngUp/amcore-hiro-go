package subtitles

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// ExtractFromMP4 extracts decoded subtitle or closed-caption tracks from a
// decrypted progressive or fragmented MP4/M4V file.
//
// It checks, in priority order:
//  1. Standard 3GPP/QuickTime timed text tracks (sbtl / tx3g)
//  2. Closed-caption tracks (clcp / c608 — both Apple HLS fMP4 track 2 and Classic .m4v)
//  3. H.264/HEVC video SEI ATSC A/53 GA94 CC1 payloads (fallback when no dedicated track yields cues)
func ExtractFromMP4(r io.ReadSeeker) ([]Track, error) {
	if r == nil {
		return nil, errors.New("subtitles: nil reader")
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	f, err := mp4ff.DecodeFile(r, mp4ff.WithDecodeMode(mp4ff.DecModeLazyMdat))
	if err != nil {
		return nil, fmt.Errorf("subtitles: decode mp4: %w", err)
	}
	if f.Moov == nil {
		return nil, nil
	}

	fragOrigin := fragmentedPresentationOrigin(f)

	var out []Track

	// 1) Standard tx3g (sbtl) timed text tracks.
	for _, trak := range f.Moov.Traks {
		hdlr := trakHandler(trak)
		if hdlr != "sbtl" && hdlr != "text" {
			continue
		}
		if !trakHasSampleEntry(trak, "tx3g") {
			continue
		}
		cues := extractTx3gTrack(f, trak, r, fragOrigin)
		if len(cues) == 0 {
			continue
		}
		out = append(out, Track{
			Language: normalizeMP4Lang(trakLanguage(trak)),
			Name:     trakName(trak, normalizeMP4Lang(trakLanguage(trak))),
			Kind:     KindTx3g,
			Cues:     cues,
		})
	}
	if len(out) > 0 {
		return out, nil
	}

	// 2) Dedicated clcp (c608) tracks (Apple HLS fMP4 CC track & Classic .m4v).
	for _, trak := range f.Moov.Traks {
		if trakHandler(trak) != "clcp" {
			continue
		}
		cues := extractClcpTrack(f, trak, r, fragOrigin)
		if len(cues) == 0 {
			continue
		}
		lang := normalizeMP4Lang(trakLanguage(trak))
		out = append(out, Track{
			Language: lang,
			Name:     trakName(trak, lang),
			Kind:     KindCLCP,
			Cues:     cues,
		})
	}
	if len(out) > 0 {
		return out, nil
	}

	// 3) Fallback: H.264 / HEVC video SEI CC1 payloads.
	for _, trak := range f.Moov.Traks {
		if trakHandler(trak) != "vide" {
			continue
		}
		isHEVC, nalLen, ok := videoTrackNALInfo(trak)
		if !ok {
			continue
		}
		cues := extractVideoSEITrack(f, trak, r, nalLen, isHEVC, fragOrigin)
		if len(cues) == 0 {
			continue
		}
		lang := normalizeMP4Lang(trakLanguage(trak))
		out = append(out, Track{
			Language: lang,
			Name:     trakName(trak, lang),
			Kind:     KindCC,
			Cues:     cues,
		})
		break
	}
	return out, nil
}

// ExtractFragmentCC1Packets extracts timestamped CEA-608 CC1 byte pairs from a
// single decrypted fMP4 media segment (supporting multi-moof CMAF segments)
// given its parsed init segment. It prefers an unencrypted clcp/c608 track
// when present (Apple Music HLS MV standard) and falls back to H.264/HEVC SEI.
func ExtractFragmentCC1Packets(init *mp4ff.InitSegment, fragBytes []byte) ([]CEA608Packet, error) {
	if init == nil || init.Moov == nil || len(fragBytes) == 0 {
		return nil, nil
	}
	var (
		clcpID, videoID uint32
		clcpTS, videoTS uint32
		clcpTrex        *mp4ff.TrexBox
		videoTrex       *mp4ff.TrexBox
		videoHEVC       bool
		videoNALLen     int
	)
	for _, trak := range init.Moov.Traks {
		if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil {
			continue
		}
		id := trak.Tkhd.TrackID
		ts := trak.Mdia.Mdhd.Timescale
		switch trakHandler(trak) {
		case "clcp":
			if clcpID == 0 {
				clcpID, clcpTS = id, ts
				clcpTrex = findTrex(init.Moov, id)
			}
		case "vide":
			if videoID == 0 {
				if isH, nl, ok := videoTrackNALInfo(trak); ok {
					videoID, videoTS = id, ts
					videoHEVC, videoNALLen = isH, nl
					videoTrex = findTrex(init.Moov, id)
				}
			}
		}
	}

	frags, err := decodeStandaloneFragments(fragBytes)
	if err != nil {
		return nil, err
	}
	var packets []CEA608Packet
	seq := 0

	if clcpID != 0 && clcpTS > 0 {
		for _, frag := range frags {
			forEachFragmentTrackSample(frag, clcpID, clcpTrex, nil, 0, nil, func(pts int64, _ uint32, data []byte) {
				p := ticksToDuration(pts, clcpTS)
				for _, pair := range ExtractCC1FromClcpSample(data) {
					packets = append(packets, CEA608Packet{PTS: p, Seq: seq, B1: pair[0], B2: pair[1]})
					seq++
				}
			})
		}
		if len(packets) > 0 {
			return packets, nil
		}
	}

	if videoID != 0 && videoTS > 0 {
		for _, frag := range frags {
			forEachFragmentTrackSample(frag, videoID, videoTrex, nil, 0, nil, func(pts int64, _ uint32, data []byte) {
				p := ticksToDuration(pts, videoTS)
				for _, pair := range ExtractCC1FromSample(data, videoNALLen, videoHEVC) {
					packets = append(packets, CEA608Packet{PTS: p, Seq: seq, B1: pair[0], B2: pair[1]})
					seq++
				}
			})
		}
	}
	return packets, nil
}

// FragmentMediaOrigin returns the earliest baseMediaDecodeTime (tfdt) in
// fragBytes for the primary media timeline (preferring vide, then soun, then
// clcp/sbtl/text). Apple Music HLS fMP4 VODs commonly start at tfdt=10s while
// players and muxed MP4 outputs rebase presentation time to 0s.
func FragmentMediaOrigin(init *mp4ff.InitSegment, fragBytes []byte) (time.Duration, bool) {
	if init == nil || init.Moov == nil || len(fragBytes) == 0 {
		return 0, false
	}
	type trackMeta struct {
		handler   string
		timescale uint32
	}
	meta := make(map[uint32]trackMeta, len(init.Moov.Traks))
	for _, trak := range init.Moov.Traks {
		if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil {
			continue
		}
		ts := trak.Mdia.Mdhd.Timescale
		if ts == 0 {
			continue
		}
		meta[trak.Tkhd.TrackID] = trackMeta{
			handler:   trakHandler(trak),
			timescale: ts,
		}
	}
	if len(meta) == 0 {
		return 0, false
	}
	var (
		hasVide, hasSoun, hasSub bool
		videMin, sounMin, subMin time.Duration
	)
	record := func(handler string, d time.Duration) {
		switch handler {
		case "vide":
			if !hasVide || d < videMin {
				videMin, hasVide = d, true
			}
		case "soun":
			if !hasSoun || d < sounMin {
				sounMin, hasSoun = d, true
			}
		case "clcp", "sbtl", "text":
			if !hasSub || d < subMin {
				subMin, hasSub = d, true
			}
		}
	}
	pos := uint64(0)
	for pos < uint64(len(fragBytes)) {
		hdr, err := mp4ff.DecodeHeader(bytes.NewReader(fragBytes[pos:]))
		if err != nil || hdr.Size < uint64(hdr.Hdrlen) || hdr.Size > uint64(len(fragBytes))-pos {
			break
		}
		boxEnd := pos + hdr.Size
		if hdr.Name == "moof" {
			box, err := mp4ff.DecodeBox(pos, bytes.NewReader(fragBytes[pos:boxEnd]))
			if err == nil {
				if moof, ok := box.(*mp4ff.MoofBox); ok {
					for _, tf := range moof.Trafs {
						if tf.Tfhd == nil || tf.Tfdt == nil {
							continue
						}
						tm, ok := meta[tf.Tfhd.TrackID]
						if !ok {
							continue
						}
						record(tm.handler, ticksToDuration(int64(tf.Tfdt.BaseMediaDecodeTime()), tm.timescale))
					}
				}
			}
		}
		pos = boxEnd
	}
	switch {
	case hasVide:
		return videMin, true
	case hasSoun:
		return sounMin, true
	case hasSub:
		return subMin, true
	default:
		return 0, false
	}
}

// MP4PresentationOrigin reads the earliest fragmented MP4 baseMediaDecodeTime
// (tfdt) from r without loading mdat payloads, preferring vide, then soun, then
// clcp/sbtl/text. It returns (0, false) for progressive MP4 files without moof
// fragments or when no track carries a tfdt box.
func MP4PresentationOrigin(r io.ReadSeeker) (time.Duration, bool) {
	if r == nil {
		return 0, false
	}
	fileSize, err := r.Seek(0, io.SeekEnd)
	if err != nil || fileSize < 8 {
		return 0, false
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return 0, false
	}
	type trackMeta struct {
		handler   string
		timescale uint32
	}
	var (
		meta                   map[uint32]trackMeta
		hasVide, hasSoun, hasS bool
		videMin, sounMin, sMin time.Duration
	)
	for {
		boxStart, err := r.Seek(0, io.SeekCurrent)
		if err != nil || boxStart < 0 || boxStart >= fileSize {
			break
		}
		hdr, err := mp4ff.DecodeHeader(r)
		if err != nil || hdr.Size < uint64(hdr.Hdrlen) || hdr.Size > uint64(fileSize-boxStart) {
			break
		}
		boxEnd := boxStart + int64(hdr.Size)
		switch hdr.Name {
		case "moov":
			if _, err := r.Seek(boxStart, io.SeekStart); err != nil {
				return 0, false
			}
			box, err := mp4ff.DecodeBox(uint64(boxStart), r)
			if err == nil {
				if moov, ok := box.(*mp4ff.MoovBox); ok {
					meta = make(map[uint32]trackMeta, len(moov.Traks))
					for _, trak := range moov.Traks {
						if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Mdhd.Timescale == 0 {
							continue
						}
						meta[trak.Tkhd.TrackID] = trackMeta{
							handler:   trakHandler(trak),
							timescale: trak.Mdia.Mdhd.Timescale,
						}
					}
				}
			}
		case "moof":
			if len(meta) > 0 {
				if _, err := r.Seek(boxStart, io.SeekStart); err != nil {
					return 0, false
				}
				box, err := mp4ff.DecodeBox(uint64(boxStart), r)
				if err == nil {
					if moof, ok := box.(*mp4ff.MoofBox); ok {
						for _, tf := range moof.Trafs {
							if tf.Tfhd == nil || tf.Tfdt == nil {
								continue
							}
							tm, ok := meta[tf.Tfhd.TrackID]
							if !ok {
								continue
							}
							d := ticksToDuration(int64(tf.Tfdt.BaseMediaDecodeTime()), tm.timescale)
							switch tm.handler {
							case "vide":
								if !hasVide || d < videMin {
									videMin, hasVide = d, true
								}
							case "soun":
								if !hasSoun || d < sounMin {
									sounMin, hasSoun = d, true
								}
							case "clcp", "sbtl", "text":
								if !hasS || d < sMin {
									sMin, hasS = d, true
								}
							}
						}
					}
				}
				if hasVide {
					return videMin, true
				}
			}
		}
		if _, err := r.Seek(boxEnd, io.SeekStart); err != nil {
			break
		}
	}
	switch {
	case hasVide:
		return videMin, true
	case hasSoun:
		return sounMin, true
	case hasS:
		return sMin, true
	default:
		return 0, false
	}
}

func fragmentedPresentationOrigin(f *mp4ff.File) time.Duration {
	if f == nil || f.Moov == nil || len(f.Segments) == 0 {
		return 0
	}
	type trackMeta struct {
		handler   string
		timescale uint32
	}
	meta := make(map[uint32]trackMeta, len(f.Moov.Traks))
	for _, trak := range f.Moov.Traks {
		if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil {
			continue
		}
		ts := trak.Mdia.Mdhd.Timescale
		if ts == 0 {
			continue
		}
		meta[trak.Tkhd.TrackID] = trackMeta{
			handler:   trakHandler(trak),
			timescale: ts,
		}
	}
	var (
		hasVide, hasSoun, hasSub bool
		videMin, sounMin, subMin time.Duration
	)
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil {
				continue
			}
			for _, tf := range frag.Moof.Trafs {
				if tf.Tfhd == nil || tf.Tfdt == nil {
					continue
				}
				tm, ok := meta[tf.Tfhd.TrackID]
				if !ok {
					continue
				}
				d := ticksToDuration(int64(tf.Tfdt.BaseMediaDecodeTime()), tm.timescale)
				switch tm.handler {
				case "vide":
					if !hasVide || d < videMin {
						videMin, hasVide = d, true
					}
				case "soun":
					if !hasSoun || d < sounMin {
						sounMin, hasSoun = d, true
					}
				case "clcp", "sbtl", "text":
					if !hasSub || d < subMin {
						subMin, hasSub = d, true
					}
				}
			}
		}
	}
	switch {
	case hasVide:
		return videMin
	case hasSoun:
		return sounMin
	case hasSub:
		return subMin
	default:
		return 0
	}
}

func progressiveEditOffset(moov *mp4ff.MoovBox, trak *mp4ff.TrakBox) time.Duration {
	if moov == nil || trak == nil || trak.Edts == nil || len(trak.Edts.Elst) == 0 {
		return 0
	}
	mvhdTS := uint32(1000)
	if moov.Mvhd != nil && moov.Mvhd.Timescale > 0 {
		mvhdTS = moov.Mvhd.Timescale
	}
	mdhdTS := trakTimescale(trak)
	if mdhdTS == 0 {
		return 0
	}
	var offset time.Duration
	for _, elst := range trak.Edts.Elst {
		for _, e := range elst.Entries {
			if e.MediaTime < 0 {
				offset += ticksToDuration(int64(e.SegmentDuration), mvhdTS)
				continue
			}
			if e.MediaTime > 0 {
				offset -= ticksToDuration(e.MediaTime, mdhdTS)
			}
			return offset
		}
	}
	return offset
}

const (
	maxTrackSamples = 1_000_000
	maxSampleBytes  = 16 << 20
)

func extractTx3gTrack(f *mp4ff.File, trak *mp4ff.TrakBox, r io.ReadSeeker, fragOrigin time.Duration) []Cue {
	ts := trakTimescale(trak)
	if ts == 0 {
		return nil
	}
	progShift := progressiveEditOffset(f.Moov, trak)
	var cues []Cue
	forEachTrackSample(f, trak, r, func(pts int64, dur uint32, data []byte, fragmented bool) {
		if len(data) < 2 {
			return
		}
		txtLen := int(binary.BigEndian.Uint16(data[0:2]))
		if txtLen <= 0 || 2+txtLen > len(data) {
			return
		}
		txt := strings.TrimSpace(string(data[2 : 2+txtLen]))
		if txt == "" {
			return
		}
		shift := progShift
		if fragmented {
			shift = -fragOrigin
		}
		start := max(time.Duration(0), ticksToDuration(pts, ts)+shift)
		end := max(start, ticksToDuration(pts+int64(dur), ts)+shift)
		cues = append(cues, Cue{Start: start, End: end, Text: txt})
	})
	return NormalizeCues(cues)
}

func extractClcpTrack(f *mp4ff.File, trak *mp4ff.TrakBox, r io.ReadSeeker, fragOrigin time.Duration) []Cue {
	ts := trakTimescale(trak)
	if ts == 0 {
		return nil
	}
	progShift := progressiveEditOffset(f.Moov, trak)
	var pkts []CEA608Packet
	seq := 0
	forEachTrackSample(f, trak, r, func(pts int64, _ uint32, data []byte, fragmented bool) {
		shift := progShift
		if fragmented {
			shift = -fragOrigin
		}
		p := max(time.Duration(0), ticksToDuration(pts, ts)+shift)
		for _, pair := range ExtractCC1FromClcpSample(data) {
			pkts = append(pkts, CEA608Packet{PTS: p, Seq: seq, B1: pair[0], B2: pair[1]})
			seq++
		}
	})
	if len(pkts) == 0 {
		return nil
	}
	return DecodeCEA608(pkts)
}

func extractVideoSEITrack(f *mp4ff.File, trak *mp4ff.TrakBox, r io.ReadSeeker, nalLen int, isHEVC bool, fragOrigin time.Duration) []Cue {
	ts := trakTimescale(trak)
	if ts == 0 {
		return nil
	}
	progShift := progressiveEditOffset(f.Moov, trak)
	var pkts []CEA608Packet
	seq := 0
	forEachTrackSample(f, trak, r, func(pts int64, _ uint32, data []byte, fragmented bool) {
		shift := progShift
		if fragmented {
			shift = -fragOrigin
		}
		p := max(time.Duration(0), ticksToDuration(pts, ts)+shift)
		for _, pair := range ExtractCC1FromSample(data, nalLen, isHEVC) {
			pkts = append(pkts, CEA608Packet{PTS: p, Seq: seq, B1: pair[0], B2: pair[1]})
			seq++
		}
	})
	if len(pkts) == 0 {
		return nil
	}
	return DecodeCEA608(pkts)
}

// forEachTrackSample streams track samples one at a time using a reusable
// scratch buffer so large media mdat payloads are never materialized in RAM.
// The data slice passed to fn is only valid for the duration of the callback.
func forEachTrackSample(f *mp4ff.File, trak *mp4ff.TrakBox, r io.ReadSeeker, fn func(pts int64, dur uint32, data []byte, fragmented bool)) {
	var fileSize int64
	if r != nil {
		if sz, err := r.Seek(0, io.SeekEnd); err == nil && sz > 0 {
			fileSize = sz
		}
	}

	var scratch []byte

	// Progressive MP4 samples from stbl.
	if trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil {
		stbl := trak.Mdia.Minf.Stbl
		if stbl.Stsz != nil && stbl.Stsz.SampleNumber > 0 && stbl.Stts != nil && stbl.Stsc != nil {
			maxCount := stbl.Stsz.SampleNumber
			if stbl.Stsz.SampleUniformSize == 0 && uint32(len(stbl.Stsz.SampleSize)) < maxCount {
				maxCount = uint32(len(stbl.Stsz.SampleSize))
			}
			if stbl.Stsz.SampleUniformSize > 0 && fileSize > 0 {
				if byFile := uint64(fileSize) / uint64(stbl.Stsz.SampleUniformSize); byFile < uint64(maxCount) {
					maxCount = uint32(byFile)
				}
			}
			if maxCount > maxTrackSamples {
				maxCount = maxTrackSamples
			}
			var (
				emitted          int
				lastChunkNr      = -1
				lastSampleNr     = 0
				lastSampleEndOff int64
				lastOffValid     bool
			)
			for nr := uint32(1); nr <= maxCount; nr++ {
				sz := stbl.Stsz.GetSampleSize(int(nr))
				decTime, dur, err := stbl.Stts.GetDecodeTime(nr)
				if err != nil {
					lastOffValid = false
					continue
				}
				dts := int64(decTime)
				var cto int64
				if stbl.Ctts != nil {
					cto = int64(stbl.Ctts.GetCompositionTimeOffset(nr))
				}
				chunkNr, firstSampleInChunk, err := stbl.Stsc.ChunkNrFromSampleNr(int(nr))
				if err != nil {
					lastOffValid = false
					continue
				}
				var off int64
				if lastOffValid && chunkNr == lastChunkNr && lastSampleNr == int(nr)-1 {
					off = lastSampleEndOff
				} else {
					chunkOff, err := chunkOffset(stbl, chunkNr)
					if err != nil || chunkOff > math.MaxInt64 {
						lastOffValid = false
						continue
					}
					off = int64(chunkOff)
					for prev := firstSampleInChunk; prev < int(nr); prev++ {
						ps := int64(stbl.Stsz.GetSampleSize(prev))
						if off > math.MaxInt64-ps {
							off = -1
							break
						}
						off += ps
					}
				}
				if off < 0 {
					lastOffValid = false
					continue
				}
				if int64(sz) <= math.MaxInt64-off {
					lastChunkNr = chunkNr
					lastSampleNr = int(nr)
					lastSampleEndOff = off + int64(sz)
					lastOffValid = true
				} else {
					lastOffValid = false
				}
				if fileSize > 0 && (off > fileSize || int64(sz) > fileSize-off) {
					continue
				}
				if sz > maxSampleBytes {
					continue
				}
				var buf []byte
				if sz > 0 {
					if r == nil {
						continue
					}
					if cap(scratch) < int(sz) {
						scratch = make([]byte, sz)
					}
					buf = scratch[:sz]
					if _, err := r.Seek(off, io.SeekStart); err != nil {
						continue
					}
					if _, err := io.ReadFull(r, buf); err != nil {
						continue
					}
				}
				emitted++
				fn(dts+cto, dur, buf, false)
			}
			if emitted > 0 {
				return
			}
		}
	}

	// Fragmented MP4 samples from moof/mdat segments.
	if trak.Tkhd == nil {
		return
	}
	trackID := trak.Tkhd.TrackID
	trex := findTrex(f.Moov, trackID)
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			forEachFragmentTrackSample(frag, trackID, trex, r, fileSize, &scratch, func(pts int64, dur uint32, data []byte) {
				fn(pts, dur, data, true)
			})
		}
	}
}

func forEachFragmentTrackSample(frag *mp4ff.Fragment, trackID uint32, trex *mp4ff.TrexBox, r io.ReadSeeker, fileSize int64, scratch *[]byte, fn func(pts int64, dur uint32, data []byte)) {
	if frag == nil || frag.Moof == nil || frag.Mdat == nil {
		return
	}
	var target *mp4ff.TrafBox
	for _, tf := range frag.Moof.Trafs {
		if tf.Tfhd != nil && tf.Tfhd.TrackID == trackID {
			target = tf
			break
		}
	}
	if target == nil || target.Tfhd == nil {
		return
	}

	if frag.Moof.StartPos > math.MaxInt64 {
		return
	}
	moofStart := int64(frag.Moof.StartPos)
	mdatHdr := uint64(frag.Mdat.HeaderSize())
	if frag.Mdat.StartPos > math.MaxInt64 || mdatHdr > math.MaxInt64-frag.Mdat.StartPos {
		return
	}
	mdatPayloadStart := int64(frag.Mdat.StartPos + mdatHdr)

	var baseOff int64
	switch {
	case target.Tfhd.HasBaseDataOffset():
		if target.Tfhd.BaseDataOffset > math.MaxInt64 {
			return
		}
		baseOff = int64(target.Tfhd.BaseDataOffset)
	default:
		baseOff = moofStart
	}

	var dts int64
	if target.Tfdt != nil {
		bdt := target.Tfdt.BaseMediaDecodeTime()
		if bdt > math.MaxInt64 {
			dts = math.MaxInt64
		} else {
			dts = int64(bdt)
		}
	}

	var localScratch []byte
	if scratch == nil {
		scratch = &localScratch
	}

	curAbs := baseOff
	curValid := true
	for _, trun := range target.Truns {
		if trun.HasDataOffset() {
			doff := int64(trun.DataOffset)
			if (doff > 0 && baseOff > math.MaxInt64-doff) || (doff < 0 && baseOff < math.MinInt64-doff) {
				curValid = false
			} else {
				curAbs = baseOff + doff
				curValid = curAbs >= 0
			}
		}
		trun.AddSampleDefaultValues(target.Tfhd, trex)
		for _, smp := range trun.GetSamples() {
			var cto int64
			if trun.HasSampleCompositionTimeOffset() {
				if trun.Version == 0 {
					cto = int64(uint32(smp.CompositionTimeOffset))
				} else {
					cto = int64(smp.CompositionTimeOffset)
				}
			}
			var data []byte
			sz := int64(smp.Size)
			if curValid && smp.Size > 0 {
				if len(frag.Mdat.Data) > 0 {
					if curAbs >= mdatPayloadStart {
						rel := curAbs - mdatPayloadStart
						mdatLen := int64(len(frag.Mdat.Data))
						if rel <= mdatLen && sz <= mdatLen-rel {
							data = frag.Mdat.Data[rel : rel+sz]
						}
					}
				} else if r != nil && curAbs >= 0 && smp.Size <= maxSampleBytes && (fileSize <= 0 || (curAbs <= fileSize && sz <= fileSize-curAbs)) {
					if cap(*scratch) < int(smp.Size) {
						*scratch = make([]byte, smp.Size)
					}
					buf := (*scratch)[:smp.Size]
					if _, err := r.Seek(curAbs, io.SeekStart); err == nil {
						if _, err := io.ReadFull(r, buf); err == nil {
							data = buf
						}
					}
				}
			}
			var pts int64
			if cto > 0 && dts > math.MaxInt64-cto {
				pts = math.MaxInt64
			} else if cto < 0 && dts < math.MinInt64-cto {
				pts = math.MinInt64
			} else {
				pts = dts + cto
			}
			fn(pts, smp.Dur, data)
			if int64(smp.Dur) <= math.MaxInt64-dts {
				dts += int64(smp.Dur)
			} else {
				dts = math.MaxInt64
			}
			if curValid {
				if sz > math.MaxInt64-curAbs {
					curValid = false
				} else {
					curAbs += sz
				}
			}
		}
	}
}

func decodeStandaloneFragments(data []byte) ([]*mp4ff.Fragment, error) {
	var out []*mp4ff.Fragment
	var cur *mp4ff.Fragment
	pos := uint64(0)
	for pos < uint64(len(data)) {
		hdr, err := mp4ff.DecodeHeader(bytes.NewReader(data[pos:]))
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Size < uint64(hdr.Hdrlen) || hdr.Size > uint64(len(data))-pos {
			break
		}
		boxEnd := pos + hdr.Size
		switch hdr.Name {
		case "moof":
			box, err := mp4ff.DecodeBox(pos, bytes.NewReader(data[pos:boxEnd]))
			if err != nil {
				return nil, err
			}
			if moof, ok := box.(*mp4ff.MoofBox); ok {
				cur = mp4ff.NewFragment()
				cur.AddChild(moof)
			}
		case "mdat":
			if cur != nil {
				mdat := &mp4ff.MdatBox{
					StartPos:  pos,
					LargeSize: hdr.Hdrlen > 8,
					Data:      data[pos+uint64(hdr.Hdrlen) : boxEnd],
				}
				cur.AddChild(mdat)
				out = append(out, cur)
				cur = nil
			}
		}
		pos = boxEnd
	}
	return out, nil
}

func chunkOffset(stbl *mp4ff.StblBox, chunkNr int) (uint64, error) {
	if stbl.Stco != nil {
		off, err := stbl.Stco.GetOffset(chunkNr)
		return uint64(off), err
	}
	if stbl.Co64 != nil {
		return stbl.Co64.GetOffset(chunkNr)
	}
	return 0, errors.New("missing stco/co64")
}

func findTrex(moov *mp4ff.MoovBox, trackID uint32) *mp4ff.TrexBox {
	if moov == nil || moov.Mvex == nil {
		return nil
	}
	for _, trex := range moov.Mvex.Trexs {
		if trex.TrackID == trackID {
			return trex
		}
	}
	return nil
}

func trakHandler(trak *mp4ff.TrakBox) string {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Hdlr == nil {
		return ""
	}
	return trak.Mdia.Hdlr.HandlerType
}

func trakTimescale(trak *mp4ff.TrakBox) uint32 {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil {
		return 0
	}
	return trak.Mdia.Mdhd.Timescale
}

func trakLanguage(trak *mp4ff.TrakBox) string {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil {
		return ""
	}
	return trak.Mdia.Mdhd.GetLanguage()
}

func trakName(trak *mp4ff.TrakBox, lang string) string {
	if trak != nil && trak.Mdia != nil && trak.Mdia.Hdlr != nil {
		n := strings.TrimSpace(trak.Mdia.Hdlr.Name)
		if n != "" && !strings.EqualFold(n, "Core Media Closed Caption") &&
			!strings.EqualFold(n, "Core Media Video") && !strings.EqualFold(n, "SubtitleHandler") {
			return n
		}
	}
	switch strings.ToLower(lang) {
	case "en", "eng":
		return "English"
	case "ja", "jpn":
		return "Japanese"
	case "zh", "zho", "chi":
		return "Chinese"
	case "ko", "kor":
		return "Korean"
	case "es", "spa":
		return "Spanish"
	case "fr", "fra", "fre":
		return "French"
	case "de", "deu", "ger":
		return "German"
	default:
		if lang != "" && lang != "und" {
			return strings.ToUpper(lang)
		}
		return "Closed Captions"
	}
}

func trakHasSampleEntry(trak *mp4ff.TrakBox, fourcc string) bool {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Minf == nil ||
		trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
		return false
	}
	for _, c := range trak.Mdia.Minf.Stbl.Stsd.Children {
		if c.Type() == fourcc {
			return true
		}
	}
	return false
}

func videoTrackNALInfo(trak *mp4ff.TrakBox) (isHEVC bool, nalLenSize int, ok bool) {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Minf == nil ||
		trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
		return false, 0, false
	}
	for _, c := range trak.Mdia.Minf.Stbl.Stsd.Children {
		vse, isVSE := c.(*mp4ff.VisualSampleEntryBox)
		if !isVSE {
			continue
		}
		switch vse.Type() {
		case "avc1", "avc3":
			return false, 4, true
		case "hvc1", "hev1", "dvh1", "dvhe":
			nl := 4
			if vse.HvcC != nil && vse.HvcC.DecConfRec.LengthSizeMinusOne <= 3 {
				nl = int(vse.HvcC.DecConfRec.LengthSizeMinusOne) + 1
			}
			return true, nl, true
		}
	}
	return false, 0, false
}

func normalizeMP4Lang(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	switch l {
	case "eng":
		return "en"
	case "jpn":
		return "ja"
	case "zho", "chi":
		return "zh"
	case "kor":
		return "ko"
	case "spa":
		return "es"
	case "fra", "fre":
		return "fr"
	case "deu", "ger":
		return "de"
	case "", "und":
		return "en"
	default:
		return l
	}
}

func ticksToDuration(ticks int64, timescale uint32) time.Duration {
	if ticks <= 0 || timescale == 0 {
		return 0
	}
	ns := float64(ticks) / float64(timescale) * float64(time.Second)
	if math.IsNaN(ns) || math.IsInf(ns, 0) || ns <= 0 {
		return 0
	}
	if ns >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ns)
}
