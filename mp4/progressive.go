package mp4

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"sync"

	mp4bits "github.com/Eyevinn/mp4ff/bits"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const (
	progressiveMuxWriteBufSize = 256 << 10
	// sbgpFragmentIndexBase is the ISO/IEC 14496-12 section 8.9.4 base offset
	// for group_description_index values referencing a fragment-local sgpd box
	// (0x10001 = entry 1 in traf/sgpd).
	sbgpFragmentIndexBase = 65536

	// faststartFreePaddingBytes is the editing cushion kept immediately after
	// ilst once tagged. The empty download shell can still use a top-level slot.
	faststartFreePaddingBytes = 16 << 10
	minMP4FreeBoxBytes        = 8
	defaultHeadReserveBytes   = 64 << 10
	maxHeadReserveBytes       = 64 << 20

	maxInlineALACDamageIndices = 50
)

// HeadReserveHint gives [ProgressiveMuxer] enough track metadata to size the
// leading faststart free reservation slot before writing samples, keeping
// muxing decoupled from tag serialization.
type HeadReserveHint struct {
	DurationMS  int
	HasLyrics   bool
	EmbedCover  bool
	EmbedLyrics bool
	CoverBytes  int
}

// InlineVerifyResult records the outcome of inline pure-Go bitstream
// verification (and optional ALAC terminator/escape-frame repair) performed
// while streaming decrypted audio samples into a progressive M4A.
type InlineVerifyResult struct {
	Codec       string
	Verified    bool
	Err         error
	SampleCount int
	ALACReport  *ALACRepairReport
}

// ProgressiveMuxOptions configures [ProgressiveMuxer].
type ProgressiveMuxOptions struct {
	// VerifyInline enables cache-hot pure-Go bitstream verification (ALAC,
	// AC-3/E-AC-3 CRC-16, and AAC raw_data_block syntax) during fragment writes.
	VerifyInline bool
	// ALACRepair selects how upstream-damaged Apple Music ALAC escape frames
	// are handled during inline processing (none, terminators-only, or
	// bilateral AR24/VAR16 concealment with cross-fragment lookahead).
	ALACRepair ALACRepairMode
	// ForceCo64 forces 64-bit co64 chunk offset tables even when all offsets fit
	// in 32 bits.
	ForceCo64 bool
	// HeadReserve explicitly sets the leading faststart reservation slot in
	// bytes. When 0, HeadReserveHint (if set) or a 64 KiB default is used.
	HeadReserve uint64
	// HeadReserveHint sizes the leading faststart reservation slot dynamically
	// from track duration and planned tag/artwork sizes when HeadReserve == 0.
	HeadReserveHint *HeadReserveHint
	// DisableHeadReserve omits the leading faststart slot and writes moov at EOF.
	DisableHeadReserve bool
	// Workers bounds adaptive multi-core decrypt+verify parallelism per
	// fragment. Values <= 0 default to GOMAXPROCS(0).
	Workers int
	// SampleObserver, when non-nil alongside a progressive M4A writer, receives
	// decrypted, inline-verified, and optionally repaired/concealed sample
	// batches in chronological order while sample bytes remain hot in cache.
	// Sample slices passed to OnSamples remain valid only for the duration of
	// the call.
	SampleObserver SampleStreamHandler
}

// ProgressiveMuxResult summarizes a finalized progressive M4A produced by
// [ProgressiveMuxer].
type ProgressiveMuxResult struct {
	Codec         string
	SampleCount   int
	MdatBytes     uint64
	HeadFaststart bool
	InlineVerify  InlineVerifyResult
	// Loudness carries ISO/IEC 14496-12 loudness metadata (moov/trak/udta/ludt)
	// extracted from the init segment when present, or nil when absent.
	Loudness *Loudness
}

var progressiveMuxBufWriterPool = sync.Pool{
	New: func() any { return bufio.NewWriterSize(nil, progressiveMuxWriteBufSize) },
}

func acquireMuxBufWriter(w io.Writer) *bufio.Writer {
	bw := progressiveMuxBufWriterPool.Get().(*bufio.Writer)
	bw.Reset(w)
	return bw
}

func releaseMuxBufWriter(bw *bufio.Writer) {
	if bw == nil {
		return
	}
	bw.Reset(nil)
	progressiveMuxBufWriterPool.Put(bw)
}

var (
	alacBatchPlausible  = PlausibleSamples(PlausibleALAC)
	dolbyBatchPlausible = PlausibleSamples(PlausibleDolby)
)

type progressiveInitInfo struct {
	codec          string
	alacParams     ALACParams
	alacSampleRate uint32
	aacConfig      AACAudioConfig
	initSgpds      []*mp4ff.SgpdBox
}

type sampleGroupState struct {
	groupingType   string
	sgpdVersion    byte
	sgpdFlags      uint32
	defaultGroupID uint32
	initEntryCount int
	entries        []mp4ff.SampleGroupEntry
	entryKeys      map[string]uint32 // encoded entry bytes -> 1-based global index

	hasSbgp      bool
	sbgpVersion  byte
	sbgpFlags    uint32
	sbgpParam    uint32
	sampleCounts []uint32
	groupIndices []uint32
}

func newSampleGroupStateFromInit(sgpd *mp4ff.SgpdBox) (*sampleGroupState, error) {
	st := &sampleGroupState{
		groupingType:   sgpd.GroupingType,
		sgpdVersion:    sgpd.Version,
		sgpdFlags:      sgpd.Flags,
		defaultGroupID: sgpd.DefaultGroupDescriptionIndex,
		initEntryCount: len(sgpd.SampleGroupEntries),
		entries:        make([]mp4ff.SampleGroupEntry, 0, len(sgpd.SampleGroupEntries)),
		entryKeys:      make(map[string]uint32, len(sgpd.SampleGroupEntries)),
	}
	for _, entry := range sgpd.SampleGroupEntries {
		key, err := encodeSampleGroupEntryBytes(entry)
		if err != nil {
			return nil, err
		}
		st.entries = append(st.entries, entry)
		idx := uint32(len(st.entries))
		if _, exists := st.entryKeys[key]; !exists {
			st.entryKeys[key] = idx
		}
	}
	return st, nil
}

func newSampleGroupState(groupingType string, sgpdVersion byte, sgpdFlags uint32) *sampleGroupState {
	if sgpdVersion < 1 {
		sgpdVersion = 1
	}
	return &sampleGroupState{
		groupingType: groupingType,
		sgpdVersion:  sgpdVersion,
		sgpdFlags:    sgpdFlags,
		entryKeys:    make(map[string]uint32, 4),
	}
}

func (g *sampleGroupState) internEntry(entry mp4ff.SampleGroupEntry) (uint32, error) {
	key, err := encodeSampleGroupEntryBytes(entry)
	if err != nil {
		return 0, err
	}
	if idx, ok := g.entryKeys[key]; ok {
		return idx, nil
	}
	g.entries = append(g.entries, entry)
	idx := uint32(len(g.entries))
	g.entryKeys[key] = idx
	return idx, nil
}

func (g *sampleGroupState) appendRun(count uint64, descIndex uint32) {
	for count > 0 {
		chunk := count
		if chunk > math.MaxUint32 {
			chunk = math.MaxUint32
		}
		c32 := uint32(chunk)
		if n := len(g.groupIndices); n > 0 && g.groupIndices[n-1] == descIndex &&
			uint64(g.sampleCounts[n-1])+chunk <= math.MaxUint32 {
			g.sampleCounts[n-1] += c32
		} else {
			g.sampleCounts = append(g.sampleCounts, c32)
			g.groupIndices = append(g.groupIndices, descIndex)
		}
		count -= chunk
	}
}

func (g *sampleGroupState) buildSgpd() *mp4ff.SgpdBox {
	if len(g.entries) == 0 {
		return nil
	}
	box := &mp4ff.SgpdBox{
		Version:                      g.sgpdVersion,
		Flags:                        g.sgpdFlags,
		GroupingType:                 g.groupingType,
		DefaultGroupDescriptionIndex: g.defaultGroupID,
		SampleGroupEntries:           g.entries,
	}
	if box.Version < 1 {
		box.Version = 1
	}
	firstLen := g.entries[0].Size()
	uniform := firstLen > 0 && firstLen <= math.MaxUint32
	if uniform {
		for _, e := range g.entries[1:] {
			if e.Size() != firstLen {
				uniform = false
				break
			}
		}
	}
	if uniform {
		box.DefaultLength = uint32(firstLen)
	} else {
		box.DefaultLength = 0
		box.DescriptionLengths = make([]uint32, len(g.entries))
		for i, e := range g.entries {
			box.DescriptionLengths[i] = uint32(e.Size())
		}
	}
	return box
}

func (g *sampleGroupState) buildSbgp() *mp4ff.SbgpBox {
	if !g.hasSbgp || len(g.sampleCounts) == 0 {
		return nil
	}
	return &mp4ff.SbgpBox{
		Version:                 g.sbgpVersion,
		Flags:                   g.sbgpFlags,
		GroupingType:            g.groupingType,
		GroupingTypeParameter:   g.sbgpParam,
		SampleCounts:            g.sampleCounts,
		GroupDescriptionIndices: g.groupIndices,
	}
}

func encodeSampleGroupEntryBytes(entry mp4ff.SampleGroupEntry) (string, error) {
	if entry == nil {
		return "", errors.New("nil sample group entry")
	}
	sz := entry.Size()
	if sz > 1<<20 {
		return "", fmt.Errorf("sample group entry too large (%d bytes)", sz)
	}
	sw := mp4bits.NewFixedSliceWriter(int(sz))
	entry.Encode(sw)
	if err := sw.AccError(); err != nil {
		return "", err
	}
	return string(sw.Bytes()), nil
}

type pendingEscapeSample struct {
	pkt       []byte
	meta      SampleMeta
	sampleNum int
}

// ProgressiveMuxer writes single-track fragmented MP4 audio samples directly
// into a progressive faststart M4A container with optional inline multi-core
// decryption, bitstream verification, and ALAC escape-frame repair.
type ProgressiveMuxer struct {
	w             io.WriteSeeker
	sampleHandler SampleStreamHandler
	initEnc       InitEncryption
	opts          ProgressiveMuxOptions

	initMoov       *mp4ff.MoovBox
	codec          string
	alacParams     ALACParams
	alacSampleRate uint32
	aacConfig      AACAudioConfig
	initSgpds      []*mp4ff.SgpdBox
	loudness       *Loudness
	packageInfo    PackageInfo

	// Pure-Go progressive M4A output state.
	sampleCount      int
	outBuf           *bufio.Writer
	outFtypSize      uint64
	outHeadReserve   uint64
	outMdatDataPos   uint64
	outMdatWritten   uint64
	sampleSizes      []uint32
	sttsCounts       []uint32
	sttsDeltas       []uint32
	hasCtts          bool
	cttsCounts       []uint32
	cttsOffsets      []int32
	chunkOffsets     []uint64
	chunkSampleCnts  []uint32
	totalDuration    uint64
	sampleGroups     map[string]*sampleGroupState
	sampleGroupOrder []*sampleGroupState

	// Inline bitstream integrity/repair accounting.
	parseErrSample         int
	unterminated           int
	firstUnterminated      int
	repairedPackets        int
	damagedEscapeFrames    int
	invisibleDamagedFrames int
	concealedEscapeFrames  int
	escapeFrames           int
	oversizeFrames         int
	damagedFrameIndices    []int
	damagedFrames          []ALACDamagedFrame
	damagedLocalIndices    []int
	pendingEscape          *pendingEscapeSample
	packetErrSample        int
	packetErr              error
	verifyResults          []fragmentVerifyResult

	// Optional fused single-pass ALAC decode+verify state (allocated lazily
	// only when a handler or SampleObserver implements DecodedALACSampleHandler).
	decodedALACHandler DecodedALACSampleHandler
	alacDecoders       []*ALACDecoder
	alacSlab           []int32
	alacDecodedCounts  []int
	alacBatchViews     [][]int32

	started bool
	closed  bool
}

// NewProgressiveMuxer creates a [ProgressiveMuxer] targeting w. The caller
// retains ownership of w and is responsible for closing it after [Finalize] or
// [Close].
func NewProgressiveMuxer(w io.WriteSeeker, opts ProgressiveMuxOptions) *ProgressiveMuxer {
	return &ProgressiveMuxer{
		w:    w,
		opts: opts,
	}
}

// Close releases pooled buffers owned by m without closing the underlying
// io.WriteSeeker. It is safe to call multiple times or after [Finalize].
func (m *ProgressiveMuxer) Close() error {
	if m.closed {
		return nil
	}
	if m.outBuf != nil {
		releaseMuxBufWriter(m.outBuf)
		m.outBuf = nil
	}
	m.releaseALACResources()
	m.closed = true
	return nil
}

// PlausibilityCheck validates a batch of leading decrypted samples against the
// codec discovered by [Init] (ALAC header check, Dolby AC-3/E-AC-3 syncword +
// CRC-16, or strict AAC raw_data_block header validation).
func (m *ProgressiveMuxer) PlausibilityCheck(samples [][]byte) bool {
	switch m.codec {
	case "alac":
		return alacBatchPlausible(samples)
	case "ec-3", "ac-3":
		return dolbyBatchPlausible(samples)
	case "mp4a":
		if m.aacConfig.IsAAC {
			cfg := m.aacConfig
			return PlausibleSamples(func(sample []byte) bool {
				return VerifyAACPacket(sample, cfg) == nil
			})(samples)
		}
		return true
	default:
		return true
	}
}

func isEncryptionGroupingType(typ string) bool {
	return typ == "seig" || typ == "seam"
}

func inspectProgressiveAudioInit(ftyp *mp4ff.FtypBox, moov *mp4ff.MoovBox) (progressiveInitInfo, string, bool) {
	if ftyp == nil || moov == nil || moov.Mvhd == nil {
		return progressiveInitInfo{}, "missing ftyp or moov/mvhd", false
	}
	if len(moov.Traks) != 1 {
		return progressiveInitInfo{}, fmt.Sprintf("track count %d != 1", len(moov.Traks)), false
	}
	trak := moov.Traks[0]
	if trak == nil || trak.Tkhd == nil {
		return progressiveInitInfo{}, "missing trak/tkhd", false
	}
	if reason, ok := validateProgressiveEditList(trak.Edts); !ok {
		return progressiveInitInfo{}, reason, false
	}
	if trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Mdhd.Timescale == 0 || trak.Mdia.Hdlr == nil {
		return progressiveInitInfo{}, "missing mdia/mdhd/hdlr", false
	}
	if trak.Mdia.Hdlr.HandlerType != "soun" {
		return progressiveInitInfo{}, "non-audio handler " + trak.Mdia.Hdlr.HandlerType, false
	}
	minf := trak.Mdia.Minf
	if minf == nil || minf.Stbl == nil || minf.Stbl.Stsd == nil {
		return progressiveInitInfo{}, "missing minf/stbl/stsd", false
	}
	stbl := minf.Stbl

	var initSgpds []*mp4ff.SgpdBox
	seenSgpd := make(map[string]bool)
	for _, child := range stbl.Children {
		switch child.Type() {
		case "stsd", "stts", "stsc", "stsz", "stco", "co64", "ctts", "stss":
			// Rebuilt or replaced in progressive output.
		case "sgpd":
			sgpd, ok := child.(*mp4ff.SgpdBox)
			if !ok {
				return progressiveInitInfo{}, "invalid sgpd box", false
			}
			if isEncryptionGroupingType(sgpd.GroupingType) {
				continue
			}
			if sgpd.Version < 1 {
				return progressiveInitInfo{}, "unsupported stbl sgpd v0", false
			}
			if seenSgpd[sgpd.GroupingType] {
				return progressiveInitInfo{}, "duplicate stbl sgpd " + sgpd.GroupingType, false
			}
			seenSgpd[sgpd.GroupingType] = true
			initSgpds = append(initSgpds, sgpd)
		case "sbgp":
			sbgp, ok := child.(*mp4ff.SbgpBox)
			if !ok {
				return progressiveInitInfo{}, "invalid sbgp box", false
			}
			if isEncryptionGroupingType(sbgp.GroupingType) {
				continue
			}
			if len(sbgp.SampleCounts) > 0 {
				return progressiveInitInfo{}, "non-empty init stbl sbgp", false
			}
		default:
			return progressiveInitInfo{}, "unsupported stbl child " + child.Type(), false
		}
	}

	if len(stbl.Stsd.Children) != 1 {
		return progressiveInitInfo{}, fmt.Sprintf("stsd entry count %d != 1", len(stbl.Stsd.Children)), false
	}
	entry, ok := stbl.Stsd.Children[0].(*mp4ff.AudioSampleEntryBox)
	if !ok {
		return progressiveInitInfo{}, "non-audio sample entry", false
	}
	if audioEntryHasSinf(entry) {
		return progressiveInitInfo{}, "encrypted sample entry still carries sinf", false
	}

	info := progressiveInitInfo{
		codec:     entry.Type(),
		initSgpds: initSgpds,
	}
	switch info.codec {
	case "alac":
		params, rate, err := extractALACParamsFromAudioEntry(entry)
		if err != nil {
			return progressiveInitInfo{}, "invalid alac config: " + err.Error(), false
		}
		info.alacParams = params
		info.alacSampleRate = rate
	case "mp4a":
		if !audioEntryHasConfigAtom(entry, "esds") {
			return progressiveInitInfo{}, "mp4a sample entry missing esds", false
		}
		info.aacConfig, _ = AACConfigFromAudioEntry(entry)
	case "ec-3":
		if !audioEntryHasConfigAtom(entry, "dec3") {
			return progressiveInitInfo{}, "ec-3 sample entry missing dec3", false
		}
	case "ac-3":
		if !audioEntryHasConfigAtom(entry, "dac3") {
			return progressiveInitInfo{}, "ac-3 sample entry missing dac3", false
		}
	default:
		return progressiveInitInfo{}, "unsupported audio sample entry " + info.codec, false
	}

	return info, "", true
}

func validateProgressiveEditList(edts *mp4ff.EdtsBox) (string, bool) {
	if edts == nil || len(edts.Elst) == 0 {
		return "", true
	}
	if len(edts.Elst) != 1 || edts.Elst[0] == nil {
		return fmt.Sprintf("unsupported edts elst count %d", len(edts.Elst)), false
	}
	elst := edts.Elst[0]
	if len(elst.Entries) == 0 {
		return "", true
	}
	indefiniteCount := 0
	for _, e := range elst.Entries {
		if e.MediaTime < -1 {
			return "unsupported negative edit list media_time", false
		}
		if e.MediaTime == -1 {
			if e.SegmentDuration == 0 {
				return "unsupported zero-duration empty edit list entry", false
			}
			continue
		}
		if e.MediaRateInteger != 1 || e.MediaRateFraction != 0 {
			return "unsupported non-forward edit list entry", false
		}
		if e.SegmentDuration == 0 {
			indefiniteCount++
			if indefiniteCount > 1 {
				return "unsupported multiple indefinite edit list entries", false
			}
		}
	}
	return "", true
}

func audioEntryHasSinf(entry *mp4ff.AudioSampleEntryBox) bool {
	if entry == nil {
		return false
	}
	if entry.Sinf != nil {
		return true
	}
	for _, child := range entry.Children {
		if child.Type() == "sinf" {
			return true
		}
		if wave, ok := child.(*mp4ff.WaveBox); ok {
			for _, nested := range wave.Children {
				if nested.Type() == "sinf" {
					return true
				}
			}
		}
	}
	return false
}

func audioEntryHasConfigAtom(entry *mp4ff.AudioSampleEntryBox, atomType string) bool {
	if entry == nil {
		return false
	}
	switch atomType {
	case "esds":
		if entry.Esds != nil {
			return true
		}
	case "dec3":
		if entry.Dec3 != nil {
			return true
		}
	case "dac3":
		if entry.Dac3 != nil {
			return true
		}
	}
	for _, child := range entry.Children {
		if child.Type() == atomType {
			return true
		}
		if wave, ok := child.(*mp4ff.WaveBox); ok {
			for _, nested := range wave.Children {
				if nested.Type() == atomType {
					return true
				}
			}
		}
	}
	return false
}

// extractALACParamsFromAudioEntry returns the decoder parameters and the
// sample rate in Hz (0 when the cookie omits it) of the entry's magic cookie.
func extractALACParamsFromAudioEntry(entry *mp4ff.AudioSampleEntryBox) (ALACParams, uint32, error) {
	var raw bytes.Buffer
	if err := entry.Encode(&raw); err != nil {
		return ALACParams{}, 0, err
	}
	data := raw.Bytes()
	// SampleEntry box header (8) + AudioSampleEntry fixed header (28).
	if len(data) < 36 {
		return ALACParams{}, 0, errors.New("alac sample entry too short")
	}
	if body, ok := findChildAtomBody(data[36:], "alac"); ok {
		return parseALACMagicCookie(body)
	}
	if wave, ok := findChildAtomBody(data[36:], "wave"); ok {
		if body, ok := findChildAtomBody(wave, "alac"); ok {
			return parseALACMagicCookie(body)
		}
	}
	return ALACParams{}, 0, errors.New("missing alac config atom")
}

func findChildAtomBody(data []byte, typ string) ([]byte, bool) {
	for pos := 0; pos+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		hdr := 8
		if size == 1 {
			if pos+16 > len(data) {
				return nil, false
			}
			ext := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if ext < 16 || ext > uint64(len(data)-pos) {
				return nil, false
			}
			size = int(ext)
			hdr = 16
		} else if size == 0 {
			size = len(data) - pos
		}
		if size < hdr || pos+size > len(data) {
			return nil, false
		}
		if string(data[pos+4:pos+8]) == typ {
			return data[pos+hdr : pos+size], true
		}
		pos += size
	}
	return nil, false
}

func parseALACMagicCookie(cookie []byte) (ALACParams, uint32, error) {
	if len(cookie) < 24 {
		return ALACParams{}, 0, errors.New("alac config atom too short")
	}
	params := ALACParams{
		MaxSamplesPerFrame: binary.BigEndian.Uint32(cookie[4:8]),
		SampleSize:         cookie[9],
		RiceHistoryMult:    cookie[10],
		RiceInitialHistory: cookie[11],
		RiceLimit:          cookie[12],
		Channels:           cookie[13],
	}
	if params.MaxSamplesPerFrame == 0 || params.SampleSize == 0 || params.Channels == 0 {
		return ALACParams{}, 0, errors.New("invalid alac config atom")
	}
	var rate uint32
	if len(cookie) >= 28 {
		rate = binary.BigEndian.Uint32(cookie[24:28])
		params.SampleRate = rate
	}
	return params, rate, nil
}

func (m *ProgressiveMuxer) resolveHeadReserve() uint64 {
	if m.opts.DisableHeadReserve {
		return 0
	}
	if m.opts.HeadReserve > 0 {
		reserve := m.opts.HeadReserve
		if reserve < minMP4FreeBoxBytes {
			reserve = minMP4FreeBoxBytes
		}
		if reserve > maxHeadReserveBytes {
			reserve = maxHeadReserveBytes
		}
		return reserve
	}
	if m.opts.HeadReserveHint == nil {
		return defaultHeadReserveBytes
	}
	return EstimateHeadReserve(*m.opts.HeadReserveHint, m.initMoov, m.codec, m.alacParams.MaxSamplesPerFrame)
}

// EstimateHeadReserve computes a tight faststart leading free-box budget (in
// bytes, 8-byte aligned) covering the finalized moov box, iTunes text tags,
// optional lyrics/cover artwork, and a 16 KiB post-tag free cushion.
func EstimateHeadReserve(hint HeadReserveHint, initMoov *mp4ff.MoovBox, codec string, alacMaxSamples uint32) uint64 {
	const (
		baseMoovBytes      uint64 = 4 << 10
		lyricsReserveBytes uint64 = 4 << 10
		coverAtomOverhead  uint64 = 512
		fallbackStblBytes  uint64 = 16 << 10
	)
	var stblEst uint64
	if hint.DurationMS > 0 {
		timescale := uint64(48000)
		if initMoov != nil && len(initMoov.Traks) > 0 && initMoov.Traks[0].Mdia != nil && initMoov.Traks[0].Mdia.Mdhd != nil && initMoov.Traks[0].Mdia.Mdhd.Timescale > 0 {
			timescale = uint64(initMoov.Traks[0].Mdia.Mdhd.Timescale)
		}
		var samplesPerFrame uint64
		switch codec {
		case "alac":
			samplesPerFrame = uint64(alacMaxSamples)
			if samplesPerFrame == 0 {
				samplesPerFrame = 4096
			}
		case "ec-3", "ac-3":
			samplesPerFrame = 1536
		default:
			samplesPerFrame = 1024
		}
		estSamples := (uint64(hint.DurationMS)*timescale)/(1000*samplesPerFrame) + 32
		// 4 bytes/sample for stsz + ~0.5 bytes/sample for stco/stts/stsc + 512 B slack.
		stblEst = estSamples*4 + estSamples/2 + 512
	} else {
		stblEst = fallbackStblBytes
	}

	total := baseMoovBytes + stblEst + faststartFreePaddingBytes
	if hint.EmbedLyrics && hint.HasLyrics {
		total += lyricsReserveBytes
	}
	if hint.EmbedCover && hint.CoverBytes > 0 {
		total += uint64(hint.CoverBytes) + coverAtomOverhead
	}
	// Round up to an 8-byte boundary so natural slot margins stay cleanly aligned.
	total = (total + 7) &^ 7
	if total < minMP4FreeBoxBytes {
		total = minMP4FreeBoxBytes
	}
	if total > maxHeadReserveBytes {
		total = maxHeadReserveBytes
	}
	return total
}

// Init inspects a prepared (plaintext) fragmented MP4 init segment and writes
// the progressive M4A leading ftyp, optional faststart head reservation slot,
// and 16-byte mdat placeholder to the underlying io.WriteSeeker.
func (m *ProgressiveMuxer) Init(initSeg *mp4ff.InitSegment) error {
	if m.w == nil && m.sampleHandler == nil {
		return errors.New("progressive mux: nil output writer")
	}
	if initSeg == nil {
		return errors.New("progressive mux: nil init segment")
	}
	for _, child := range initSeg.Children {
		switch child.Type() {
		case "ftyp", "moov", "free", "skip", "wide":
		default:
			return fmt.Errorf("progressive mux: unexpected box %s before moov", child.Type())
		}
	}
	m.initMoov = initSeg.Moov
	info, reason, eligible := inspectProgressiveAudioInit(initSeg.Ftyp, m.initMoov)
	if !eligible {
		return fmt.Errorf("progressive mux: %s", reason)
	}
	m.codec = info.codec
	m.alacParams = info.alacParams
	m.alacSampleRate = info.alacSampleRate
	m.aacConfig = info.aacConfig
	m.initSgpds = info.initSgpds
	if l, ok := extractMoovLoudness(m.initMoov); ok {
		m.loudness = l
	}
	m.packageInfo = extractPackageInfoFromMoov(m.initMoov)
	if m.sampleHandler != nil {
		if m.codec == "alac" {
			if dh, ok := m.sampleHandler.(DecodedALACSampleHandler); ok {
				m.decodedALACHandler = dh
			}
		}
		if err := m.sampleHandler.OnInit(m.buildSampleStreamInfo(info)); err != nil {
			return err
		}
		m.started = true
		return nil
	}
	if m.opts.SampleObserver != nil {
		if m.codec == "alac" {
			if dh, ok := m.opts.SampleObserver.(DecodedALACSampleHandler); ok {
				m.decodedALACHandler = dh
			}
		}
		if err := m.opts.SampleObserver.OnInit(m.buildSampleStreamInfo(info)); err != nil {
			return err
		}
	}
	return m.beginOutput()
}

func (m *ProgressiveMuxer) buildSampleStreamInfo(info progressiveInitInfo) SampleStreamInfo {
	streamInfo := SampleStreamInfo{
		Codec:          info.codec,
		Encryption:     m.initEnc,
		Timescale:      m.initMoov.Traks[0].Mdia.Mdhd.Timescale,
		ALACSampleRate: info.alacSampleRate,
		Loudness:       m.loudness,
	}
	if info.codec == "alac" {
		p := info.alacParams
		streamInfo.ALAC = &p
	}
	return streamInfo
}

func (m *ProgressiveMuxer) beginOutput() error {
	if len(m.initSgpds) > 0 {
		m.sampleGroups = make(map[string]*sampleGroupState, len(m.initSgpds))
		for _, sgpd := range m.initSgpds {
			st, err := newSampleGroupStateFromInit(sgpd)
			if err != nil {
				return fmt.Errorf("progressive mux: init sgpd encode failed: %w", err)
			}
			m.sampleGroups[st.groupingType] = st
			m.sampleGroupOrder = append(m.sampleGroupOrder, st)
		}
	}

	if _, err := m.w.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("progressive mux: seek start: %w", err)
	}
	bw := acquireMuxBufWriter(m.w)

	compatBrands := []string{"M4A ", "mp42", "isom", "iso2"}
	if m.codec == "ec-3" || m.codec == "ac-3" {
		compatBrands = []string{"M4A ", "mp42", "dby1", "isom", "iso2"}
	}
	ftyp := mp4ff.NewFtyp("M4A ", 0, compatBrands)
	if err := ftyp.Encode(bw); err != nil {
		releaseMuxBufWriter(bw)
		return fmt.Errorf("progressive mux: write ftyp: %w", err)
	}
	ftypSize := ftyp.Size()
	headReserve := m.resolveHeadReserve()
	if headReserve > 0 {
		// Write an initial free-box header at ftypSize and seek past the
		// reserved span so OS zero-filling backs the slot without upfront I/O.
		var freeHdr [8]byte
		binary.BigEndian.PutUint32(freeHdr[0:4], uint32(headReserve))
		copy(freeHdr[4:8], "free")
		if _, err := bw.Write(freeHdr[:]); err != nil {
			releaseMuxBufWriter(bw)
			return fmt.Errorf("progressive mux: write head free placeholder: %w", err)
		}
		if err := bw.Flush(); err != nil {
			releaseMuxBufWriter(bw)
			return fmt.Errorf("progressive mux: flush head free placeholder: %w", err)
		}
		if _, err := m.w.Seek(int64(ftypSize+headReserve), io.SeekStart); err != nil {
			releaseMuxBufWriter(bw)
			return fmt.Errorf("progressive mux: seek past head reserve: %w", err)
		}
		bw.Reset(m.w)
	}

	// Reserve 8-byte free box + 8-byte mdat header placeholder. If mdat stays
	// <= 4 GiB, only the 8-byte mdat header is patched on finalize (and its
	// leading 8-byte free box merges into the head slot); if it grows past
	// 4 GiB, both slots become a single 16-byte extended mdat header with zero
	// payload shifting and unchanged sample offsets.
	placeholder := [16]byte{
		0, 0, 0, 8, 'f', 'r', 'e', 'e',
		0, 0, 0, 0, 'm', 'd', 'a', 't',
	}
	if _, err := bw.Write(placeholder[:]); err != nil {
		releaseMuxBufWriter(bw)
		return fmt.Errorf("progressive mux: write mdat placeholder: %w", err)
	}

	m.outBuf = bw
	m.outFtypSize = ftypSize
	m.outHeadReserve = headReserve
	m.outMdatDataPos = ftypSize + headReserve + 16
	m.started = true
	return nil
}

func (m *ProgressiveMuxer) collectFragmentSampleGroups(traf *mp4ff.TrafBox, priorSamples, fragSamples uint64) error {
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
				return fmt.Errorf("progressive mux: unsupported fragment sgpd v%d for %q", b.Version, b.GroupingType)
			}
			if fragSgpds == nil {
				fragSgpds = make(map[string]*mp4ff.SgpdBox, 2)
			}
			if _, dup := fragSgpds[b.GroupingType]; dup {
				return fmt.Errorf("progressive mux: duplicate fragment sgpd for %q", b.GroupingType)
			}
			fragSgpds[b.GroupingType] = b
		case *mp4ff.SbgpBox:
			if isEncryptionGroupingType(b.GroupingType) {
				continue
			}
			if b.Version > 1 {
				return fmt.Errorf("progressive mux: unsupported fragment sbgp v%d for %q", b.Version, b.GroupingType)
			}
			fragSbgps = append(fragSbgps, b)
		}
	}

	seenInFrag := make(map[string]bool, len(fragSbgps))
	for _, sbgp := range fragSbgps {
		gt := sbgp.GroupingType
		if seenInFrag[gt] {
			return fmt.Errorf("progressive mux: duplicate fragment sbgp for %q", gt)
		}
		seenInFrag[gt] = true
		if len(sbgp.SampleCounts) != len(sbgp.GroupDescriptionIndices) {
			return fmt.Errorf("progressive mux: malformed fragment sbgp %q count mismatch", gt)
		}

		if m.sampleGroups == nil {
			m.sampleGroups = make(map[string]*sampleGroupState, 2)
		}
		st := m.sampleGroups[gt]
		if st == nil {
			var ver byte = 1
			var flags uint32
			if fg := fragSgpds[gt]; fg != nil {
				ver, flags = fg.Version, fg.Flags
			}
			st = newSampleGroupState(gt, ver, flags)
			m.sampleGroups[gt] = st
			m.sampleGroupOrder = append(m.sampleGroupOrder, st)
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
			return fmt.Errorf("progressive mux: inconsistent sbgp version/flags for %q", gt)
		}

		var covered uint64
		for i, cnt := range sbgp.SampleCounts {
			if cnt == 0 {
				return fmt.Errorf("progressive mux: zero sample count in sbgp %q", gt)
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
					return fmt.Errorf("progressive mux: sbgp %q references missing fragment sgpd entry %d", gt, idx-sbgpFragmentIndexBase)
				}
				var err error
				mapped, err = st.internEntry(fg.SampleGroupEntries[localIdx])
				if err != nil {
					return fmt.Errorf("progressive mux: intern fragment sgpd %q: %w", gt, err)
				}
			case idx == sbgpFragmentIndexBase:
				return fmt.Errorf("progressive mux: invalid sbgp %q group description index %d", gt, idx)
			default:
				if int(idx) > st.initEntryCount {
					return fmt.Errorf("progressive mux: sbgp %q references init sgpd entry %d of %d", gt, idx, st.initEntryCount)
				}
				mapped = idx
			}
			st.appendRun(uint64(cnt), mapped)
			covered += uint64(cnt)
		}
		if covered > fragSamples {
			return fmt.Errorf("progressive mux: sbgp %q covers %d samples, fragment has %d", gt, covered, fragSamples)
		}
		if covered < fragSamples {
			st.appendRun(fragSamples-covered, 0)
		}
	}

	if fragSamples > 0 {
		for _, st := range m.sampleGroupOrder {
			if st.hasSbgp && !seenInFrag[st.groupingType] {
				st.appendRun(fragSamples, 0)
			}
		}
	}
	return nil
}

func writeAtOrSeek(w io.WriteSeeker, p []byte, off int64) error {
	if wa, ok := w.(io.WriterAt); ok {
		n, err := wa.WriteAt(p, off)
		if err != nil {
			return err
		}
		if n != len(p) {
			return io.ErrShortWrite
		}
		return nil
	}
	if _, err := w.Seek(off, io.SeekStart); err != nil {
		return err
	}
	n, err := w.Write(p)
	if err != nil {
		return err
	}
	if n != len(p) {
		return io.ErrShortWrite
	}
	return nil
}

// Finalize flushes any pending cross-fragment concealed ALAC sample, patches
// the mdat box header (using a 16-byte extended header automatically when mdat
// exceeds 4 GiB with zero payload shifting), and writes the finalized moov box
// into the leading faststart head slot (or at EOF if the head slot was disabled
// or overflowed).
func (m *ProgressiveMuxer) Finalize() (*ProgressiveMuxResult, error) {
	return m.finalizeWithContext(context.Background())
}

func (m *ProgressiveMuxer) finalizeWithContext(ctx context.Context) (*ProgressiveMuxResult, error) {
	if m.sampleHandler != nil {
		if !m.started {
			return nil, errors.New("progressive mux: stream ended before init moov")
		}
		if m.pendingEscape != nil {
			if err := m.flushPendingEscape(ctx, nil); err != nil {
				return nil, err
			}
		}
		if m.sampleCount == 0 {
			return nil, errors.New("progressive mux: no samples written")
		}
		m.releaseALACResources()
		m.closed = true
		return &ProgressiveMuxResult{
			Codec:        m.codec,
			SampleCount:  m.sampleCount,
			InlineVerify: m.buildInlineVerify(),
			Loudness:     m.loudness,
		}, nil
	}
	if !m.started || m.outBuf == nil {
		return nil, errors.New("progressive mux: stream ended before init moov")
	}
	if m.pendingEscape != nil {
		if err := m.flushPendingEscape(ctx, nil); err != nil {
			return nil, err
		}
	}
	if len(m.sampleSizes) == 0 {
		return nil, errors.New("progressive mux: no samples written")
	}
	if err := m.outBuf.Flush(); err != nil {
		return nil, fmt.Errorf("progressive mux: flush mdat: %w", err)
	}

	// Patch mdat box header in place.
	extendedMdat := m.outMdatWritten+8 > math.MaxUint32
	var mdatBoxStart uint64
	if !extendedMdat {
		mdatBoxStart = m.outFtypSize + m.outHeadReserve + 8
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(m.outMdatWritten+8))
		copy(hdr[4:8], "mdat")
		if err := writeAtOrSeek(m.w, hdr[:], int64(mdatBoxStart)); err != nil {
			return nil, fmt.Errorf("progressive mux: patch mdat header: %w", err)
		}
	} else {
		mdatBoxStart = m.outFtypSize + m.outHeadReserve
		var hdr [16]byte
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "mdat")
		binary.BigEndian.PutUint64(hdr[8:16], m.outMdatWritten+16)
		if err := writeAtOrSeek(m.w, hdr[:], int64(mdatBoxStart)); err != nil {
			return nil, fmt.Errorf("progressive mux: patch extended mdat header: %w", err)
		}
	}

	moov, err := m.buildProgressiveMoov()
	if err != nil {
		return nil, err
	}
	var moovBuf bytes.Buffer
	if err := moov.Encode(&moovBuf); err != nil {
		return nil, fmt.Errorf("progressive mux: encode moov: %w", err)
	}
	moovBytes := moovBuf.Bytes()
	slot, err := findMetadataSlot(moovBytes)
	if err != nil {
		return nil, err
	}
	tagged := slot.ilstEnd-slot.ilst > 8
	if tagged && m.outHeadReserve > 0 {
		moovBytes, err = slot.compact(moovBytes)
		if err != nil {
			return nil, err
		}
	}
	moovLen := uint64(len(moovBytes))

	headSlotSize := uint64(0)
	if m.outHeadReserve > 0 {
		headSlotSize = mdatBoxStart - m.outFtypSize
	}
	fitsHead := headSlotSize > 0 && moovLen <= headSlotSize &&
		(headSlotSize-moovLen == 0 || (headSlotSize-moovLen >= minMP4FreeBoxBytes && headSlotSize-moovLen <= math.MaxUint32))

	if fitsHead {
		rem := headSlotSize - moovLen
		at := len(moovBytes)
		if tagged && rem > 0 {
			at, err = openPadding(moovBytes, int(rem))
			if err != nil {
				return nil, err
			}
		}
		if _, err := m.w.Seek(int64(m.outFtypSize), io.SeekStart); err != nil {
			return nil, fmt.Errorf("progressive mux: seek head moov slot: %w", err)
		}
		m.outBuf.Reset(m.w)
		if _, err := m.outBuf.Write(moovBytes[:at]); err != nil {
			return nil, fmt.Errorf("progressive mux: write head moov: %w", err)
		}
		if rem >= minMP4FreeBoxBytes {
			var freeHdr [8]byte
			putFreeHeader(freeHdr[:], int(rem))
			if _, err := m.outBuf.Write(freeHdr[:]); err != nil {
				return nil, fmt.Errorf("progressive mux: write head free box: %w", err)
			}
		}
		if err := m.outBuf.Flush(); err != nil {
			return nil, fmt.Errorf("progressive mux: flush head moov: %w", err)
		}
		// The reservation is already zero-filled. If ilst has siblings, place
		// them at the end of the slot instead of writing the gap again.
		if at < len(moovBytes) {
			if err := writeAtOrSeek(m.w, moovBytes[at:], int64(m.outFtypSize+uint64(at)+rem)); err != nil {
				return nil, fmt.Errorf("progressive mux: write moov suffix: %w", err)
			}
		} else if !extendedMdat && rem >= minMP4FreeBoxBytes {
			// Clear the stale 8-byte pre-mdat header absorbed into free.
			zeroFrom := max(m.outFtypSize+moovLen+minMP4FreeBoxBytes, m.outFtypSize+m.outHeadReserve)
			if zeroFrom < mdatBoxStart {
				var zeros [8]byte
				if err := writeAtOrSeek(m.w, zeros[:mdatBoxStart-zeroFrom], int64(zeroFrom)); err != nil {
					return nil, fmt.Errorf("progressive mux: clear merged free header: %w", err)
				}
			}
		}
	} else {
		// Untagged moov overflowed the reserved head slot (or left an illegal
		// 1-7 byte gap): keep a valid leading free box and append moov at EOF;
		// WriteTags/MigrateFileToFaststart will stream-remux to faststart.
		if headSlotSize >= minMP4FreeBoxBytes && headSlotSize <= math.MaxUint32 {
			var freeHdr [8]byte
			binary.BigEndian.PutUint32(freeHdr[0:4], uint32(headSlotSize))
			copy(freeHdr[4:8], "free")
			if err := writeAtOrSeek(m.w, freeHdr[:], int64(m.outFtypSize)); err != nil {
				return nil, fmt.Errorf("progressive mux: update fallback head free: %w", err)
			}
			if !extendedMdat && m.outFtypSize+minMP4FreeBoxBytes < mdatBoxStart {
				zeroFrom := max(m.outFtypSize+minMP4FreeBoxBytes, m.outFtypSize+m.outHeadReserve)
				if zeroFrom < mdatBoxStart {
					var zeros [8]byte
					if err := writeAtOrSeek(m.w, zeros[:mdatBoxStart-zeroFrom], int64(zeroFrom)); err != nil {
						return nil, fmt.Errorf("progressive mux: clear fallback free header: %w", err)
					}
				}
			}
		}
		if _, err := m.w.Seek(0, io.SeekEnd); err != nil {
			return nil, fmt.Errorf("progressive mux: seek moov tail: %w", err)
		}
		m.outBuf.Reset(m.w)
		if _, err := m.outBuf.Write(moovBytes); err != nil {
			return nil, fmt.Errorf("progressive mux: write tail moov: %w", err)
		}
		if err := m.outBuf.Flush(); err != nil {
			return nil, fmt.Errorf("progressive mux: flush tail moov: %w", err)
		}
	}

	releaseMuxBufWriter(m.outBuf)
	m.outBuf = nil
	m.releaseALACResources()
	m.closed = true

	return &ProgressiveMuxResult{
		Codec:         m.codec,
		SampleCount:   m.sampleCount,
		MdatBytes:     m.outMdatWritten,
		HeadFaststart: fitsHead,
		InlineVerify:  m.buildInlineVerify(),
		Loudness:      m.loudness,
	}, nil
}

func (m *ProgressiveMuxer) buildInlineVerify() InlineVerifyResult {
	var check InlineVerifyResult
	if m.shouldInspectSamples() {
		switch m.codec {
		case "alac":
			check.Codec = m.codec
			check.Verified = m.opts.VerifyInline
			check.SampleCount = m.sampleCount
			if m.repairedPackets > 0 || m.damagedEscapeFrames > 0 || m.concealedEscapeFrames > 0 {
				var indices []int
				if len(m.damagedFrameIndices) > 0 {
					indices = append([]int(nil), m.damagedFrameIndices...)
				}
				var frames []ALACDamagedFrame
				if len(m.damagedFrames) > 0 {
					frames = append([]ALACDamagedFrame(nil), m.damagedFrames...)
				}
				sr := int(m.alacSampleRate)
				if sr == 0 {
					sr = int(m.alacParams.SampleRate)
				}
				check.ALACReport = &ALACRepairReport{
					PatchedPackets:         m.repairedPackets,
					DamagedEscapeFrames:    m.damagedEscapeFrames,
					InvisibleDamagedFrames: m.invisibleDamagedFrames,
					ConcealedEscapeFrames:  m.concealedEscapeFrames,
					EscapeFrames:           m.escapeFrames,
					OversizeFrames:         m.oversizeFrames,
					DamagedFrameIndices:    indices,
					DamagedFrames:          frames,
					TotalPackets:           m.sampleCount,
					SamplesPerFrame:        m.alacParams.MaxSamplesPerFrame,
					BitDepth:               int(m.alacParams.SampleSize),
					SampleRate:             sr,
					PackagedAt:             m.packageInfo.PackagedAt,
					Packager:               m.packageInfo.Packager,
				}
			}
			if m.opts.VerifyInline {
				switch {
				case m.parseErrSample > 0:
					check.Err = fmt.Errorf("mp4: ALAC packet %d of %d does not parse", m.parseErrSample, m.sampleCount)
				case m.unterminated > 0:
					check.Err = fmt.Errorf("mp4: %d ALAC packets of %d lack a clean END element (first: packet %d)",
						m.unterminated, m.sampleCount, m.firstUnterminated)
				}
			}
		case "ec-3", "ac-3":
			if m.opts.VerifyInline {
				check.Codec = m.codec
				check.Verified = true
				check.SampleCount = m.sampleCount
				if m.packetErr != nil {
					check.Err = fmt.Errorf("mp4: %s packet %d of %d: %w", m.codec, m.packetErrSample, m.sampleCount, m.packetErr)
				}
			}
		case "mp4a":
			if m.opts.VerifyInline && m.aacConfig.IsAAC {
				check.Codec = m.codec
				check.Verified = true
				check.SampleCount = m.sampleCount
				if m.packetErr != nil {
					check.Err = fmt.Errorf("mp4: mp4a packet %d of %d: %w", m.packetErrSample, m.sampleCount, m.packetErr)
				}
			}
		}
	}
	return check
}

func (m *ProgressiveMuxer) shouldInspectSamples() bool {
	return m.opts.VerifyInline || (m.codec == "alac" && m.opts.ALACRepair != ALACRepairNone)
}

func (m *ProgressiveMuxer) buildProgressiveMoov() (*mp4ff.MoovBox, error) {
	inMoov := m.initMoov
	inTrak := inMoov.Traks[0]
	inMdhd := inTrak.Mdia.Mdhd
	inMvhd := inMoov.Mvhd
	inTkhd := inTrak.Tkhd

	inMovieTimescale := inMvhd.Timescale
	if inMovieTimescale == 0 {
		inMovieTimescale = inMdhd.Timescale
	}
	movieTimescale := inMovieTimescale

	hasEdts := inTrak.Edts != nil && len(inTrak.Edts.Elst) == 1 && len(inTrak.Edts.Elst[0].Entries) > 0
	hasIndefiniteEdit := false
	if hasEdts {
		for _, e := range inTrak.Edts.Elst[0].Entries {
			if e.MediaTime >= 0 && e.SegmentDuration == 0 {
				hasIndefiniteEdit = true
				break
			}
		}
	}
	// When a fragmented init carries a zero-duration priming placeholder
	// (segment_duration=0, media_time=priming), a coarse movie timescale such
	// as 1000 Hz would quantize elst.segment_duration to whole milliseconds and
	// drop/pad trailing samples in gapless players. Adopting mdhd.Timescale
	// keeps presentation duration exact to the single audio sample.
	if hasIndefiniteEdit {
		movieTimescale = inMdhd.Timescale
	}

	movieDuration := mulDivRound(m.totalDuration, uint64(movieTimescale), uint64(inMdhd.Timescale))
	var outEdts *mp4ff.EdtsBox
	if hasEdts {
		inElst := inTrak.Edts.Elst[0]
		outEntries := make([]mp4ff.ElstEntry, len(inElst.Entries))
		var totalEditDur uint64
		needV1 := false
		for i, entry := range inElst.Entries {
			if entry.MediaTime >= 0 && entry.SegmentDuration == 0 {
				mediaTime := uint64(entry.MediaTime)
				if mediaTime >= m.totalDuration {
					return nil, fmt.Errorf("progressive mux: edit list media_time %d >= media duration %d", mediaTime, m.totalDuration)
				}
				presentationMedia := m.totalDuration - mediaTime
				segDur := mulDivRound(presentationMedia, uint64(movieTimescale), uint64(inMdhd.Timescale))
				if segDur == 0 {
					return nil, errors.New("progressive mux: edit list presentation duration rounds to zero")
				}
				entry.SegmentDuration = segDur
			} else if movieTimescale != inMovieTimescale {
				entry.SegmentDuration = mulDivRound(entry.SegmentDuration, uint64(movieTimescale), uint64(inMovieTimescale))
			}
			outEntries[i] = entry
			totalEditDur += entry.SegmentDuration
			if entry.SegmentDuration > math.MaxUint32 || entry.MediaTime > math.MaxInt32 || entry.MediaTime < math.MinInt32 {
				needV1 = true
			}
		}
		movieDuration = totalEditDur
		elst := &mp4ff.ElstBox{
			Flags:   inElst.Flags,
			Entries: outEntries,
		}
		if needV1 {
			elst.Version = 1
		} else {
			elst.Version = 0
		}
		outEdts = &mp4ff.EdtsBox{}
		outEdts.AddChild(elst)
	}

	mvhd := *inMvhd
	mvhd.Timescale = movieTimescale
	mvhd.Duration = movieDuration
	if mvhd.Rate == 0 {
		mvhd.Rate = 0x00010000
	}
	if mvhd.Volume == 0 {
		mvhd.Volume = 0x0100
	}
	if mvhd.NextTrackID <= inTkhd.TrackID {
		mvhd.NextTrackID = inTkhd.TrackID + 1
	}
	if mvhd.Duration > math.MaxUint32 || mvhd.CreationTime > math.MaxUint32 || mvhd.ModificationTime > math.MaxUint32 {
		mvhd.Version = 1
	} else {
		mvhd.Version = 0
	}

	tkhd := *inTkhd
	tkhd.Flags = 0x000003 // track_enabled | track_in_movie
	tkhd.Duration = movieDuration
	if tkhd.Volume == 0 {
		tkhd.Volume = 0x0100
	}
	if tkhd.Duration > math.MaxUint32 || tkhd.CreationTime > math.MaxUint32 || tkhd.ModificationTime > math.MaxUint32 {
		tkhd.Version = 1
	} else {
		tkhd.Version = 0
	}

	mdhd := *inMdhd
	mdhd.Duration = m.totalDuration
	if mdhd.Duration > math.MaxUint32 || mdhd.CreationTime > math.MaxUint32 || mdhd.ModificationTime > math.MaxUint32 {
		mdhd.Version = 1
	} else {
		mdhd.Version = 0
	}

	stts := &mp4ff.SttsBox{
		SampleCount:     m.sttsCounts,
		SampleTimeDelta: m.sttsDeltas,
	}

	stsc := &mp4ff.StscBox{}
	var prevPerChunk uint32
	for i, cnt := range m.chunkSampleCnts {
		if i == 0 || cnt != prevPerChunk {
			if err := stsc.AddEntry(uint32(i+1), cnt, 1); err != nil {
				return nil, fmt.Errorf("progressive mux: build stsc: %w", err)
			}
			prevPerChunk = cnt
		}
	}

	stsz := &mp4ff.StszBox{
		SampleNumber: uint32(len(m.sampleSizes)),
		SampleSize:   m.sampleSizes,
	}

	stsd := inTrak.Mdia.Minf.Stbl.Stsd
	if m.codec == "alac" {
		if entry, ok := stsd.Children[0].(*mp4ff.AudioSampleEntryBox); ok {
			NormalizeALACSampleEntry(entry, m.alacParams.SampleSize, m.alacSampleRate)
		}
	}
	stbl := mp4ff.NewStblBox()
	stbl.AddChild(stsd)
	stbl.AddChild(stts)
	if m.hasCtts {
		cttsVersion := byte(0)
		for _, off := range m.cttsOffsets {
			if off < 0 {
				cttsVersion = 1
				break
			}
		}
		ctts := &mp4ff.CttsBox{Version: cttsVersion}
		if err := ctts.AddSampleCountsAndOffset(m.cttsCounts, m.cttsOffsets); err != nil {
			return nil, fmt.Errorf("progressive mux: build ctts: %w", err)
		}
		stbl.AddChild(ctts)
	}
	stbl.AddChild(stsc)
	stbl.AddChild(stsz)

	maxOffset := m.chunkOffsets[len(m.chunkOffsets)-1]
	if !m.opts.ForceCo64 && maxOffset <= math.MaxUint32 {
		offsets32 := make([]uint32, len(m.chunkOffsets))
		for i, off := range m.chunkOffsets {
			offsets32[i] = uint32(off)
		}
		stbl.AddChild(&mp4ff.StcoBox{ChunkOffset: offsets32})
	} else {
		stbl.AddChild(&mp4ff.Co64Box{ChunkOffset: m.chunkOffsets})
	}

	for _, sg := range m.sampleGroupOrder {
		if sgpd := sg.buildSgpd(); sgpd != nil {
			stbl.AddChild(sgpd)
		}
		if sbgp := sg.buildSbgp(); sbgp != nil {
			stbl.AddChild(sbgp)
		}
	}

	minf := mp4ff.NewMinfBox()
	if inTrak.Mdia.Minf.Smhd != nil {
		minf.AddChild(inTrak.Mdia.Minf.Smhd)
	} else {
		minf.AddChild(&mp4ff.SmhdBox{})
	}
	if inTrak.Mdia.Minf.Dinf != nil {
		minf.AddChild(inTrak.Mdia.Minf.Dinf)
	} else {
		dinf := &mp4ff.DinfBox{}
		dinf.AddChild(mp4ff.CreateDref())
		minf.AddChild(dinf)
	}
	minf.AddChild(stbl)

	mdia := mp4ff.NewMdiaBox()
	mdia.AddChild(&mdhd)
	mdia.AddChild(inTrak.Mdia.Hdlr)
	mdia.AddChild(minf)

	trak := mp4ff.NewTrakBox()
	trak.AddChild(&tkhd)
	if outEdts != nil {
		trak.AddChild(outEdts)
	}
	trak.AddChild(mdia)
	for _, child := range inTrak.Children {
		if child.Type() == "udta" {
			trak.AddChild(child)
		}
	}

	moov := mp4ff.NewMoovBox()
	moov.AddChild(&mvhd)
	moov.AddChild(trak)
	hasUdta := false
	for _, child := range inMoov.Children {
		if child.Type() == "udta" {
			hasUdta = true
			if udta, ok := child.(*mp4ff.UdtaBox); ok {
				ensureUdtaMetadataShell(udta)
			}
			moov.AddChild(child)
		}
	}
	if !hasUdta {
		moov.AddChild(newMetadataUdtaBox())
	}
	return moov, nil
}

func newMetadataUdtaBox() *mp4ff.UdtaBox {
	udta := &mp4ff.UdtaBox{}
	udta.AddChild(newMetadataMetaBox())
	return udta
}

func newMetadataMetaBox() *mp4ff.MetaBox {
	hdlr := &mp4ff.HdlrBox{HandlerType: "mdir"}
	hdlr.Reserved[0] = binary.BigEndian.Uint32([]byte("appl"))
	meta := mp4ff.CreateMetaBox(0, hdlr)
	meta.AddChild(&mp4ff.IlstBox{})
	return meta
}

func ensureUdtaMetadataShell(udta *mp4ff.UdtaBox) {
	var meta *mp4ff.MetaBox
	for _, child := range udta.Children {
		if box, ok := child.(*mp4ff.MetaBox); ok {
			meta = box
			break
		}
	}
	if meta == nil {
		udta.AddChild(newMetadataMetaBox())
		return
	}
	for _, child := range meta.Children {
		if child.Type() == "ilst" {
			return
		}
	}
	meta.AddChild(&mp4ff.IlstBox{})
}

// NormalizeALACSampleEntry rewrites an ALAC AudioSampleEntry's sample size and
// sample rate fields from the ALAC magic cookie. Apple's fragmented init
// segments always declare 16 bits and 1 Hz for sample rates above 65535;
// writing the cookie's bit depth and halving rates that overflow uint16 (e.g.
// 96/192 kHz -> 48000) matches ffmpeg's muxed output for readers that inspect
// only the sample entry header.
func NormalizeALACSampleEntry(entry *mp4ff.AudioSampleEntryBox, bitDepth uint8, sampleRate uint32) {
	if entry == nil {
		return
	}
	if bitDepth > 0 {
		entry.SampleSize = uint16(bitDepth)
	}
	if sampleRate > 0 {
		for sampleRate > math.MaxUint16 {
			sampleRate /= 2
		}
		entry.SampleRate = uint16(sampleRate)
	}
}

func mulDivRound(val, num, den uint64) uint64 {
	if den == 0 || num == den {
		return val
	}
	hi, lo := bits.Mul64(val, num)
	q, r := bits.Div64(hi, lo, den)
	if r >= (den+1)/2 {
		q++
	}
	return q
}
