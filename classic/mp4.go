package classic

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"

	"github.com/SyngUp/amcore-hiro-go/internal/aescbc"
)

const (
	classicVideoOffset      = 16
	classicVideoStride      = 512
	classicVideoChunk       = 32
	classicVideoCryptBlocks = classicVideoChunk / aescbc.BlockSize
	classicVideoSkipBlocks  = (classicVideoStride - classicVideoChunk) / aescbc.BlockSize

	defaultMaxMoovBytes   int64 = 64 << 20
	defaultMaxTailBytes   int64 = 256 << 20
	maxStreamSampleBytes  int64 = 64 << 20
	streamCopyBufferBytes       = 32 << 10
)

// ErrDecrypt reports a Classic FairPlay container parsing or decryption failure
// (invalid MP4 structure, missing/mismatched sample tables or keys, overlapping
// or out-of-bounds samples, or container size limits). Output writer I/O errors
// and context cancellation never wrap ErrDecrypt.
var ErrDecrypt = errors.New("classic: decrypt failed")

type decryptError struct {
	err error
}

func (e decryptError) Error() string { return e.err.Error() }
func (e decryptError) Unwrap() error { return e.err }
func (e decryptError) Is(target error) bool {
	return target == ErrDecrypt
}

func wrapDecryptErr(err error) error {
	if err == nil || errors.Is(err, ErrDecrypt) {
		return err
	}
	return decryptError{err: err}
}

func wrapInputTruncErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return wrapDecryptErr(err)
	}
	return err
}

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
	TracksDecrypted map[string]int      `json:"tracks_decrypted"`
	BoxesPatched    map[string]int      `json:"boxes_patched"`
	TrackCodecs     map[string][]string `json:"track_codecs,omitempty"`
	TotalBytes      int                 `json:"total_bytes"`
	HeadFaststart   bool                `json:"head_faststart,omitempty"`
}

// DecryptStreamOptions configures [DecryptMP4Stream].
type DecryptStreamOptions struct {
	// KeepEncryptedBoxes leaves sample entry tags (drms/drmi/p608), sinf, and
	// ftyp brands untouched instead of patching them to cleartext MP4 boxes.
	KeepEncryptedBoxes bool
	// OnFlush is invoked immediately after ftyp and patched moov have been
	// written in the head-moov streaming path so streaming callers (such as
	// amhelper) can flush headers to the player before media data arrives.
	OnFlush func()
	// OnProgress is invoked periodically with cumulative decrypted output bytes.
	OnProgress func(written int64)
	// MaxMoovBytes bounds the buffered prefix/moov size (default 64 MiB).
	MaxMoovBytes int64
	// MaxTailBytes bounds fallback buffering when mdat precedes moov on a
	// non-seekable reader (default 256 MiB).
	MaxTailBytes int64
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
	return extractTrackSamplesBounded(data, stbl, uint64(len(data)))
}

type sampleSizeTable struct {
	box       rawBox
	isStz2    bool
	fieldSize uint8
	fixedSize uint64
	count     uint64
}

func parseSampleSizeTable(data []byte, stbl rawBox, containerSize uint64) (sampleSizeTable, bool, error) {
	if stsz, ok := findRawBox(data, stbl.payload, stbl.end, "stsz"); ok {
		if stsz.payload+12 > stsz.end {
			return sampleSizeTable{}, true, errors.New("classic: truncated stsz box")
		}
		fixedSize := uint64(binary.BigEndian.Uint32(data[stsz.payload+4 : stsz.payload+8]))
		count := uint64(binary.BigEndian.Uint32(data[stsz.payload+8 : stsz.payload+12]))
		if count > 0 {
			if fixedSize == 0 {
				if count > uint64(stsz.end-stsz.payload-12)/4 {
					return sampleSizeTable{}, true, errors.New("classic: truncated stsz table")
				}
			} else if containerSize > 0 && count > containerSize/fixedSize {
				return sampleSizeTable{}, true, fmt.Errorf("classic: stsz fixed sample count %d exceeds container size %d", count, containerSize)
			} else if count > 10_000_000 {
				return sampleSizeTable{}, true, fmt.Errorf("classic: stsz fixed sample count %d exceeds streaming safety limit", count)
			}
		}
		return sampleSizeTable{box: stsz, fixedSize: fixedSize, count: count}, true, nil
	}

	stz2, ok := findRawBox(data, stbl.payload, stbl.end, "stz2")
	if !ok {
		return sampleSizeTable{}, false, nil
	}
	if stz2.payload+12 > stz2.end {
		return sampleSizeTable{}, true, errors.New("classic: truncated stz2 box")
	}
	fieldSize := data[stz2.payload+7]
	if fieldSize != 4 && fieldSize != 8 && fieldSize != 16 {
		return sampleSizeTable{}, true, fmt.Errorf("classic: unsupported stz2 field size %d", fieldSize)
	}
	count := uint64(binary.BigEndian.Uint32(data[stz2.payload+8 : stz2.payload+12]))
	if count > 10_000_000 {
		return sampleSizeTable{}, true, fmt.Errorf("classic: stz2 sample count %d exceeds safety limit", count)
	}
	avail := uint64(stz2.end - (stz2.payload + 12))
	switch fieldSize {
	case 4:
		if (count+1)/2 > avail {
			return sampleSizeTable{}, true, errors.New("classic: truncated stz2 table")
		}
	case 8:
		if count > avail {
			return sampleSizeTable{}, true, errors.New("classic: truncated stz2 table")
		}
	case 16:
		if count > avail/2 {
			return sampleSizeTable{}, true, errors.New("classic: truncated stz2 table")
		}
	}
	return sampleSizeTable{box: stz2, isStz2: true, fieldSize: fieldSize, count: count}, true, nil
}

func (t sampleSizeTable) sampleSize(data []byte, i int) int64 {
	if !t.isStz2 {
		if t.fixedSize != 0 {
			return int64(t.fixedSize)
		}
		off := t.box.payload + 12 + i*4
		return int64(binary.BigEndian.Uint32(data[off : off+4]))
	}
	switch t.fieldSize {
	case 16:
		off := t.box.payload + 12 + i*2
		return int64(binary.BigEndian.Uint16(data[off : off+2]))
	case 8:
		return int64(data[t.box.payload+12+i])
	default: // 4-bit packed high nibble first (ISO/IEC 14496-12 §8.7.3.3)
		b := data[t.box.payload+12+i/2]
		if i%2 == 0 {
			return int64(b >> 4)
		}
		return int64(b & 0x0f)
	}
}

// extractTrackSamplesBounded parses sample spans from stbl. When containerSize
// is > 0, chunk offsets and fixed sample counts are checked against it; when 0
// (streaming head-moov where total file size is not yet known), chunk offsets
// are checked only against math.MaxInt64 and per-sample bounds are enforced as
// bytes stream past.
func extractTrackSamplesBounded(data []byte, stbl rawBox, containerSize uint64) ([]sampleSpan, error) {
	sizeTbl, hasSizeTbl, err := parseSampleSizeTable(data, stbl, containerSize)
	if err != nil {
		return nil, err
	}
	stsc, hasStsc := findRawBox(data, stbl.payload, stbl.end, "stsc")
	stco, hasStco := findRawBox(data, stbl.payload, stbl.end, "stco")
	co64, hasCo64 := findRawBox(data, stbl.payload, stbl.end, "co64")
	if !hasSizeTbl || !hasStsc || (!hasStco && !hasCo64) {
		return nil, errors.New("classic: missing required sample table boxes (stsz/stz2/stsc/stco/co64)")
	}
	if stsc.payload+8 > stsc.end {
		return nil, errors.New("classic: truncated stsc box")
	}
	sampleCountU64 := sizeTbl.count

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
			if (containerSize > 0 && val > containerSize) || val > math.MaxInt64 {
				return nil, fmt.Errorf("classic: co64 chunk offset %d exceeds container size %d", val, containerSize)
			}
			chunks[i] = int64(val)
		}
	}
	stscCountU64 := uint64(binary.BigEndian.Uint32(data[stsc.payload+4 : stsc.payload+8]))
	if stscCountU64 > uint64(stsc.end-stsc.payload-8)/12 {
		return nil, errors.New("classic: truncated stsc table")
	}
	if stscCountU64 == 0 {
		if sampleCountU64 == 0 {
			return nil, nil
		}
		return nil, errors.New("classic: empty stsc table for non-empty track")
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
	// Pre-check that raw stsc + chunk table mapping equals sampleCountU64 exactly
	// (rejecting both under-mapping and over-mapping, including sampleCount==0 with
	// non-zero mapped samples) before allocating sample spans.
	var rawMapped uint64
	entIdx := 0
	for chunkIdx := range chunks {
		chunkNum := uint64(chunkIdx + 1)
		for entIdx+1 < len(entries) && chunkNum >= entries[entIdx+1].firstChunk {
			entIdx++
		}
		spc := entries[entIdx].samplesPerChunk
		if spc > math.MaxUint64-rawMapped {
			return nil, fmt.Errorf("classic: sample table mapping overflows uint64 for %d samples", sampleCountU64)
		}
		rawMapped += spc
	}
	if rawMapped != sampleCountU64 {
		return nil, fmt.Errorf("classic: sample table maps %d of %d samples", rawMapped, sampleCountU64)
	}
	if sampleCountU64 == 0 {
		return nil, nil
	}

	sampleCount := int(sampleCountU64)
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
			sz := sizeTbl.sampleSize(data, sampleIdx)
			if off < 0 || sz < 0 || off > math.MaxInt64-sz {
				return nil, fmt.Errorf("classic: sample offset overflow (offset=%d size=%d)", off, sz)
			}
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
	if len(iv) != aes.BlockSize {
		return 0, fmt.Errorf("classic: audio IV must be 16 bytes, got %d", len(iv))
	}
	if len(key) != aescbc.KeySize {
		return decryptAudioSamplesFallback(buf, samples, key, iv)
	}
	var sched aescbc.DecryptSchedule
	if err := sched.Init(key); err != nil {
		return 0, fmt.Errorf("classic: audio key: %w", err)
	}
	var ivArr [aescbc.IVSize]byte
	copy(ivArr[:], iv)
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
		sched.DecryptBlocks(buf[s.Offset:s.Offset+nblk], &ivArr)
		decrypted++
	}
	return decrypted, nil
}

func decryptAudioSamplesFallback(buf []byte, samples []sampleSpan, key, iv []byte) (int, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return 0, fmt.Errorf("classic: audio key: %w", err)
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

// decryptVideoSamples decrypts Classic video samples in place (offset 16,
// stride 512, 32-byte continuous AES-128-CBC chunks per sample).
func decryptVideoSamples(buf []byte, samples []sampleSpan, key, iv []byte) (int, error) {
	if len(iv) != aes.BlockSize {
		return 0, fmt.Errorf("classic: video IV must be 16 bytes, got %d", len(iv))
	}
	if len(key) != aescbc.KeySize {
		return decryptVideoSamplesFallback(buf, samples, key, iv)
	}
	var sched aescbc.DecryptSchedule
	if err := sched.Init(key); err != nil {
		return 0, fmt.Errorf("classic: video key: %w", err)
	}
	var ivArr [aescbc.IVSize]byte
	copy(ivArr[:], iv)
	decrypted := 0
	total := int64(len(buf))
	for _, s := range samples {
		if s.Offset < 0 || s.Size < 0 || s.Offset+s.Size > total {
			return decrypted, fmt.Errorf("classic: video sample offset out of container bounds (offset=%d size=%d)", s.Offset, s.Size)
		}
		if decryptOneVideoSampleSched(buf[s.Offset:s.Offset+s.Size], &sched, &ivArr) {
			decrypted++
		}
	}
	return decrypted, nil
}

func decryptVideoSamplesFallback(buf []byte, samples []sampleSpan, key, iv []byte) (int, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return 0, fmt.Errorf("classic: video key: %w", err)
	}
	decrypted := 0
	total := int64(len(buf))
	var ctBuf []byte
	for _, s := range samples {
		if s.Offset < 0 || s.Size < 0 || s.Offset+s.Size > total {
			return decrypted, fmt.Errorf("classic: video sample offset out of container bounds (offset=%d size=%d)", s.Offset, s.Size)
		}
		if decryptOneVideoSampleFallback(buf[s.Offset:s.Offset+s.Size], blk, iv, &ctBuf) {
			decrypted++
		}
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
	entryMap := map[string]string{"drms": "mp4a", "drmi": "avc1", "encv": "avc1", "enca": "mp4a", "p608": "c608"}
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
			children := classicSampleEntryChildren(buf, handler, e.payload, e.end)
			if newTag, ok := entryMap[e.typ]; ok {
				if orig := classicSampleEntryOriginalFormat(buf, children); orig != "" {
					newTag = orig
				}
				copy(buf[e.start+4:e.start+8], newTag)
				counts[newTag]++
			}
			for _, c := range children {
				if c.typ == "sinf" {
					copy(buf[c.start+4:c.start+8], "free")
					clear(buf[c.payload:c.end])
					counts["free"]++
				}
			}
		}
	}
	return counts
}

// classicSampleEntryOriginalFormat extracts the 4-byte original codec tag from
// sinf/frma inside an encrypted sample entry (for example "hvc1" or "avc1").
func classicSampleEntryOriginalFormat(buf []byte, children []rawBox) string {
	for _, c := range children {
		if c.typ != "sinf" {
			continue
		}
		frma, ok := findRawBox(buf, c.payload, c.end, "frma")
		if !ok || frma.payload+4 > frma.end {
			continue
		}
		tag := buf[frma.payload : frma.payload+4]
		valid := true
		for _, b := range tag {
			if b < 0x20 || b > 0x7e {
				valid = false
				break
			}
		}
		if valid {
			return string(tag)
		}
	}
	return ""
}

// patchClassicFtyp rewrites protected "M4P " brands in an ftyp box to "M4A "
// in place (zero offset shift) once audio tracks have been decrypted.
func patchClassicFtyp(buf []byte) int {
	ftyp, ok := findRawBox(buf, 0, len(buf), "ftyp")
	if !ok || ftyp.payload+8 > ftyp.end {
		return 0
	}
	patched := 0
	if string(buf[ftyp.payload:ftyp.payload+4]) == "M4P " {
		copy(buf[ftyp.payload:ftyp.payload+4], "M4A ")
		patched++
	}
	for pos := ftyp.payload + 8; pos+4 <= ftyp.end; pos += 4 {
		if string(buf[pos:pos+4]) == "M4P " {
			copy(buf[pos:pos+4], "M4A ")
			patched++
		}
	}
	return patched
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
	return decryptMP4InPlace(bytes.Clone(data), keysByTrack, patchBoxes)
}

func decryptMP4InPlace(buf []byte, keysByTrack map[string]TrackKey, patchBoxes bool) ([]byte, *DecryptStats, error) {
	tracks, err := listClassicTracks(buf)
	if err != nil {
		return nil, nil, wrapDecryptErr(err)
	}
	headFaststart := false
	if moov, okM := findRawBox(buf, 0, len(buf), "moov"); okM {
		if mdat, okD := findRawBox(buf, 0, len(buf), "mdat"); okD && moov.start < mdat.start {
			headFaststart = true
		}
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
				return nil, nil, wrapDecryptErr(perr)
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
				return nil, nil, wrapDecryptErr(fmt.Errorf("classic: %s track samples: %w", trackName, err))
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
				return nil, nil, wrapDecryptErr(fmt.Errorf("classic: decrypt %s track: %w", trackName, err))
			}
			total += n
			decryptedTrackStarts[w.track.trakStart] = true
		}
		tracksDecrypted[trackName] = total
	}
	if len(tracksDecrypted) == 0 {
		return nil, nil, wrapDecryptErr(errors.New("classic: no matching encrypted tracks decrypted in classic container"))
	}
	patched := map[string]int{"mp4a": 0, "avc1": 0, "free": 0}
	if patchBoxes {
		patched = patchClassicCodecBoxes(buf, nil, decryptedTrackStarts)
		if _, ok := tracksDecrypted["audio"]; ok {
			if n := patchClassicFtyp(buf); n > 0 {
				patched["ftyp"] = n
			}
		}
	}
	return buf, &DecryptStats{
		TracksDecrypted: tracksDecrypted,
		BoxesPatched:    patched,
		TrackCodecs:     InspectTrackCodecs(buf),
		TotalBytes:      len(buf),
		HeadFaststart:   headFaststart,
	}, nil
}

type streamSampleCipher struct {
	name          string
	isVideo       bool
	sched         aescbc.DecryptSchedule
	fallbackBlock cipher.Block // non-nil only for non-16-byte AES keys (AES-192/256)
	iv            [aescbc.IVSize]byte
}

func newStreamSampleCipher(trackName string, isVideo bool, key, iv []byte) (*streamSampleCipher, error) {
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("classic: %s IV must be 16 bytes, got %d", trackName, len(iv))
	}
	sc := &streamSampleCipher{
		name:    trackName,
		isVideo: isVideo,
	}
	copy(sc.iv[:], iv)
	if len(key) == aescbc.KeySize {
		if err := sc.sched.Init(key); err != nil {
			return nil, fmt.Errorf("classic: %s key: %w", trackName, err)
		}
		return sc, nil
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("classic: %s key: %w", trackName, err)
	}
	sc.fallbackBlock = blk
	return sc, nil
}

func (sc *streamSampleCipher) decryptSample(sample []byte, ctBuf *[]byte) bool {
	if sc == nil {
		return false
	}
	if sc.isVideo {
		if sc.fallbackBlock == nil {
			return decryptOneVideoSampleSched(sample, &sc.sched, &sc.iv)
		}
		return decryptOneVideoSampleFallback(sample, sc.fallbackBlock, sc.iv[:], ctBuf)
	}
	nblk := len(sample) &^ (aes.BlockSize - 1)
	if nblk <= 0 {
		return false
	}
	if sc.fallbackBlock == nil {
		sc.sched.DecryptBlocks(sample[:nblk], &sc.iv)
	} else {
		cipher.NewCBCDecrypter(sc.fallbackBlock, sc.iv[:]).CryptBlocks(sample[:nblk], sample[:nblk])
	}
	return true
}

type streamSample struct {
	offset int64
	size   int64
	cipher *streamSampleCipher
}

// decryptOneVideoSampleSched decrypts a Classic video sample in place using the
// hardware-accelerated Stride-2 pattern kernel (offset 16, 2:30 = 32B/512B).
func decryptOneVideoSampleSched(sample []byte, sched *aescbc.DecryptSchedule, iv *[aescbc.IVSize]byte) bool {
	if len(sample) < classicVideoOffset+aescbc.BlockSize {
		return false
	}
	sched.DecryptPattern(sample[classicVideoOffset:], iv, classicVideoCryptBlocks, classicVideoSkipBlocks)
	return true
}

func decryptOneVideoSampleFallback(sample []byte, blk cipher.Block, iv []byte, ctBuf *[]byte) bool {
	type span struct{ pos, n int }
	var chunks []span
	totalBytes := 0
	for pos := classicVideoOffset; pos < len(sample); pos += classicVideoStride {
		rem := len(sample) - pos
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
		return false
	}
	if cap(*ctBuf) < totalBytes {
		*ctBuf = make([]byte, totalBytes)
	} else {
		*ctBuf = (*ctBuf)[:totalBytes]
	}
	ct := *ctBuf
	cursor := 0
	for _, c := range chunks {
		copy(ct[cursor:cursor+c.n], sample[c.pos:c.pos+c.n])
		cursor += c.n
	}
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(ct, ct)
	cursor = 0
	for _, c := range chunks {
		copy(sample[c.pos:c.pos+c.n], ct[cursor:cursor+c.n])
		cursor += c.n
	}
	return true
}

func buildStreamDecryptionPlan(moovBuf []byte, keysByTrack map[string]TrackKey, containerSize uint64) (
	samples []streamSample,
	decryptedTrackStarts map[int]bool,
	hasAudio bool,
	expectedTrackNames []string,
	err error,
) {
	tracks, err := listClassicTracks(moovBuf)
	if err != nil {
		return nil, nil, false, nil, wrapDecryptErr(err)
	}
	decryptedTrackStarts = make(map[int]bool)
	for _, trackName := range []string{"audio", "video", "subtitle"} {
		handler := trackHandlers[trackName]
		var matching []classicTrack
		for _, tr := range tracks {
			if tr.handler != handler {
				continue
			}
			encTrack, perr := classifyClassicTrackProtection(moovBuf, tr)
			if perr != nil {
				return nil, nil, false, nil, wrapDecryptErr(perr)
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
		sc, err := newStreamSampleCipher(trackName, trackName == "video", tk.Key, tk.IV)
		if err != nil {
			return nil, nil, false, nil, wrapDecryptErr(err)
		}
		for _, tr := range matching {
			spans, err := extractTrackSamplesBounded(moovBuf, tr.stbl, containerSize)
			if err != nil {
				return nil, nil, false, nil, wrapDecryptErr(fmt.Errorf("classic: %s track samples: %w", trackName, err))
			}
			for _, sp := range spans {
				if sp.Size > maxStreamSampleBytes {
					return nil, nil, false, nil, wrapDecryptErr(fmt.Errorf("classic: %s sample size %d exceeds stream limit %d", trackName, sp.Size, maxStreamSampleBytes))
				}
				samples = append(samples, streamSample{offset: sp.Offset, size: sp.Size, cipher: sc})
			}
			decryptedTrackStarts[tr.trakStart] = true
		}
		expectedTrackNames = append(expectedTrackNames, trackName)
		if trackName == "audio" {
			hasAudio = true
		}
	}
	if len(expectedTrackNames) == 0 {
		return nil, nil, false, nil, wrapDecryptErr(errors.New("classic: no matching encrypted tracks decrypted in classic container"))
	}
	sort.SliceStable(samples, func(i, j int) bool {
		if samples[i].offset != samples[j].offset {
			return samples[i].offset < samples[j].offset
		}
		return samples[i].size < samples[j].size
	})
	for i := 1; i < len(samples); i++ {
		prev := samples[i-1]
		if prev.offset+prev.size > samples[i].offset {
			return nil, nil, false, nil, wrapDecryptErr(fmt.Errorf("classic: overlapping encrypted samples at offset %d and %d", prev.offset, samples[i].offset))
		}
	}
	return samples, decryptedTrackStarts, hasAudio, expectedTrackNames, nil
}

func readTopBoxHeader(r io.Reader) (hdrBytes []byte, boxType string, boxSize uint64, err error) {
	var h8 [8]byte
	if _, err := io.ReadFull(r, h8[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, "", 0, wrapDecryptErr(err)
		}
		return nil, "", 0, err
	}
	sz := uint64(binary.BigEndian.Uint32(h8[0:4]))
	typ := string(h8[4:8])
	if sz == 1 {
		var h16 [16]byte
		copy(h16[0:8], h8[:])
		if _, err := io.ReadFull(r, h16[8:16]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, "", 0, wrapDecryptErr(io.ErrUnexpectedEOF)
			}
			return nil, "", 0, err
		}
		sz = binary.BigEndian.Uint64(h16[8:16])
		if sz < 16 {
			return nil, "", 0, wrapDecryptErr(fmt.Errorf("classic: invalid 64-bit box size %d for %q", sz, typ))
		}
		return h16[:], typ, sz, nil
	}
	if sz != 0 && sz < 8 {
		return nil, "", 0, wrapDecryptErr(fmt.Errorf("classic: invalid box size %d for %q", sz, typ))
	}
	return h8[:], typ, sz, nil
}

func copyExactCtx(ctx context.Context, w io.Writer, r io.Reader, n int64, buf []byte, written *int64, onProgress func(int64)) error {
	for n > 0 {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		step := int64(len(buf))
		if step > n {
			step = n
		}
		nr, err := r.Read(buf[:step])
		if nr > 0 {
			if _, werr := w.Write(buf[:nr]); werr != nil {
				return werr
			}
			n -= int64(nr)
			*written += int64(nr)
			if onProgress != nil {
				onProgress(*written)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && n == 0 {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return wrapDecryptErr(io.ErrUnexpectedEOF)
			}
			return err
		}
	}
	return nil
}

// DecryptMP4Stream decrypts a non-fragmented Classic MP4/M4V/M4P stream from r
// into w with O(moov) memory when moov precedes mdat (faststart layout used by
// Apple CDN .m4p assets). When mdat precedes moov, seekable readers stream in
// O(moov) memory via a single header scan, and non-seekable readers fall back
// to bounded buffering up to opts.MaxTailBytes.
func DecryptMP4Stream(ctx context.Context, r io.Reader, w io.Writer, keysByTrack map[string]TrackKey, opts DecryptStreamOptions) (*DecryptStats, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	maxMoov := opts.MaxMoovBytes
	if maxMoov <= 0 {
		maxMoov = defaultMaxMoovBytes
	}
	maxTail := opts.MaxTailBytes
	if maxTail <= 0 {
		maxTail = defaultMaxTailBytes
	}

	br := bufio.NewReaderSize(r, streamCopyBufferBytes)
	var prefix bytes.Buffer
	var sawMdat bool
	var sawMoov bool

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		hdr, typ, sz, err := readTopBoxHeader(br)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if typ == "mdat" {
			sawMdat = true
			if rs, ok := r.(io.ReadSeeker); ok {
				return decryptTailMoovSeekable(ctx, rs, w, keysByTrack, opts, maxMoov)
			}
			return decryptTailMoovBuffered(ctx, br, prefix.Bytes(), hdr, sz, w, keysByTrack, opts, maxTail)
		}
		if sz == 0 {
			// Box extends to EOF; only valid if moov or trailing clear box.
			rest, rerr := io.ReadAll(io.LimitReader(br, maxMoov-int64(prefix.Len())+1))
			if rerr != nil {
				return nil, rerr
			}
			if int64(prefix.Len())+int64(len(hdr))+int64(len(rest)) > maxMoov {
				return nil, wrapDecryptErr(fmt.Errorf("classic: pre-mdat box %q exceeds %d-byte limit", typ, maxMoov))
			}
			prefix.Write(hdr)
			prefix.Write(rest)
			if typ == "moov" {
				sawMoov = true
			}
			break
		}
		if int64(prefix.Len())+int64(sz) > maxMoov {
			return nil, wrapDecryptErr(fmt.Errorf("classic: pre-mdat box %q (%d bytes) exceeds %d-byte limit", typ, sz, maxMoov))
		}
		prefix.Write(hdr)
		payloadLen := int64(sz) - int64(len(hdr))
		if _, err := io.CopyN(&prefix, br, payloadLen); err != nil {
			return nil, wrapInputTruncErr(err)
		}
		if typ == "moov" {
			sawMoov = true
			break
		}
	}

	if !sawMoov || sawMdat {
		return nil, wrapDecryptErr(errors.New("classic: no moov box in classic media container"))
	}

	prefixBytes := prefix.Bytes()
	moovEnd := int64(len(prefixBytes))
	samples, decryptedTrackStarts, hasAudio, expectedTrackNames, err := buildStreamDecryptionPlan(prefixBytes, keysByTrack, 0)
	if err != nil {
		return nil, err
	}
	for _, s := range samples {
		if s.offset < moovEnd {
			return nil, wrapDecryptErr(fmt.Errorf("classic: encrypted sample at offset %d precedes moov end %d", s.offset, moovEnd))
		}
	}

	patched := map[string]int{"mp4a": 0, "avc1": 0, "free": 0}
	if !opts.KeepEncryptedBoxes {
		patched = patchClassicCodecBoxes(prefixBytes, nil, decryptedTrackStarts)
		if hasAudio {
			if n := patchClassicFtyp(prefixBytes); n > 0 {
				patched["ftyp"] = n
			}
		}
	}
	if _, err := w.Write(prefixBytes); err != nil {
		return nil, err
	}
	written := moovEnd
	if opts.OnFlush != nil {
		opts.OnFlush()
	}
	if opts.OnProgress != nil {
		opts.OnProgress(written)
	}

	tracksDecrypted := make(map[string]int, len(expectedTrackNames))
	for _, name := range expectedTrackNames {
		tracksDecrypted[name] = 0
	}
	copyBuf := make([]byte, streamCopyBufferBytes)
	var sampleBuf []byte
	var ctBuf []byte
	pos := moovEnd

	for _, s := range samples {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if gap := s.offset - pos; gap > 0 {
			if err := copyExactCtx(ctx, w, br, gap, copyBuf, &written, opts.OnProgress); err != nil {
				return nil, err
			}
			pos = s.offset
		}
		if s.size == 0 {
			continue
		}
		if cap(sampleBuf) < int(s.size) {
			sampleBuf = make([]byte, s.size)
		} else {
			sampleBuf = sampleBuf[:s.size]
		}
		if _, err := io.ReadFull(br, sampleBuf); err != nil {
			return nil, wrapInputTruncErr(err)
		}
		if s.cipher.decryptSample(sampleBuf, &ctBuf) {
			tracksDecrypted[s.cipher.name]++
		}
		if _, err := w.Write(sampleBuf); err != nil {
			return nil, err
		}
		pos += s.size
		written += s.size
		if opts.OnProgress != nil {
			opts.OnProgress(written)
		}
	}

	// Copy any trailing clear bytes after the last encrypted sample to EOF.
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		nr, rerr := br.Read(copyBuf)
		if nr > 0 {
			if _, werr := w.Write(copyBuf[:nr]); werr != nil {
				return nil, werr
			}
			written += int64(nr)
			if opts.OnProgress != nil {
				opts.OnProgress(written)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}

	return &DecryptStats{
		TracksDecrypted: tracksDecrypted,
		BoxesPatched:    patched,
		TrackCodecs:     InspectTrackCodecs(prefixBytes),
		TotalBytes:      int(written),
		HeadFaststart:   true,
	}, nil
}

func decryptTailMoovBuffered(ctx context.Context, br *bufio.Reader, prefix, mdatHdr []byte, _ uint64, w io.Writer, keysByTrack map[string]TrackKey, opts DecryptStreamOptions, maxTail int64) (*DecryptStats, error) {
	var all bytes.Buffer
	all.Write(prefix)
	all.Write(mdatHdr)
	rem := maxTail - int64(all.Len())
	if rem < 0 {
		return nil, wrapDecryptErr(fmt.Errorf("classic: tail-moov container exceeds %d-byte limit", maxTail))
	}
	n, err := io.Copy(&all, io.LimitReader(br, rem+1))
	if err != nil {
		return nil, err
	}
	if n > rem {
		return nil, wrapDecryptErr(fmt.Errorf("classic: tail-moov container exceeds %d-byte limit", maxTail))
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	plain, stats, err := decryptMP4InPlace(all.Bytes(), keysByTrack, !opts.KeepEncryptedBoxes)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plain); err != nil {
		return nil, err
	}
	if opts.OnFlush != nil {
		opts.OnFlush()
	}
	if opts.OnProgress != nil {
		opts.OnProgress(int64(len(plain)))
	}
	return stats, nil
}

func decryptTailMoovSeekable(ctx context.Context, rs io.ReadSeeker, w io.Writer, keysByTrack map[string]TrackKey, opts DecryptStreamOptions, maxMoov int64) (*DecryptStats, error) {
	fileSize, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var (
		ftypStart, ftypEnd int64 = -1, -1
		moovStart, moovEnd int64 = -1, -1
		off                int64
	)
	for off+8 <= fileSize {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if _, err := rs.Seek(off, io.SeekStart); err != nil {
			return nil, err
		}
		hdr, typ, sz, err := readTopBoxHeader(rs)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if sz == 0 {
			sz = uint64(fileSize - off)
		}
		if sz < uint64(len(hdr)) || sz > uint64(fileSize-off) {
			return nil, wrapDecryptErr(fmt.Errorf("classic: invalid box %q size %d at offset %d", typ, sz, off))
		}
		end := off + int64(sz)
		switch typ {
		case "ftyp":
			if ftypStart < 0 {
				ftypStart, ftypEnd = off, end
			}
		case "moov":
			if moovStart < 0 {
				moovStart, moovEnd = off, end
			}
		}
		off = end
	}
	if moovStart < 0 {
		return nil, wrapDecryptErr(errors.New("classic: no moov box in classic media container"))
	}
	moovSize := moovEnd - moovStart
	if moovSize > maxMoov {
		return nil, wrapDecryptErr(fmt.Errorf("classic: moov box (%d bytes) exceeds %d-byte limit", moovSize, maxMoov))
	}
	moovBuf := make([]byte, moovSize)
	if _, err := rs.Seek(moovStart, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(rs, moovBuf); err != nil {
		return nil, wrapInputTruncErr(err)
	}

	samples, decryptedTrackStarts, hasAudio, expectedTrackNames, err := buildStreamDecryptionPlan(moovBuf, keysByTrack, uint64(fileSize))
	if err != nil {
		return nil, err
	}
	for _, s := range samples {
		if s.offset+s.size > fileSize {
			return nil, wrapDecryptErr(fmt.Errorf("classic: sample offset out of container bounds (offset=%d size=%d)", s.offset, s.size))
		}
		if s.offset < moovEnd && s.offset+s.size > moovStart {
			return nil, wrapDecryptErr(fmt.Errorf("classic: encrypted sample at offset %d overlaps moov", s.offset))
		}
		if ftypStart >= 0 && s.offset < ftypEnd && s.offset+s.size > ftypStart {
			return nil, wrapDecryptErr(fmt.Errorf("classic: encrypted sample at offset %d overlaps ftyp", s.offset))
		}
	}

	var ftypBuf []byte
	if ftypStart >= 0 && ftypEnd-ftypStart <= maxMoov {
		ftypBuf = make([]byte, ftypEnd-ftypStart)
		if _, err := rs.Seek(ftypStart, io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(rs, ftypBuf); err != nil {
			return nil, wrapInputTruncErr(err)
		}
	}

	patched := map[string]int{"mp4a": 0, "avc1": 0, "free": 0}
	if !opts.KeepEncryptedBoxes {
		patched = patchClassicCodecBoxes(moovBuf, nil, decryptedTrackStarts)
		if hasAudio && len(ftypBuf) > 0 {
			if n := patchClassicFtyp(ftypBuf); n > 0 {
				patched["ftyp"] = n
			}
		}
	}

	type patchRegion struct {
		start  int64
		end    int64
		data   []byte
		sample *streamSample
	}
	regions := make([]patchRegion, 0, len(samples)+2)
	if len(ftypBuf) > 0 {
		regions = append(regions, patchRegion{start: ftypStart, end: ftypEnd, data: ftypBuf})
	}
	regions = append(regions, patchRegion{start: moovStart, end: moovEnd, data: moovBuf})
	for i := range samples {
		if samples[i].size > 0 {
			regions = append(regions, patchRegion{start: samples[i].offset, end: samples[i].offset + samples[i].size, sample: &samples[i]})
		}
	}
	sort.Slice(regions, func(i, j int) bool { return regions[i].start < regions[j].start })

	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(rs, streamCopyBufferBytes)
	copyBuf := make([]byte, streamCopyBufferBytes)
	var sampleBuf []byte
	var ctBuf []byte
	tracksDecrypted := make(map[string]int, len(expectedTrackNames))
	for _, name := range expectedTrackNames {
		tracksDecrypted[name] = 0
	}

	var pos, written int64
	for _, reg := range regions {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if gap := reg.start - pos; gap > 0 {
			if err := copyExactCtx(ctx, w, br, gap, copyBuf, &written, opts.OnProgress); err != nil {
				return nil, err
			}
			pos = reg.start
		}
		size := reg.end - reg.start
		if reg.data != nil {
			if _, err := io.CopyN(io.Discard, br, size); err != nil {
				return nil, wrapInputTruncErr(err)
			}
			if _, err := w.Write(reg.data); err != nil {
				return nil, err
			}
		} else {
			if cap(sampleBuf) < int(size) {
				sampleBuf = make([]byte, size)
			} else {
				sampleBuf = sampleBuf[:size]
			}
			if _, err := io.ReadFull(br, sampleBuf); err != nil {
				return nil, wrapInputTruncErr(err)
			}
			s := reg.sample
			if s.cipher.decryptSample(sampleBuf, &ctBuf) {
				tracksDecrypted[s.cipher.name]++
			}
			if _, err := w.Write(sampleBuf); err != nil {
				return nil, err
			}
		}
		pos = reg.end
		written += size
		if opts.OnProgress != nil {
			opts.OnProgress(written)
		}
	}
	if tail := fileSize - pos; tail > 0 {
		if err := copyExactCtx(ctx, w, br, tail, copyBuf, &written, opts.OnProgress); err != nil {
			return nil, err
		}
	}
	if opts.OnFlush != nil {
		opts.OnFlush()
	}
	return &DecryptStats{
		TracksDecrypted: tracksDecrypted,
		BoxesPatched:    patched,
		TrackCodecs:     InspectTrackCodecs(moovBuf),
		TotalBytes:      int(written),
		HeadFaststart:   false,
	}, nil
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
