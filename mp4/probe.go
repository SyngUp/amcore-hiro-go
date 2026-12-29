package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/eac3"
)

// AudioStreamInfo summarizes container-level audio stream parameters extracted
// via zero-load ReadAt box header walks (without reading udta/covr or mdat).
type AudioStreamInfo struct {
	Codec      string
	BitDepth   int
	SampleRate int
	Channels   int
	Duration   time.Duration // Track/movie duration from mdhd/mvhd, 0 when unavailable
}

// VideoStreamInfo summarizes container-level video stream parameters extracted
// via zero-load ReadAt box header walks (without reading udta/covr or mdat).
// When the sample entry is encrypted ("drmi" / "encv") and carries sinf/frma,
// Codec holds the original clear 4CC (e.g. "avc1" or "hvc1") and Encrypted is true.
type VideoStreamInfo struct {
	Codec          string
	Width          int
	Height         int
	Encrypted      bool
	DisplayWidth   int
	DisplayHeight  int
	PixelAspectNum uint32
	PixelAspectDen uint32
	VideoRange     string        // "SDR", "PQ", "HLG", or "DV"
	FrameRate      float64       // Estimated frames per second, 0 when unavailable
	Bitrate        int           // Estimated video bitrate in bits/sec, 0 when unavailable
	Duration       time.Duration // Movie/track duration from mvhd/mdhd, 0 when unavailable
}

const (
	maxCatalogIDAtomBytes     = 64
	maxReadableLyricsAtomSize = 4 << 20
	maxProbeStszBytes         = 64 << 20
)

// ErrNoAudioTrack is returned by [ProbeAudioInfo] when an MP4 container has no
// sound track sample entry.
var ErrNoAudioTrack = errors.New("mp4: no audio sample entry")

// ErrNoVideoTrack is returned by [ProbeVideoInfo] when an MP4 container has no
// video track sample entry.
var ErrNoVideoTrack = errors.New("mp4: no video sample entry")

// ProbeAudioInfo walks only MP4 box headers (moov -> trak -> mdia ->
// hdlr/minf -> stbl -> stsd -> AudioSampleEntry and ALAC magic cookie) via
// ReadAt so large udta/covr artwork atoms and mdat payloads are never read into
// memory.
func ProbeAudioInfo(r io.ReaderAt, size int64) (AudioStreamInfo, error) {
	entries, err := readAudioEntriesAt(r, size)
	if err != nil {
		return AudioStreamInfo{}, err
	}
	if len(entries) == 0 {
		return AudioStreamInfo{}, ErrNoAudioTrack
	}
	return entries[0], nil
}

// ProbeVideoInfo walks only MP4 box headers (moov -> trak -> mdia ->
// hdlr/minf -> stbl -> stsd -> VisualSampleEntry and optional sinf/frma) via
// ReadAt so large udta/covr artwork atoms and mdat payloads are never loaded.
func ProbeVideoInfo(r io.ReaderAt, size int64) (VideoStreamInfo, error) {
	entries, err := readVideoEntriesAt(r, size)
	if err != nil {
		return VideoStreamInfo{}, err
	}
	if len(entries) == 0 {
		return VideoStreamInfo{}, ErrNoVideoTrack
	}
	return entries[0], nil
}

func readVideoEntriesAt(r io.ReaderAt, size int64) ([]VideoStreamInfo, error) {
	boxes, err := readTopLevelMP4Boxes(r, size)
	if err != nil {
		return nil, fmt.Errorf("mp4: read boxes: %w", err)
	}
	var (
		moov    topLevelMP4Box
		hasMoov bool
	)
	for _, box := range boxes {
		if box.typ == "moov" {
			moov, hasMoov = box, true
			break
		}
	}
	if !hasMoov {
		return nil, errors.New("mp4: missing moov box")
	}

	var (
		movieDurSec float64
		entries     []videoEntryMeta
	)
	moovStart := moov.start + moov.headerSize
	moovEnd := moov.start + moov.size
	for off := moovStart; off < moovEnd; {
		childStart, childEnd, childHdr, ok, err := nextMP4BoxAt(r, off, moovEnd)
		if err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		if !ok {
			break
		}
		off = childEnd
		var typ [4]byte
		if _, err := r.ReadAt(typ[:], childStart+4); err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		switch string(typ[:]) {
		case "mvhd":
			if dur, ok := readHeaderDurationAt(r, childStart+childHdr, childEnd); ok && dur > 0 {
				movieDurSec = dur
			}
		case "trak":
			trakEntries, err := readTrakVideoEntriesAt(r, childStart+childHdr, childEnd)
			if err != nil {
				return nil, fmt.Errorf("mp4: read boxes: %w", err)
			}
			entries = append(entries, trakEntries...)
		}
	}
	out := make([]VideoStreamInfo, len(entries))
	for i, em := range entries {
		info := em.info
		durSec := movieDurSec
		if durSec <= 0 {
			durSec = em.trackDurSec
		}
		if durSec > 0 {
			info.Duration = safeDurationFromSeconds(durSec)
		}
		trackDurSec := em.trackDurSec
		if trackDurSec <= 0 {
			trackDurSec = movieDurSec
		}
		if em.sampleCount > 0 && trackDurSec > 0 {
			fps := float64(em.sampleCount) / trackDurSec
			if fps >= 1 && fps <= 240 {
				info.FrameRate = roundVideoFrameRate(fps)
			}
		}
		switch {
		case em.videoBytes > 0 && trackDurSec > 0:
			info.Bitrate = safeBitrateFromBytes(em.videoBytes, trackDurSec)
		case em.btrtAvgBitrate > 0:
			if uint64(em.btrtAvgBitrate) <= uint64(math.MaxInt) {
				info.Bitrate = int(em.btrtAvgBitrate)
			}
		case size > 0 && trackDurSec > 0:
			info.Bitrate = safeBitrateFromBytes(uint64(size), trackDurSec)
		}
		out[i] = info
	}
	return out, nil
}

type videoEntryMeta struct {
	info           VideoStreamInfo
	trackDurSec    float64
	sampleCount    uint32
	videoBytes     uint64
	btrtAvgBitrate uint32
}

func readTrakVideoEntriesAt(r io.ReaderAt, start, end int64) ([]videoEntryMeta, error) {
	mdiaStart, mdiaEnd, mdiaHdr, ok, err := findMP4ChildBoxAt(r, start, end, "mdia")
	if err != nil || !ok {
		return nil, err
	}
	hdlrStart, hdlrEnd, hdlrHdr, hasHdlr, err := findMP4ChildBoxAt(r, mdiaStart+mdiaHdr, mdiaEnd, "hdlr")
	if err != nil || !hasHdlr || hdlrStart+hdlrHdr+12 > hdlrEnd {
		return nil, err
	}
	var h [4]byte
	if _, err := r.ReadAt(h[:], hdlrStart+hdlrHdr+8); err != nil {
		return nil, err
	}
	if string(h[:]) != "vide" {
		return nil, nil
	}
	var trackDurSec float64
	if mdhdStart, mdhdEnd, mdhdHdr, hasMdhd, err := findMP4ChildBoxAt(r, mdiaStart+mdiaHdr, mdiaEnd, "mdhd"); err == nil && hasMdhd {
		if dur, ok := readHeaderDurationAt(r, mdhdStart+mdhdHdr, mdhdEnd); ok && dur > 0 {
			trackDurSec = dur
		}
	}
	minfStart, minfEnd, minfHdr, ok, err := findMP4ChildBoxAt(r, mdiaStart+mdiaHdr, mdiaEnd, "minf")
	if err != nil || !ok {
		return nil, err
	}
	stblStart, stblEnd, stblHdr, ok, err := findMP4ChildBoxAt(r, minfStart+minfHdr, minfEnd, "stbl")
	if err != nil || !ok {
		return nil, err
	}
	var (
		sampleCount uint32
		videoBytes  uint64
	)
	if stszStart, stszEnd, stszHdr, hasStsz, err := findMP4ChildBoxAt(r, stblStart+stblHdr, stblEnd, "stsz"); err == nil && hasStsz {
		sampleCount, videoBytes = readStszSummaryAt(r, stszStart+stszHdr, stszEnd)
	} else if stz2Start, stz2End, stz2Hdr, hasStz2, err := findMP4ChildBoxAt(r, stblStart+stblHdr, stblEnd, "stz2"); err == nil && hasStz2 {
		sampleCount, videoBytes = readStz2SummaryAt(r, stz2Start+stz2Hdr, stz2End)
	}
	stsdStart, stsdEnd, stsdHdr, ok, err := findMP4ChildBoxAt(r, stblStart+stblHdr, stblEnd, "stsd")
	if err != nil || !ok {
		return nil, err
	}
	body := stsdStart + stsdHdr
	if body+8 > stsdEnd {
		return nil, errInvalidTopLevelMP4
	}
	var countBuf [4]byte
	if _, err := r.ReadAt(countBuf[:], body+4); err != nil {
		return nil, err
	}
	count := binary.BigEndian.Uint32(countBuf[:])
	var out []videoEntryMeta
	off := body + 8
	for i := uint32(0); i < count && off < stsdEnd; i++ {
		eStart, eEnd, eHdr, ok, err := nextMP4BoxAt(r, off, stsdEnd)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		off = eEnd
		var typ [4]byte
		if _, err := r.ReadAt(typ[:], eStart+4); err != nil {
			return nil, err
		}
		info := VideoStreamInfo{Codec: string(typ[:])}
		// VisualSampleEntry fixed body (78 bytes after box header, ISO/IEC 14496-12 §12.1.3.2):
		//   24..26: width (uint16)
		//   26..28: height (uint16)
		if eStart+eHdr+28 <= eEnd {
			var dims [4]byte
			if _, err := r.ReadAt(dims[:], eStart+eHdr+24); err != nil {
				return nil, err
			}
			info.Width = int(binary.BigEndian.Uint16(dims[0:2]))
			info.Height = int(binary.BigEndian.Uint16(dims[2:4]))
			info.DisplayWidth = info.Width
			info.DisplayHeight = info.Height
		}
		var (
			btrtAvg    uint32
			hasDoVi    bool
			colrRange  string
			hasHDRMeta bool
		)
		if eStart+eHdr+78 < eEnd {
			if info.Codec == "drmi" || info.Codec == "encv" {
				info.Encrypted = true
			}
			for childOff := eStart + eHdr + 78; childOff < eEnd; {
				cStart, cEnd, cHdr, ok, err := nextMP4BoxAt(r, childOff, eEnd)
				if err != nil || !ok {
					break
				}
				childOff = cEnd
				var cTyp [4]byte
				if _, err := r.ReadAt(cTyp[:], cStart+4); err != nil {
					break
				}
				cBody := cStart + cHdr
				switch strings.ToLower(string(cTyp[:])) {
				case "sinf":
					if info.Encrypted {
						if orig, ok := readFrmaInSinfAt(r, cBody, cEnd); ok {
							info.Codec = orig
						}
					}
				case "pasp":
					if cBody+8 <= cEnd {
						var pasp [8]byte
						if _, err := r.ReadAt(pasp[:], cBody); err == nil {
							hSp := binary.BigEndian.Uint32(pasp[0:4])
							vSp := binary.BigEndian.Uint32(pasp[4:8])
							if hSp > 0 && vSp > 0 {
								info.PixelAspectNum = hSp
								info.PixelAspectDen = vSp
								if info.Width > 0 && hSp != vSp {
									scaled := math.Round(float64(info.Width) * float64(hSp) / float64(vSp))
									if !math.IsNaN(scaled) && !math.IsInf(scaled, 0) && scaled >= 1 && scaled <= maxProbeInt {
										info.DisplayWidth = int(scaled)
									}
								}
							}
						}
					}
				case "colr":
					if cBody+10 <= cEnd {
						var colr [10]byte
						if _, err := r.ReadAt(colr[:], cBody); err == nil {
							ct := string(colr[0:4])
							if ct == "nclx" || ct == "nclc" {
								switch binary.BigEndian.Uint16(colr[6:8]) {
								case 16:
									colrRange = "PQ"
								case 18:
									colrRange = "HLG"
								}
							}
						}
					}
				case "dvcc", "dvvc", "dvwc":
					hasDoVi = true
				case "mdcv", "clli":
					hasHDRMeta = true
				case "btrt":
					if cBody+12 <= cEnd {
						var btrt [12]byte
						if _, err := r.ReadAt(btrt[:], cBody); err == nil {
							btrtAvg = binary.BigEndian.Uint32(btrt[8:12])
						}
					}
				}
			}
		}
		switch {
		case hasDoVi || strings.HasPrefix(strings.ToLower(strings.TrimSpace(info.Codec)), "dvh"):
			info.VideoRange = "DV"
		case colrRange != "":
			info.VideoRange = colrRange
		case hasHDRMeta:
			info.VideoRange = "PQ"
		default:
			info.VideoRange = "SDR"
		}
		out = append(out, videoEntryMeta{
			info:           info,
			trackDurSec:    trackDurSec,
			sampleCount:    sampleCount,
			videoBytes:     videoBytes,
			btrtAvgBitrate: btrtAvg,
		})
	}
	return out, nil
}

func readFrmaInSinfAt(r io.ReaderAt, start, end int64) (string, bool) {
	frmaStart, frmaEnd, frmaHdr, ok, err := findMP4ChildBoxAt(r, start, end, "frma")
	if err != nil || !ok || frmaStart+frmaHdr+4 > frmaEnd {
		return "", false
	}
	var orig [4]byte
	if _, err := r.ReadAt(orig[:], frmaStart+frmaHdr); err != nil {
		return "", false
	}
	return string(orig[:]), true
}

// readHeaderDurationAt reads timescale and duration from an mvhd or mdhd FullBox
// body (ISO/IEC 14496-12 §8.2.2 and §8.4.2).
func readHeaderDurationAt(r io.ReaderAt, body, end int64) (float64, bool) {
	if body+20 > end {
		return 0, false
	}
	var verBuf [1]byte
	if _, err := r.ReadAt(verBuf[:], body); err != nil {
		return 0, false
	}
	switch verBuf[0] {
	case 0:
		var buf [8]byte
		if _, err := r.ReadAt(buf[:], body+12); err != nil {
			return 0, false
		}
		ts := binary.BigEndian.Uint32(buf[0:4])
		dur := binary.BigEndian.Uint32(buf[4:8])
		if ts == 0 || dur == 0 || dur == 0xFFFFFFFF {
			return 0, false
		}
		return float64(dur) / float64(ts), true
	case 1:
		if body+32 > end {
			return 0, false
		}
		var buf [12]byte
		if _, err := r.ReadAt(buf[:], body+20); err != nil {
			return 0, false
		}
		ts := binary.BigEndian.Uint32(buf[0:4])
		dur := binary.BigEndian.Uint64(buf[4:12])
		if ts == 0 || dur == 0 || dur == 0xFFFFFFFFFFFFFFFF {
			return 0, false
		}
		return float64(dur) / float64(ts), true
	default:
		return 0, false
	}
}

// readStszSummaryAt reads sample_count and total video sample bytes from an
// stsz FullBox body (ISO/IEC 14496-12 §8.7.3.2) using bounded streaming chunks.
func readStszSummaryAt(r io.ReaderAt, body, end int64) (sampleCount uint32, totalBytes uint64) {
	if body+12 > end {
		return 0, 0
	}
	var hdr [12]byte
	if _, err := r.ReadAt(hdr[:], body); err != nil {
		return 0, 0
	}
	uniform := binary.BigEndian.Uint32(hdr[4:8])
	count := binary.BigEndian.Uint32(hdr[8:12])
	if count == 0 {
		return 0, 0
	}
	if uniform > 0 {
		return count, uint64(uniform) * uint64(count)
	}
	tableBytes := int64(count) * 4
	avail := end - (body + 12)
	if avail < tableBytes || tableBytes > maxProbeStszBytes {
		return count, 0
	}
	const chunkSize = 16 * 1024
	var buf [chunkSize]byte
	off := body + 12
	rem := tableBytes
	var sum uint64
	for rem > 0 {
		n := min(rem, int64(len(buf)))
		if _, err := r.ReadAt(buf[:n], off); err != nil {
			return count, 0
		}
		for i := int64(0); i+4 <= n; i += 4 {
			sum += uint64(binary.BigEndian.Uint32(buf[i : i+4]))
		}
		off += n
		rem -= n
	}
	return count, sum
}

// readStz2SummaryAt reads sample_count and total video sample bytes from a
// compact stz2 FullBox body (ISO/IEC 14496-12 §8.7.3.3) using bounded chunks.
func readStz2SummaryAt(r io.ReaderAt, body, end int64) (sampleCount uint32, totalBytes uint64) {
	if body+12 > end {
		return 0, 0
	}
	var hdr [12]byte
	if _, err := r.ReadAt(hdr[:], body); err != nil {
		return 0, 0
	}
	fieldSize := hdr[7]
	count := binary.BigEndian.Uint32(hdr[8:12])
	if count == 0 || (fieldSize != 4 && fieldSize != 8 && fieldSize != 16) {
		return 0, 0
	}
	var tableBytes int64
	switch fieldSize {
	case 4:
		tableBytes = (int64(count) + 1) / 2
	case 8:
		tableBytes = int64(count)
	case 16:
		tableBytes = int64(count) * 2
	}
	avail := end - (body + 12)
	if avail < tableBytes || tableBytes > maxProbeStszBytes {
		return count, 0
	}
	const chunkSize = 16 * 1024
	var buf [chunkSize]byte
	off := body + 12
	rem := tableBytes
	var sum uint64
	var seen uint64
	total := uint64(count)
	for rem > 0 {
		n := min(rem, int64(len(buf)))
		if fieldSize == 16 && n%2 != 0 {
			n--
		}
		if _, err := r.ReadAt(buf[:n], off); err != nil {
			return count, 0
		}
		switch fieldSize {
		case 16:
			for i := int64(0); i+2 <= n; i += 2 {
				sum += uint64(binary.BigEndian.Uint16(buf[i : i+2]))
			}
		case 8:
			for i := int64(0); i < n; i++ {
				sum += uint64(buf[i])
			}
		case 4:
			for i := int64(0); i < n && seen < total; i++ {
				b := buf[i]
				sum += uint64(b >> 4)
				seen++
				if seen < total {
					sum += uint64(b & 0x0f)
					seen++
				}
			}
		}
		off += n
		rem -= n
	}
	return count, sum
}

var (
	maxProbeDurationNS = math.Nextafter(float64(math.MaxInt64), 0)
	maxProbeInt        = func() float64 {
		f := float64(math.MaxInt)
		if int64(f) < 0 || uint64(f) > uint64(math.MaxInt) {
			return math.Nextafter(f, 0)
		}
		return f
	}()
)

func safeDurationFromSeconds(sec float64) time.Duration {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0
	}
	ns := sec * float64(time.Second)
	if math.IsNaN(ns) || math.IsInf(ns, 0) || ns <= 0 || ns > maxProbeDurationNS {
		return 0
	}
	return time.Duration(ns)
}

func safeBitrateFromBytes(bytes uint64, durSec float64) int {
	if bytes == 0 || durSec <= 0 || math.IsNaN(durSec) || math.IsInf(durSec, 0) {
		return 0
	}
	bps := math.Round(float64(bytes) * 8 / durSec)
	if math.IsNaN(bps) || math.IsInf(bps, 0) || bps <= 0 || bps > maxProbeInt {
		return 0
	}
	return int(bps)
}

func roundVideoFrameRate(fps float64) float64 {
	// Snap common cinema/NTSC fractional rates cleanly by nearest match while
	// keeping 23.976/24, 29.97/30, and 59.94/60 strictly distinct.
	standard := []float64{23.976, 24, 25, 29.97, 30, 48, 50, 59.94, 60, 120}
	best, bestDiff := 0.0, 0.015
	for _, s := range standard {
		if d := math.Abs(fps - s); d < bestDiff {
			best, bestDiff = s, d
		}
	}
	if best > 0 {
		return best
	}
	return math.Round(fps*100) / 100
}

func readAudioEntriesAt(r io.ReaderAt, size int64) ([]AudioStreamInfo, error) {
	boxes, err := readTopLevelMP4Boxes(r, size)
	if err != nil {
		return nil, fmt.Errorf("mp4: read boxes: %w", err)
	}
	var (
		moov    topLevelMP4Box
		hasMoov bool
	)
	for _, box := range boxes {
		if box.typ == "moov" {
			moov, hasMoov = box, true
			break
		}
	}
	if !hasMoov {
		return nil, errors.New("mp4: missing moov box")
	}

	var (
		movieDurSec float64
		entries     []AudioStreamInfo
	)
	moovStart := moov.start + moov.headerSize
	moovEnd := moov.start + moov.size
	for off := moovStart; off < moovEnd; {
		childStart, childEnd, childHdr, ok, err := nextMP4BoxAt(r, off, moovEnd)
		if err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		if !ok {
			break
		}
		off = childEnd
		var typ [4]byte
		if _, err := r.ReadAt(typ[:], childStart+4); err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		switch string(typ[:]) {
		case "mvhd":
			if dur, ok := readHeaderDurationAt(r, childStart+childHdr, childEnd); ok && dur > 0 {
				movieDurSec = dur
			}
		case "trak":
			trakEntries, err := readTrakAudioEntriesAt(r, childStart+childHdr, childEnd)
			if err != nil {
				return nil, fmt.Errorf("mp4: read boxes: %w", err)
			}
			entries = append(entries, trakEntries...)
		}
	}
	if movieDurSec > 0 {
		// Prefer movie presentation duration (mvhd) over coded media duration
		// (mdhd) so edit-list trimmed encoder priming samples (e.g. 1024-sample
		// AAC priming) do not inflate reported playback duration; fall back to
		// track mdhd only when mvhd is absent or zero.
		movieDur := safeDurationFromSeconds(movieDurSec)
		for i := range entries {
			entries[i].Duration = movieDur
		}
	}
	return entries, nil
}

func readTrakAudioEntriesAt(r io.ReaderAt, start, end int64) ([]AudioStreamInfo, error) {
	mdiaStart, mdiaEnd, mdiaHdr, ok, err := findMP4ChildBoxAt(r, start, end, "mdia")
	if err != nil || !ok {
		return nil, err
	}
	// Skip non-sound tracks (e.g. video, timed text, chapters).
	if hdlrStart, hdlrEnd, hdlrHdr, hasHdlr, err := findMP4ChildBoxAt(r, mdiaStart+mdiaHdr, mdiaEnd, "hdlr"); err != nil {
		return nil, err
	} else if hasHdlr && hdlrStart+hdlrHdr+12 <= hdlrEnd {
		var h [4]byte
		if _, err := r.ReadAt(h[:], hdlrStart+hdlrHdr+8); err != nil {
			return nil, err
		}
		if string(h[:]) != "soun" {
			return nil, nil
		}
	}
	var trackDur time.Duration
	if mdhdStart, mdhdEnd, mdhdHdr, hasMdhd, err := findMP4ChildBoxAt(r, mdiaStart+mdiaHdr, mdiaEnd, "mdhd"); err == nil && hasMdhd {
		if durSec, ok := readHeaderDurationAt(r, mdhdStart+mdhdHdr, mdhdEnd); ok && durSec > 0 {
			trackDur = safeDurationFromSeconds(durSec)
		}
	}
	minfStart, minfEnd, minfHdr, ok, err := findMP4ChildBoxAt(r, mdiaStart+mdiaHdr, mdiaEnd, "minf")
	if err != nil || !ok {
		return nil, err
	}
	stblStart, stblEnd, stblHdr, ok, err := findMP4ChildBoxAt(r, minfStart+minfHdr, minfEnd, "stbl")
	if err != nil || !ok {
		return nil, err
	}
	stsdStart, stsdEnd, stsdHdr, ok, err := findMP4ChildBoxAt(r, stblStart+stblHdr, stblEnd, "stsd")
	if err != nil || !ok {
		return nil, err
	}
	// FullBox header: 4 bytes version/flags + 4 bytes entry_count.
	body := stsdStart + stsdHdr
	if body+8 > stsdEnd {
		return nil, errInvalidTopLevelMP4
	}
	var countBuf [4]byte
	if _, err := r.ReadAt(countBuf[:], body+4); err != nil {
		return nil, err
	}
	count := binary.BigEndian.Uint32(countBuf[:])
	var out []AudioStreamInfo
	off := body + 8
	for i := uint32(0); i < count && off < stsdEnd; i++ {
		eStart, eEnd, eHdr, ok, err := nextMP4BoxAt(r, off, stsdEnd)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		off = eEnd
		var typ [4]byte
		if _, err := r.ReadAt(typ[:], eStart+4); err != nil {
			return nil, err
		}
		info := AudioStreamInfo{Codec: string(typ[:]), Duration: trackDur}
		// AudioSampleEntry fixed body (28 bytes after box header):
		//   16..18: channelcount (uint16)
		//   18..20: samplesize / bit depth (uint16)
		//   24..28: samplerate (16.16 fixed-point)
		if eStart+eHdr+28 <= eEnd {
			var fixed [12]byte
			if _, err := r.ReadAt(fixed[:], eStart+eHdr+16); err != nil {
				return nil, err
			}
			info.Channels = int(binary.BigEndian.Uint16(fixed[0:2]))
			info.BitDepth = int(binary.BigEndian.Uint16(fixed[2:4]))
			info.SampleRate = int(binary.BigEndian.Uint16(fixed[8:10]))
		}
		// ALAC stores its exact bit depth, channel count, and 32-bit sample
		// rate (needed for 88.2/96/192 kHz where the 16-bit AudioSampleEntry
		// field overflows) inside the child "alac" magic cookie box.
		if info.Codec == "alac" && eStart+eHdr+28 < eEnd {
			if bd, sr, ch, ok := readALACCookieAt(r, eStart+eHdr+28, eEnd); ok {
				info.BitDepth = bd
				info.SampleRate = sr
				if ch > 0 {
					info.Channels = ch
				}
			}
		} else if (info.Codec == "ec-3" || info.Codec == "ac-3") && eStart+eHdr+28 < eEnd {
			if sr, ch, ok := readDolbyConfigAt(r, info.Codec, eStart+eHdr+28, eEnd); ok {
				if sr > 0 {
					info.SampleRate = sr
				}
				if ch > 0 {
					info.Channels = ch
				}
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func readALACCookieAt(r io.ReaderAt, start, end int64) (bitDepth, sampleRate, channels int, ok bool) {
	for _, base := range []int64{start, start + 16} {
		if base >= end {
			continue
		}
		cStart, cEnd, cHdr, found, err := findMP4ChildBoxAt(r, base, end, "alac")
		if err != nil || !found {
			// Also check QuickTime wave container if alac box is nested inside wave.
			if wStart, wEnd, wHdr, hasWave, wErr := findMP4ChildBoxAt(r, base, end, "wave"); wErr == nil && hasWave {
				cStart, cEnd, cHdr, found, err = findMP4ChildBoxAt(r, wStart+wHdr, wEnd, "alac")
			}
		}
		if err != nil || !found {
			continue
		}
		// FullBox (4 bytes version/flags) + 24-byte ALACSpecificConfig:
		// bitDepth at payload+9, channels at payload+13, sampleRate (uint32) at payload+24..28.
		payload := cStart + cHdr
		if payload+28 > cEnd {
			continue
		}
		var cfg [28]byte
		if _, err := r.ReadAt(cfg[:], payload); err != nil {
			continue
		}
		bd := int(cfg[9])
		ch := int(cfg[13])
		sr := int(binary.BigEndian.Uint32(cfg[24:28]))
		if bd > 0 && sr > 0 {
			return bd, sr, ch, true
		}
	}
	return 0, 0, 0, false
}

func readDolbyConfigAt(r io.ReaderAt, codec string, start, end int64) (sampleRate, channels int, ok bool) {
	boxType := "dec3"
	if codec == "ac-3" {
		boxType = "dac3"
	}
	for _, base := range []int64{start, start + 16, start + 36} {
		if base >= end {
			continue
		}
		cStart, cEnd, cHdr, found, err := findMP4ChildBoxAt(r, base, end, boxType)
		if err != nil || !found {
			if wStart, wEnd, wHdr, hasWave, wErr := findMP4ChildBoxAt(r, base, end, "wave"); wErr == nil && hasWave {
				cStart, cEnd, cHdr, found, err = findMP4ChildBoxAt(r, wStart+wHdr, wEnd, boxType)
			}
		}
		if err != nil || !found {
			continue
		}
		payloadLen := cEnd - (cStart + cHdr)
		if payloadLen <= 0 || payloadLen > 256 {
			continue
		}
		buf := make([]byte, payloadLen)
		if _, err := r.ReadAt(buf, cStart+cHdr); err != nil {
			continue
		}
		var (
			cfg eac3.StreamConfig
			per error
		)
		if codec == "ac-3" {
			cfg, per = eac3.ParseDAC3(buf)
		} else {
			cfg, per = eac3.ParseDEC3(buf)
		}
		if per == nil && cfg.SampleRate > 0 && cfg.Channels > 0 {
			return cfg.SampleRate, cfg.Channels, true
		}
	}
	return 0, 0, false
}

// locateIlstBoxAt walks top-level boxes -> moov -> udta -> meta -> ilst using
// ReadAt header reads only, returning the byte bounds [ilstStart, ilstEnd) and
// header size of the ilst box.
func locateIlstBoxAt(r io.ReaderAt, size int64) (ilstStart, ilstEnd, ilstHdr int64, found bool, err error) {
	boxes, err := readTopLevelMP4Boxes(r, size)
	if err != nil {
		return 0, 0, 0, false, err
	}
	var (
		moov    topLevelMP4Box
		hasMoov bool
	)
	for _, box := range boxes {
		if box.typ == "moov" {
			moov, hasMoov = box, true
			break
		}
	}
	if !hasMoov {
		return 0, 0, 0, false, errors.New("mp4: missing moov box")
	}
	udtaStart, udtaEnd, udtaHdr, ok, err := findMP4ChildBoxAt(r, moov.start+moov.headerSize, moov.start+moov.size, "udta")
	if err != nil || !ok {
		return 0, 0, 0, false, err
	}
	metaStart, metaEnd, metaHdr, ok, _, err := findMP4UdtaChildBoxAt(r, udtaStart+udtaHdr, udtaEnd, "meta")
	if err != nil || !ok {
		return 0, 0, 0, false, err
	}
	if metaStart+metaHdr+4 > metaEnd {
		return 0, 0, 0, false, errInvalidTopLevelMP4
	}
	iStart, iEnd, iHdr, ok, err := findMP4ChildBoxAt(r, metaStart+metaHdr+4, metaEnd, "ilst")
	// QuickTime omits FullBox flags and starts with hdlr. Don't add another
	// ReadAt to the usual ISO path, or probe inside artwork.
	if err != nil && metaStart+metaHdr+8 <= metaEnd {
		var typ [4]byte
		if _, readErr := r.ReadAt(typ[:], metaStart+metaHdr+4); readErr != nil {
			return 0, 0, 0, false, readErr
		}
		if string(typ[:]) == "hdlr" {
			return findMP4ChildBoxAt(r, metaStart+metaHdr, metaEnd, "ilst")
		}
	}
	if err != nil || !ok {
		return 0, 0, 0, false, err
	}
	return iStart, iEnd, iHdr, true, nil
}

// ReadLyrics reads the embedded iTunes lyrics atom (moov.udta.meta.ilst.©lyr)
// directly via ReadAt without loading the full moov box or embedded artwork.
// Returns ("", nil) when the MP4 container is valid but contains no ©lyr atom.
func ReadLyrics(r io.ReaderAt, size int64) (string, error) {
	ilstStart, ilstEnd, ilstHdr, found, err := locateIlstBoxAt(r, size)
	if err != nil || !found {
		return "", err
	}
	// iTunes lyrics atom type is ISO-8859-1 "©lyr" (0xA9, 'l', 'y', 'r').
	lyrStart, lyrEnd, lyrHdr, ok, err := findMP4ChildBoxAt(r, ilstStart+ilstHdr, ilstEnd, "\xa9lyr")
	if err != nil || !ok {
		return "", err
	}
	dataStart, dataEnd, dataHdr, ok, err := findMP4ChildBoxAt(r, lyrStart+lyrHdr, lyrEnd, "data")
	if err != nil || !ok {
		return "", err
	}
	payloadStart := dataStart + dataHdr + 8
	if payloadStart > dataEnd {
		return "", errInvalidTopLevelMP4
	}
	payloadLen := dataEnd - payloadStart
	if payloadLen > maxReadableLyricsAtomSize {
		return "", fmt.Errorf("mp4: lyrics atom too large (%d bytes)", payloadLen)
	}
	var typeBuf [4]byte
	if _, err := r.ReadAt(typeBuf[:], dataStart+dataHdr); err != nil {
		return "", err
	}
	dt := binary.BigEndian.Uint32(typeBuf[:])
	if dt != itunesDataTypeUTF8 && dt != itunesDataTypeUTF16 && dt != itunesDataTypeImplicit {
		return "", fmt.Errorf("mp4: unsupported lyrics data type 0x%x", dt)
	}
	buf := make([]byte, payloadLen)
	if _, err := io.ReadFull(io.NewSectionReader(r, payloadStart, payloadLen), buf); err != nil {
		return "", err
	}
	text, ok := decodeItunesText(dt, buf)
	if !ok {
		return "", fmt.Errorf("mp4: invalid lyrics payload for data type 0x%x (len=%d)", dt, len(buf))
	}
	return text, nil
}

// ReadCatalogID reads the iTunes catalog track ID atom (moov.udta.meta.ilst.cnID)
// directly via ReadAt without loading moov or embedded artwork. Both 32-bit and
// 64-bit cnID payloads are supported. Returns (0, false, nil) when the MP4 is
// valid but has no positive cnID atom.
func ReadCatalogID(r io.ReaderAt, size int64) (int64, bool, error) {
	ilstStart, ilstEnd, ilstHdr, found, err := locateIlstBoxAt(r, size)
	if err != nil || !found {
		return 0, false, err
	}
	cnStart, cnEnd, cnHdr, ok, err := findMP4ChildBoxAt(r, ilstStart+ilstHdr, ilstEnd, "cnID")
	if err != nil || !ok {
		return 0, false, err
	}
	cnSize := cnEnd - cnStart
	if cnSize < 8 || cnSize > maxCatalogIDAtomBytes {
		return 0, false, nil
	}
	dataStart, dataEnd, dataHdr, ok, err := findMP4ChildBoxAt(r, cnStart+cnHdr, cnEnd, "data")
	if err != nil || !ok || dataStart+dataHdr+8 > dataEnd {
		return 0, false, err
	}
	payloadLen := dataEnd - (dataStart + dataHdr + 8)
	if payloadLen != 4 && payloadLen != 8 {
		return 0, false, nil
	}
	var buf [8]byte
	if _, err := io.ReadFull(io.NewSectionReader(r, dataStart+dataHdr+8, payloadLen), buf[:payloadLen]); err != nil {
		return 0, false, err
	}
	id := decodeBigEndianInt64(buf[:payloadLen])
	if id <= 0 {
		return 0, false, nil
	}
	return id, true, nil
}
