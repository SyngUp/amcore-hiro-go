package mp4

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// SubtitleCue is one timed subtitle caption entry for tx3g MP4 muxing.
type SubtitleCue struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

// SubtitleTrackInput describes one 3GPP/QuickTime soft-subtitle (sbtl / tx3g)
// track to mux alongside video and audio in [MuxInterleavedMP4].
type SubtitleTrackInput struct {
	Language string // ISO-639-1 or ISO-639-2/T (e.g. "en", "eng", "ja")
	Name     string // Display handler name (e.g. "English")
	Forced   bool
	Cues     []SubtitleCue
}

type builtSubtitleTrack struct {
	trackID   uint32
	langCode  uint16
	name      string
	width     uint32 // 16.16 fixed-point
	height    uint32 // 16.16 fixed-point
	offsetY   uint32 // 16.16 fixed-point vertical placement
	timescale uint32
	duration  uint64 // in subtitle timescale (1000 = ms)
	samples   []mediaSample
	payload   []byte // concatenated tx3g sample bytes
	relOffset uint64 // offset of payload relative to mdat data start
}

const subtitleTimescale = uint32(1000)

func buildSubtitleTracks(inputs []SubtitleTrackInput, video *parsedTrack, baseRelOffset uint64) ([]builtSubtitleTrack, uint64) {
	if len(inputs) == 0 {
		return nil, baseRelOffset
	}
	vidW := video.Tkhd.Width >> 16
	vidH := video.Tkhd.Height >> 16
	if vidW == 0 {
		vidW = 1920
	}
	if vidH == 0 {
		vidH = 1080
	}
	subH := max(uint32(60), vidH*15/100)
	subY := uint32(0)
	if vidH > subH {
		subY = vidH - subH
	}

	var out []builtSubtitleTrack
	relOff := baseRelOffset
	nextID := uint32(3)
	for _, in := range inputs {
		built, ok := buildSingleSubtitleTrack(nextID, in, vidW, subH, subY, relOff)
		if !ok {
			continue
		}
		relOff += uint64(len(built.payload))
		out = append(out, built)
		nextID++
	}
	return out, relOff
}

func buildSingleSubtitleTrack(trackID uint32, in SubtitleTrackInput, widthPx, heightPx, offsetYPx uint32, relOff uint64) (builtSubtitleTrack, bool) {
	type normCue struct {
		startMS uint64
		endMS   uint64
		text    string
	}
	var cues []normCue
	for _, c := range in.Cues {
		txt := strings.TrimSpace(strings.ReplaceAll(c.Text, "\r\n", "\n"))
		if txt == "" {
			continue
		}
		s := max(int64(0), c.Start.Milliseconds())
		e := c.End.Milliseconds()
		if e <= s {
			e = s + 2000
		}
		cues = append(cues, normCue{startMS: uint64(s), endMS: uint64(e), text: txt})
	}
	if len(cues) == 0 {
		return builtSubtitleTrack{}, false
	}
	sort.SliceStable(cues, func(i, j int) bool {
		if cues[i].startMS != cues[j].startMS {
			return cues[i].startMS < cues[j].startMS
		}
		return cues[i].endMS < cues[j].endMS
	})

	var (
		samples []mediaSample
		payload []byte
		cursor  uint64
	)
	appendSample := func(dur uint64, text string) {
		if dur == 0 {
			return
		}
		// Split >MaxUint32 durations safely (theoretical multi-day edge case).
		raw := encodeTx3gSample(text)
		for dur > 0 {
			step := dur
			if step > math.MaxUint32 {
				step = math.MaxUint32
			}
			samples = append(samples, mediaSample{
				Duration:  uint32(step),
				Size:      uint32(len(raw)),
				DescIndex: 1,
				IsSync:    true,
			})
			payload = append(payload, raw...)
			dur -= step
		}
	}

	for i, c := range cues {
		if c.startMS > cursor {
			appendSample(c.startMS-cursor, "")
			cursor = c.startMS
		}
		end := c.endMS
		if i+1 < len(cues) && cues[i+1].startMS < end && cues[i+1].startMS > cursor {
			end = cues[i+1].startMS
		}
		if end <= cursor {
			continue
		}
		appendSample(end-cursor, c.text)
		cursor = end
	}
	// Trailing empty sample so players clear the final cue cleanly at endMS.
	appendSample(100, "")
	cursor += 100

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "SubtitleHandler"
	}
	return builtSubtitleTrack{
		trackID:   trackID,
		langCode:  packISO639Language(in.Language),
		name:      name,
		width:     widthPx << 16,
		height:    heightPx << 16,
		offsetY:   offsetYPx << 16,
		timescale: subtitleTimescale,
		duration:  cursor,
		samples:   samples,
		payload:   payload,
		relOffset: relOff,
	}, true
}

func encodeTx3gSample(text string) []byte {
	b := []byte(text)
	if len(b) > math.MaxUint16 {
		b = b[:math.MaxUint16]
	}
	out := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(out[0:2], uint16(len(b)))
	copy(out[2:], b)
	return out
}

func encodeSubtitleTrakBox(sub builtSubtitleTrack, movieTimescale uint32, mdatDataPos uint64, useCo64 bool) ([]byte, error) {
	tkhdDur, err := checkedMulDivRound(sub.duration, uint64(movieTimescale), uint64(sub.timescale))
	if err != nil {
		return nil, err
	}
	tkhdIn := parsedTkhd{
		Layer:          -1, // render above video layer 0
		AlternateGroup: 2,  // standard subtitle alternate group
		Width:          sub.width,
		Height:         sub.height,
		Matrix: [36]byte{
			0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
			0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
			0, 0, 0, 0,
			byte(sub.offsetY >> 24), byte(sub.offsetY >> 16), byte(sub.offsetY >> 8), byte(sub.offsetY),
			0x40, 0x00, 0x00, 0x00,
		},
	}
	tkhd := encodeTkhdBox(tkhdIn, sub.trackID, tkhdDur, true)
	mdhd := encodeMdhdBox(parsedMdhd{
		Timescale: sub.timescale,
		Language:  sub.langCode,
	}, sub.duration)
	hdlr := encodeSubtitleHdlrBox(sub.name)
	nmhd := encodeNmhdBox()
	dinf := encodeDefaultDinfBox()

	stsd := encodeTx3gStsdBox(uint16(sub.width>>16), uint16(sub.height>>16))
	stts := encodeSttsBox(sub.samples)
	stsc := encodeStscBox([]uint32{uint32(len(sub.samples))}, []uint32{1})
	stsz := encodeStszBox(sub.samples)

	var chunkBox []byte
	if useCo64 {
		chunkBox = encodeCo64Box([]uint64{sub.relOffset}, mdatDataPos)
	} else {
		chunkBox = encodeStcoBox([]uint64{sub.relOffset}, mdatDataPos)
	}

	stbl, err := encodeContainerBox("stbl", stsd, stts, stsc, stsz, chunkBox)
	if err != nil {
		return nil, err
	}
	minf, err := encodeContainerBox("minf", nmhd, dinf, stbl)
	if err != nil {
		return nil, err
	}
	mdia, err := encodeContainerBox("mdia", mdhd, hdlr, minf)
	if err != nil {
		return nil, err
	}
	return encodeContainerBox("trak", tkhd, mdia)
}

func encodeSubtitleHdlrBox(name string) []byte {
	nameBytes := append([]byte(name), 0)
	size := 32 + len(nameBytes)
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], "hdlr")
	copy(out[16:20], "sbtl")
	copy(out[32:], nameBytes)
	return out
}

func encodeNmhdBox() []byte {
	out := make([]byte, 12)
	binary.BigEndian.PutUint32(out[0:4], 12)
	copy(out[4:8], "nmhd")
	return out
}

// encodeTx3gStsdBox encodes a 3GPP TS 26.245 / QuickTime compliant stsd/tx3g box.
func encodeTx3gStsdBox(widthPx, heightPx uint16) []byte {
	fontName := "Sans-Serif"
	// ftab box: header(8) + entry_count(2) + font_id(2) + name_len(1) + name
	ftabSize := 8 + 2 + 2 + 1 + len(fontName)
	ftab := make([]byte, ftabSize)
	binary.BigEndian.PutUint32(ftab[0:4], uint32(ftabSize))
	copy(ftab[4:8], "ftab")
	binary.BigEndian.PutUint16(ftab[8:10], 1)
	binary.BigEndian.PutUint16(ftab[10:12], 1)
	ftab[12] = byte(len(fontName))
	copy(ftab[13:], fontName)

	// tx3g sample entry: header(8) + reserved(6) + data_ref_idx(2)
	// + displayFlags(4) + horizJust(1) + vertJust(1) + bgRGBA(4)
	// + defaultTextBox(8: top, left, bottom, right)
	// + defaultStyle(12: startChar(2), endChar(2), fontID(2), faceStyle(1), fontSize(1), textRGBA(4))
	// + ftab
	tx3gHeader := 46
	tx3gSize := tx3gHeader + len(ftab)
	tx3g := make([]byte, tx3gSize)
	binary.BigEndian.PutUint32(tx3g[0:4], uint32(tx3gSize))
	copy(tx3g[4:8], "tx3g")
	binary.BigEndian.PutUint16(tx3g[14:16], 1) // data_reference_index = 1
	// displayFlags = 0, horizontal justification = 1 (centered), vertical justification = -1 (bottom = 0xFF)
	tx3g[20] = 1
	tx3g[21] = 0xFF
	// background RGBA = transparent (0,0,0,0)
	// defaultTextBox: top=0, left=0, bottom=heightPx, right=widthPx
	binary.BigEndian.PutUint16(tx3g[30:32], heightPx)
	binary.BigEndian.PutUint16(tx3g[32:34], widthPx)
	// defaultStyle: start=0, end=0, fontID=1, face=0, fontSize=0.05*height (clamped 18..54), RGBA=white
	fontSize := byte(min(54, max(18, int(heightPx)/3)))
	binary.BigEndian.PutUint16(tx3g[38:40], 1)
	tx3g[41] = fontSize
	tx3g[42], tx3g[43], tx3g[44], tx3g[45] = 0xFF, 0xFF, 0xFF, 0xFF
	copy(tx3g[46:], ftab)

	// stsd fullbox: header(8) + version/flags(4) + entry_count(4) + tx3g
	stsdSize := 16 + len(tx3g)
	stsd := make([]byte, stsdSize)
	binary.BigEndian.PutUint32(stsd[0:4], uint32(stsdSize))
	copy(stsd[4:8], "stsd")
	binary.BigEndian.PutUint32(stsd[12:16], 1)
	copy(stsd[16:], tx3g)
	return stsd
}

func packISO639Language(lang string) uint16 {
	l := strings.ToLower(strings.TrimSpace(lang))
	if idx := strings.IndexAny(l, "-_"); idx > 0 {
		l = l[:idx]
	}
	code3 := "und"
	switch l {
	case "en", "eng":
		code3 = "eng"
	case "ja", "jpn":
		code3 = "jpn"
	case "zh", "zho", "chi":
		code3 = "zho"
	case "ko", "kor":
		code3 = "kor"
	case "es", "spa":
		code3 = "spa"
	case "fr", "fra", "fre":
		code3 = "fra"
	case "de", "deu", "ger":
		code3 = "deu"
	case "it", "ita":
		code3 = "ita"
	case "pt", "por":
		code3 = "por"
	case "ru", "rus":
		code3 = "rus"
	default:
		if len(l) == 3 && l[0] >= 'a' && l[0] <= 'z' && l[1] >= 'a' && l[1] <= 'z' && l[2] >= 'a' && l[2] <= 'z' {
			code3 = l
		}
	}
	c0 := uint16(code3[0]-0x60) & 0x1F
	c1 := uint16(code3[1]-0x60) & 0x1F
	c2 := uint16(code3[2]-0x60) & 0x1F
	return (c0 << 10) | (c1 << 5) | c2
}

func SubtitleInputSummary(sub builtSubtitleTrack) InterleavedTrackSummary {
	return InterleavedTrackSummary{
		TrackID:     sub.trackID,
		Codec:       "tx3g",
		Timescale:   sub.timescale,
		Duration:    sub.duration,
		SampleCount: len(sub.samples),
		ChunkCount:  1,
	}
}

func validateSubtitleTrackInputs(inputs []SubtitleTrackInput) error {
	for i, in := range inputs {
		if len(in.Cues) > maxInterleavedSamples {
			return fmt.Errorf("mp4: subtitle track %d cue count %d exceeds limit %d", i, len(in.Cues), maxInterleavedSamples)
		}
	}
	return nil
}
