package mp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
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

type parsedTrack struct {
	HandlerType    string // "vide" or "soun"
	Codec          string // primary stsd entry fourCC (e.g. "avc1", "hvc1", "dvh1", "mp4a", "ec-3", "alac")
	MovieTimescale uint32 // source mvhd timescale (for rescaling elst segment_duration)
	Tkhd           parsedTkhd
	Mdhd           parsedMdhd
	HdlrRaw        []byte // verbatim hdlr box
	MediaHdrRaw    []byte // verbatim vmhd or smhd box
	DinfRaw        []byte // verbatim dinf box (optional)
	StsdRaw        []byte // verbatim stsd box (preserves avcC/hvcC/dvcC/dvvC/colr/pasp/btrt/esds/dec3/dac3/alac)
	UdtaRaws       [][]byte
	Elst           []parsedElstEntry
	HasElst        bool
	HasCtts        bool
	AllSync        bool // true when every sample is a sync sample (stss omitted per ISO 14496-12)
	FirstTFDT      uint64
	HasTFDT        bool
	Samples        []mediaSample
	TotalDuration  uint64
	TotalBytes     uint64

	// Preserved non-encryption sample groups (e.g. audio "roll").
	SampleGroupOrder []*sampleGroupState
}

type sourceBoxSpan struct {
	typ        string
	start      int64
	size       int64
	headerSize int64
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
		moovSpan  *sourceBoxSpan
		moofSpans []sourceBoxSpan
		mdatSpans []sourceBoxSpan
		allBoxes  []sourceBoxSpan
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
			mdatSpans = append(mdatSpans, sp)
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

	track, trex, sgMap, err := parseMoovTrack(moovBytes, wantHandler)
	if err != nil {
		return nil, err
	}

	// If fragmented, index all moof/mdat fragments matching track.Tkhd.TrackID.
	if len(moofSpans) > 0 {
		if err := indexFragmentedSamples(src, allBoxes, track, trex, sgMap); err != nil {
			return nil, err
		}
	}

	if len(track.Samples) == 0 {
		return nil, fmt.Errorf("mp4: %s track contains no samples", wantHandler)
	}

	// Validate that every sample lies within the source file bounds.
	var totalDur uint64
	var totalBytes uint64
	allSync := true
	hasCtts := false
	for i := range track.Samples {
		s := &track.Samples[i]
		if s.Offset < 0 || s.Offset+int64(s.Size) > fileSize {
			return nil, fmt.Errorf("mp4: %s sample %d (offset=%d size=%d) exceeds source size %d",
				wantHandler, i, s.Offset, s.Size, fileSize)
		}
		if s.DescIndex == 0 {
			s.DescIndex = 1
		}
		totalDur += uint64(s.Duration)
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
	track.TotalDuration = totalDur
	track.TotalBytes = totalBytes
	track.AllSync = allSync
	track.HasCtts = hasCtts

	return track, nil
}

func parseMoovTrack(moov []byte, wantHandler string) (*parsedTrack, *mp4ff.TrexBox, map[string]*sampleGroupState, error) {
	if len(moov) < 8 || string(moov[4:8]) != "moov" {
		return nil, nil, nil, errors.New("mp4: invalid moov box")
	}
	_, moovEnd, moovHdr, err := nextMP4Box(moov, 0, len(moov))
	if err != nil || moovEnd != len(moov) {
		return nil, nil, nil, errors.New("mp4: malformed moov box")
	}

	var (
		movieTimescale uint32
		trexs          []*mp4ff.TrexBox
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
			trexs = append(trexs, parsed...)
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
		var matchedTrex *mp4ff.TrexBox
		for _, tx := range trexs {
			if tx.TrackID == track.Tkhd.TrackID {
				matchedTrex = tx
				break
			}
		}
		if matchedTrex == nil && len(trexs) == 1 {
			matchedTrex = trexs[0]
		}
		return track, matchedTrex, sgMap, nil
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

func tryParseTrak(trakRaw []byte, wantHandler string, movieTimescale uint32) (*parsedTrack, map[string]*sampleGroupState, bool, error) {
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
		// p[16:20] reserved
		out.Duration = uint64(binary.BigEndian.Uint32(p[20:24]))
		off = 24
	case 1:
		if len(p) < 96 {
			return parsedTkhd{}, errors.New("tkhd v1 too short")
		}
		out.CreationTime = binary.BigEndian.Uint64(p[4:12])
		out.ModificationTime = binary.BigEndian.Uint64(p[12:20])
		out.TrackID = binary.BigEndian.Uint32(p[20:24])
		// p[24:28] reserved
		out.Duration = binary.BigEndian.Uint64(p[28:36])
		off = 36
	default:
		return parsedTkhd{}, fmt.Errorf("unsupported tkhd version %d", ver)
	}
	// reserved(8) + layer(2) + alternate_group(2) + volume(2) + reserved(2) + matrix(36) + width(4) + height(4) = 60 bytes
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
	count := binary.BigEndian.Uint32(p[4:8])
	if count == 0 {
		return nil, false, nil
	}
	entries := make([]parsedElstEntry, 0, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		var e parsedElstEntry
		switch ver {
		case 0:
			if off+12 > len(p) {
				return nil, false, errors.New("elst v0 truncated")
			}
			e.SegmentDuration = uint64(binary.BigEndian.Uint32(p[off : off+4]))
			e.MediaTime = int64(int32(binary.BigEndian.Uint32(p[off+4 : off+8])))
			e.MediaRateInteger = int16(binary.BigEndian.Uint16(p[off+8 : off+10]))
			e.MediaRateFraction = int16(binary.BigEndian.Uint16(p[off+10 : off+12]))
			off += 12
		case 1:
			if off+20 > len(p) {
				return nil, false, errors.New("elst v1 truncated")
			}
			e.SegmentDuration = binary.BigEndian.Uint64(p[off : off+8])
			e.MediaTime = int64(binary.BigEndian.Uint64(p[off+8 : off+16]))
			e.MediaRateInteger = int16(binary.BigEndian.Uint16(p[off+16 : off+18]))
			e.MediaRateFraction = int16(binary.BigEndian.Uint16(p[off+18 : off+20]))
			off += 20
		default:
			return nil, false, fmt.Errorf("unsupported elst version %d", ver)
		}
		entries = append(entries, e)
	}
	return entries, true, nil
}

func parseStblBox(stblRaw []byte, track *parsedTrack) (map[string]*sampleGroupState, error) {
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

	codec, err := firstStsdEntryType(stsdRaw, stsdHdr)
	if err != nil {
		return nil, err
	}
	track.Codec = codec
	track.StsdRaw = bytes.Clone(stsdRaw)

	// Normalize ALAC AudioSampleEntry if coming from Apple's fMP4 init
	// (which declares 16-bit and 1 Hz for sample rates > 65535).
	if track.HandlerType == "soun" && codec == "alac" {
		if norm, err := normalizeALACStsdRaw(track.StsdRaw); err == nil && len(norm) > 0 {
			track.StsdRaw = norm
		}
	}

	// Preserve non-encryption sample groups from stbl.
	var sgMap map[string]*sampleGroupState
	if len(sgpdBox) > 0 || len(sbgpBox) > 0 {
		sgMap = make(map[string]*sampleGroupState, len(sgpdBox))
		for _, sgpd := range sgpdBox {
			st, err := newSampleGroupStateFromInit(sgpd)
			if err != nil {
				return nil, fmt.Errorf("init sgpd %q: %w", sgpd.GroupingType, err)
			}
			sgMap[st.groupingType] = st
			track.SampleGroupOrder = append(track.SampleGroupOrder, st)
		}
		for _, sbgp := range sbgpBox {
			if len(sbgp.SampleCounts) == 0 {
				continue
			}
			st := sgMap[sbgp.GroupingType]
			if st == nil {
				st = newSampleGroupState(sbgp.GroupingType, 1, 0)
				sgMap[sbgp.GroupingType] = st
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
	stscEntries, err := parseStscBox(stscRaw)
	if err != nil {
		return nil, fmt.Errorf("parse stsc: %w", err)
	}

	samples := make([]mediaSample, 0, len(sizes))
	sampleIdx := 0
	for i, entry := range stscEntries {
		if entry.firstChunk == 0 || int(entry.firstChunk) > len(chunkOffsets) {
			return nil, fmt.Errorf("stsc first_chunk %d out of range [1..%d]", entry.firstChunk, len(chunkOffsets))
		}
		lastChunk := uint32(len(chunkOffsets))
		if i+1 < len(stscEntries) {
			if stscEntries[i+1].firstChunk <= entry.firstChunk {
				return nil, errors.New("stsc first_chunk not strictly increasing")
			}
			lastChunk = stscEntries[i+1].firstChunk - 1
		}
		for chunkNum := entry.firstChunk; chunkNum <= lastChunk && sampleIdx < len(sizes); chunkNum++ {
			off := chunkOffsets[chunkNum-1]
			if off > math.MaxInt64 {
				return nil, fmt.Errorf("chunk offset %d overflows int64", off)
			}
			curOff := int64(off)
			for j := uint32(0); j < entry.samplesPerChunk && sampleIdx < len(sizes); j++ {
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
				curOff += int64(sz)
				sampleIdx++
			}
		}
	}
	if sampleIdx != len(sizes) {
		return nil, fmt.Errorf("stsc/stco placed %d samples, stsz lists %d", sampleIdx, len(sizes))
	}

	track.Samples = samples
	return sgMap, nil
}

func firstStsdEntryType(stsdRaw []byte, hdr int) (string, error) {
	cur := hdr + 8 // version/flags(4) + entry_count(4)
	if cur+8 > len(stsdRaw) {
		return "", errors.New("stsd too short")
	}
	count := binary.BigEndian.Uint32(stsdRaw[cur-4 : cur])
	if count == 0 {
		return "", errors.New("stsd has zero entries")
	}
	typ, _, _, err := nextMP4Box(stsdRaw, cur, len(stsdRaw))
	if err != nil {
		return "", err
	}
	return typ, nil
}

func normalizeALACStsdRaw(stsdRaw []byte) ([]byte, error) {
	box, err := mp4ff.DecodeBox(0, bytes.NewReader(stsdRaw))
	if err != nil {
		return nil, err
	}
	stsd, ok := box.(*mp4ff.StsdBox)
	if !ok || len(stsd.Children) == 0 {
		return nil, nil
	}
	entry, ok := stsd.Children[0].(*mp4ff.AudioSampleEntryBox)
	if !ok || entry.Type() != "alac" {
		return nil, nil
	}
	params, rate, err := extractALACParamsFromAudioEntry(entry)
	if err != nil {
		return nil, err
	}
	NormalizeALACSampleEntry(entry, params.SampleSize, rate)
	var buf bytes.Buffer
	if err := stsd.Encode(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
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
	sizes := make([]uint32, count)
	if uniformSize > 0 {
		for i := range sizes {
			sizes[i] = uniformSize
		}
		return sizes, nil
	}
	if int64(12)+int64(count)*4 > int64(len(p)) {
		return nil, errors.New("stsz truncated")
	}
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
	if int64(8)+int64(entryCount)*8 > int64(len(p)) {
		return nil, errors.New("stts truncated")
	}
	durs := make([]uint32, 0, wantSamples)
	for i := uint32(0); i < entryCount; i++ {
		cnt := binary.BigEndian.Uint32(p[8+i*8 : 12+i*8])
		delta := binary.BigEndian.Uint32(p[12+i*8 : 16+i*8])
		if len(durs)+int(cnt) > wantSamples {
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
	if int64(8)+int64(entryCount)*8 > int64(len(p)) {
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
		for range cnt {
			if len(offsets) >= wantSamples {
				break
			}
			offsets = append(offsets, off)
		}
	}
	// Pad trailing samples with 0 if ctts ends early (valid in some muxers).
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
	if int64(8)+int64(count)*4 > int64(len(p)) {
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
	if int64(8)+int64(count)*12 > int64(len(p)) {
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
	if int64(8)+int64(count)*4 > int64(len(p)) {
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
	if int64(8)+int64(count)*8 > int64(len(p)) {
		return nil, errors.New("co64 truncated")
	}
	out := make([]uint64, count)
	for i := uint32(0); i < count; i++ {
		out[i] = binary.BigEndian.Uint64(p[8+i*8 : 16+i*8])
	}
	return out, nil
}

// indexFragmentedSamples reads each moof box from src (without reading mdat
// payloads) and appends sample index records for track.Tkhd.TrackID.
func indexFragmentedSamples(
	src io.ReadSeeker,
	boxes []sourceBoxSpan,
	track *parsedTrack,
	trex *mp4ff.TrexBox,
	sgMap map[string]*sampleGroupState,
) error {
	var moofBuf []byte
	for i := 0; i < len(boxes); i++ {
		if boxes[i].typ != "moof" {
			continue
		}
		moofSpan := boxes[i]
		// Find the matching mdat following this moof (before the next moof).
		var mdatSpan *sourceBoxSpan
		for j := i + 1; j < len(boxes); j++ {
			if boxes[j].typ == "moof" {
				break
			}
			if boxes[j].typ == "mdat" {
				cp := boxes[j]
				mdatSpan = &cp
				break
			}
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

		for _, traf := range moof.Trafs {
			if traf == nil || traf.Tfhd == nil {
				continue
			}
			if traf.Tfhd.TrackID != track.Tkhd.TrackID {
				continue
			}
			if !track.HasTFDT && traf.Tfdt != nil {
				track.FirstTFDT = traf.Tfdt.BaseMediaDecodeTime()
				track.HasTFDT = true
			}
			priorSamples := uint64(len(track.Samples))

			tfhd := traf.Tfhd
			descIdx := uint32(1)
			if trex != nil && trex.DefaultSampleDescriptionIndex > 0 {
				descIdx = trex.DefaultSampleDescriptionIndex
			}
			if tfhd.HasSampleDescriptionIndex() && tfhd.SampleDescriptionIndex > 0 {
				descIdx = tfhd.SampleDescriptionIndex
			}

			baseOff := moofSpan.start
			if tfhd.HasBaseDataOffset() {
				baseOff = int64(tfhd.BaseDataOffset)
			}

			var mdatDataStart, mdatDataEnd int64
			if mdatSpan != nil {
				mdatDataStart = mdatSpan.start + mdatSpan.headerSize
				mdatDataEnd = mdatSpan.start + mdatSpan.size
			}

			var (
				curAbs    int64
				hasCurAbs bool
				fragCount uint64
			)

			for ti, trun := range traf.Truns {
				if trun.HasDataOffset() {
					curAbs = baseOff + int64(trun.DataOffset)
					hasCurAbs = true
				} else if ti == 0 {
					if tfhd.HasBaseDataOffset() {
						curAbs = baseOff
						hasCurAbs = true
					} else if mdatSpan != nil {
						curAbs = mdatDataStart
						hasCurAbs = true
					}
				}
				if !hasCurAbs {
					return fmt.Errorf("mp4: fragment at %d has no data offset and no mdat", moofSpan.start)
				}

				hasPerSampleFlags := trun.HasSampleFlags()
				firstFlags, hasFirstFlags := trun.FirstSampleFlags()
				defaultFlags := uint32(0)
				if tfhd.HasDefaultSampleFlags() {
					defaultFlags = tfhd.DefaultSampleFlags
				} else if trex != nil {
					defaultFlags = trex.DefaultSampleFlags
				}

				trun.AddSampleDefaultValues(tfhd, trex)
				trunSamples := trun.GetSamples()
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

					if mdatSpan != nil && (curAbs < mdatDataStart || curAbs+int64(smp.Size) > mdatDataEnd) {
						return fmt.Errorf("mp4: fragment sample at %d (size %d) outside mdat [%d..%d]",
							curAbs, smp.Size, mdatDataStart, mdatDataEnd)
					}

					track.Samples = append(track.Samples, mediaSample{
						Offset:    curAbs,
						Size:      smp.Size,
						Duration:  smp.Dur,
						CTS:       cts,
						DescIndex: descIdx,
						IsSync:    isSync,
					})
					curAbs += int64(smp.Size)
					fragCount++
				}
			}

			// Merge fragment-level non-encryption sample groups (e.g. roll).
			if err := mergeTrackFragmentSampleGroups(track, &sgMap, traf, priorSamples, fragCount); err != nil {
				return err
			}
		}
	}
	return nil
}

func mergeTrackFragmentSampleGroups(
	track *parsedTrack,
	sgMapPtr *map[string]*sampleGroupState,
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
				continue
			}
			if fragSgpds == nil {
				fragSgpds = make(map[string]*mp4ff.SgpdBox, 2)
			}
			fragSgpds[b.GroupingType] = b
		case *mp4ff.SbgpBox:
			if isEncryptionGroupingType(b.GroupingType) {
				continue
			}
			if b.Version > 1 {
				continue
			}
			fragSbgps = append(fragSbgps, b)
		}
	}

	seenInFrag := make(map[string]bool, len(fragSbgps))
	for _, sbgp := range fragSbgps {
		gt := sbgp.GroupingType
		if seenInFrag[gt] || len(sbgp.SampleCounts) != len(sbgp.GroupDescriptionIndices) {
			continue
		}
		seenInFrag[gt] = true
		if *sgMapPtr == nil {
			*sgMapPtr = make(map[string]*sampleGroupState, 2)
		}
		st := (*sgMapPtr)[gt]
		if st == nil {
			var ver byte = 1
			var flags uint32
			if fg := fragSgpds[gt]; fg != nil {
				ver, flags = fg.Version, fg.Flags
			}
			st = newSampleGroupState(gt, ver, flags)
			(*sgMapPtr)[gt] = st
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
		}
		var covered uint64
		for i, cnt := range sbgp.SampleCounts {
			if cnt == 0 {
				continue
			}
			idx := sbgp.GroupDescriptionIndices[i]
			var mapped uint32
			switch {
			case idx == 0:
				mapped = 0
			case idx > sbgpFragmentIndexBase:
				fg := fragSgpds[gt]
				localIdx := int(idx - sbgpFragmentIndexBase - 1)
				if fg == nil || localIdx < 0 || localIdx >= len(fg.SampleGroupEntries) {
					return fmt.Errorf("mp4: fragment sbgp %q references missing sgpd entry %d", gt, idx-sbgpFragmentIndexBase)
				}
				var err error
				mapped, err = st.internEntry(fg.SampleGroupEntries[localIdx])
				if err != nil {
					return err
				}
			default:
				mapped = idx
			}
			st.appendRun(uint64(cnt), mapped)
			covered += uint64(cnt)
		}
		if covered < fragSamples {
			st.appendRun(fragSamples-covered, 0)
		}
	}

	if fragSamples > 0 {
		for _, st := range track.SampleGroupOrder {
			if st.hasSbgp && !seenInFrag[st.groupingType] {
				st.appendRun(fragSamples, 0)
			}
		}
	}
	return nil
}
