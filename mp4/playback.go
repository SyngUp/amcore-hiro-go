package mp4

import (
	"encoding/binary"
	"io"
	"strconv"
	"strings"
)

// PlaybackHeader describes the first sound track in a complete movie header.
// Audio payload and artwork are skipped. Times are in the media timescale.
type PlaybackHeader struct {
	AudioStreamInfo
	Timescale                         int64
	HasEditList                       bool
	Priming, Padding, OriginalSamples int64
}

// ProbePlaybackHeader also accepts a partial download ending anywhere after
// moov, including part way through a following media fragment.
func ProbePlaybackHeader(r io.ReaderAt, available int64) (PlaybackHeader, error) {
	var out PlaybackHeader
	start, end, hdr, ok, err := findMP4ChildBoxAt(r, 0, available, "moov")
	if err != nil {
		return out, err
	}
	if !ok {
		return out, ErrNoAudioTrack
	}
	for at := start + hdr; at < end; {
		lo, hi, h, ok, err := findMP4ChildBoxAt(r, at, end, "trak")
		if err != nil {
			return out, err
		}
		if !ok {
			break
		}
		at = hi
		entries, err := readTrakAudioEntriesAt(r, lo+h, hi)
		if err != nil {
			return out, err
		}
		if len(entries) == 0 {
			continue
		}
		out.AudioStreamInfo = entries[0]
		if out.Codec != "mp4a" {
			return out, nil
		}
		if a, b, n, found, e := findMP4ChildBoxAt(r, lo+h, hi, "edts"); e != nil {
			return out, e
		} else if found {
			_, _, _, out.HasEditList, err = findMP4ChildBoxAt(r, a+n, b, "elst")
			if err != nil {
				return out, err
			}
		}
		mdia, mend, mh, found, e := findMP4ChildBoxAt(r, lo+h, hi, "mdia")
		if e != nil || !found {
			return out, e
		}
		m, me, ms, found, e := findMP4ChildBoxAt(r, mdia+mh, mend, "mdhd")
		if e != nil || !found {
			return out, e
		}
		var head [24]byte
		if me-m-ms < 24 {
			return out, errInvalidTopLevelMP4
		}
		if _, e = r.ReadAt(head[:], m+ms); e != nil {
			return out, e
		}
		switch head[0] {
		case 0:
			out.Timescale = int64(binary.BigEndian.Uint32(head[12:16]))
		case 1:
			out.Timescale = int64(binary.BigEndian.Uint32(head[20:24]))
		default:
			return out, errInvalidTopLevelMP4
		}
		err = readGapless(r, end, &out)
		return out, err
	}
	return out, ErrNoAudioTrack
}

func readGapless(r io.ReaderAt, end int64, out *PlaybackHeader) error {
	a, b, h, ok, err := locateIlstBoxAt(r, end)
	if !ok || err != nil {
		return err
	}
	for pos := a + h; pos < b; {
		lo, hi, _, ok, err := findMP4ChildBoxAt(r, pos, b, "----")
		if err != nil || !ok {
			return err
		}
		pos = hi
		if hi-lo > 4096 {
			continue
		}
		raw := make([]byte, hi-lo)
		if _, err = r.ReadAt(raw, lo); err != nil {
			return err
		}
		mean, key, values := parseFreeformAtom(raw)
		if mean != itunesFreeformMean || key != "iTunSMPB" || len(values) == 0 {
			continue
		}
		parts := strings.Fields(values[0])
		if len(parts) < 4 || len(parts[0]) != 8 || len(parts[1]) != 8 || len(parts[2]) != 8 || len(parts[3]) != 16 {
			continue
		}
		prime, e1 := strconv.ParseUint(parts[1], 16, 14)
		pad, e2 := strconv.ParseUint(parts[2], 16, 14)
		original, e3 := strconv.ParseUint(parts[3], 16, 43)
		if e1 == nil && e2 == nil && e3 == nil && original > 0 {
			out.Priming, out.Padding, out.OriginalSamples = int64(prime), int64(pad), int64(original)
			break
		}
	}
	return nil
}

// PCMWindow converts iTunSMPB to a start and length in decoded PCM frames.
// Only an exact agreement with the decoder's length authorizes a trim. A
// decoder which already applied an edit list must never skip priming twice.
func (p PlaybackHeader) PCMWindow(rate int, decoded int64) (start, length int64, ok bool) {
	if p.Codec != "mp4a" || rate <= 0 || rate > 768000 || p.Timescale <= 0 || p.OriginalSamples <= 0 || decoded <= 0 {
		return 0, 0, false
	}
	scale := func(n int64) int64 { return (n*int64(rate) + p.Timescale/2) / p.Timescale }
	if !p.HasEditList {
		start = scale(p.Priming)
	}
	length = scale(p.OriginalSamples)
	if length <= 0 || start+length+scale(p.Padding) != decoded || length == decoded {
		return 0, 0, false
	}
	return start, length, true
}
