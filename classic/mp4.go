package classic

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	classicVideoOffset = 16
	classicVideoStride = 512
	classicVideoChunk  = 32
)

// TrackHandlers maps canonical Classic track names to their 4CC MP4 hdlr types.
var TrackHandlers = map[string]string{
	"audio":    "soun",
	"video":    "vide",
	"subtitle": "clcp",
}

// TrackKey holds the 16-byte AES-128 key and 16-byte IV for a Classic track.
type TrackKey struct {
	Key []byte
	IV  []byte
}

// SampleSpan locates one media sample inside a non-fragmented MP4 container.
type SampleSpan struct {
	Offset int64
	Size   int64
}

// DecryptStats summarizes decrypted Classic MP4 tracks and patched moov boxes.
type DecryptStats struct {
	TracksDecrypted map[string]int `json:"tracks_decrypted"`
	BoxesPatched    map[string]int `json:"boxes_patched"`
	TotalBytes      int            `json:"total_bytes"`
}

type rawBox struct {
	typ     string
	start   int
	payload int
	end     int
}

func iterRawBoxes(data []byte, start, end int) []rawBox {
	var out []rawBox
	off := start
	for off+8 <= end {
		sz := uint64(binary.BigEndian.Uint32(data[off : off+4]))
		hdr := 8
		if sz == 1 {
			if off+16 > end {
				break
			}
			sz = binary.BigEndian.Uint64(data[off+8 : off+16])
			hdr = 16
		} else if sz == 0 {
			sz = uint64(end - off)
		}
		if sz < uint64(hdr) || int(sz) > end-off {
			break
		}
		out = append(out, rawBox{typ: string(data[off+4 : off+8]), start: off, payload: off + hdr, end: off + int(sz)})
		off += int(sz)
	}
	return out
}

func findRawBox(data []byte, start, end int, target string) (rawBox, bool) {
	for _, b := range iterRawBoxes(data, start, end) {
		if b.typ == target {
			return b, true
		}
	}
	return rawBox{}, false
}

func classicTrackStbl(data []byte, trakPayload, trakEnd int) (string, rawBox, bool) {
	mdia, ok := findRawBox(data, trakPayload, trakEnd, "mdia")
	if !ok {
		return "", rawBox{}, false
	}
	hdlr, ok := findRawBox(data, mdia.payload, mdia.end, "hdlr")
	if !ok || hdlr.payload+12 > hdlr.end {
		return "", rawBox{}, false
	}
	handler := string(data[hdlr.payload+8 : hdlr.payload+12])
	minf, ok := findRawBox(data, mdia.payload, mdia.end, "minf")
	if !ok {
		return "", rawBox{}, false
	}
	stbl, ok := findRawBox(data, minf.payload, minf.end, "stbl")
	if !ok {
		return "", rawBox{}, false
	}
	return handler, stbl, true
}

// ListTrackHandlers returns the 4CC media handler types (e.g. "vide", "soun", "clcp")
// present in a non-fragmented Classic MP4 container.
func ListTrackHandlers(data []byte) ([]string, error) {
	moov, ok := findRawBox(data, 0, len(data), "moov")
	if !ok {
		return nil, errors.New("classic: no moov box in classic media container")
	}
	var handlers []string
	for _, b := range iterRawBoxes(data, moov.payload, moov.end) {
		if b.typ != "trak" {
			continue
		}
		if h, _, ok := classicTrackStbl(data, b.payload, b.end); ok {
			handlers = append(handlers, h)
		}
	}
	return handlers, nil
}

// ListTrackSamples extracts (fileOffset, byteSize) spans for one track handler from moov/stbl.
func ListTrackSamples(data []byte, handler string) ([]SampleSpan, error) {
	moov, ok := findRawBox(data, 0, len(data), "moov")
	if !ok {
		return nil, errors.New("classic: no moov box in classic media container")
	}
	for _, b := range iterRawBoxes(data, moov.payload, moov.end) {
		if b.typ != "trak" {
			continue
		}
		h, stbl, ok := classicTrackStbl(data, b.payload, b.end)
		if !ok || h != handler {
			continue
		}
		stsz, hasStsz := findRawBox(data, stbl.payload, stbl.end, "stsz")
		stsc, hasStsc := findRawBox(data, stbl.payload, stbl.end, "stsc")
		stco, hasStco := findRawBox(data, stbl.payload, stbl.end, "stco")
		co64, hasCo64 := findRawBox(data, stbl.payload, stbl.end, "co64")
		if !hasStsz || !hasStsc || (!hasStco && !hasCo64) {
			continue
		}
		if stsz.payload+12 > stsz.end || stsc.payload+8 > stsc.end {
			return nil, errors.New("classic: truncated stsz/stsc box")
		}
		fixedSize := binary.BigEndian.Uint32(data[stsz.payload+4 : stsz.payload+8])
		sampleCount := int(binary.BigEndian.Uint32(data[stsz.payload+8 : stsz.payload+12]))
		sizes := make([]int64, sampleCount)
		if fixedSize != 0 {
			for i := range sampleCount {
				sizes[i] = int64(fixedSize)
			}
		} else {
			if stsz.payload+12+sampleCount*4 > stsz.end {
				return nil, errors.New("classic: truncated stsz table")
			}
			for i := range sampleCount {
				off := stsz.payload + 12 + i*4
				sizes[i] = int64(binary.BigEndian.Uint32(data[off : off+4]))
			}
		}
		var chunks []int64
		if hasStco {
			if stco.payload+8 > stco.end {
				return nil, errors.New("classic: truncated stco box")
			}
			chunkCount := int(binary.BigEndian.Uint32(data[stco.payload+4 : stco.payload+8]))
			if stco.payload+8+chunkCount*4 > stco.end {
				return nil, errors.New("classic: truncated stco table")
			}
			chunks = make([]int64, chunkCount)
			for i := range chunkCount {
				off := stco.payload + 8 + i*4
				chunks[i] = int64(binary.BigEndian.Uint32(data[off : off+4]))
			}
		} else {
			if co64.payload+8 > co64.end {
				return nil, errors.New("classic: truncated co64 box")
			}
			chunkCount := int(binary.BigEndian.Uint32(data[co64.payload+4 : co64.payload+8]))
			if co64.payload+8+chunkCount*8 > co64.end {
				return nil, errors.New("classic: truncated co64 table")
			}
			chunks = make([]int64, chunkCount)
			for i := range chunkCount {
				off := co64.payload + 8 + i*8
				chunks[i] = int64(binary.BigEndian.Uint64(data[off : off+8]))
			}
		}
		stscCount := int(binary.BigEndian.Uint32(data[stsc.payload+4 : stsc.payload+8]))
		if stscCount <= 0 {
			return nil, nil
		}
		if stsc.payload+8+stscCount*12 > stsc.end {
			return nil, errors.New("classic: truncated stsc table")
		}
		type stscEntry struct{ firstChunk, samplesPerChunk int }
		entries := make([]stscEntry, stscCount)
		for i := range stscCount {
			off := stsc.payload + 8 + i*12
			entries[i] = stscEntry{
				firstChunk:      int(binary.BigEndian.Uint32(data[off : off+4])),
				samplesPerChunk: int(binary.BigEndian.Uint32(data[off+4 : off+8])),
			}
		}
		samples := make([]SampleSpan, 0, sampleCount)
		sampleIdx, entIdx := 0, 0
		for chunkIdx, chunkOff := range chunks {
			chunkNum := chunkIdx + 1
			for entIdx+1 < len(entries) && chunkNum >= entries[entIdx+1].firstChunk {
				entIdx++
			}
			spc := entries[entIdx].samplesPerChunk
			off := chunkOff
			for range spc {
				if sampleIdx >= sampleCount {
					break
				}
				sz := sizes[sampleIdx]
				samples = append(samples, SampleSpan{Offset: off, Size: sz})
				off += sz
				sampleIdx++
			}
		}
		return samples, nil
	}
	return nil, nil
}

// DecryptAudioSamples decrypts Classic full-sample AES-128-CBC audio or subtitle samples in place.
func DecryptAudioSamples(buf []byte, samples []SampleSpan, key, iv []byte) (int, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return 0, fmt.Errorf("classic: audio key: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return 0, fmt.Errorf("classic: audio IV must be 16 bytes, got %d", len(iv))
	}
	decrypted := 0
	total := int64(len(buf))
	for _, s := range samples {
		if s.Offset < 0 || s.Size < 0 || s.Offset+s.Size > total {
			return decrypted, fmt.Errorf("classic: sample offset out of container bounds (offset=%d size=%d)", s.Offset, s.Size)
		}
		nblk := (s.Size / aes.BlockSize) * aes.BlockSize
		if nblk <= 0 {
			continue
		}
		region := buf[s.Offset : s.Offset+nblk]
		cipher.NewCBCDecrypter(blk, iv).CryptBlocks(region, region)
		decrypted++
	}
	return decrypted, nil
}

// DecryptVideoSamples decrypts Classic video samples in place (offset 16,
// stride 512, 32-byte continuous AES-128-CBC chunks per sample).
func DecryptVideoSamples(buf []byte, samples []SampleSpan, key, iv []byte) (int, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return 0, fmt.Errorf("classic: video key: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return 0, fmt.Errorf("classic: video IV must be 16 bytes, got %d", len(iv))
	}
	decrypted := 0
	total := int64(len(buf))
	var ctBuf []byte
	for _, s := range samples {
		if s.Offset < 0 || s.Size < 0 || s.Offset+s.Size > total {
			return decrypted, fmt.Errorf("classic: video sample offset out of container bounds (offset=%d size=%d)", s.Offset, s.Size)
		}
		type span struct{ pos, n int64 }
		var chunks []span
		var totalBytes int64
		for pos := int64(classicVideoOffset); pos < s.Size; pos += classicVideoStride {
			rem := s.Size - pos
			if rem > classicVideoChunk {
				rem = classicVideoChunk
			}
			nblk := (rem / aes.BlockSize) * aes.BlockSize
			if nblk > 0 {
				chunks = append(chunks, span{pos, nblk})
				totalBytes += nblk
			}
		}
		if len(chunks) == 0 {
			continue
		}
		if cap(ctBuf) < int(totalBytes) {
			ctBuf = make([]byte, totalBytes)
		} else {
			ctBuf = ctBuf[:totalBytes]
		}
		cursor := int64(0)
		for _, c := range chunks {
			copy(ctBuf[cursor:cursor+c.n], buf[s.Offset+c.pos:s.Offset+c.pos+c.n])
			cursor += c.n
		}
		cipher.NewCBCDecrypter(blk, iv).CryptBlocks(ctBuf, ctBuf)
		cursor = 0
		for _, c := range chunks {
			copy(buf[s.Offset+c.pos:s.Offset+c.pos+c.n], ctBuf[cursor:cursor+c.n])
			cursor += c.n
		}
		decrypted++
	}
	return decrypted, nil
}

func classicSampleEntryChildren(buf []byte, handler string, entryPayload, entryEnd int) []rawBox {
	var candidates []int
	switch handler {
	case "vide":
		candidates = append(candidates, entryPayload+78, entryPayload+8)
	case "soun":
		if entryPayload+28 <= entryEnd {
			version := binary.BigEndian.Uint16(buf[entryPayload+8 : entryPayload+10])
			switch version {
			case 0:
				candidates = append(candidates, entryPayload+28)
			case 1:
				candidates = append(candidates, entryPayload+44)
			case 2:
				candidates = append(candidates, entryPayload+64)
			}
		}
		candidates = append(candidates, entryPayload+8)
	default:
		candidates = append(candidates, entryPayload+8)
	}
	for _, childStart := range candidates {
		if childStart > entryEnd {
			continue
		}
		var boxes []rawBox
		pos := childStart
		valid := true
		for pos < entryEnd {
			if pos+8 > entryEnd {
				valid = false
				break
			}
			bSize := uint64(binary.BigEndian.Uint32(buf[pos : pos+4]))
			bType := buf[pos+4 : pos+8]
			hdr := 8
			if bSize == 1 {
				if pos+16 > entryEnd {
					valid = false
					break
				}
				bSize = binary.BigEndian.Uint64(buf[pos+8 : pos+16])
				hdr = 16
			} else if bSize == 0 {
				bSize = uint64(entryEnd - pos)
			}
			if bSize < uint64(hdr) || int(bSize) > entryEnd-pos {
				valid = false
				break
			}
			for _, ch := range bType {
				if ch < 0x20 || ch > 0x7E {
					valid = false
					break
				}
			}
			if !valid {
				break
			}
			boxes = append(boxes, rawBox{typ: string(bType), start: pos, payload: pos + hdr, end: pos + int(bSize)})
			pos += int(bSize)
		}
		if valid && pos == entryEnd && len(boxes) > 0 {
			return boxes
		}
	}
	return nil
}

// PatchClassicCodecBoxes patches encrypted codec sample entries inside moov/trak
// stsd for tracks whose hdlr is in handlers (nil means all tracks).
func PatchClassicCodecBoxes(buf []byte, handlers []string) map[string]int {
	counts := map[string]int{"mp4a": 0, "avc1": 0, "free": 0}
	moov, ok := findRawBox(buf, 0, len(buf), "moov")
	if !ok {
		return counts
	}
	allowed := map[string]bool{}
	if handlers != nil {
		for _, h := range handlers {
			allowed[h] = true
		}
	}
	entryMap := map[string]string{"drms": "mp4a", "drmi": "avc1", "p608": "c608"}
	for _, b := range iterRawBoxes(buf, moov.payload, moov.end) {
		if b.typ != "trak" {
			continue
		}
		handler, stbl, ok := classicTrackStbl(buf, b.payload, b.end)
		if !ok {
			continue
		}
		if handlers != nil && !allowed[handler] {
			continue
		}
		stsd, ok := findRawBox(buf, stbl.payload, stbl.end, "stsd")
		if !ok || stsd.payload+8 > stsd.end {
			continue
		}
		entryCount := int(binary.BigEndian.Uint32(buf[stsd.payload+4 : stsd.payload+8]))
		seen := 0
		for _, e := range iterRawBoxes(buf, stsd.payload+8, stsd.end) {
			if seen >= entryCount {
				break
			}
			seen++
			if newTag, ok := entryMap[e.typ]; ok {
				copy(buf[e.start+4:e.start+8], newTag)
				counts[newTag]++
			}
			for _, c := range classicSampleEntryChildren(buf, handler, e.payload, e.end) {
				if c.typ == "sinf" {
					copy(buf[c.start+4:c.start+8], "free")
					counts["free"]++
				}
			}
		}
	}
	return counts
}

// PatchCodecBoxes patches all Classic encrypted codec boxes in buf.
func PatchCodecBoxes(buf []byte) map[string]int {
	return PatchClassicCodecBoxes(buf, nil)
}

// DecryptMP4 decrypts a non-fragmented Classic MP4/M4V/M4P container across
// audio, video, and subtitle tracks.
func DecryptMP4(data []byte, keysByTrack map[string]TrackKey, patchBoxes bool) ([]byte, *DecryptStats, error) {
	buf := bytes.Clone(data)
	handlers, err := ListTrackHandlers(buf)
	if err != nil {
		return nil, nil, err
	}
	present := make(map[string]bool, len(handlers))
	for _, h := range handlers {
		present[h] = true
	}
	tracksDecrypted := make(map[string]int)
	var decryptedHandlers []string
	for _, trackName := range []string{"audio", "video", "subtitle"} {
		handler := TrackHandlers[trackName]
		if !present[handler] {
			continue
		}
		tk, ok := keysByTrack[trackName]
		if !ok {
			continue
		}
		samples, err := ListTrackSamples(buf, handler)
		if err != nil {
			return nil, nil, err
		}
		decryptedHandlers = append(decryptedHandlers, handler)
		if len(samples) == 0 {
			tracksDecrypted[trackName] = 0
			continue
		}
		var n int
		if trackName == "video" {
			n, err = DecryptVideoSamples(buf, samples, tk.Key, tk.IV)
		} else {
			n, err = DecryptAudioSamples(buf, samples, tk.Key, tk.IV)
		}
		if err != nil {
			return nil, nil, err
		}
		tracksDecrypted[trackName] = n
	}
	if len(tracksDecrypted) == 0 {
		return nil, nil, errors.New("classic: no matching encrypted tracks decrypted in classic container")
	}
	patched := map[string]int{"mp4a": 0, "avc1": 0, "free": 0}
	if patchBoxes {
		patched = PatchClassicCodecBoxes(buf, decryptedHandlers)
	}
	return buf, &DecryptStats{TracksDecrypted: tracksDecrypted, BoxesPatched: patched, TotalBytes: len(buf)}, nil
}
