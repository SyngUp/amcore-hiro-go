package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/SyngUp/amcore-hiro-go/eac3"
)

// AudioStreamInfo summarizes container-level audio stream parameters extracted
// via zero-load ReadAt box header walks (without reading udta/covr or mdat).
type AudioStreamInfo struct {
	Codec      string
	BitDepth   int
	SampleRate int
	Channels   int
}

// VideoStreamInfo summarizes container-level video stream parameters extracted
// via zero-load ReadAt box header walks (without reading udta/covr or mdat).
// When the sample entry is encrypted ("drmi" / "encv") and carries sinf/frma,
// Codec holds the original clear 4CC (e.g. "avc1" or "hvc1") and Encrypted is true.
type VideoStreamInfo struct {
	Codec     string
	Width     int
	Height    int
	Encrypted bool
}

const (
	maxCatalogIDAtomBytes     = 64
	maxReadableLyricsAtomSize = 4 << 20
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

	var entries []VideoStreamInfo
	moovStart := moov.start + moov.headerSize
	moovEnd := moov.start + moov.size
	for off := moovStart; off < moovEnd; {
		trakStart, trakEnd, trakHdr, ok, err := nextMP4BoxAt(r, off, moovEnd)
		if err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		if !ok {
			break
		}
		off = trakEnd
		var typ [4]byte
		if _, err := r.ReadAt(typ[:], trakStart+4); err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		if string(typ[:]) != "trak" {
			continue
		}
		trakEntries, err := readTrakVideoEntriesAt(r, trakStart+trakHdr, trakEnd)
		if err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		entries = append(entries, trakEntries...)
	}
	return entries, nil
}

func readTrakVideoEntriesAt(r io.ReaderAt, start, end int64) ([]VideoStreamInfo, error) {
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
	body := stsdStart + stsdHdr
	if body+8 > stsdEnd {
		return nil, errInvalidTopLevelMP4
	}
	var countBuf [4]byte
	if _, err := r.ReadAt(countBuf[:], body+4); err != nil {
		return nil, err
	}
	count := binary.BigEndian.Uint32(countBuf[:])
	var out []VideoStreamInfo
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
		}
		if (info.Codec == "drmi" || info.Codec == "encv") && eStart+eHdr+78 < eEnd {
			info.Encrypted = true
			if orig, ok := readSinfFrmaAt(r, eStart+eHdr+78, eEnd); ok {
				info.Codec = orig
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func readSinfFrmaAt(r io.ReaderAt, start, end int64) (string, bool) {
	sinfStart, sinfEnd, sinfHdr, ok, err := findMP4ChildBoxAt(r, start, end, "sinf")
	if err != nil || !ok {
		return "", false
	}
	frmaStart, frmaEnd, frmaHdr, ok, err := findMP4ChildBoxAt(r, sinfStart+sinfHdr, sinfEnd, "frma")
	if err != nil || !ok || frmaStart+frmaHdr+4 > frmaEnd {
		return "", false
	}
	var orig [4]byte
	if _, err := r.ReadAt(orig[:], frmaStart+frmaHdr); err != nil {
		return "", false
	}
	return string(orig[:]), true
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

	var entries []AudioStreamInfo
	moovStart := moov.start + moov.headerSize
	moovEnd := moov.start + moov.size
	for off := moovStart; off < moovEnd; {
		trakStart, trakEnd, trakHdr, ok, err := nextMP4BoxAt(r, off, moovEnd)
		if err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		if !ok {
			break
		}
		off = trakEnd
		var typ [4]byte
		if _, err := r.ReadAt(typ[:], trakStart+4); err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		if string(typ[:]) != "trak" {
			continue
		}
		trakEntries, err := readTrakAudioEntriesAt(r, trakStart+trakHdr, trakEnd)
		if err != nil {
			return nil, fmt.Errorf("mp4: read boxes: %w", err)
		}
		entries = append(entries, trakEntries...)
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
		info := AudioStreamInfo{Codec: string(typ[:])}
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
