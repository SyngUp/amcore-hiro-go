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
var trackHandlers = map[string]string{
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
type sampleSpan struct {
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
		if sz < uint64(hdr) || sz > uint64(end-off) {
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

type classicTrack struct {
	handler   string
	trakStart int
	stbl      rawBox
}

func listClassicTracks(data []byte) ([]classicTrack, error) {
	moov, ok := findRawBox(data, 0, len(data), "moov")
	if !ok {
		return nil, errors.New("classic: no moov box in classic media container")
	}
	var tracks []classicTrack
	for _, b := range iterRawBoxes(data, moov.payload, moov.end) {
		if b.typ != "trak" {
			continue
		}
		if h, stbl, ok := classicTrackStbl(data, b.payload, b.end); ok {
			tracks = append(tracks, classicTrack{handler: h, trakStart: b.start, stbl: stbl})
		}
	}
	return tracks, nil
}

func extractTrackSamples(data []byte, stbl rawBox) ([]sampleSpan, error) {
	stsz, hasStsz := findRawBox(data, stbl.payload, stbl.end, "stsz")
	stsc, hasStsc := findRawBox(data, stbl.payload, stbl.end, "stsc")
	stco, hasStco := findRawBox(data, stbl.payload, stbl.end, "stco")
	co64, hasCo64 := findRawBox(data, stbl.payload, stbl.end, "co64")
	if !hasStsz || !hasStsc || (!hasStco && !hasCo64) {
		return nil, errors.New("classic: missing required sample table boxes (stsz/stsc/stco/co64)")
	}
	if stsz.payload+12 > stsz.end || stsc.payload+8 > stsc.end {
		return nil, errors.New("classic: truncated stsz/stsc box")
	}
	fixedSize := uint64(binary.BigEndian.Uint32(data[stsz.payload+4 : stsz.payload+8]))
	sampleCountU64 := uint64(binary.BigEndian.Uint32(data[stsz.payload+8 : stsz.payload+12]))
	if sampleCountU64 == 0 {
		return nil, nil
	}
	if fixedSize == 0 {
		if sampleCountU64 > uint64(stsz.end-stsz.payload-12)/4 {
			return nil, errors.New("classic: truncated stsz table")
		}
	} else if sampleCountU64 > uint64(len(data))/fixedSize {
		return nil, fmt.Errorf("classic: stsz fixed sample count %d exceeds container size %d", sampleCountU64, len(data))
	}

	var chunks []int64
	if hasStco {
		if stco.payload+8 > stco.end {
			return nil, errors.New("classic: truncated stco box")
		}
		chunkCountU64 := uint64(binary.BigEndian.Uint32(data[stco.payload+4 : stco.payload+8]))
		if chunkCountU64 > uint64(stco.end-stco.payload-8)/4 {
			return nil, errors.New("classic: truncated stco table")
		}
		chunkCount := int(chunkCountU64)
		chunks = make([]int64, chunkCount)
		for i := range chunkCount {
			off := stco.payload + 8 + i*4
			chunks[i] = int64(binary.BigEndian.Uint32(data[off : off+4]))
		}
	} else {
		if co64.payload+8 > co64.end {
			return nil, errors.New("classic: truncated co64 box")
		}
		chunkCountU64 := uint64(binary.BigEndian.Uint32(data[co64.payload+4 : co64.payload+8]))
		if chunkCountU64 > uint64(co64.end-co64.payload-8)/8 {
			return nil, errors.New("classic: truncated co64 table")
		}
		chunkCount := int(chunkCountU64)
		chunks = make([]int64, chunkCount)
		for i := range chunkCount {
			off := co64.payload + 8 + i*8
			val := binary.BigEndian.Uint64(data[off : off+8])
			if val > uint64(len(data)) {
				return nil, fmt.Errorf("classic: co64 chunk offset %d exceeds container size %d", val, len(data))
			}
			chunks[i] = int64(val)
		}
	}
	stscCountU64 := uint64(binary.BigEndian.Uint32(data[stsc.payload+4 : stsc.payload+8]))
	if stscCountU64 == 0 {
		return nil, errors.New("classic: empty stsc table for non-empty track")
	}
	if stscCountU64 > uint64(stsc.end-stsc.payload-8)/12 {
		return nil, errors.New("classic: truncated stsc table")
	}
	stscCount := int(stscCountU64)
	type stscEntry struct{ firstChunk, samplesPerChunk uint64 }
	entries := make([]stscEntry, stscCount)
	for i := range stscCount {
		off := stsc.payload + 8 + i*12
		entries[i] = stscEntry{
			firstChunk:      uint64(binary.BigEndian.Uint32(data[off : off+4])),
			samplesPerChunk: uint64(binary.BigEndian.Uint32(data[off+4 : off+8])),
		}
	}
	// Pre-check that stsc + chunk table actually map sampleCountU64 samples before
	// allocating sample tables, guarding against OOM from crafted stsz headers.
	var mapped uint64
	entIdx := 0
	for chunkIdx := range chunks {
		chunkNum := uint64(chunkIdx + 1)
		for entIdx+1 < len(entries) && chunkNum >= entries[entIdx+1].firstChunk {
			entIdx++
		}
		spc := entries[entIdx].samplesPerChunk
		rem := sampleCountU64 - mapped
		if spc > rem {
			spc = rem
		}
		mapped += spc
		if mapped >= sampleCountU64 {
			break
		}
	}
	if mapped != sampleCountU64 {
		return nil, fmt.Errorf("classic: sample table maps %d of %d samples", mapped, sampleCountU64)
	}

	sampleCount := int(sampleCountU64)
	sizes := make([]int64, sampleCount)
	if fixedSize != 0 {
		for i := range sampleCount {
			sizes[i] = int64(fixedSize)
		}
	} else {
		for i := range sampleCount {
			off := stsz.payload + 12 + i*4
			sizes[i] = int64(binary.BigEndian.Uint32(data[off : off+4]))
		}
	}
	samples := make([]sampleSpan, 0, sampleCount)
	sampleIdx := 0
	entIdx = 0
	for chunkIdx, chunkOff := range chunks {
		chunkNum := uint64(chunkIdx + 1)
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
			samples = append(samples, sampleSpan{Offset: off, Size: sz})
			off += sz
			sampleIdx++
		}
	}
	if sampleIdx != sampleCount {
		return nil, fmt.Errorf("classic: sample table maps %d of %d samples", sampleIdx, sampleCount)
	}
	return samples, nil
}

// ListTrackHandlers returns the 4CC media handler types (e.g. "vide", "soun", "clcp")
// present in a non-fragmented Classic MP4 container.
func listTrackHandlers(data []byte) ([]string, error) {
	tracks, err := listClassicTracks(data)
	if err != nil {
		return nil, err
	}
	handlers := make([]string, len(tracks))
	for i, tr := range tracks {
		handlers[i] = tr.handler
	}
	return handlers, nil
}

// ListTrackSamples extracts (fileOffset, byteSize) spans for all tracks matching
// one track handler from moov/stbl.
func listTrackSamples(data []byte, handler string) ([]sampleSpan, error) {
	tracks, err := listClassicTracks(data)
	if err != nil {
		return nil, err
	}
	var all []sampleSpan
	for _, tr := range tracks {
		if tr.handler != handler {
			continue
		}
		samples, err := extractTrackSamples(data, tr.stbl)
		if err != nil {
			return nil, err
		}
		all = append(all, samples...)
	}
	return all, nil
}

// DecryptAudioSamples decrypts Classic full-sample AES-128-CBC audio or subtitle samples in place.
func decryptAudioSamples(buf []byte, samples []sampleSpan, key, iv []byte) (int, error) {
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
func decryptVideoSamples(buf []byte, samples []sampleSpan, key, iv []byte) (int, error) {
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
			if bSize < uint64(hdr) || bSize > uint64(entryEnd-pos) {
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

// patchClassicCodecBoxes patches encrypted codec sample entries inside moov/trak
// stsd for tracks matching handlers (nil means all handlers) and allowedTracks
// (nil means all tracks).
func patchClassicCodecBoxes(buf []byte, handlers []string, allowedTracks map[int]bool) map[string]int {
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
		if allowedTracks != nil && !allowedTracks[b.start] {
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

// PatchClassicCodecBoxes patches encrypted codec sample entries inside moov/trak
// stsd for tracks whose hdlr is in handlers (nil means all tracks).
func patchClassicCodecBoxesByHandler(buf []byte, handlers []string) map[string]int {
	return patchClassicCodecBoxes(buf, handlers, nil)
}

// PatchCodecBoxes patches all Classic encrypted codec boxes in buf.
func patchCodecBoxes(buf []byte) map[string]int {
	return patchClassicCodecBoxesByHandler(buf, nil)
}

func classifyClassicTrackProtection(buf []byte, tr classicTrack) (encrypted bool, err error) {
	stsd, ok := findRawBox(buf, tr.stbl.payload, tr.stbl.end, "stsd")
	if !ok || stsd.payload+8 > stsd.end {
		return false, nil
	}
	entryCount := int(binary.BigEndian.Uint32(buf[stsd.payload+4 : stsd.payload+8]))
	var sawEncrypted, sawClear bool
	seen := 0
	for _, e := range iterRawBoxes(buf, stsd.payload+8, stsd.end) {
		if seen >= entryCount {
			break
		}
		seen++
		entryEncrypted := e.typ == "drms" || e.typ == "drmi" || e.typ == "p608"
		if !entryEncrypted {
			for _, c := range classicSampleEntryChildren(buf, tr.handler, e.payload, e.end) {
				if c.typ == "sinf" {
					entryEncrypted = true
					break
				}
			}
		}
		if entryEncrypted {
			sawEncrypted = true
		} else {
			sawClear = true
		}
	}
	if sawEncrypted && sawClear {
		return false, fmt.Errorf("classic: track %q mixes encrypted and clear sample entries in stsd", tr.handler)
	}
	return sawEncrypted, nil
}

// DecryptMP4 decrypts a non-fragmented Classic MP4/M4V/M4P container across
// audio, video, and subtitle tracks.
func DecryptMP4(data []byte, keysByTrack map[string]TrackKey, patchBoxes bool) ([]byte, *DecryptStats, error) {
	buf := bytes.Clone(data)
	tracks, err := listClassicTracks(buf)
	if err != nil {
		return nil, nil, err
	}
	tracksDecrypted := make(map[string]int)
	decryptedTrackStarts := make(map[int]bool)
	for _, trackName := range []string{"audio", "video", "subtitle"} {
		handler := trackHandlers[trackName]
		var matching []classicTrack
		for _, tr := range tracks {
			if tr.handler != handler {
				continue
			}
			encTrack, perr := classifyClassicTrackProtection(buf, tr)
			if perr != nil {
				return nil, nil, perr
			}
			if encTrack {
				matching = append(matching, tr)
			}
		}
		if len(matching) == 0 {
			continue
		}
		tk, ok := keysByTrack[trackName]
		if !ok {
			continue
		}
		type trackWork struct {
			track   classicTrack
			samples []sampleSpan
		}
		works := make([]trackWork, 0, len(matching))
		for _, tr := range matching {
			samples, err := extractTrackSamples(buf, tr.stbl)
			if err != nil {
				return nil, nil, fmt.Errorf("classic: %s track samples: %w", trackName, err)
			}
			works = append(works, trackWork{track: tr, samples: samples})
		}
		total := 0
		for _, w := range works {
			var n int
			if trackName == "video" {
				n, err = decryptVideoSamples(buf, w.samples, tk.Key, tk.IV)
			} else {
				n, err = decryptAudioSamples(buf, w.samples, tk.Key, tk.IV)
			}
			if err != nil {
				return nil, nil, fmt.Errorf("classic: decrypt %s track: %w", trackName, err)
			}
			total += n
			decryptedTrackStarts[w.track.trakStart] = true
		}
		tracksDecrypted[trackName] = total
	}
	if len(tracksDecrypted) == 0 {
		return nil, nil, errors.New("classic: no matching encrypted tracks decrypted in classic container")
	}
	patched := map[string]int{"mp4a": 0, "avc1": 0, "free": 0}
	if patchBoxes {
		patched = patchClassicCodecBoxes(buf, nil, decryptedTrackStarts)
	}
	return buf, &DecryptStats{TracksDecrypted: tracksDecrypted, BoxesPatched: patched, TotalBytes: len(buf)}, nil
}

// InspectTrackCodecs returns each track handler's sample entry 4CC tags.
func InspectTrackCodecs(data []byte) map[string][]string {
	out := map[string][]string{}
	tracks, err := listClassicTracks(data)
	if err != nil {
		return out
	}
	for _, tr := range tracks {
		stsd, ok := findRawBox(data, tr.stbl.payload, tr.stbl.end, "stsd")
		if !ok || stsd.payload+8 > stsd.end {
			continue
		}
		entryCount := int(binary.BigEndian.Uint32(data[stsd.payload+4 : stsd.payload+8]))
		seen := 0
		for _, e := range iterRawBoxes(data, stsd.payload+8, stsd.end) {
			if seen >= entryCount {
				break
			}
			seen++
			out[tr.handler] = append(out[tr.handler], e.typ)
		}
	}
	return out
}
