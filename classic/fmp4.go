package classic

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"sort"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const (
	defaultFMP4TargetSegmentDur       = 4 * time.Second
	defaultFMP4MaxSegmentBytes  int64 = 64 << 20
	fmp4CoalesceGapBytes        int64 = 256 << 10
)

// FMP4Options configures [OpenFMP4Segmenter].
type FMP4Options struct {
	// InitialProbeBytes controls the initial prefix Range fetch used to read
	// ftyp and moov in one round-trip on faststart assets (default 256 KiB).
	InitialProbeBytes int64
	// MaxMoovBytes bounds the maximum moov box size loaded into memory (default 64 MiB).
	MaxMoovBytes int64
	// TargetSegmentDur sets the target duration for GOP-aligned fMP4 segments
	// (default 4s). Each segment always begins on a video sync (IDR) keyframe.
	TargetSegmentDur time.Duration
	// MaxSegmentBytes caps total upstream Range bytes and decoded payload bytes
	// per fragment or segment pair read (default 64 MiB).
	MaxSegmentBytes int64
}

// FMP4SegmentInfo describes one keyframe-aligned fMP4 segment pair on the
// movie presentation timeline (after applying edit lists and composition time
// offsets).
type FMP4SegmentInfo struct {
	Index            int           `json:"index"`
	Start            time.Duration `json:"start"`
	Duration         time.Duration `json:"duration"`
	VideoSampleStart int           `json:"video_sample_start"`
	VideoSampleCount int           `json:"video_sample_count"`
	AudioSampleStart int           `json:"audio_sample_start"`
	AudioSampleCount int           `json:"audio_sample_count"`
}

type fmp4TrackSample struct {
	offset     int64
	size       int64
	decodeTime uint64
	pts        int64 // presentation time in track timescale after elst + ctts
	dur        uint32
	cto        int32
	isSync     bool
}

type fmp4EditTiming struct {
	emptyDelayTicks uint64 // leading empty edit duration converted to track timescale
	mediaTimeOffset uint64 // initial media_time offset in track timescale
}

type fmp4TrackPlan struct {
	timescale    uint32
	totalDur     uint64 // sum of sample durations in track timescale
	presDur      uint64 // presentation end in track timescale after edit list
	mimeType     string
	initBytes    []byte
	samples      []fmp4TrackSample
	cipher       *streamSampleCipher // nil if track is already cleartext
	hasSignedCTO bool
}

// FMP4Segmenter exposes on-demand, keyframe-aligned, separate-track fMP4
// initialization and media segments (CMAF/MSE compatible) over a Classic
// encrypted or cleartext MP4/M4V container backed by a [RangeSource].
//
// Video and audio tracks are emitted as independent single-track fMP4 streams
// (TrackID 1) so browser Media Source Extensions (MSE) pipelines can share one
// dual-SourceBuffer engine across both Classic MV assets and future split-track
// HLS fMP4 streams.
//
// FMP4Segmenter is safe for concurrent use by multiple goroutines.
type FMP4Segmenter struct {
	src             RangeSource
	fileSize        int64
	maxSegmentBytes int64
	duration        time.Duration
	width           int
	height          int
	video           fmp4TrackPlan
	audio           *fmp4TrackPlan
	segments        []FMP4SegmentInfo
}

// OpenFMP4Segmenter probes ftyp/moov from src, validates and prepares Classic
// decryption keys for encrypted video/audio tracks, builds standalone fMP4
// init segments and RFC 6381 codec strings, and computes a keyframe-aligned
// presentation-time segment index for streaming and seeking.
func OpenFMP4Segmenter(ctx context.Context, src RangeSource, fileSize int64, keysByTrack map[string]TrackKey, opts FMP4Options) (*FMP4Segmenter, error) {
	layout, err := locateClassicHeaders(ctx, src, fileSize, opts.InitialProbeBytes, opts.MaxMoovBytes)
	if err != nil {
		return nil, err
	}

	tracks, err := listClassicTracks(layout.moovBytes)
	if err != nil {
		return nil, err
	}

	var videoRaw, audioRaw *classicTrack
	for i := range tracks {
		tr := &tracks[i]
		switch tr.handler {
		case "vide":
			if videoRaw == nil {
				videoRaw = tr
			}
		case "soun":
			if audioRaw == nil {
				audioRaw = tr
			}
		}
	}
	if videoRaw == nil {
		return nil, errors.New("classic: fmp4 segmenter requires a video track")
	}

	decryptedStarts := make(map[int]bool)
	videoCipher, err := buildTrackCipher(layout.moovBytes, *videoRaw, "video", keysByTrack, decryptedStarts)
	if err != nil {
		return nil, err
	}
	var audioCipher *streamSampleCipher
	if audioRaw != nil {
		audioCipher, err = buildTrackCipher(layout.moovBytes, *audioRaw, "audio", keysByTrack, decryptedStarts)
		if err != nil {
			return nil, err
		}
	}

	moovPatched := append([]byte(nil), layout.moovBytes...)
	if len(decryptedStarts) > 0 {
		patchClassicCodecBoxes(moovPatched, nil, decryptedStarts)
	}

	// Normalize an extended-size (size==1) or open-ended (size==0) outer moov
	// box header in a private copy before decoding with mp4ff, leaving sample
	// table container offsets untouched.
	moovForDecode, err := normalizeOuterMoovHeader(moovPatched)
	if err != nil {
		return nil, err
	}
	box, err := mp4ff.DecodeBox(0, bytes.NewReader(moovForDecode))
	if err != nil {
		return nil, fmt.Errorf("classic: decode patched moov: %w", err)
	}
	moovBox, ok := box.(*mp4ff.MoovBox)
	if !ok || moovBox == nil {
		return nil, errors.New("classic: decoded header is not a moov box")
	}

	var videoTrak, audioTrak *mp4ff.TrakBox
	for _, tr := range moovBox.Traks {
		if tr == nil || tr.Mdia == nil || tr.Mdia.Hdlr == nil {
			continue
		}
		switch tr.Mdia.Hdlr.HandlerType {
		case "vide":
			if videoTrak == nil {
				videoTrak = tr
			}
		case "soun":
			if audioTrak == nil {
				audioTrak = tr
			}
		}
	}
	if videoTrak == nil {
		return nil, errors.New("classic: decoded moov missing video track")
	}

	videoSpans, err := extractTrackSamplesBounded(moovPatched, videoRaw.stbl, uint64(fileSize))
	if err != nil {
		return nil, fmt.Errorf("classic: video sample table: %w", err)
	}
	if err := validateSampleSpans(videoSpans, fileSize); err != nil {
		return nil, fmt.Errorf("classic: video sample bounds: %w", err)
	}
	videoPlan, width, height, err := buildFMP4TrackPlan(videoTrak, videoSpans, videoCipher, true, moovBox.Mvhd)
	if err != nil {
		return nil, fmt.Errorf("classic: build video fmp4 plan: %w", err)
	}

	var audioPlan *fmp4TrackPlan
	if audioTrak != nil && audioRaw != nil {
		audioSpans, aerr := extractTrackSamplesBounded(moovPatched, audioRaw.stbl, uint64(fileSize))
		if aerr != nil {
			return nil, fmt.Errorf("classic: audio sample table: %w", aerr)
		}
		if len(audioSpans) > 0 {
			if aerr := validateSampleSpans(audioSpans, fileSize); aerr != nil {
				return nil, fmt.Errorf("classic: audio sample bounds: %w", aerr)
			}
			ap, _, _, aerr := buildFMP4TrackPlan(audioTrak, audioSpans, audioCipher, false, moovBox.Mvhd)
			if aerr != nil {
				return nil, fmt.Errorf("classic: build audio fmp4 plan: %w", aerr)
			}
			audioPlan = &ap
		}
	}

	targetDur := opts.TargetSegmentDur
	if targetDur <= 0 {
		targetDur = defaultFMP4TargetSegmentDur
	}
	maxSegBytes := opts.MaxSegmentBytes
	if maxSegBytes <= 0 {
		maxSegBytes = defaultFMP4MaxSegmentBytes
	}

	segments := buildFMP4SegmentIndex(videoPlan, audioPlan, targetDur)
	if len(segments) == 0 {
		return nil, errors.New("classic: video track contains no samples")
	}

	dur := ticksToDuration(videoPlan.presDur, videoPlan.timescale)
	if audioPlan != nil {
		if ad := ticksToDuration(audioPlan.presDur, audioPlan.timescale); ad > dur {
			dur = ad
		}
	}

	return &FMP4Segmenter{
		src:             src,
		fileSize:        fileSize,
		maxSegmentBytes: maxSegBytes,
		duration:        dur,
		width:           width,
		height:          height,
		video:           videoPlan,
		audio:           audioPlan,
		segments:        segments,
	}, nil
}

func validateSampleSpans(spans []sampleSpan, fileSize int64) error {
	for i, sp := range spans {
		if sp.Offset < 0 || sp.Size < 0 || sp.Offset > fileSize || sp.Size > fileSize-sp.Offset {
			return fmt.Errorf("sample %d [%d,+%d) out of container bounds (size=%d)", i, sp.Offset, sp.Size, fileSize)
		}
	}
	return nil
}

func normalizeOuterMoovHeader(moov []byte) ([]byte, error) {
	if len(moov) < 8 || string(moov[4:8]) != "moov" {
		return nil, errors.New("classic: invalid moov box header")
	}
	sz := binary.BigEndian.Uint32(moov[0:4])
	if sz != 0 && sz != 1 && int(sz) == len(moov) {
		return moov, nil
	}
	hdrLen := 8
	if sz == 1 {
		if len(moov) < 16 {
			return nil, errors.New("classic: truncated 64-bit moov header")
		}
		hdrLen = 16
	}
	payload := moov[hdrLen:]
	total := uint64(8) + uint64(len(payload))
	if total > math.MaxUint32 {
		return nil, fmt.Errorf("classic: moov size %d exceeds 32-bit header limit", total)
	}
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	copy(out[4:8], "moov")
	copy(out[8:], payload)
	return out, nil
}

func buildTrackCipher(moovBuf []byte, tr classicTrack, trackName string, keysByTrack map[string]TrackKey, decryptedStarts map[int]bool) (*streamSampleCipher, error) {
	enc, err := classifyClassicTrackProtection(moovBuf, tr)
	if err != nil {
		return nil, err
	}
	if !enc {
		return nil, nil
	}
	tk, ok := keysByTrack[trackName]
	if !ok {
		return nil, fmt.Errorf("classic: missing decryption key for encrypted %s track", trackName)
	}
	blk, err := aes.NewCipher(tk.Key)
	if err != nil {
		return nil, fmt.Errorf("classic: %s key: %w", trackName, err)
	}
	if len(tk.IV) != aes.BlockSize {
		return nil, fmt.Errorf("classic: %s IV must be 16 bytes, got %d", trackName, len(tk.IV))
	}
	decryptedStarts[tr.trakStart] = true
	return &streamSampleCipher{
		name:    trackName,
		isVideo: trackName == "video",
		blk:     blk,
		iv:      append([]byte(nil), tk.IV...),
	}, nil
}

func parseTrackEditTiming(trak *mp4ff.TrakBox, trackTimescale, mvhdTimescale uint32) (fmp4EditTiming, *mp4ff.ElstBox, error) {
	if trak.Edts == nil || len(trak.Edts.Elst) == 0 || trak.Edts.Elst[0] == nil || len(trak.Edts.Elst[0].Entries) == 0 {
		return fmp4EditTiming{}, nil, nil
	}
	if len(trak.Edts.Elst) > 1 {
		return fmp4EditTiming{}, nil, errors.New("classic: multiple elst boxes in track edts are not supported for MSE fMP4")
	}
	src := trak.Edts.Elst[0]
	entries := src.Entries

	var timing fmp4EditTiming
	outEntries := make([]mp4ff.ElstEntry, 0, len(entries))

	switch len(entries) {
	case 1:
		e := entries[0]
		if e.MediaTime < 0 || e.MediaRateInteger != 1 || e.MediaRateFraction != 0 {
			return fmp4EditTiming{}, nil, fmt.Errorf("classic: unsupported single elst entry (mediaTime=%d rate=%d.%d)", e.MediaTime, e.MediaRateInteger, e.MediaRateFraction)
		}
		timing.mediaTimeOffset = uint64(e.MediaTime)
		e.SegmentDuration = 0
		outEntries = append(outEntries, e)
	case 2:
		e0, e1 := entries[0], entries[1]
		if e0.MediaTime != -1 || e0.SegmentDuration == 0 {
			return fmp4EditTiming{}, nil, fmt.Errorf("classic: unsupported multi-entry elst (first entry mediaTime=%d segDur=%d)", e0.MediaTime, e0.SegmentDuration)
		}
		if e1.MediaTime < 0 || e1.MediaRateInteger != 1 || e1.MediaRateFraction != 0 {
			return fmp4EditTiming{}, nil, fmt.Errorf("classic: unsupported second elst entry (mediaTime=%d rate=%d.%d)", e1.MediaTime, e1.MediaRateInteger, e1.MediaRateFraction)
		}
		scale := mvhdTimescale
		if scale == 0 {
			scale = trackTimescale
		}
		timing.emptyDelayTicks = rescaleUint64(e0.SegmentDuration, scale, trackTimescale)
		timing.mediaTimeOffset = uint64(e1.MediaTime)
		e1.SegmentDuration = 0
		outEntries = append(outEntries, e0, e1)
	default:
		return fmp4EditTiming{}, nil, fmt.Errorf("classic: edit list with %d entries is not supported for MSE fMP4", len(entries))
	}

	return timing, &mp4ff.ElstBox{
		Version: src.Version,
		Flags:   src.Flags,
		Entries: outEntries,
	}, nil
}

func resolveTrackSampleDescriptionIndex(stbl *mp4ff.StblBox) (int, error) {
	if stbl == nil || stbl.Stsd == nil || len(stbl.Stsd.Children) == 0 {
		return 0, errors.New("stsd has no sample entries")
	}
	if stbl.Stsc == nil || len(stbl.Stsc.SampleDescriptionID) == 0 {
		return 0, nil
	}
	var chosen uint32
	for _, id := range stbl.Stsc.SampleDescriptionID {
		if id == 0 || int(id) > len(stbl.Stsd.Children) {
			return 0, fmt.Errorf("stsc references invalid sample_description_index %d (stsd count=%d)", id, len(stbl.Stsd.Children))
		}
		if chosen == 0 {
			chosen = id
		} else if chosen != id {
			return 0, fmt.Errorf("multiple sample_description_index values (%d, %d) in one track are not supported for fMP4", chosen, id)
		}
	}
	if chosen == 0 {
		return 0, nil
	}
	return int(chosen - 1), nil
}

func buildFMP4TrackPlan(trak *mp4ff.TrakBox, spans []sampleSpan, sc *streamSampleCipher, isVideo bool, mvhd *mp4ff.MvhdBox) (fmp4TrackPlan, int, int, error) {
	if len(spans) == 0 {
		return fmp4TrackPlan{}, 0, 0, errors.New("track has no samples")
	}
	if trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil {
		return fmp4TrackPlan{}, 0, 0, errors.New("track missing mdia/mdhd/stbl")
	}
	stbl := trak.Mdia.Minf.Stbl
	if stbl.Stts == nil || stbl.Stsd == nil {
		return fmp4TrackPlan{}, 0, 0, errors.New("track missing stts or stsd")
	}
	timescale := trak.Mdia.Mdhd.Timescale
	if timescale == 0 {
		return fmp4TrackPlan{}, 0, 0, errors.New("track timescale is zero")
	}

	var mvhdTimescale uint32
	if mvhd != nil {
		mvhdTimescale = mvhd.Timescale
	}
	editTiming, fragElst, err := parseTrackEditTiming(trak, timescale, mvhdTimescale)
	if err != nil {
		return fmp4TrackPlan{}, 0, 0, err
	}

	descIdx, err := resolveTrackSampleDescriptionIndex(stbl)
	if err != nil {
		return fmp4TrackPlan{}, 0, 0, err
	}

	nr := uint32(len(spans))
	durs, err := stbl.Stts.SampleDurations(nr)
	if err != nil {
		return fmp4TrackPlan{}, 0, 0, fmt.Errorf("stts durations: %w", err)
	}

	var ctos []int32
	hasSignedCTO := false
	if stbl.Ctts != nil {
		ctos, err = stbl.Ctts.CompositionTimeOffsets(nr)
		if err != nil {
			return fmp4TrackPlan{}, 0, 0, fmt.Errorf("ctts offsets: %w", err)
		}
		for _, off := range ctos {
			if stbl.Ctts.Version == 0 && off < 0 {
				return fmp4TrackPlan{}, 0, 0, errors.New("classic: unsigned ctts v0 composition offset exceeds signed int32 range")
			}
			if off < 0 {
				hasSignedCTO = true
			}
		}
	}

	var syncMap []bool
	if isVideo && stbl.Stss != nil {
		syncMap, err = stbl.Stss.SampleIsSync(nr)
		if err != nil {
			return fmp4TrackPlan{}, 0, 0, fmt.Errorf("stss sync samples: %w", err)
		}
		if len(syncMap) > 0 && !syncMap[0] {
			return fmp4TrackPlan{}, 0, 0, errors.New("classic: video track does not start with a sync sample")
		}
	}

	samples := make([]fmp4TrackSample, len(spans))
	var decTime uint64
	var maxPresEnd int64
	for i, sp := range spans {
		if sp.Size > maxStreamSampleBytes {
			return fmp4TrackPlan{}, 0, 0, fmt.Errorf("sample %d size %d exceeds limit %d", i, sp.Size, maxStreamSampleBytes)
		}
		var cto int32
		if i < len(ctos) {
			cto = ctos[i]
		}
		isSync := true
		if isVideo && syncMap != nil {
			isSync = syncMap[i]
		}
		pts := int64(decTime) + int64(cto) - int64(editTiming.mediaTimeOffset) + int64(editTiming.emptyDelayTicks)
		if end := pts + int64(durs[i]); end > maxPresEnd {
			maxPresEnd = end
		}
		samples[i] = fmp4TrackSample{
			offset:     sp.Offset,
			size:       sp.Size,
			decodeTime: decTime,
			pts:        pts,
			dur:        durs[i],
			cto:        cto,
			isSync:     isSync,
		}
		decTime += uint64(durs[i])
	}

	var presDur uint64
	if maxPresEnd > 0 {
		presDur = uint64(maxPresEnd)
	}

	initBytes, mimeType, width, height, err := buildSingleTrackInit(trak, descIdx, isVideo, timescale, presDur, hasSignedCTO, fragElst, mvhd)
	if err != nil {
		return fmp4TrackPlan{}, 0, 0, err
	}

	return fmp4TrackPlan{
		timescale:    timescale,
		totalDur:     decTime,
		presDur:      presDur,
		mimeType:     mimeType,
		initBytes:    initBytes,
		samples:      samples,
		cipher:       sc,
		hasSignedCTO: hasSignedCTO,
	}, width, height, nil
}

func buildSingleTrackInit(
	srcTrak *mp4ff.TrakBox,
	descIdx int,
	isVideo bool,
	timescale uint32,
	presTrackDur uint64,
	hasSignedCTO bool,
	fragElst *mp4ff.ElstBox,
	srcMvhd *mp4ff.MvhdBox,
) (initBytes []byte, mimeType string, width, height int, err error) {
	stsd := srcTrak.Mdia.Minf.Stbl.Stsd
	if stsd == nil || descIdx < 0 || descIdx >= len(stsd.Children) {
		return nil, "", 0, 0, errors.New("stsd missing referenced sample entry")
	}

	var sampleEntry mp4ff.Box
	if isVideo {
		vse, ok := stsd.Children[descIdx].(*mp4ff.VisualSampleEntryBox)
		if !ok {
			return nil, "", 0, 0, fmt.Errorf("unexpected video sample entry type %T", stsd.Children[descIdx])
		}
		clean := sanitizeVisualSampleEntry(vse)
		width = int(clean.Width)
		height = int(clean.Height)
		mimeType, err = visualMIMEType(clean)
		if err != nil {
			return nil, "", 0, 0, err
		}
		sampleEntry = clean
	} else {
		ase, ok := stsd.Children[descIdx].(*mp4ff.AudioSampleEntryBox)
		if !ok {
			return nil, "", 0, 0, fmt.Errorf("unexpected audio sample entry type %T", stsd.Children[descIdx])
		}
		clean, cerr := sanitizeAudioSampleEntry(ase)
		if cerr != nil {
			return nil, "", 0, 0, cerr
		}
		mimeType, err = audioMIMEType(clean)
		if err != nil {
			return nil, "", 0, 0, err
		}
		sampleEntry = clean
	}

	init := mp4ff.CreateEmptyInit()

	mvhdTimescale := timescale
	if srcMvhd != nil && srcMvhd.Timescale > 0 {
		mvhdTimescale = srcMvhd.Timescale
	}
	init.Moov.Mvhd.Timescale = mvhdTimescale
	init.Moov.Mvhd.Duration = 0

	lang := "und"
	if srcTrak.Mdia.Mdhd != nil && srcTrak.Mdia.Mdhd.GetLanguage() != "" {
		lang = srcTrak.Mdia.Mdhd.GetLanguage()
	}
	mediaType := "audio"
	if isVideo {
		mediaType = "video"
	}
	trak := init.AddEmptyTrack(timescale, mediaType, lang)
	trak.Tkhd.Flags = 0x000003 // track_enabled | track_in_movie
	trak.Tkhd.Duration = 0
	if isVideo {
		if srcTrak.Tkhd != nil && srcTrak.Tkhd.Width > 0 && srcTrak.Tkhd.Height > 0 {
			trak.Tkhd.Width = srcTrak.Tkhd.Width
			trak.Tkhd.Height = srcTrak.Tkhd.Height
			if width == 0 {
				width = int(srcTrak.Tkhd.Width >> 16)
			}
			if height == 0 {
				height = int(srcTrak.Tkhd.Height >> 16)
			}
		} else {
			trak.Tkhd.Width = mp4ff.Fixed32(uint32(width) << 16)
			trak.Tkhd.Height = mp4ff.Fixed32(uint32(height) << 16)
		}
	} else {
		trak.Tkhd.Volume = 0x0100
	}

	if fragElst != nil {
		edts := &mp4ff.EdtsBox{}
		edts.AddChild(fragElst)
		trak.AddChild(edts)
	}

	trak.Mdia.Minf.Stbl.Stsd.AddChild(sampleEntry)

	// Add mehd with presentation duration in movie timescale inside mvex.
	if init.Moov.Mvex != nil {
		mehdDur := rescaleUint64(presTrackDur, timescale, mvhdTimescale)
		init.Moov.Mvex.AddChild(&mp4ff.MehdBox{
			Version:          1,
			FragmentDuration: int64(mehdDur),
		})
	}

	// Generate ISO/IEC 14496-12 compatible ftyp brands matching the actual
	// fragment boxes (default-base-is-moof, tfdt, and trun v1 when signed CTOs exist).
	ftyp, err := init.GenerateFtyp(mp4ff.FtypOptions{
		Fragments: &mp4ff.FragmentFeatures{
			DefaultBaseIsMoof: true,
			Tfdt:              true,
			TrunV1:            hasSignedCTO,
		},
	})
	if err != nil {
		return nil, "", 0, 0, fmt.Errorf("generate fmp4 ftyp: %w", err)
	}
	init.SetFtyp(ftyp)

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		return nil, "", 0, 0, fmt.Errorf("encode fmp4 init segment: %w", err)
	}
	return buf.Bytes(), mimeType, width, height, nil
}

func sanitizeVisualSampleEntry(src *mp4ff.VisualSampleEntryBox) *mp4ff.VisualSampleEntryBox {
	clean := mp4ff.NewVisualSampleEntryBox(src.Type())
	clean.DataReferenceIndex = 1
	clean.Width = src.Width
	clean.Height = src.Height
	clean.Horizresolution = src.Horizresolution
	clean.Vertresolution = src.Vertresolution
	if clean.Horizresolution == 0 {
		clean.Horizresolution = 0x00480000
	}
	if clean.Vertresolution == 0 {
		clean.Vertresolution = 0x00480000
	}
	clean.FrameCount = src.FrameCount
	if clean.FrameCount == 0 {
		clean.FrameCount = 1
	}
	clean.Depth = src.Depth
	if clean.Depth == 0 {
		clean.Depth = 0x0018
	}
	clean.ColorTableID = -1
	for _, ch := range src.Children {
		if ch == nil {
			continue
		}
		switch ch.Type() {
		case "free", "skip", "sinf":
			continue
		}
		clean.AddChild(ch)
	}
	return clean
}

func sanitizeAudioSampleEntry(src *mp4ff.AudioSampleEntryBox) (*mp4ff.AudioSampleEntryBox, error) {
	// Re-encode and decode a private copy so NormalizeQuickTime does not mutate src.
	var raw bytes.Buffer
	if err := src.Encode(&raw); err != nil {
		return nil, fmt.Errorf("clone audio sample entry: %w", err)
	}
	dec, err := mp4ff.DecodeBox(0, bytes.NewReader(raw.Bytes()))
	if err != nil {
		return nil, fmt.Errorf("decode cloned audio sample entry: %w", err)
	}
	cloned, ok := dec.(*mp4ff.AudioSampleEntryBox)
	if !ok {
		return nil, fmt.Errorf("unexpected cloned audio entry %T", dec)
	}
	if cloned.QuickTimeVersion != 0 {
		if !cloned.NormalizeQuickTime() {
			return nil, fmt.Errorf("classic: QuickTime sound sample entry v%d (%q) cannot be normalized to ISO BMFF for MSE", cloned.QuickTimeVersion, cloned.Type())
		}
	}

	clean := mp4ff.NewAudioSampleEntryBox(cloned.Type())
	clean.DataReferenceIndex = 1
	clean.ChannelCount = cloned.ChannelCount
	if clean.ChannelCount == 0 {
		clean.ChannelCount = 2
	}
	clean.SampleSize = cloned.SampleSize
	if clean.SampleSize == 0 {
		clean.SampleSize = 16
	}
	clean.SampleRate = cloned.SampleRate
	for _, ch := range cloned.Children {
		if ch == nil {
			continue
		}
		switch ch.Type() {
		case "free", "skip", "sinf":
			continue
		case "wave":
			// Only drop wave if normalization already promoted its codec config.
			if cloned.QuickTimeVersion == 0 && cloned.Esds != nil {
				continue
			}
			return nil, fmt.Errorf("classic: unnormalized QuickTime wave box in audio sample entry %q", cloned.Type())
		}
		clean.AddChild(ch)
	}
	if clean.Esds == nil && cloned.Esds != nil {
		clean.AddChild(cloned.Esds)
	}
	return clean, nil
}

func visualMIMEType(vse *mp4ff.VisualSampleEntryBox) (string, error) {
	typ := vse.Type()
	switch typ {
	case "avc1", "avc3":
		if vse.AvcC == nil {
			return "", fmt.Errorf("classic: %s sample entry missing avcC box", typ)
		}
		return fmt.Sprintf(`video/mp4; codecs="%s.%02x%02x%02x"`,
			typ,
			vse.AvcC.AVCProfileIndication,
			vse.AvcC.ProfileCompatibility,
			vse.AvcC.AVCLevelIndication,
		), nil
	case "hvc1", "hev1":
		if vse.HvcC == nil {
			return "", fmt.Errorf("classic: %s sample entry missing hvcC box", typ)
		}
		return fmt.Sprintf(`video/mp4; codecs="%s"`, hevcCodecString(typ, vse.HvcC)), nil
	default:
		return fmt.Sprintf(`video/mp4; codecs="%s"`, typ), nil
	}
}

func hevcCodecString(sampleEntry string, hvcc *mp4ff.HvcCBox) string {
	profileSpace := ""
	switch hvcc.GeneralProfileSpace {
	case 1:
		profileSpace = "A"
	case 2:
		profileSpace = "B"
	case 3:
		profileSpace = "C"
	}
	tier := "L"
	if hvcc.GeneralTierFlag {
		tier = "H"
	}
	compat := bits.Reverse32(hvcc.GeneralProfileCompatibilityFlags)
	cif := hvcc.GeneralConstraintIndicatorFlags
	nrBytes := 6
	for i := 0; i < 5; i++ {
		if cif&0xff == 0 {
			cif >>= 8
			nrBytes--
		} else {
			break
		}
	}
	var constraints bytes.Buffer
	for i := 0; i < nrBytes; i++ {
		fmt.Fprintf(&constraints, ".%X", (cif>>((nrBytes-1-i)*8))&0xff)
	}
	return fmt.Sprintf("%s.%s%d.%X.%s%d%s",
		sampleEntry,
		profileSpace,
		hvcc.GeneralProfileIDC,
		compat,
		tier,
		hvcc.GeneralLevelIDC,
		constraints.String(),
	)
}

func audioMIMEType(ase *mp4ff.AudioSampleEntryBox) (string, error) {
	typ := ase.Type()
	if typ == "mp4a" {
		if ase.Esds == nil || ase.Esds.ESDescriptor.DecConfigDescriptor == nil {
			return "", errors.New("classic: mp4a sample entry missing esds decoder configuration")
		}
		dcd := ase.Esds.ESDescriptor.DecConfigDescriptor
		oti := dcd.ObjectType
		if oti == 0 {
			return "", errors.New("classic: mp4a esds missing objectTypeIndication")
		}
		// Per RFC 6381 Section 3.3, only MPEG-4 Audio (OTI 0x40) appends an
		// Audio Object Type derived from AudioSpecificConfig.
		if oti == 0x40 {
			if dcd.DecSpecificInfo == nil || len(dcd.DecSpecificInfo.DecConfig) == 0 {
				return "", errors.New("classic: mp4a esds missing AudioSpecificConfig for MPEG-4 Audio")
			}
			asc := dcd.DecSpecificInfo.DecConfig
			aot := int(asc[0] >> 3)
			if aot == 31 {
				if len(asc) < 2 {
					return "", errors.New("classic: truncated extended AudioObjectType in mp4a esds")
				}
				aot = 32 + int((asc[0]&0x07)<<3|(asc[1]>>5))
			}
			if aot <= 0 {
				return "", errors.New("classic: invalid AudioObjectType 0 in mp4a esds")
			}
			return fmt.Sprintf(`audio/mp4; codecs="mp4a.40.%d"`, aot), nil
		}
		return fmt.Sprintf(`audio/mp4; codecs="mp4a.%02X"`, oti), nil
	}
	return fmt.Sprintf(`audio/mp4; codecs="%s"`, typ), nil
}

func nonNegativeTicks(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func buildFMP4SegmentIndex(video fmp4TrackPlan, audio *fmp4TrackPlan, targetDur time.Duration) []FMP4SegmentInfo {
	if len(video.samples) == 0 {
		return nil
	}
	var keyframes []int
	for i, s := range video.samples {
		if s.isSync {
			keyframes = append(keyframes, i)
		}
	}
	if len(keyframes) == 0 {
		return nil
	}

	targetTicks := uint64(float64(targetDur) / float64(time.Second) * float64(video.timescale))
	if targetTicks == 0 {
		targetTicks = uint64(video.timescale)
	}

	type videoSpan struct {
		startIdx int
		endIdx   int // exclusive
	}
	var vSpans []videoSpan
	curStart := keyframes[0]
	for k := 1; k < len(keyframes); k++ {
		nextIdx := keyframes[k]
		if nonNegativeTicks(video.samples[nextIdx].pts)-nonNegativeTicks(video.samples[curStart].pts) >= targetTicks {
			vSpans = append(vSpans, videoSpan{startIdx: curStart, endIdx: nextIdx})
			curStart = nextIdx
		}
	}
	vSpans = append(vSpans, videoSpan{startIdx: curStart, endIdx: len(video.samples)})

	segments := make([]FMP4SegmentInfo, len(vSpans))
	audioCursor := 0
	for i, vs := range vSpans {
		vStartPTS := nonNegativeTicks(video.samples[vs.startIdx].pts)
		var vEndPTS uint64
		if vs.endIdx < len(video.samples) {
			vEndPTS = nonNegativeTicks(video.samples[vs.endIdx].pts)
		} else {
			vEndPTS = video.presDur
		}
		if vEndPTS < vStartPTS {
			vEndPTS = vStartPTS
		}

		aStart := audioCursor
		aEnd := audioCursor
		if audio != nil && len(audio.samples) > 0 {
			if i == len(vSpans)-1 {
				aEnd = len(audio.samples)
			} else {
				aEnd = sort.Search(len(audio.samples), func(idx int) bool {
					return compareTrackTime(nonNegativeTicks(audio.samples[idx].pts), audio.timescale, vEndPTS, video.timescale) >= 0
				})
				if aEnd < aStart {
					aEnd = aStart
				}
			}
			audioCursor = aEnd
		}

		segments[i] = FMP4SegmentInfo{
			Index:            i,
			Start:            ticksToDuration(vStartPTS, video.timescale),
			Duration:         ticksToDuration(vEndPTS-vStartPTS, video.timescale),
			VideoSampleStart: vs.startIdx,
			VideoSampleCount: vs.endIdx - vs.startIdx,
			AudioSampleStart: aStart,
			AudioSampleCount: aEnd - aStart,
		}
	}
	return segments
}

// compareTrackTime compares (t1 / scale1) vs (t2 / scale2) using exact integer
// cross-multiplication without overflow or floating-point drift.
func compareTrackTime(t1 uint64, scale1 uint32, t2 uint64, scale2 uint32) int {
	var lhs, rhs big.Int
	lhs.Mul(new(big.Int).SetUint64(t1), new(big.Int).SetUint64(uint64(scale2)))
	rhs.Mul(new(big.Int).SetUint64(t2), new(big.Int).SetUint64(uint64(scale1)))
	return lhs.Cmp(&rhs)
}

func rescaleUint64(val uint64, fromScale, toScale uint32) uint64 {
	if fromScale == 0 || toScale == 0 || fromScale == toScale {
		return val
	}
	var num, den big.Int
	num.Mul(new(big.Int).SetUint64(val), new(big.Int).SetUint64(uint64(toScale)))
	den.SetUint64(uint64(fromScale))
	num.Quo(&num, &den)
	return num.Uint64()
}

func ticksToDuration(ticks uint64, timescale uint32) time.Duration {
	if timescale == 0 {
		return 0
	}
	var num, den big.Int
	num.Mul(new(big.Int).SetUint64(ticks), new(big.Int).SetUint64(uint64(time.Second)))
	den.SetUint64(uint64(timescale))
	num.Quo(&num, &den)
	return time.Duration(num.Int64())
}

// Duration returns the total media presentation duration across video and audio
// tracks after applying edit lists.
func (s *FMP4Segmenter) Duration() time.Duration { return s.duration }

// Width returns the display/coded video width in pixels.
func (s *FMP4Segmenter) Width() int { return s.width }

// Height returns the display/coded video height in pixels.
func (s *FMP4Segmenter) Height() int { return s.height }

// HasAudio reports whether the asset includes an audio track.
func (s *FMP4Segmenter) HasAudio() bool { return s.audio != nil && len(s.audio.samples) > 0 }

// VideoMIMEType returns the RFC 6381 MIME type for MSE SourceBuffer creation.
func (s *FMP4Segmenter) VideoMIMEType() string { return s.video.mimeType }

// AudioMIMEType returns the RFC 6381 MIME type for the audio MSE SourceBuffer,
// or an empty string if the asset has no audio track.
func (s *FMP4Segmenter) AudioMIMEType() string {
	if s.audio == nil {
		return ""
	}
	return s.audio.mimeType
}

// VideoInit returns a copy of the standalone video fMP4 initialization segment.
func (s *FMP4Segmenter) VideoInit() []byte {
	return append([]byte(nil), s.video.initBytes...)
}

// AudioInit returns a copy of the standalone audio fMP4 initialization segment,
// or nil if the asset has no audio track.
func (s *FMP4Segmenter) AudioInit() []byte {
	if s.audio == nil {
		return nil
	}
	return append([]byte(nil), s.audio.initBytes...)
}

// SegmentCount returns the number of keyframe-aligned segments.
func (s *FMP4Segmenter) SegmentCount() int { return len(s.segments) }

// SegmentInfo returns metadata for segment index.
func (s *FMP4Segmenter) SegmentInfo(index int) (FMP4SegmentInfo, bool) {
	if index < 0 || index >= len(s.segments) {
		return FMP4SegmentInfo{}, false
	}
	return s.segments[index], true
}

// SegmentIndexForTime returns the segment index whose presentation start time
// is at or immediately before d, clamped to [0, SegmentCount()-1].
func (s *FMP4Segmenter) SegmentIndexForTime(d time.Duration) int {
	if len(s.segments) == 0 || d <= 0 {
		return 0
	}
	idx := sort.Search(len(s.segments), func(i int) bool {
		return s.segments[i].Start > d
	}) - 1
	if idx < 0 {
		return 0
	}
	if idx >= len(s.segments) {
		return len(s.segments) - 1
	}
	return idx
}

type byteSpan struct {
	start int64
	end   int64
}

type fetchedSpan struct {
	start int64
	end   int64
	data  []byte
}

func (s *FMP4Segmenter) fetchSamplesBounded(ctx context.Context, lists ...[]fmp4TrackSample) ([]fetchedSpan, error) {
	var rawSpans []byteSpan
	var payloadBytes int64
	for _, list := range lists {
		for _, sp := range list {
			if sp.size == 0 {
				continue
			}
			if sp.size > s.maxSegmentBytes-payloadBytes {
				return nil, fmt.Errorf("classic: fmp4 segment payload exceeds limit %d bytes", s.maxSegmentBytes)
			}
			payloadBytes += sp.size
			rawSpans = append(rawSpans, byteSpan{start: sp.offset, end: sp.offset + sp.size})
		}
	}
	if len(rawSpans) == 0 {
		return nil, nil
	}

	sort.Slice(rawSpans, func(i, j int) bool {
		if rawSpans[i].start != rawSpans[j].start {
			return rawSpans[i].start < rawSpans[j].start
		}
		return rawSpans[i].end < rawSpans[j].end
	})

	// Coalesce adjacent or near-adjacent spans (gap <= 256 KiB) while bounding
	// total fetched bytes across all spans by maxSegmentBytes.
	merged := make([]byteSpan, 0, len(rawSpans))
	cur := rawSpans[0]
	for _, sp := range rawSpans[1:] {
		if sp.start <= cur.end+fmp4CoalesceGapBytes {
			if sp.end > cur.end {
				cur.end = sp.end
			}
			continue
		}
		merged = append(merged, cur)
		cur = sp
	}
	merged = append(merged, cur)

	var totalFetch int64
	for _, m := range merged {
		spanLen := m.end - m.start
		if spanLen > s.maxSegmentBytes-totalFetch {
			return nil, fmt.Errorf("classic: fmp4 segment Range fetch (%d bytes) exceeds limit %d bytes", totalFetch+spanLen, s.maxSegmentBytes)
		}
		totalFetch += spanLen
	}

	out := make([]fetchedSpan, 0, len(merged))
	for _, m := range merged {
		data, err := readRangeExact(ctx, s.src, s.fileSize, m.start, m.end-m.start)
		if err != nil {
			return nil, err
		}
		out = append(out, fetchedSpan{start: m.start, end: m.end, data: data})
	}
	return out, nil
}

func sliceFromFetchedSpans(spans []fetchedSpan, offset, size int64) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	end := offset + size
	idx := sort.Search(len(spans), func(i int) bool {
		return spans[i].end > offset
	})
	if idx >= len(spans) || spans[idx].start > offset || spans[idx].end < end {
		return nil, fmt.Errorf("classic: sample [%d,+%d) not covered by fetched spans", offset, size)
	}
	rel := offset - spans[idx].start
	return append([]byte(nil), spans[idx].data[rel:rel+size]...), nil
}

// ReadVideoSegment fetches, decrypts, and encodes the standalone video fMP4
// media fragment (moof+mdat) for segment index.
func (s *FMP4Segmenter) ReadVideoSegment(ctx context.Context, index int, seqNumber uint32) ([]byte, error) {
	info, ok := s.SegmentInfo(index)
	if !ok {
		return nil, fmt.Errorf("classic: fmp4 segment index %d out of range [0, %d)", index, len(s.segments))
	}
	samples := s.video.samples[info.VideoSampleStart : info.VideoSampleStart+info.VideoSampleCount]
	spans, err := s.fetchSamplesBounded(ctx, samples)
	if err != nil {
		return nil, err
	}
	return encodeFragmentFromSpans(spans, samples, s.video.cipher, true, seqNumber)
}

// ReadAudioSegment fetches, decrypts, and encodes the standalone audio fMP4
// media fragment (moof+mdat) for segment index. Returns (nil, nil) if the asset
// has no audio track or segment index contains zero audio samples.
func (s *FMP4Segmenter) ReadAudioSegment(ctx context.Context, index int, seqNumber uint32) ([]byte, error) {
	info, ok := s.SegmentInfo(index)
	if !ok {
		return nil, fmt.Errorf("classic: fmp4 segment index %d out of range [0, %d)", index, len(s.segments))
	}
	if s.audio == nil || info.AudioSampleCount == 0 {
		return nil, nil
	}
	samples := s.audio.samples[info.AudioSampleStart : info.AudioSampleStart+info.AudioSampleCount]
	spans, err := s.fetchSamplesBounded(ctx, samples)
	if err != nil {
		return nil, err
	}
	return encodeFragmentFromSpans(spans, samples, s.audio.cipher, false, seqNumber)
}

// ReadSegmentPair fetches the tightly coalesced upstream byte spans covering
// both video and audio samples for segment index (typically one Range request
// for interleaved mdat layouts), decrypts both tracks in memory, and returns
// their independent fMP4 media fragments.
func (s *FMP4Segmenter) ReadSegmentPair(ctx context.Context, index int, seqNumber uint32) (videoFrag, audioFrag []byte, err error) {
	info, ok := s.SegmentInfo(index)
	if !ok {
		return nil, nil, fmt.Errorf("classic: fmp4 segment index %d out of range [0, %d)", index, len(s.segments))
	}
	vSamples := s.video.samples[info.VideoSampleStart : info.VideoSampleStart+info.VideoSampleCount]
	var aSamples []fmp4TrackSample
	if s.audio != nil && info.AudioSampleCount > 0 {
		aSamples = s.audio.samples[info.AudioSampleStart : info.AudioSampleStart+info.AudioSampleCount]
	}

	spans, err := s.fetchSamplesBounded(ctx, vSamples, aSamples)
	if err != nil {
		return nil, nil, err
	}
	videoFrag, err = encodeFragmentFromSpans(spans, vSamples, s.video.cipher, true, seqNumber)
	if err != nil {
		return nil, nil, err
	}
	if len(aSamples) > 0 {
		audioFrag, err = encodeFragmentFromSpans(spans, aSamples, s.audio.cipher, false, seqNumber)
		if err != nil {
			return nil, nil, err
		}
	}
	return videoFrag, audioFrag, nil
}

func encodeFragmentFromSpans(spans []fetchedSpan, samples []fmp4TrackSample, sc *streamSampleCipher, isVideo bool, seqNumber uint32) ([]byte, error) {
	if seqNumber == 0 {
		seqNumber = 1
	}
	frag, err := mp4ff.CreateFragment(seqNumber, 1)
	if err != nil {
		return nil, fmt.Errorf("classic: create fmp4 fragment: %w", err)
	}
	var ctBuf []byte
	for _, sp := range samples {
		data, err := sliceFromFetchedSpans(spans, sp.offset, sp.size)
		if err != nil {
			return nil, err
		}
		decryptStreamSampleInPlace(data, sc, &ctBuf)

		flags := mp4ff.SyncSampleFlags
		if isVideo && !sp.isSync {
			flags = mp4ff.NonSyncSampleFlags
		}
		frag.AddFullSample(mp4ff.FullSample{
			Sample: mp4ff.Sample{
				Flags:                 flags,
				Dur:                   sp.dur,
				Size:                  uint32(sp.size),
				CompositionTimeOffset: sp.cto,
			},
			DecodeTime: sp.decodeTime,
			Data:       data,
		})
	}
	var out bytes.Buffer
	if err := frag.Encode(&out); err != nil {
		return nil, fmt.Errorf("classic: encode fmp4 fragment: %w", err)
	}
	return out.Bytes(), nil
}
