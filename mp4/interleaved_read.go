package mp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const (
	// maxInterleavedSamples caps the maximum number of samples per track to
	// guard against malformed stsz/trun counts triggering unbounded allocation.
	// 50M samples covers >230 hours of 60fps video or >290 hours of 48kHz AAC.
	maxInterleavedSamples = 50_000_000
)

// mediaSample is a compact per-sample index record extracted during Pass 1
// without buffering sample payload bytes in memory.
type mediaSample struct {
	Offset    int64  // absolute byte offset in the source io.ReadSeeker
	Size      uint32 // sample payload size in bytes
	Duration  uint32 // sample duration in track mdhd timescale
	CTS       int64  // composition time offset in track mdhd timescale
	DescIndex uint32 // 1-based stsd sample description index
	IsSync    bool   // true for IDR / sync sample
}

type parsedTkhd struct {
	TrackID          uint32
	CreationTime     uint64
	ModificationTime uint64
	Duration         uint64
	Layer            int16
	AlternateGroup   int16
	Volume           uint16
	Matrix           [36]byte
	Width            uint32 // 16.16 fixed-point
	Height           uint32 // 16.16 fixed-point
}

type parsedMdhd struct {
	CreationTime     uint64
	ModificationTime uint64
	Timescale        uint32
	Duration         uint64
	Language         uint16 // packed ISO-639-2/T 3x5-bit language code
}

type parsedElstEntry struct {
	SegmentDuration   uint64
	MediaTime         int64
	MediaRateInteger  int16
	MediaRateFraction int16
}

type sampleGroupKey struct {
	groupingType string
	param        uint32
}

type parsedTrack struct {
	HandlerType     string // "vide" or "soun"
	Codec           string // primary stsd entry fourCC (e.g. "avc1", "hvc1", "dvh1", "mp4a", "ec-3", "alac")
	StsdEntryCount  uint32 // entry_count declared in stsd
	MovieTimescale  uint32 // source mvhd timescale (for rescaling elst segment_duration)
	Tkhd            parsedTkhd
	Mdhd            parsedMdhd
	HdlrRaw         []byte // verbatim hdlr box
	MediaHdrRaw     []byte // verbatim vmhd or smhd box
	DinfRaw         []byte // verbatim dinf box (optional)
	StsdRaw         []byte // verbatim stsd box (preserves avcC/hvcC/dvcC/dvvC/colr/pasp/btrt/esds/dec3/dac3/alac)
	UdtaRaws        [][]byte
	Elst            []parsedElstEntry
	HasElst         bool
	HasCtts         bool
	AllSync         bool // true when every sample is a sync sample (stss omitted per ISO 14496-12)
	FirstTFDT       uint64
	HasTFDT         bool
	Samples         []mediaSample
	TotalDuration   uint64 // sum of sample decode durations in mdhd timescale
	PresentationEnd uint64 // max(dts + cts + dur) in mdhd timescale (>= TotalDuration)
	TotalBytes      uint64

	// Preserved non-encryption sample groups (e.g. audio "roll").
	SampleGroupOrder []*sampleGroupState
}

type sourceBoxSpan struct {
	typ        string
	start      int64
	size       int64
	headerSize int64
}

type payloadRange struct {
	start int64
	end   int64
}

func insideAnyRange(ranges []payloadRange, off int64, size uint32) bool {
	if off < 0 {
		return false
	}
	sz := int64(size)
	for _, r := range ranges {
		if off >= r.start && off <= r.end && sz <= r.end-off {
			return true
		}
	}
	return false
}

// checkedMulDivRound computes round(val * num / den) in 128-bit arithmetic and
// returns an error instead of panicking if the quotient overflows uint64.
func checkedMulDivRound(val, num, den uint64) (uint64, error) {
	if den == 0 {
		return 0, errors.New("mp4: division by zero in timescale conversion")
	}
	if num == den || val == 0 {
		return val, nil
	}
	hi, lo := bits.Mul64(val, num)
	if hi >= den {
		return 0, fmt.Errorf("mp4: timescale conversion overflow (%d * %d / %d)", val, num, den)
	}
	q, r := bits.Div64(hi, lo, den)
	if r >= (den+1)/2 {
		if q == math.MaxUint64 {
			return 0, fmt.Errorf("mp4: timescale conversion rounding overflow (%d * %d / %d)", val, num, den)
		}
		q++
	}
	return q, nil
}

// readSourceTrack scans src (which may be a progressive MP4 or fragmented fMP4)
// and extracts metadata plus per-sample file offsets for the first track
// matching wantHandler ("vide" or "soun"). Media payload bytes in mdat boxes
// are skipped via Seek rather than read into memory.
func readSourceTrack(src io.ReadSeeker, wantHandler string) (*parsedTrack, error) {
	if src == nil {
		return nil, fmt.Errorf("mp4: nil %s source", wantHandler)
	}
	fileSize, err := src.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, fmt.Errorf("mp4: seek %s source end: %w", wantHandler, err)
	}
	if fileSize < 8 {
		return nil, fmt.Errorf("mp4: %s source too small (%d bytes)", wantHandler, fileSize)
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("mp4: seek %s source start: %w", wantHandler, err)
	}

	var (
		moovSpan   *sourceBoxSpan
		moofSpans  []sourceBoxSpan
		mdatRanges []payloadRange
		allBoxes   []sourceBoxSpan
	)

	for offset := int64(0); offset < fileSize; {
		if fileSize-offset < 8 {
			return nil, fmt.Errorf("mp4: %s source truncated top-level box header at %d", wantHandler, offset)
		}
		var hdr [16]byte
		if _, err := io.ReadFull(src, hdr[:8]); err != nil {
			return nil, fmt.Errorf("mp4: read %s box header at %d: %w", wantHandler, offset, err)
		}
		rawSize := binary.BigEndian.Uint32(hdr[0:4])
		typ := string(hdr[4:8])
		var (
			size    int64
			hdrSize int64 = 8
		)
		switch rawSize {
		case 0:
			size = fileSize - offset
		case 1:
			if fileSize-offset < 16 {
				return nil, fmt.Errorf("mp4: %s source truncated 64-bit box header at %d", wantHandler, offset)
			}
			if _, err := io.ReadFull(src, hdr[8:16]); err != nil {
				return nil, fmt.Errorf("mp4: read %s extended box header at %d: %w", wantHandler, offset, err)
			}
			ext := binary.BigEndian.Uint64(hdr[8:16])
			if ext < 16 || ext > uint64(fileSize-offset) {
				return nil, fmt.Errorf("mp4: %s source invalid extended box %q size %d at %d", wantHandler, typ, ext, offset)
			}
			size = int64(ext)
			hdrSize = 16
		default:
			if int64(rawSize) < 8 || int64(rawSize) > fileSize-offset {
				return nil, fmt.Errorf("mp4: %s source invalid box %q size %d at %d", wantHandler, typ, rawSize, offset)
			}
			size = int64(rawSize)
		}

		sp := sourceBoxSpan{
			typ:        typ,
			start:      offset,
			size:       size,
			headerSize: hdrSize,
		}
		allBoxes = append(allBoxes, sp)
		switch typ {
		case "moov":
			if moovSpan != nil {
				return nil, fmt.Errorf("mp4: %s source contains multiple moov boxes", wantHandler)
			}
			cp := sp
			moovSpan = &cp
		case "moof":
			moofSpans = append(moofSpans, sp)
		case "mdat":
			mdatRanges = append(mdatRanges, payloadRange{
				start: offset + hdrSize,
				end:   offset + size,
			})
		}

		offset += size
		if offset < fileSize {
			if _, err := src.Seek(offset, io.SeekStart); err != nil {
				return nil, fmt.Errorf("mp4: seek %s source to %d: %w", wantHandler, offset, err)
			}
		}
	}

	if moovSpan == nil {
		return nil, fmt.Errorf("mp4: %s source missing moov box", wantHandler)
	}
	if moovSpan.size > maxHeadReserveBytes*4 {
		return nil, fmt.Errorf("mp4: %s source moov box too large (%d bytes)", wantHandler, moovSpan.size)
	}

	moovBytes := make([]byte, moovSpan.size)
	if _, err := src.Seek(moovSpan.start, io.SeekStart); err != nil {
		return nil, fmt.Errorf("mp4: seek %s moov: %w", wantHandler, err)
	}
	if _, err := io.ReadFull(src, moovBytes); err != nil {
		return nil, fmt.Errorf("mp4: read %s moov: %w", wantHandler, err)
	}

	track, trexsByID, sgMap, err := parseMoovTrack(moovBytes, wantHandler)
	if err != nil {
		return nil, err
	}

	// If fragmented, index all moof/mdat fragments matching track.Tkhd.TrackID.
	if len(moofSpans) > 0 {
		if err := indexFragmentedSamples(src, allBoxes, mdatRanges, track, trexsByID, sgMap); err != nil {
			return nil, err
		}
	}

	if len(track.Samples) == 0 {
		return nil, fmt.Errorf("mp4: %s track contains no samples", wantHandler)
	}

	// Validate sample bounds against mdat ranges, description indices, and compute
	// decode duration and presentation timeline end.
	var (
		totalDur   uint64
		presEnd    uint64
		totalBytes uint64
		allSync    = true
		hasCtts    = false
	)
	for i := range track.Samples {
		s := &track.Samples[i]
		if s.DescIndex < 1 || s.DescIndex > track.StsdEntryCount {
			return nil, fmt.Errorf("mp4: %s sample %d has out-of-range sample_description_index %d (stsd count %d)",
				wantHandler, i, s.DescIndex, track.StsdEntryCount)
		}
		if s.Offset < 0 || int64(s.Size) > fileSize-s.Offset {
			return nil, fmt.Errorf("mp4: %s sample %d (offset=%d size=%d) exceeds source size %d",
				wantHandler, i, s.Offset, s.Size, fileSize)
		}
		if s.Size > 0 && !insideAnyRange(mdatRanges, s.Offset, s.Size) {
			return nil, fmt.Errorf("mp4: %s sample %d (offset=%d size=%d) lies outside mdat payload",
				wantHandler, i, s.Offset, s.Size)
		}

		// Compute composition end: dts + cts + dur.
		var ptsEnd uint64
		if s.CTS >= 0 {
			uCTS := uint64(s.CTS)
			if totalDur > math.MaxUint64-uCTS || totalDur+uCTS > math.MaxUint64-uint64(s.Duration) {
				return nil, fmt.Errorf("mp4: %s presentation timestamp overflow at sample %d", wantHandler, i)
			}
			ptsEnd = totalDur + uCTS + uint64(s.Duration)
		} else {
			absNeg := uint64(-s.CTS)
			if totalDur+uint64(s.Duration) > absNeg {
				ptsEnd = totalDur + uint64(s.Duration) - absNeg
			}
		}
		if ptsEnd > presEnd {
			presEnd = ptsEnd
		}

		if totalDur > math.MaxUint64-uint64(s.Duration) {
			return nil, fmt.Errorf("mp4: %s total duration overflow at sample %d", wantHandler, i)
		}
		totalDur += uint64(s.Duration)

		if totalBytes > math.MaxUint64-uint64(s.Size) {
			return nil, fmt.Errorf("mp4: %s total byte size overflow at sample %d", wantHandler, i)
		}
		totalBytes += uint64(s.Size)

		if !s.IsSync {
			allSync = false
		}
		if s.CTS != 0 {
			hasCtts = true
		}
	}
	if totalDur == 0 {
		return nil, fmt.Errorf("mp4: %s track has zero total duration", wantHandler)
	}
	if presEnd < totalDur {
		presEnd = totalDur
	}
	track.TotalDuration = totalDur
	track.PresentationEnd = presEnd
	track.TotalBytes = totalBytes
	track.AllSync = allSync
	track.HasCtts = hasCtts

	return track, nil
}

func parseMoovTrack(moov []byte, wantHandler string) (*parsedTrack, map[uint32]*mp4ff.TrexBox, map[sampleGroupKey]*sampleGroupState, error) {
	if len(moov) < 8 || string(moov[4:8]) != "moov" {
		return nil, nil, nil, errors.New("mp4: invalid moov box")
	}
	_, moovEnd, moovHdr, err := nextMP4Box(moov, 0, len(moov))
	if err != nil || moovEnd != len(moov) {
		return nil, nil, nil, errors.New("mp4: malformed moov box")
	}

	var (
		movieTimescale uint32
		trexsByID      = make(map[uint32]*mp4ff.TrexBox, 2)
		trakSlices     [][]byte
	)

	for off := moovHdr; off < moovEnd; {
		typ, end, hdr, err := nextMP4Box(moov, off, moovEnd)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("mp4: parse moov child: %w", err)
		}
		switch typ {
		case "mvhd":
			ts, err := parseMvhdTimescale(moov[off+hdr : end])
			if err != nil {
				return nil, nil, nil, fmt.Errorf("mp4: parse mvhd: %w", err)
			}
			movieTimescale = ts
		case "trak":
			trakSlices = append(trakSlices, moov[off:end])
		case "mvex":
			parsed, err := parseMvexTrexs(moov[off:end])
			if err != nil {
				return nil, nil, nil, fmt.Errorf("mp4: parse mvex: %w", err)
			}
			for _, tx := range parsed {
				trexsByID[tx.TrackID] = tx
			}
		}
		off = end
	}

	for _, trakRaw := range trakSlices {
		track, sgMap, matched, err := tryParseTrak(trakRaw, wantHandler, movieTimescale)
		if err != nil {
			return nil, nil, nil, err
		}
		if !matched {
			continue
		}
		return track, trexsByID, sgMap, nil
	}

	return nil, nil, nil, fmt.Errorf("mp4: no %q track found in moov", wantHandler)
}

func parseMvhdTimescale(payload []byte) (uint32, error) {
	if len(payload) < 20 {
		return 0, errors.New("mvhd too short")
	}
	ver := payload[0]
	if ver == 0 {
		if len(payload) < 16 {
			return 0, errors.New("mvhd v0 too short")
		}
		return binary.BigEndian.Uint32(payload[12:16]), nil
	}
	if ver == 1 {
		if len(payload) < 24 {
			return 0, errors.New("mvhd v1 too short")
		}
		return binary.BigEndian.Uint32(payload[20:24]), nil
	}
	return 0, fmt.Errorf("unsupported mvhd version %d", ver)
}

func parseMvexTrexs(mvexRaw []byte) ([]*mp4ff.TrexBox, error) {
	box, err := mp4ff.DecodeBox(0, bytes.NewReader(mvexRaw))
	if err != nil {
		return nil, err
	}
	mvex, ok := box.(*mp4ff.MvexBox)
	if !ok {
		return nil, nil
	}
	return mvex.Trexs, nil
}

func tryParseTrak(trakRaw []byte, wantHandler string, movieTimescale uint32) (*parsedTrack, map[sampleGroupKey]*sampleGroupState, bool, error) {
	_, trakEnd, trakHdr, err := nextMP4Box(trakRaw, 0, len(trakRaw))
	if err != nil {
		return nil, nil, false, err
	}

	var (
		tkhdRaw  []byte
		edtsRaw  []byte
		mdiaRaw  []byte
		udtaRaws [][]byte
	)

	for off := trakHdr; off < trakEnd; {
		typ, end, _, err := nextMP4Box(trakRaw, off, trakEnd)
		if err != nil {
			return nil, nil, false, err
		}
		switch typ {
		case "tkhd":
			tkhdRaw = trakRaw[off:end]
		case "edts":
			edtsRaw = trakRaw[off:end]
		case "mdia":
			mdiaRaw = trakRaw[off:end]
		case "udta":
			udtaRaws = append(udtaRaws, bytes.Clone(trakRaw[off:end]))
		}
		off = end
	}
	if len(mdiaRaw) == 0 || len(tkhdRaw) == 0 {
		return nil, nil, false, nil
	}

	_, mdiaEnd, mdiaHdr, err := nextMP4Box(mdiaRaw, 0, len(mdiaRaw))
	if err != nil {
		return nil, nil, false, err
	}
	var (
		mdhdRaw []byte
		hdlrRaw []byte
		minfRaw []byte
	)
	for off := mdiaHdr; off < mdiaEnd; {
		typ, end, _, err := nextMP4Box(mdiaRaw, off, mdiaEnd)
		if err != nil {
			return nil, nil, false, err
		}
		switch typ {
		case "mdhd":
			mdhdRaw = mdiaRaw[off:end]
		case "hdlr":
			hdlrRaw = mdiaRaw[off:end]
		case "minf":
			minfRaw = mdiaRaw[off:end]
		}
		off = end
	}
	if len(hdlrRaw) == 0 || len(mdhdRaw) == 0 || len(minfRaw) == 0 {
		return nil, nil, false, nil
	}

	handlerType, err := parseHdlrType(hdlrRaw)
	if err != nil {
		return nil, nil, false, err
	}
	if handlerType != wantHandler {
		return nil, nil, false, nil
	}

	tkhd, err := parseTkhdBox(tkhdRaw)
	if err != nil {
		return nil, nil, false, fmt.Errorf("mp4: parse %s tkhd: %w", wantHandler, err)
	}
	mdhd, err := parseMdhdBox(mdhdRaw)
	if err != nil {
		return nil, nil, false, fmt.Errorf("mp4: parse %s mdhd: %w", wantHandler, err)
	}
	if mdhd.Timescale == 0 {
		return nil, nil, false, fmt.Errorf("mp4: %s mdhd has zero timescale", wantHandler)
	}

	track := &parsedTrack{
		HandlerType:    handlerType,
		MovieTimescale: movieTimescale,
		Tkhd:           tkhd,
		Mdhd:           mdhd,
		HdlrRaw:        bytes.Clone(hdlrRaw),
		UdtaRaws:       udtaRaws,
	}

	if len(edtsRaw) > 0 {
		entries, hasElst, err := parseEdtsBox(edtsRaw)
		if err != nil {
			return nil, nil, false, fmt.Errorf("mp4: parse %s edts: %w", wantHandler, err)
		}
		track.Elst = entries
		track.HasElst = hasElst
	}

	// Parse minf: vmhd/smhd, dinf, stbl.
	_, minfEnd, minfHdr, err := nextMP4Box(minfRaw, 0, len(minfRaw))
	if err != nil {
		return nil, nil, false, err
	}
	var stblRaw []byte
	for off := minfHdr; off < minfEnd; {
		typ, end, _, err := nextMP4Box(minfRaw, off, minfEnd)
		if err != nil {
			return nil, nil, false, err
		}
		switch typ {
		case "vmhd", "smhd":
			track.MediaHdrRaw = bytes.Clone(minfRaw[off:end])
		case "dinf":
			track.DinfRaw = bytes.Clone(minfRaw[off:end])
		case "stbl":
			stblRaw = minfRaw[off:end]
		}
		off = end
	}
	if len(stblRaw) == 0 {
		return nil, nil, false, fmt.Errorf("mp4: %s track missing stbl", wantHandler)
	}

	sgMap, err := parseStblBox(stblRaw, track)
	if err != nil {
		return nil, nil, false, fmt.Errorf("mp4: parse %s stbl: %w", wantHandler, err)
	}

	return track, sgMap, true, nil
}

func parseHdlrType(hdlrRaw []byte) (string, error) {
	_, end, hdr, err := nextMP4Box(hdlrRaw, 0, len(hdlrRaw))
	if err != nil {
		return "", err
	}
	// FullBox header(4) + pre_defined(4) + handler_type(4)
	if hdr+12 > end {
		return "", errors.New("hdlr box too short")
	}
	return string(hdlrRaw[hdr+8 : hdr+12]), nil
}

func parseTkhdBox(raw []byte) (parsedTkhd, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return parsedTkhd{}, err
	}
	p := raw[hdr:end]
	if len(p) < 84 {
		return parsedTkhd{}, errors.New("tkhd too short")
	}
	ver := p[0]
	var out parsedTkhd
	var off int
	switch ver {
	case 0:
		out.CreationTime = uint64(binary.BigEndian.Uint32(p[4:8]))
		out.ModificationTime = uint64(binary.BigEndian.Uint32(p[8:12]))
		out.TrackID = binary.BigEndian.Uint32(p[12:16])
		out.Duration = uint64(binary.BigEndian.Uint32(p[20:24]))
		off = 24
	case 1:
		if len(p) < 96 {
			return parsedTkhd{}, errors.New("tkhd v1 too short")
		}
		out.CreationTime = binary.BigEndian.Uint64(p[4:12])
		out.ModificationTime = binary.BigEndian.Uint64(p[12:20])
		out.TrackID = binary.BigEndian.Uint32(p[20:24])
		out.Duration = binary.BigEndian.Uint64(p[28:36])
		off = 36
	default:
		return parsedTkhd{}, fmt.Errorf("unsupported tkhd version %d", ver)
	}
	if off+60 > len(p) {
		return parsedTkhd{}, errors.New("tkhd truncated")
	}
	out.Layer = int16(binary.BigEndian.Uint16(p[off+8 : off+10]))
	out.AlternateGroup = int16(binary.BigEndian.Uint16(p[off+10 : off+12]))
	out.Volume = binary.BigEndian.Uint16(p[off+12 : off+14])
	copy(out.Matrix[:], p[off+16:off+52])
	out.Width = binary.BigEndian.Uint32(p[off+52 : off+56])
	out.Height = binary.BigEndian.Uint32(p[off+56 : off+60])
	return out, nil
}

func parseMdhdBox(raw []byte) (parsedMdhd, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return parsedMdhd{}, err
	}
	p := raw[hdr:end]
	if len(p) < 24 {
		return parsedMdhd{}, errors.New("mdhd too short")
	}
	ver := p[0]
	var out parsedMdhd
	switch ver {
	case 0:
		out.CreationTime = uint64(binary.BigEndian.Uint32(p[4:8]))
		out.ModificationTime = uint64(binary.BigEndian.Uint32(p[8:12]))
		out.Timescale = binary.BigEndian.Uint32(p[12:16])
		out.Duration = uint64(binary.BigEndian.Uint32(p[16:20]))
		out.Language = binary.BigEndian.Uint16(p[20:22])
	case 1:
		if len(p) < 36 {
			return parsedMdhd{}, errors.New("mdhd v1 too short")
		}
		out.CreationTime = binary.BigEndian.Uint64(p[4:12])
		out.ModificationTime = binary.BigEndian.Uint64(p[12:20])
		out.Timescale = binary.BigEndian.Uint32(p[20:24])
		out.Duration = binary.BigEndian.Uint64(p[24:32])
		out.Language = binary.BigEndian.Uint16(p[32:34])
	default:
		return parsedMdhd{}, fmt.Errorf("unsupported mdhd version %d", ver)
	}
	return out, nil
}

func parseEdtsBox(raw []byte) ([]parsedElstEntry, bool, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, false, err
	}
	a, b, elstHdr, ok, err := findMP4ChildBox(raw, hdr, end, "elst")
	if err != nil || !ok {
		return nil, false, err
	}
	p := raw[a+elstHdr : b]
	if len(p) < 8 {
		return nil, false, errors.New("elst too short")
	}
	ver := p[0]
	var entrySize int64
	switch ver {
	case 0:
		entrySize = 12
	case 1:
		entrySize = 20
	default:
		return nil, false, fmt.Errorf("unsupported elst version %d", ver)
	}
	count := binary.BigEndian.Uint32(p[4:8])
	if count == 0 {
		return nil, false, nil
	}
	if int64(count)*entrySize > int64(len(p)-8) {
		return nil, false, errors.New("elst truncated")
	}
	entries := make([]parsedElstEntry, 0, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		var e parsedElstEntry
		if ver == 0 {
			e.SegmentDuration = uint64(binary.BigEndian.Uint32(p[off : off+4]))
			e.MediaTime = int64(int32(binary.BigEndian.Uint32(p[off+4 : off+8])))
			e.MediaRateInteger = int16(binary.BigEndian.Uint16(p[off+8 : off+10]))
			e.MediaRateFraction = int16(binary.BigEndian.Uint16(p[off+10 : off+12]))
			off += 12
		} else {
			e.SegmentDuration = binary.BigEndian.Uint64(p[off : off+8])
			e.MediaTime = int64(binary.BigEndian.Uint64(p[off+8 : off+16]))
			e.MediaRateInteger = int16(binary.BigEndian.Uint16(p[off+16 : off+18]))
			e.MediaRateFraction = int16(binary.BigEndian.Uint16(p[off+18 : off+20]))
			off += 20
		}
		entries = append(entries, e)
	}
	return entries, true, nil
}

func parseStblBox(stblRaw []byte, track *parsedTrack) (map[sampleGroupKey]*sampleGroupState, error) {
	_, stblEnd, stblHdr, err := nextMP4Box(stblRaw, 0, len(stblRaw))
	if err != nil {
		return nil, err
	}

	var (
		stsdRaw []byte
		sttsRaw []byte
		cttsRaw []byte
		stssRaw []byte
		stscRaw []byte
		stszRaw []byte
		stcoRaw []byte
		co64Raw []byte
		sgpdBox []*mp4ff.SgpdBox
		sbgpBox []*mp4ff.SbgpBox
	)

	for off := stblHdr; off < stblEnd; {
		typ, end, _, err := nextMP4Box(stblRaw, off, stblEnd)
		if err != nil {
			return nil, err
		}
		child := stblRaw[off:end]
		switch typ {
		case "stsd":
			stsdRaw = child
		case "stts":
			sttsRaw = child
		case "ctts":
			cttsRaw = child
		case "stss":
			stssRaw = child
		case "stsc":
			stscRaw = child
		case "stsz":
			stszRaw = child
		case "stco":
			stcoRaw = child
		case "co64":
			co64Raw = child
		case "sgpd":
			box, err := mp4ff.DecodeBox(0, bytes.NewReader(child))
			if err != nil {
				return nil, fmt.Errorf("decode sgpd: %w", err)
			}
			if sgpd, ok := box.(*mp4ff.SgpdBox); ok && !isEncryptionGroupingType(sgpd.GroupingType) {
				sgpdBox = append(sgpdBox, sgpd)
			}
		case "sbgp":
			box, err := mp4ff.DecodeBox(0, bytes.NewReader(child))
			if err != nil {
				return nil, fmt.Errorf("decode sbgp: %w", err)
			}
			if sbgp, ok := box.(*mp4ff.SbgpBox); ok && !isEncryptionGroupingType(sbgp.GroupingType) {
				sbgpBox = append(sbgpBox, sbgp)
			}
		}
		off = end
	}

	if len(stsdRaw) == 0 {
		return nil, errors.New("missing stsd")
	}
	_, _, stsdHdr, err := nextMP4Box(stsdRaw, 0, len(stsdRaw))
	if err != nil {
		return nil, err
	}
	encrypted, err := stsdHasEncryptedEntry(stsdRaw, stsdHdr)
	if err != nil {
		return nil, fmt.Errorf("inspect stsd: %w", err)
	}
	if encrypted {
		return nil, errors.New("encrypted sample entry (enca/encv/sinf) is not supported; decrypt input first")
	}

	codec, entryCount, err := inspectStsdHeader(stsdRaw, stsdHdr)
	if err != nil {
		return nil, err
	}
	track.Codec = codec
	track.StsdEntryCount = entryCount
	track.StsdRaw = bytes.Clone(stsdRaw)

	// Normalize ALAC AudioSampleEntry fixed header fields only when Apple's fMP4
	// init declared placeholder values (16-bit / 1 Hz for >65535 Hz), patching
	// only the 2+2 header bytes in place to keep all child atoms verbatim.
	if track.HandlerType == "soun" && codec == "alac" {
		if err := normalizeALACStsdInPlace(track.StsdRaw, stsdHdr); err != nil {
			return nil, fmt.Errorf("normalize alac stsd: %w", err)
		}
	}

	// Preserve non-encryption sample groups from stbl keyed by (groupingType, param).
	var sgMap map[sampleGroupKey]*sampleGroupState
	if len(sgpdBox) > 0 || len(sbgpBox) > 0 {
		sgMap = make(map[sampleGroupKey]*sampleGroupState, len(sgpdBox)+len(sbgpBox))
		for _, sgpd := range sgpdBox {
			st, err := newSampleGroupStateFromInit(sgpd)
			if err != nil {
				return nil, fmt.Errorf("init sgpd %q: %w", sgpd.GroupingType, err)
			}
			key := sampleGroupKey{groupingType: st.groupingType, param: 0}
			sgMap[key] = st
			track.SampleGroupOrder = append(track.SampleGroupOrder, st)
		}
		for _, sbgp := range sbgpBox {
			if len(sbgp.SampleCounts) == 0 {
				continue
			}
			if len(sbgp.SampleCounts) != len(sbgp.GroupDescriptionIndices) {
				return nil, fmt.Errorf("malformed stbl sbgp %q count mismatch", sbgp.GroupingType)
			}
			key := sampleGroupKey{groupingType: sbgp.GroupingType, param: sbgp.GroupingTypeParameter}
			st := sgMap[key]
			if st == nil {
				st = newSampleGroupState(sbgp.GroupingType, 1, 0)
				sgMap[key] = st
				track.SampleGroupOrder = append(track.SampleGroupOrder, st)
			}
			st.hasSbgp = true
			st.sbgpVersion = sbgp.Version
			st.sbgpFlags = sbgp.Flags
			st.sbgpParam = sbgp.GroupingTypeParameter
			for i := range sbgp.SampleCounts {
				st.appendRun(uint64(sbgp.SampleCounts[i]), sbgp.GroupDescriptionIndices[i])
			}
		}
	}

	// Parse progressive sample table if stsz lists samples.
	if len(stszRaw) == 0 {
		return sgMap, nil
	}
	sizes, err := parseStszBox(stszRaw)
	if err != nil {
		return nil, fmt.Errorf("parse stsz: %w", err)
	}
	if len(sizes) == 0 {
		return sgMap, nil
	}

	durations, err := parseSttsBox(sttsRaw, len(sizes))
	if err != nil {
		return nil, fmt.Errorf("parse stts: %w", err)
	}
	var ctsOffsets []int64
	if len(cttsRaw) > 0 {
		ctsOffsets, err = parseCttsBox(cttsRaw, len(sizes))
		if err != nil {
			return nil, fmt.Errorf("parse ctts: %w", err)
		}
	}
	var syncSet map[uint32]bool
	if len(stssRaw) > 0 {
		syncSet, err = parseStssBox(stssRaw)
		if err != nil {
			return nil, fmt.Errorf("parse stss: %w", err)
		}
	}
	var chunkOffsets []uint64
	switch {
	case len(co64Raw) > 0:
		chunkOffsets, err = parseCo64Box(co64Raw)
	case len(stcoRaw) > 0:
		chunkOffsets, err = parseStcoBox(stcoRaw)
	default:
		return nil, errors.New("stbl has samples but neither stco nor co64")
	}
	if err != nil {
		return nil, fmt.Errorf("parse chunk offsets: %w", err)
	}
	if len(chunkOffsets) == 0 {
		return nil, errors.New("stco/co64 has zero chunks")
	}
	stscEntries, err := parseStscBox(stscRaw)
	if err != nil {
		return nil, fmt.Errorf("parse stsc: %w", err)
	}

	// Validate stsc completely before expanding to prevent out-of-bounds access or
	// silent sample-count mismatch.
	if stscEntries[0].firstChunk != 1 {
		return nil, fmt.Errorf("stsc first entry must start at chunk 1, got %d", stscEntries[0].firstChunk)
	}
	var totalPlaced uint64
	numChunks := uint32(len(chunkOffsets))
	for i, entry := range stscEntries {
		if entry.firstChunk == 0 || entry.firstChunk > numChunks {
			return nil, fmt.Errorf("stsc first_chunk %d out of range [1..%d]", entry.firstChunk, numChunks)
		}
		if i > 0 && entry.firstChunk <= stscEntries[i-1].firstChunk {
			return nil, errors.New("stsc first_chunk not strictly increasing")
		}
		if entry.samplesPerChunk == 0 {
			return nil, fmt.Errorf("stsc entry %d has zero samples_per_chunk", i)
		}
		if entry.sampleDescIndex < 1 || entry.sampleDescIndex > track.StsdEntryCount {
			return nil, fmt.Errorf("stsc entry %d sample_description_index %d out of range [1..%d]",
				i, entry.sampleDescIndex, track.StsdEntryCount)
		}
		lastChunk := numChunks
		if i+1 < len(stscEntries) {
			if stscEntries[i+1].firstChunk <= entry.firstChunk || stscEntries[i+1].firstChunk > numChunks {
				return nil, fmt.Errorf("stsc next first_chunk %d invalid for chunk count %d", stscEntries[i+1].firstChunk, numChunks)
			}
			lastChunk = stscEntries[i+1].firstChunk - 1
		}
		spanChunks := uint64(lastChunk-entry.firstChunk) + 1
		hi, prod := bits.Mul64(spanChunks, uint64(entry.samplesPerChunk))
		if hi != 0 || totalPlaced > math.MaxUint64-prod {
			return nil, errors.New("stsc sample count overflow")
		}
		totalPlaced += prod
	}
	if totalPlaced != uint64(len(sizes)) {
		return nil, fmt.Errorf("stsc/stco places %d samples, stsz lists %d", totalPlaced, len(sizes))
	}

	samples := make([]mediaSample, 0, len(sizes))
	sampleIdx := 0
	for i, entry := range stscEntries {
		lastChunk := numChunks
		if i+1 < len(stscEntries) {
			lastChunk = stscEntries[i+1].firstChunk - 1
		}
		for chunkNum := entry.firstChunk; chunkNum <= lastChunk; chunkNum++ {
			off := chunkOffsets[chunkNum-1]
			if off > math.MaxInt64 {
				return nil, fmt.Errorf("chunk offset %d overflows int64", off)
			}
			curOff := int64(off)
			for j := uint32(0); j < entry.samplesPerChunk; j++ {
				sz := sizes[sampleIdx]
				var cts int64
				if len(ctsOffsets) > sampleIdx {
					cts = ctsOffsets[sampleIdx]
				}
				isSync := syncSet == nil || syncSet[uint32(sampleIdx+1)]
				samples = append(samples, mediaSample{
					Offset:    curOff,
					Size:      sz,
					Duration:  durations[sampleIdx],
					CTS:       cts,
					DescIndex: entry.sampleDescIndex,
					IsSync:    isSync,
				})
				if int64(sz) > math.MaxInt64-curOff {
					return nil, fmt.Errorf("sample %d offset overflow", sampleIdx)
				}
				curOff += int64(sz)
				sampleIdx++
			}
		}
	}

	track.Samples = samples
	return sgMap, nil
}

func inspectStsdHeader(stsdRaw []byte, hdr int) (string, uint32, error) {
	cur := hdr + 8 // version/flags(4) + entry_count(4)
	if cur+8 > len(stsdRaw) {
		return "", 0, errors.New("stsd too short")
	}
	count := binary.BigEndian.Uint32(stsdRaw[cur-4 : cur])
	if count == 0 {
		return "", 0, errors.New("stsd has zero entries")
	}
	typ, _, _, err := nextMP4Box(stsdRaw, cur, len(stsdRaw))
	if err != nil {
		return "", 0, err
	}
	return typ, count, nil
}

// normalizeALACStsdInPlace patches only the 2-byte SampleSize and 2-byte
// SampleRate fixed fields inside an ALAC AudioSampleEntry when they disagree
// with the embedded ALAC magic cookie (e.g. Apple fMP4 init declaring 16-bit
// and 1 Hz for >65535 Hz), keeping all child atoms byte-for-byte untouched.
func normalizeALACStsdInPlace(stsdRaw []byte, stsdHdr int) error {
	entryStart := stsdHdr + 8
	typ, entryEnd, entryHdr, err := nextMP4Box(stsdRaw, entryStart, len(stsdRaw))
	if err != nil || typ != "alac" {
		return nil
	}
	// AudioSampleEntry fixed header is 28 bytes after entryHdr.
	fixedEnd := entryStart + entryHdr + 28
	if fixedEnd > entryEnd {
		return errors.New("alac sample entry too short")
	}
	children := stsdRaw[fixedEnd:entryEnd]
	cookie, ok := findChildAtomBody(children, "alac")
	if !ok {
		if wave, okW := findChildAtomBody(children, "wave"); okW {
			cookie, ok = findChildAtomBody(wave, "alac")
		}
	}
	if !ok {
		return errors.New("missing alac config atom")
	}
	params, rate, err := parseALACMagicCookie(cookie)
	if err != nil {
		return err
	}
	if params.SampleSize > 0 {
		binary.BigEndian.PutUint16(stsdRaw[entryStart+entryHdr+18:entryStart+entryHdr+20], uint16(params.SampleSize))
	}
	if rate > 0 {
		for rate > math.MaxUint16 {
			rate /= 2
		}
		binary.BigEndian.PutUint16(stsdRaw[entryStart+entryHdr+24:entryStart+entryHdr+26], uint16(rate))
	}
	return nil
}

func parseStszBox(raw []byte) ([]uint32, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 12 {
		return nil, errors.New("stsz too short")
	}
	uniformSize := binary.BigEndian.Uint32(p[4:8])
	count := binary.BigEndian.Uint32(p[8:12])
	if count == 0 {
		return nil, nil
	}
	if uint64(count) > maxInterleavedSamples {
		return nil, fmt.Errorf("stsz sample count %d exceeds limit %d", count, maxInterleavedSamples)
	}
	if uniformSize > 0 {
		sizes := make([]uint32, count)
		for i := range sizes {
			sizes[i] = uniformSize
		}
		return sizes, nil
	}
	if int64(count)*4 > int64(len(p)-12) {
		return nil, errors.New("stsz truncated")
	}
	sizes := make([]uint32, count)
	for i := uint32(0); i < count; i++ {
		sizes[i] = binary.BigEndian.Uint32(p[12+i*4 : 16+i*4])
	}
	return sizes, nil
}

func parseSttsBox(raw []byte, wantSamples int) ([]uint32, error) {
	if len(raw) == 0 {
		return nil, errors.New("missing stts")
	}
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 8 {
		return nil, errors.New("stts too short")
	}
	entryCount := binary.BigEndian.Uint32(p[4:8])
	if int64(entryCount)*8 > int64(len(p)-8) {
		return nil, errors.New("stts truncated")
	}
	durs := make([]uint32, 0, wantSamples)
	for i := uint32(0); i < entryCount; i++ {
		cnt := binary.BigEndian.Uint32(p[8+i*8 : 12+i*8])
		delta := binary.BigEndian.Uint32(p[12+i*8 : 16+i*8])
		if uint64(cnt) > uint64(wantSamples-len(durs)) {
			return nil, fmt.Errorf("stts sample count exceeds stsz count %d", wantSamples)
		}
		for range cnt {
			durs = append(durs, delta)
		}
	}
	if len(durs) != wantSamples {
		return nil, fmt.Errorf("stts covers %d samples, stsz lists %d", len(durs), wantSamples)
	}
	return durs, nil
}

func parseCttsBox(raw []byte, wantSamples int) ([]int64, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 8 {
		return nil, errors.New("ctts too short")
	}
	ver := p[0]
	entryCount := binary.BigEndian.Uint32(p[4:8])
	if int64(entryCount)*8 > int64(len(p)-8) {
		return nil, errors.New("ctts truncated")
	}
	offsets := make([]int64, 0, wantSamples)
	for i := uint32(0); i < entryCount; i++ {
		cnt := binary.BigEndian.Uint32(p[8+i*8 : 12+i*8])
		rawOff := binary.BigEndian.Uint32(p[12+i*8 : 16+i*8])
		var off int64
		if ver == 0 {
			off = int64(rawOff)
		} else {
			off = int64(int32(rawOff))
		}
		limit := min(uint64(cnt), uint64(wantSamples-len(offsets)))
		for range limit {
			offsets = append(offsets, off)
		}
	}
	for len(offsets) < wantSamples {
		offsets = append(offsets, 0)
	}
	return offsets, nil
}

func parseStssBox(raw []byte) (map[uint32]bool, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 8 {
		return nil, errors.New("stss too short")
	}
	count := binary.BigEndian.Uint32(p[4:8])
	if int64(count)*4 > int64(len(p)-8) {
		return nil, errors.New("stss truncated")
	}
	set := make(map[uint32]bool, count)
	for i := uint32(0); i < count; i++ {
		num := binary.BigEndian.Uint32(p[8+i*4 : 12+i*4])
		set[num] = true
	}
	return set, nil
}

type stscEntry struct {
	firstChunk      uint32
	samplesPerChunk uint32
	sampleDescIndex uint32
}

func parseStscBox(raw []byte) ([]stscEntry, error) {
	if len(raw) == 0 {
		return nil, errors.New("missing stsc")
	}
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 8 {
		return nil, errors.New("stsc too short")
	}
	count := binary.BigEndian.Uint32(p[4:8])
	if count == 0 {
		return nil, errors.New("empty stsc")
	}
	if int64(count)*12 > int64(len(p)-8) {
		return nil, errors.New("stsc truncated")
	}
	entries := make([]stscEntry, count)
	for i := uint32(0); i < count; i++ {
		base := 8 + i*12
		entries[i] = stscEntry{
			firstChunk:      binary.BigEndian.Uint32(p[base : base+4]),
			samplesPerChunk: binary.BigEndian.Uint32(p[base+4 : base+8]),
			sampleDescIndex: binary.BigEndian.Uint32(p[base+8 : base+12]),
		}
	}
	return entries, nil
}

func parseStcoBox(raw []byte) ([]uint64, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 8 {
		return nil, errors.New("stco too short")
	}
	count := binary.BigEndian.Uint32(p[4:8])
	if int64(count)*4 > int64(len(p)-8) {
		return nil, errors.New("stco truncated")
	}
	out := make([]uint64, count)
	for i := uint32(0); i < count; i++ {
		out[i] = uint64(binary.BigEndian.Uint32(p[8+i*4 : 12+i*4]))
	}
	return out, nil
}

func parseCo64Box(raw []byte) ([]uint64, error) {
	_, end, hdr, err := nextMP4Box(raw, 0, len(raw))
	if err != nil {
		return nil, err
	}
	p := raw[hdr:end]
	if len(p) < 8 {
		return nil, errors.New("co64 too short")
	}
	count := binary.BigEndian.Uint32(p[4:8])
	if int64(count)*8 > int64(len(p)-8) {
		return nil, errors.New("co64 truncated")
	}
	out := make([]uint64, count)
	for i := uint32(0); i < count; i++ {
		out[i] = binary.BigEndian.Uint64(p[8+i*8 : 16+i*8])
	}
	return out, nil
}

// indexFragmentedSamples reads each moof box from src (without reading mdat
// payloads), tracks implicit data offsets across all trafs in order per
// ISO/IEC 14496-12 8.8.7, verifies contiguous tfdt timelines, and appends
// sample index records for track.Tkhd.TrackID.
func indexFragmentedSamples(
	src io.ReadSeeker,
	boxes []sourceBoxSpan,
	allMdatRanges []payloadRange,
	track *parsedTrack,
	trexsByID map[uint32]*mp4ff.TrexBox,
	sgMap map[sampleGroupKey]*sampleGroupState,
) error {
	var (
		moofBuf     []byte
		expectedDTS uint64
		hasDTS      bool
	)

	// If the progressive stbl already contributed samples, seed expectedDTS.
	for _, s := range track.Samples {
		expectedDTS += uint64(s.Duration)
		hasDTS = true
	}

	for i := 0; i < len(boxes); i++ {
		if boxes[i].typ != "moof" {
			continue
		}
		moofSpan := boxes[i]
		if moofSpan.size > maxHeadReserveBytes*4 {
			return fmt.Errorf("mp4: moof box at %d too large (%d bytes)", moofSpan.start, moofSpan.size)
		}

		// Collect all mdat boxes following this moof before the next moof.
		var segMdatRanges []payloadRange
		for j := i + 1; j < len(boxes); j++ {
			if boxes[j].typ == "moof" {
				break
			}
			if boxes[j].typ == "mdat" {
				segMdatRanges = append(segMdatRanges, payloadRange{
					start: boxes[j].start + boxes[j].headerSize,
					end:   boxes[j].start + boxes[j].size,
				})
			}
		}
		validRanges := segMdatRanges
		if len(validRanges) == 0 {
			validRanges = allMdatRanges
		}

		if int64(cap(moofBuf)) < moofSpan.size {
			moofBuf = make([]byte, moofSpan.size)
		} else {
			moofBuf = moofBuf[:moofSpan.size]
		}
		if _, err := src.Seek(moofSpan.start, io.SeekStart); err != nil {
			return fmt.Errorf("mp4: seek moof at %d: %w", moofSpan.start, err)
		}
		if _, err := io.ReadFull(src, moofBuf); err != nil {
			return fmt.Errorf("mp4: read moof at %d: %w", moofSpan.start, err)
		}
		box, err := mp4ff.DecodeBox(uint64(moofSpan.start), bytes.NewReader(moofBuf))
		if err != nil {
			return fmt.Errorf("mp4: decode moof at %d: %w", moofSpan.start, err)
		}
		moof, ok := box.(*mp4ff.MoofBox)
		if !ok {
			return fmt.Errorf("mp4: expected moof at %d, got %T", moofSpan.start, box)
		}

		// Per ISO/IEC 14496-12 8.8.7, implicit base_data_offset for the first
		// traf is moof.start; for subsequent trafs without base_data_offset or
		// default-base-is-moof, it is the end of the preceding traf's data.
		implicitOffset := moofSpan.start

		for _, traf := range moof.Trafs {
			if traf == nil || traf.Tfhd == nil {
				continue
			}
			tfhd := traf.Tfhd
			trafTrex := trexsByID[tfhd.TrackID]
			isTarget := tfhd.TrackID == track.Tkhd.TrackID

			var baseOff int64
			switch {
			case tfhd.HasBaseDataOffset():
				if tfhd.BaseDataOffset > math.MaxInt64 {
					return fmt.Errorf("mp4: tfhd base_data_offset %d overflows int64", tfhd.BaseDataOffset)
				}
				baseOff = int64(tfhd.BaseDataOffset)
			case tfhd.DefaultBaseIfMoof():
				baseOff = moofSpan.start
			default:
				baseOff = implicitOffset
			}

			var (
				curAbs    int64
				hasCurAbs bool
				fragCount uint64
			)

			if isTarget {
				if traf.Tfdt != nil {
					tfdt := traf.Tfdt.BaseMediaDecodeTime()
					if !hasDTS {
						track.FirstTFDT = tfdt
						track.HasTFDT = true
						expectedDTS = tfdt
						hasDTS = true
					} else if tfdt != expectedDTS {
						return fmt.Errorf("mp4: fragmented %s track has non-contiguous tfdt %d (expected %d)",
							track.HandlerType, tfdt, expectedDTS)
					}
				}
			}

			priorSamples := uint64(len(track.Samples))
			descIdx := uint32(1)
			if trafTrex != nil && trafTrex.DefaultSampleDescriptionIndex > 0 {
				descIdx = trafTrex.DefaultSampleDescriptionIndex
			}
			if tfhd.HasSampleDescriptionIndex() {
				descIdx = tfhd.SampleDescriptionIndex
			}

			for ti, trun := range traf.Truns {
				if trun.HasDataOffset() {
					curAbs = baseOff + int64(trun.DataOffset)
					hasCurAbs = true
				} else if ti == 0 {
					if tfhd.HasBaseDataOffset() || tfhd.DefaultBaseIfMoof() || implicitOffset != moofSpan.start {
						curAbs = baseOff
						hasCurAbs = true
					} else if len(segMdatRanges) > 0 {
						curAbs = segMdatRanges[0].start
						hasCurAbs = true
					}
				}
				if !hasCurAbs {
					if isTarget {
						return fmt.Errorf("mp4: fragment at %d has no data offset and no mdat", moofSpan.start)
					}
					continue
				}

				hasPerSampleFlags := trun.HasSampleFlags()
				firstFlags, hasFirstFlags := trun.FirstSampleFlags()
				defaultFlags := uint32(0)
				if tfhd.HasDefaultSampleFlags() {
					defaultFlags = tfhd.DefaultSampleFlags
				} else if trafTrex != nil {
					defaultFlags = trafTrex.DefaultSampleFlags
				}

				trun.AddSampleDefaultValues(tfhd, trafTrex)
				trunSamples := trun.GetSamples()

				if !isTarget {
					for _, smp := range trunSamples {
						if int64(smp.Size) > math.MaxInt64-curAbs {
							return fmt.Errorf("mp4: non-target fragment sample offset overflow at moof %d", moofSpan.start)
						}
						curAbs += int64(smp.Size)
					}
					continue
				}

				if len(track.Samples)+len(trunSamples) > maxInterleavedSamples {
					return fmt.Errorf("mp4: %s fragment sample count exceeds limit %d", track.HandlerType, maxInterleavedSamples)
				}

				for si, smp := range trunSamples {
					flags := defaultFlags
					if hasPerSampleFlags {
						flags = smp.Flags
					} else if si == 0 && hasFirstFlags {
						flags = firstFlags
					}
					isNonSync := (flags & 0x00010000) != 0
					dependsOn := (flags >> 24) & 0x03
					isSync := !isNonSync && dependsOn != 1

					var cts int64
					if trun.HasSampleCompositionTimeOffset() {
						if trun.Version == 0 {
							cts = int64(uint32(smp.CompositionTimeOffset))
						} else {
							cts = int64(smp.CompositionTimeOffset)
						}
					}

					if smp.Size > 0 && !insideAnyRange(validRanges, curAbs, smp.Size) {
						return fmt.Errorf("mp4: fragment sample at %d (size %d) outside mdat", curAbs, smp.Size)
					}

					track.Samples = append(track.Samples, mediaSample{
						Offset:    curAbs,
						Size:      smp.Size,
						Duration:  smp.Dur,
						CTS:       cts,
						DescIndex: descIdx,
						IsSync:    isSync,
					})
					if int64(smp.Size) > math.MaxInt64-curAbs {
						return fmt.Errorf("mp4: fragment sample offset overflow at moof %d", moofSpan.start)
					}
					curAbs += int64(smp.Size)
					if expectedDTS > math.MaxUint64-uint64(smp.Dur) {
						return fmt.Errorf("mp4: %s fragment decode timestamp overflow", track.HandlerType)
					}
					expectedDTS += uint64(smp.Dur)
					hasDTS = true
					fragCount++
				}
			}

			if hasCurAbs {
				implicitOffset = curAbs
			}

			if isTarget {
				if err := mergeTrackFragmentSampleGroups(track, &sgMap, traf, priorSamples, fragCount); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func mergeTrackFragmentSampleGroups(
	track *parsedTrack,
	sgMapPtr *map[sampleGroupKey]*sampleGroupState,
	traf *mp4ff.TrafBox,
	priorSamples, fragSamples uint64,
) error {
	if traf == nil {
		return nil
	}
	var (
		fragSgpds map[string]*mp4ff.SgpdBox
		fragSbgps []*mp4ff.SbgpBox
	)
	for _, child := range traf.Children {
		switch b := child.(type) {
		case *mp4ff.SgpdBox:
			if isEncryptionGroupingType(b.GroupingType) {
				continue
			}
			if b.Version < 1 {
				return fmt.Errorf("mp4: unsupported fragment sgpd v%d for %q", b.Version, b.GroupingType)
			}
			if fragSgpds == nil {
				fragSgpds = make(map[string]*mp4ff.SgpdBox, 2)
			}
			if _, dup := fragSgpds[b.GroupingType]; dup {
				return fmt.Errorf("mp4: duplicate fragment sgpd for %q", b.GroupingType)
			}
			fragSgpds[b.GroupingType] = b
		case *mp4ff.SbgpBox:
			if isEncryptionGroupingType(b.GroupingType) {
				continue
			}
			if b.Version > 1 {
				return fmt.Errorf("mp4: unsupported fragment sbgp v%d for %q", b.Version, b.GroupingType)
			}
			fragSbgps = append(fragSbgps, b)
		}
	}

	seenInFrag := make(map[sampleGroupKey]bool, len(fragSbgps))
	for _, sbgp := range fragSbgps {
		key := sampleGroupKey{groupingType: sbgp.GroupingType, param: sbgp.GroupingTypeParameter}
		if seenInFrag[key] {
			return fmt.Errorf("mp4: duplicate fragment sbgp for %q (param %d)", sbgp.GroupingType, sbgp.GroupingTypeParameter)
		}
		if len(sbgp.SampleCounts) != len(sbgp.GroupDescriptionIndices) {
			return fmt.Errorf("mp4: malformed fragment sbgp %q count mismatch", sbgp.GroupingType)
		}
		seenInFrag[key] = true
		if *sgMapPtr == nil {
			*sgMapPtr = make(map[sampleGroupKey]*sampleGroupState, 2)
		}
		st := (*sgMapPtr)[key]
		if st == nil {
			var ver byte = 1
			var flags uint32
			if fg := fragSgpds[sbgp.GroupingType]; fg != nil {
				ver, flags = fg.Version, fg.Flags
			}
			st = newSampleGroupState(sbgp.GroupingType, ver, flags)
			// Carry over init sgpd entry count if an init sgpd existed under param 0.
			if base := (*sgMapPtr)[sampleGroupKey{groupingType: sbgp.GroupingType, param: 0}]; base != nil {
				st.initEntryCount = base.initEntryCount
			}
			(*sgMapPtr)[key] = st
			track.SampleGroupOrder = append(track.SampleGroupOrder, st)
		}
		if !st.hasSbgp {
			st.hasSbgp = true
			st.sbgpVersion = sbgp.Version
			st.sbgpFlags = sbgp.Flags
			st.sbgpParam = sbgp.GroupingTypeParameter
			if priorSamples > 0 {
				st.appendRun(priorSamples, 0)
			}
		} else if st.sbgpVersion != sbgp.Version || st.sbgpFlags != sbgp.Flags || st.sbgpParam != sbgp.GroupingTypeParameter {
			return fmt.Errorf("mp4: inconsistent sbgp version/flags/param for %q", sbgp.GroupingType)
		}
		var covered uint64
		for i, cnt := range sbgp.SampleCounts {
			if cnt == 0 {
				return fmt.Errorf("mp4: zero sample count in fragment sbgp %q", sbgp.GroupingType)
			}
			idx := sbgp.GroupDescriptionIndices[i]
			var mapped uint32
			switch {
			case idx == 0:
				mapped = 0
			case idx > sbgpFragmentIndexBase:
				fg := fragSgpds[sbgp.GroupingType]
				localIdx := int(idx - sbgpFragmentIndexBase - 1)
				if fg == nil || localIdx < 0 || localIdx >= len(fg.SampleGroupEntries) {
					return fmt.Errorf("mp4: fragment sbgp %q references missing sgpd entry %d", sbgp.GroupingType, idx-sbgpFragmentIndexBase)
				}
				var err error
				mapped, err = st.internEntry(fg.SampleGroupEntries[localIdx])
				if err != nil {
					return err
				}
			case idx == sbgpFragmentIndexBase:
				return fmt.Errorf("mp4: invalid fragment sbgp %q group description index %d", sbgp.GroupingType, idx)
			default:
				if int(idx) > st.initEntryCount {
					return fmt.Errorf("mp4: fragment sbgp %q references init sgpd entry %d of %d", sbgp.GroupingType, idx, st.initEntryCount)
				}
				mapped = idx
			}
			st.appendRun(uint64(cnt), mapped)
			covered += uint64(cnt)
		}
		if covered > fragSamples {
			return fmt.Errorf("mp4: fragment sbgp %q covers %d samples, fragment has %d", sbgp.GroupingType, covered, fragSamples)
		}
		if covered < fragSamples {
			st.appendRun(fragSamples-covered, 0)
		}
	}

	if fragSamples > 0 {
		for _, st := range track.SampleGroupOrder {
			key := sampleGroupKey{groupingType: st.groupingType, param: st.sbgpParam}
			if st.hasSbgp && !seenInFrag[key] {
				st.appendRun(fragSamples, 0)
			}
		}
	}
	return nil
}
