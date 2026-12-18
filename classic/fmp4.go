package classic

import (
	"bytes"
	"context"
	"crypto/aes"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"sort"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const defaultFMP4TargetSegmentDur = 4 * time.Second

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
}

// FMP4SegmentInfo describes one keyframe-aligned fMP4 segment pair.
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
	dur        uint32
	cto        int32
	isSync     bool
}

type fmp4TrackPlan struct {
	timescale uint32
	totalDur  uint64
	mimeType  string
	initBytes []byte
	samples   []fmp4TrackSample
	cipher    *streamSampleCipher // nil if track is already cleartext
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
	src      RangeSource
	fileSize int64
	duration time.Duration
	width    int
	height   int
	video    fmp4TrackPlan
	audio    *fmp4TrackPlan
	segments []FMP4SegmentInfo
}

// OpenFMP4Segmenter probes ftyp/moov from src, validates and prepares Classic
// decryption keys for encrypted video/audio tracks, builds standalone fMP4
// init segments and RFC 6381 codec strings, and computes a keyframe-aligned
// segment index for streaming and seeking.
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

	box, err := mp4ff.DecodeBox(0, bytes.NewReader(moovPatched))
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
		ap, _, _, aerr := buildFMP4TrackPlan(audioTrak, audioSpans, audioCipher, false, moovBox.Mvhd)
		if aerr != nil {
			return nil, fmt.Errorf("classic: build audio fmp4 plan: %w", aerr)
		}
		audioPlan = &ap
	}

	targetDur := opts.TargetSegmentDur
	if targetDur <= 0 {
		targetDur = defaultFMP4TargetSegmentDur
	}
	segments := buildFMP4SegmentIndex(videoPlan, audioPlan, targetDur)
	if len(segments) == 0 {
		return nil, errors.New("classic: video track contains no samples")
	}

	dur := ticksToDuration(videoPlan.totalDur, videoPlan.timescale)
	if audioPlan != nil {
		if ad := ticksToDuration(audioPlan.totalDur, audioPlan.timescale); ad > dur {
			dur = ad
		}
	}

	return &FMP4Segmenter{
		src:      src,
		fileSize: fileSize,
		duration: dur,
		width:    width,
		height:   height,
		video:    videoPlan,
		audio:    audioPlan,
		segments: segments,
	}, nil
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

	nr := uint32(len(spans))
	durs, err := stbl.Stts.SampleDurations(nr)
	if err != nil {
		return fmp4TrackPlan{}, 0, 0, fmt.Errorf("stts durations: %w", err)
	}

	var ctos []int32
	if stbl.Ctts != nil {
		ctos, err = stbl.Ctts.CompositionTimeOffsets(nr)
		if err != nil {
			return fmp4TrackPlan{}, 0, 0, fmt.Errorf("ctts offsets: %w", err)
		}
	}

	var syncMap []bool
	if isVideo && stbl.Stss != nil {
		syncMap, err = stbl.Stss.SampleIsSync(nr)
		if err != nil {
			return fmp4TrackPlan{}, 0, 0, fmt.Errorf("stss sync samples: %w", err)
		}
	}

	samples := make([]fmp4TrackSample, len(spans))
	var decTime uint64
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
		samples[i] = fmp4TrackSample{
			offset:     sp.Offset,
			size:       sp.Size,
			decodeTime: decTime,
			dur:        durs[i],
			cto:        cto,
			isSync:     isSync,
		}
		decTime += uint64(durs[i])
	}

	initBytes, mimeType, width, height, err := buildSingleTrackInit(trak, isVideo, timescale, decTime, mvhd)
	if err != nil {
		return fmp4TrackPlan{}, 0, 0, err
	}

	return fmp4TrackPlan{
		timescale: timescale,
		totalDur:  decTime,
		mimeType:  mimeType,
		initBytes: initBytes,
		samples:   samples,
		cipher:    sc,
	}, width, height, nil
}

func buildSingleTrackInit(srcTrak *mp4ff.TrakBox, isVideo bool, timescale uint32, totalTrackDur uint64, srcMvhd *mp4ff.MvhdBox) (initBytes []byte, mimeType string, width, height int, err error) {
	stsd := srcTrak.Mdia.Minf.Stbl.Stsd
	if stsd == nil || len(stsd.Children) == 0 {
		return nil, "", 0, 0, errors.New("stsd has no sample entries")
	}

	var sampleEntry mp4ff.Box
	if isVideo {
		vse, ok := stsd.Children[0].(*mp4ff.VisualSampleEntryBox)
		if !ok {
			return nil, "", 0, 0, fmt.Errorf("unexpected video sample entry type %T", stsd.Children[0])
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
		ase, ok := stsd.Children[0].(*mp4ff.AudioSampleEntryBox)
		if !ok {
			return nil, "", 0, 0, fmt.Errorf("unexpected audio sample entry type %T", stsd.Children[0])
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
	init.SetFtyp(mp4ff.NewFtyp("isom", 0x200, []string{"isom", "iso5", "iso6", "mp41"}))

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

	// Preserve edit list (e.g. H.264 initial CTS shift or AAC encoder delay)
	// in fragmented CMAF form (segment_duration=0 on active media edits).
	if srcTrak.Edts != nil && len(srcTrak.Edts.Elst) > 0 {
		if elst := buildFragmentedElst(srcTrak.Edts.Elst[0]); elst != nil {
			edts := &mp4ff.EdtsBox{}
			edts.AddChild(elst)
			trak.AddChild(edts)
		}
	}

	trak.Mdia.Minf.Stbl.Stsd.AddChild(sampleEntry)

	// Add mehd with movie-timescale duration inside mvex so players know total length.
	if init.Moov.Mvex != nil {
		mehdDur := rescaleUint64(totalTrackDur, timescale, mvhdTimescale)
		init.Moov.Mvex.AddChild(&mp4ff.MehdBox{
			Version:          1,
			FragmentDuration: int64(mehdDur),
		})
	}

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		return nil, "", 0, 0, fmt.Errorf("encode fmp4 init segment: %w", err)
	}
	return buf.Bytes(), mimeType, width, height, nil
}

func buildFragmentedElst(src *mp4ff.ElstBox) *mp4ff.ElstBox {
	if src == nil || len(src.Entries) == 0 {
		return nil
	}
	entries := make([]mp4ff.ElstEntry, len(src.Entries))
	for i, e := range src.Entries {
		if e.MediaTime >= 0 {
			// Fragmented MP4 / CMAF signals an open-ended media edit with SegmentDuration=0.
			e.SegmentDuration = 0
		}
		entries[i] = e
	}
	return &mp4ff.ElstBox{
		Version: src.Version,
		Flags:   src.Flags,
		Entries: entries,
	}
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
	cloned.NormalizeQuickTime()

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
		case "free", "skip", "sinf", "wave":
			continue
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
		space := ""
		switch vse.HvcC.GeneralProfileSpace {
		case 1:
			space = "A"
		case 2:
			space = "B"
		case 3:
			space = "C"
		}
		tier := "L"
		if vse.HvcC.GeneralTierFlag {
			tier = "H"
		}
		compat := bits.Reverse32(vse.HvcC.GeneralProfileCompatibilityFlags)
		return fmt.Sprintf(`video/mp4; codecs="%s.%s%d.%X.%s%d.B0"`,
			typ,
			space,
			vse.HvcC.GeneralProfileIDC,
			compat,
			tier,
			vse.HvcC.GeneralLevelIDC,
		), nil
	default:
		return fmt.Sprintf(`video/mp4; codecs="%s"`, typ), nil
	}
}

func audioMIMEType(ase *mp4ff.AudioSampleEntryBox) (string, error) {
	typ := ase.Type()
	if typ == "mp4a" {
		if ase.Esds != nil && ase.Esds.ESDescriptor.DecConfigDescriptor != nil {
			dcd := ase.Esds.ESDescriptor.DecConfigDescriptor
			oti := dcd.ObjectType
			if oti == 0 {
				oti = 0x40
			}
			if dcd.DecSpecificInfo != nil && len(dcd.DecSpecificInfo.DecConfig) >= 1 {
				asc := dcd.DecSpecificInfo.DecConfig
				aot := int(asc[0] >> 3)
				if aot == 31 && len(asc) >= 2 {
					aot = 32 + int((asc[0]&0x07)<<3|(asc[1]>>5))
				}
				if aot > 0 {
					return fmt.Sprintf(`audio/mp4; codecs="mp4a.%02x.%d"`, oti, aot), nil
				}
			}
			return fmt.Sprintf(`audio/mp4; codecs="mp4a.%02x.2"`, oti), nil
		}
		return `audio/mp4; codecs="mp4a.40.2"`, nil
	}
	return fmt.Sprintf(`audio/mp4; codecs="%s"`, typ), nil
}

func buildFMP4SegmentIndex(video fmp4TrackPlan, audio *fmp4TrackPlan, targetDur time.Duration) []FMP4SegmentInfo {
	if len(video.samples) == 0 {
		return nil
	}
	var keyframes []int
	for i, s := range video.samples {
		if s.isSync || i == 0 {
			keyframes = append(keyframes, i)
		}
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
		if video.samples[nextIdx].decodeTime-video.samples[curStart].decodeTime >= targetTicks {
			vSpans = append(vSpans, videoSpan{startIdx: curStart, endIdx: nextIdx})
			curStart = nextIdx
		}
	}
	vSpans = append(vSpans, videoSpan{startIdx: curStart, endIdx: len(video.samples)})

	segments := make([]FMP4SegmentInfo, len(vSpans))
	audioCursor := 0
	for i, vs := range vSpans {
		vStartTicks := video.samples[vs.startIdx].decodeTime
		var vEndTicks uint64
		if vs.endIdx < len(video.samples) {
			vEndTicks = video.samples[vs.endIdx].decodeTime
		} else {
			vEndTicks = video.totalDur
		}

		aStart := audioCursor
		aEnd := audioCursor
		if audio != nil && len(audio.samples) > 0 {
			if i == len(vSpans)-1 {
				aEnd = len(audio.samples)
			} else {
				aEnd = sort.Search(len(audio.samples), func(idx int) bool {
					return compareTrackTime(audio.samples[idx].decodeTime, audio.timescale, vEndTicks, video.timescale) >= 0
				})
				if aEnd < aStart {
					aEnd = aStart
				}
			}
			audioCursor = aEnd
		}

		segments[i] = FMP4SegmentInfo{
			Index:            i,
			Start:            ticksToDuration(vStartTicks, video.timescale),
			Duration:         ticksToDuration(vEndTicks-vStartTicks, video.timescale),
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

// Duration returns the total media duration across video and audio tracks.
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

// SegmentIndexForTime returns the segment index whose keyframe starts at or
// immediately before d, clamped to [0, SegmentCount()-1].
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

// ReadVideoSegment fetches, decrypts, and encodes the standalone video fMP4
// media fragment (moof+mdat) for segment index.
func (s *FMP4Segmenter) ReadVideoSegment(ctx context.Context, index int, seqNumber uint32) ([]byte, error) {
	info, ok := s.SegmentInfo(index)
	if !ok {
		return nil, fmt.Errorf("classic: fmp4 segment index %d out of range [0, %d)", index, len(s.segments))
	}
	samples := s.video.samples[info.VideoSampleStart : info.VideoSampleStart+info.VideoSampleCount]
	return s.readSingleTrackFragment(ctx, samples, s.video.cipher, true, seqNumber)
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
	return s.readSingleTrackFragment(ctx, samples, s.audio.cipher, false, seqNumber)
}

// ReadSegmentPair fetches the combined upstream byte span covering both video
// and audio samples for segment index in a single Range request (when tracks
// are interleaved in mdat), decrypts both tracks in memory, and returns their
// independent fMP4 media fragments.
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
	if len(aSamples) == 0 {
		vf, err := s.readSingleTrackFragment(ctx, vSamples, s.video.cipher, true, seqNumber)
		return vf, nil, err
	}

	vMin, vMax := sampleByteBounds(vSamples)
	aMin, aMax := sampleByteBounds(aSamples)

	// Coalesce into one upstream Range request whenever the two track spans
	// are interleaved or separated by at most 256 KiB; otherwise fetch each
	// track's span independently to avoid downloading huge gaps.
	const maxCoalesceGap int64 = 256 << 10
	gap := int64(0)
	if vMax < aMin {
		gap = aMin - vMax
	} else if aMax < vMin {
		gap = vMin - aMax
	}
	if gap > maxCoalesceGap {
		vf, err := s.readSingleTrackFragment(ctx, vSamples, s.video.cipher, true, seqNumber)
		if err != nil {
			return nil, nil, err
		}
		af, err := s.readSingleTrackFragment(ctx, aSamples, s.audio.cipher, false, seqNumber)
		if err != nil {
			return nil, nil, err
		}
		return vf, af, nil
	}

	minOff := vMin
	if aMin < minOff {
		minOff = aMin
	}
	maxEnd := vMax
	if aMax > maxEnd {
		maxEnd = aMax
	}

	raw, err := readRangeExact(ctx, s.src, s.fileSize, minOff, maxEnd-minOff)
	if err != nil {
		return nil, nil, err
	}

	videoFrag, err = encodeFragmentFromBuffer(raw, minOff, vSamples, s.video.cipher, true, seqNumber)
	if err != nil {
		return nil, nil, err
	}
	audioFrag, err = encodeFragmentFromBuffer(raw, minOff, aSamples, s.audio.cipher, false, seqNumber)
	if err != nil {
		return nil, nil, err
	}
	return videoFrag, audioFrag, nil
}

func sampleByteBounds(samples []fmp4TrackSample) (minOff, maxEnd int64) {
	if len(samples) == 0 {
		return 0, 0
	}
	minOff = samples[0].offset
	maxEnd = samples[0].offset + samples[0].size
	for _, s := range samples[1:] {
		if s.offset < minOff {
			minOff = s.offset
		}
		if end := s.offset + s.size; end > maxEnd {
			maxEnd = end
		}
	}
	return minOff, maxEnd
}

func (s *FMP4Segmenter) readSingleTrackFragment(ctx context.Context, samples []fmp4TrackSample, sc *streamSampleCipher, isVideo bool, seqNumber uint32) ([]byte, error) {
	if len(samples) == 0 {
		return nil, nil
	}
	minOff, maxEnd := sampleByteBounds(samples)
	raw, err := readRangeExact(ctx, s.src, s.fileSize, minOff, maxEnd-minOff)
	if err != nil {
		return nil, err
	}
	return encodeFragmentFromBuffer(raw, minOff, samples, sc, isVideo, seqNumber)
}

func encodeFragmentFromBuffer(raw []byte, baseOffset int64, samples []fmp4TrackSample, sc *streamSampleCipher, isVideo bool, seqNumber uint32) ([]byte, error) {
	if seqNumber == 0 {
		seqNumber = 1
	}
	frag, err := mp4ff.CreateFragment(seqNumber, 1)
	if err != nil {
		return nil, fmt.Errorf("classic: create fmp4 fragment: %w", err)
	}
	var ctBuf []byte
	for _, sp := range samples {
		rel := sp.offset - baseOffset
		if rel < 0 || rel+sp.size > int64(len(raw)) {
			return nil, fmt.Errorf("classic: sample [%d,+%d) outside fetched span [%d,+%d)", sp.offset, sp.size, baseOffset, len(raw))
		}
		data := append([]byte(nil), raw[rel:rel+sp.size]...)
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
