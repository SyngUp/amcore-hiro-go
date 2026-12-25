package mp4

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// ac3FrameSizeWords is ETSI TS 102 366 Table 4.13: AC-3 syncframe length in
// 16-bit words indexed by [frmsizecod][fscod] (0=48 kHz, 1=44.1 kHz, 2=32 kHz).
var ac3FrameSizeWords = [38][3]int{
	{64, 69, 96},       // 32 kbps
	{64, 70, 96},       // 32 kbps
	{80, 87, 120},      // 40 kbps
	{80, 88, 120},      // 40 kbps
	{96, 104, 144},     // 48 kbps
	{96, 105, 144},     // 48 kbps
	{112, 121, 168},    // 56 kbps
	{112, 122, 168},    // 56 kbps
	{128, 139, 192},    // 64 kbps
	{128, 140, 192},    // 64 kbps
	{160, 174, 240},    // 80 kbps
	{160, 175, 240},    // 80 kbps
	{192, 208, 288},    // 96 kbps
	{192, 209, 288},    // 96 kbps
	{224, 243, 336},    // 112 kbps
	{224, 244, 336},    // 112 kbps
	{256, 278, 384},    // 128 kbps
	{256, 279, 384},    // 128 kbps
	{320, 348, 480},    // 160 kbps
	{320, 349, 480},    // 160 kbps
	{384, 417, 576},    // 192 kbps
	{384, 418, 576},    // 192 kbps
	{448, 487, 672},    // 224 kbps
	{448, 488, 672},    // 224 kbps
	{512, 557, 768},    // 256 kbps
	{512, 558, 768},    // 256 kbps
	{640, 696, 960},    // 320 kbps
	{640, 697, 960},    // 320 kbps
	{768, 835, 1152},   // 384 kbps
	{768, 836, 1152},   // 384 kbps
	{896, 975, 1344},   // 448 kbps
	{896, 976, 1344},   // 448 kbps
	{1024, 1114, 1536}, // 512 kbps
	{1024, 1115, 1536}, // 512 kbps
	{1152, 1253, 1728}, // 576 kbps
	{1152, 1254, 1728}, // 576 kbps
	{1280, 1393, 1920}, // 640 kbps
	{1280, 1394, 1920}, // 640 kbps
}

// VerifyDolbyPacket validates every AC-3 or E-AC-3 syncframe tiling packet
// according to ETSI TS 102 366: 0x0B77 syncword, bitstream ID, exact frame
// length, and CRC-16 (crc1+crc2 for AC-3; crc2 for every E-AC-3 substream).
func VerifyDolbyPacket(packet []byte) error {
	return verifyDolbyPacket("ec-3", packet)
}

// verifyDolbyPacket validates every AC-3 or E-AC-3 syncframe tiling pkt. When
// codec is "ac-3", E-AC-3 bitstream IDs (11..16) are rejected.
func verifyDolbyPacket(codec string, pkt []byte) error {
	if len(pkt) < 8 {
		return fmt.Errorf("packet too short (%d bytes)", len(pkt))
	}
	allowEAC3 := codec != "ac-3" && codec != "ac3"
	off := 0
	for off < len(pkt) {
		rem := pkt[off:]
		if len(rem) < 8 {
			return fmt.Errorf("truncated syncframe at offset %d (%d bytes left)", off, len(rem))
		}
		if rem[0] != 0x0b || rem[1] != 0x77 {
			return fmt.Errorf("missing 0x0B77 syncword at offset %d (got 0x%02x%02x)", off, rem[0], rem[1])
		}
		bsid := rem[5] >> 3
		switch {
		case bsid <= 10:
			fscod := rem[4] >> 6
			frmsizecod := rem[4] & 0x3f
			if fscod >= 3 {
				return fmt.Errorf("invalid AC-3 fscod %d at offset %d", fscod, off)
			}
			if frmsizecod >= 38 {
				return fmt.Errorf("invalid AC-3 frmsizecod %d at offset %d", frmsizecod, off)
			}
			words := ac3FrameSizeWords[frmsizecod][fscod]
			frameBytes := words * 2
			if frameBytes > len(rem) {
				return fmt.Errorf("AC-3 syncframe at offset %d declares %d bytes, only %d remain", off, frameBytes, len(rem))
			}
			frame := rem[:frameBytes]
			// ETSI TS 102 366 §4.1.1: crc1 covers the first floor(5/8 * words)
			// 16-bit words after the syncword. Because CRC-16 is linear with
			// zero initial remainder, a zero crc1 residue means the remainder
			// entering frame[crc1End:] is already 0, so crc2 only needs to
			// continue over the remaining tail frame[crc1End:frameBytes].
			crc1End := ((5 * words) >> 3) * 2
			if ac3CRC16(frame[2:crc1End]) != 0 {
				return fmt.Errorf("AC-3 crc1 mismatch at offset %d", off)
			}
			if ac3CRC16(frame[crc1End:frameBytes]) != 0 {
				return fmt.Errorf("AC-3 crc2 mismatch at offset %d", off)
			}
			off += frameBytes
		case allowEAC3 && bsid >= 11 && bsid <= 16:
			frmsiz := (int(rem[2]&0x07) << 8) | int(rem[3])
			frameBytes := (frmsiz + 1) * 2
			if frameBytes < 8 {
				return fmt.Errorf("E-AC-3 syncframe too short (%d bytes) at offset %d", frameBytes, off)
			}
			if frameBytes > len(rem) {
				return fmt.Errorf("E-AC-3 syncframe at offset %d declares %d bytes, only %d remain", off, frameBytes, len(rem))
			}
			if ac3CRC16(rem[2:frameBytes]) != 0 {
				return fmt.Errorf("E-AC-3 crc2 mismatch at offset %d", off)
			}
			off += frameBytes
		default:
			return fmt.Errorf("invalid Dolby bsid %d for %s at offset %d", bsid, codec, off)
		}
	}
	return nil
}

// PlausibleDolby reports whether sample is a valid AC-3 or E-AC-3 packet
// (0x0B77 syncword + exact syncframe tiling + CRC-16).
func PlausibleDolby(sample []byte) bool {
	return VerifyDolbyPacket(sample) == nil
}

// AACAudioConfig summarizes the ISO/IEC 14496-3 AudioSpecificConfig metadata
// extracted from an mp4a AudioSampleEntry's esds box.
type AACAudioConfig struct {
	IsAAC         bool
	ObjectType    uint8
	ChannelConfig uint8
}

// aacBitReader reads big-endian bits from an AAC raw_data_block payload.
type aacBitReader struct {
	buf []byte
	pos int
}

func (r *aacBitReader) left() int {
	return len(r.buf)*8 - r.pos
}

func (r *aacBitReader) read(n int) (uint32, bool) {
	if n < 0 || n > 32 || r.pos+n > len(r.buf)*8 {
		return 0, false
	}
	var v uint32
	for range n {
		v = (v << 1) | uint32((r.buf[r.pos>>3]>>uint(7-(r.pos&7)))&1)
		r.pos++
	}
	return v, true
}

func (r *aacBitReader) skip(n int) bool {
	if n < 0 || r.pos+n > len(r.buf)*8 {
		return false
	}
	r.pos += n
	return true
}

func (r *aacBitReader) byteAlign() {
	if rem := r.pos & 7; rem != 0 {
		r.pos += 8 - rem
	}
}

// validateAACICSInfo verifies the ISO/IEC 14496-3 Table 4.6 ics_info() header:
// ics_reserved_bit must be 0, and long-window max_sfb must not exceed 51 (the
// largest num_swb_long_window across all MPEG-4 AAC sampling frequencies).
func validateAACICSInfo(br *aacBitReader) error {
	reserved, ok := br.read(1)
	if !ok {
		return errors.New("truncated ics_info")
	}
	if reserved != 0 {
		return errors.New("non-zero ics_reserved_bit")
	}
	windowSeq, ok := br.read(2)
	if !ok {
		return errors.New("truncated window_sequence")
	}
	if !br.skip(1) { // window_shape
		return errors.New("truncated window_shape")
	}
	if windowSeq == 2 { // EIGHT_SHORT_SEQUENCE
		if !br.skip(4 + 7) { // max_sfb(4) + scale_factor_grouping(7)
			return errors.New("truncated short ics_info")
		}
		return nil
	}
	maxSFB, ok := br.read(6)
	if !ok {
		return errors.New("truncated long max_sfb")
	}
	if maxSFB > 51 {
		return fmt.Errorf("invalid AAC max_sfb %d", maxSFB)
	}
	if !br.skip(1) { // predictor_data_present
		return errors.New("truncated predictor_data_present")
	}
	return nil
}

// VerifyAACPacket validates the syntactic header of an ISO/IEC 14496-3 AAC
// raw_data_block() without requiring an external decoder. It skips any leading
// DSE/FIL metadata elements (checking their exact byte bounds), rejects stray
// ID_END terminators (such as 0xFF garble), enforces mono/stereo element and
// instance-tag constraints when cfg.ChannelConfig is 1 or 2, and checks the
// first audio element's ics_info() reserved bit, max_sfb range, and CPE ms_mask.
func VerifyAACPacket(packet []byte, cfg AACAudioConfig) error {
	return verifyAACPacket(packet, cfg.ChannelConfig)
}

func verifyAACPacket(pkt []byte, channelConfig byte) error {
	if len(pkt) == 0 {
		return errors.New("empty AAC packet")
	}
	br := aacBitReader{buf: pkt}
	stereoOrMono := channelConfig == 1 || channelConfig == 2
	const maxLeadingElements = 16
	for range maxLeadingElements {
		elem, ok := br.read(3)
		if !ok {
			return errors.New("truncated AAC syntactic element")
		}
		switch elem {
		case 0: // ID_SCE
			tag, ok := br.read(4)
			if !ok {
				return errors.New("truncated SCE element")
			}
			if stereoOrMono && tag != 0 {
				return fmt.Errorf("unexpected SCE instance tag %d for %d-channel AAC", tag, channelConfig)
			}
			if !br.skip(8) { // global_gain
				return errors.New("truncated SCE global_gain")
			}
			return validateAACICSInfo(&br)

		case 1: // ID_CPE
			tag, ok := br.read(4)
			if !ok {
				return errors.New("truncated CPE element")
			}
			if stereoOrMono && tag != 0 {
				return fmt.Errorf("unexpected CPE instance tag %d for %d-channel AAC", tag, channelConfig)
			}
			commonWindow, ok := br.read(1)
			if !ok {
				return errors.New("truncated CPE common_window")
			}
			if commonWindow == 1 {
				if err := validateAACICSInfo(&br); err != nil {
					return err
				}
				msMask, ok := br.read(2)
				if !ok {
					return errors.New("truncated CPE ms_mask_present")
				}
				if msMask == 3 {
					return errors.New("reserved CPE ms_mask_present value 3")
				}
				return nil
			}
			if !br.skip(8) { // first ICS global_gain
				return errors.New("truncated CPE global_gain")
			}
			return validateAACICSInfo(&br)

		case 2, 3: // ID_CCE, ID_LFE
			if stereoOrMono {
				return fmt.Errorf("unexpected multichannel AAC element %d for %d-channel AAC", elem, channelConfig)
			}
			return nil

		case 4: // ID_DSE
			if !br.skip(4) { // element_instance_tag
				return errors.New("truncated DSE header")
			}
			byteAlign, ok := br.read(1)
			if !ok {
				return errors.New("truncated DSE byte_align flag")
			}
			cnt, ok := br.read(8)
			if !ok {
				return errors.New("truncated DSE count")
			}
			if cnt == 255 {
				esc, ok := br.read(8)
				if !ok {
					return errors.New("truncated DSE esc_count")
				}
				cnt += esc
			}
			if byteAlign == 1 {
				br.byteAlign()
			}
			if !br.skip(int(cnt) * 8) {
				return fmt.Errorf("truncated DSE payload (%d bytes)", cnt)
			}

		case 5: // ID_PCE
			if stereoOrMono {
				return fmt.Errorf("unexpected PCE element for %d-channel AAC", channelConfig)
			}
			if br.left() < 24 {
				return errors.New("truncated PCE element")
			}
			return nil

		case 6: // ID_FIL
			cnt, ok := br.read(4)
			if !ok {
				return errors.New("truncated FIL count")
			}
			if cnt == 15 {
				esc, ok := br.read(8)
				if !ok {
					return errors.New("truncated FIL esc_count")
				}
				cnt = 14 + esc
			}
			if !br.skip(int(cnt) * 8) {
				return fmt.Errorf("truncated FIL payload (%d bytes)", cnt)
			}

		case 7: // ID_END
			rem := br.left()
			if rem >= 8 {
				return fmt.Errorf("premature ID_END with %d trailing bits", rem)
			}
			if rem > 0 {
				pad, _ := br.read(rem)
				if pad != 0 {
					return fmt.Errorf("non-zero padding bits after ID_END (0x%x)", pad)
				}
			}
			return nil
		}
	}
	return errors.New("too many leading non-audio AAC elements")
}

// AACConfigFromAudioEntry inspects an mp4a AudioSampleEntry box's esds atom and
// returns its parsed [AACAudioConfig] and true when the track carries MPEG-4
// AAC audio (raw_data_block syntax).
func AACConfigFromAudioEntry(entry mp4ff.Box) (AACAudioConfig, bool) {
	ase, ok := entry.(*mp4ff.AudioSampleEntryBox)
	if !ok || ase == nil {
		return AACAudioConfig{}, false
	}
	esds := ase.Esds
	if esds == nil {
		for _, child := range ase.Children {
			if box, ok := child.(*mp4ff.EsdsBox); ok {
				esds = box
				break
			}
			if wave, ok := child.(*mp4ff.WaveBox); ok {
				for _, nested := range wave.Children {
					if box, ok := nested.(*mp4ff.EsdsBox); ok {
						esds = box
						break
					}
				}
			}
		}
	}
	if esds == nil || esds.DecConfigDescriptor == nil {
		return AACAudioConfig{}, false
	}
	// ISO/IEC 14496-1 ObjectTypeIndication 0x40 = MPEG-4 Audio (ISO/IEC 14496-3).
	if esds.DecConfigDescriptor.ObjectType != 0x40 {
		return AACAudioConfig{}, false
	}
	dsi := esds.DecConfigDescriptor.DecSpecificInfo
	if dsi == nil || len(dsi.DecConfig) < 2 {
		return AACAudioConfig{IsAAC: true}, true
	}
	br := aacBitReader{buf: dsi.DecConfig}
	aot, ok := br.read(5)
	if !ok {
		return AACAudioConfig{IsAAC: true}, true
	}
	if aot == 31 {
		ext, ok := br.read(6)
		if !ok {
			return AACAudioConfig{IsAAC: true}, true
		}
		aot = 32 + ext
	}
	switch aot {
	case 1, 2, 3, 4, 5, 29: // AAC Main/LC/SSR/LTP/SBR/PS (raw_data_block syntax)
	default:
		return AACAudioConfig{}, false
	}
	cfg := AACAudioConfig{
		IsAAC:      true,
		ObjectType: uint8(aot),
	}
	sfIdx, ok := br.read(4)
	if !ok {
		return cfg, true
	}
	if sfIdx == 15 && !br.skip(24) {
		return cfg, true
	}
	chCfg, ok := br.read(4)
	if !ok {
		return cfg, true
	}
	cfg.ChannelConfig = byte(chCfg)
	return cfg, true
}

func readAACTrackConfigsFromMoov(moovBytes []byte) []AACAudioConfig {
	box, err := mp4ff.DecodeBox(0, bytes.NewReader(moovBytes))
	if err != nil {
		return nil
	}
	moov, ok := box.(*mp4ff.MoovBox)
	if !ok {
		return nil
	}
	var configs []AACAudioConfig
	for _, trak := range moov.Traks {
		if trak == nil || trak.Mdia == nil || trak.Mdia.Hdlr == nil || trak.Mdia.Hdlr.HandlerType != "soun" {
			continue
		}
		var cfg AACAudioConfig
		if trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil && len(trak.Mdia.Minf.Stbl.Stsd.Children) > 0 {
			child := trak.Mdia.Minf.Stbl.Stsd.Children[0]
			if child.Type() == "mp4a" {
				cfg, _ = AACConfigFromAudioEntry(child)
			}
		}
		configs = append(configs, cfg)
	}
	return configs
}

const audioScanReadWindow = 1 << 20

type audioSampleWindow struct {
	r     io.ReaderAt
	size  int64
	buf   []byte
	start int64
	end   int64
}

func (w *audioSampleWindow) readSample(loc SampleLocation) ([]byte, error) {
	if loc.Size < 0 || loc.Offset < 0 || loc.Offset > w.size || int64(loc.Size) > w.size-loc.Offset {
		return nil, fmt.Errorf("sample range (offset=%d, size=%d) outside file size %d", loc.Offset, loc.Size, w.size)
	}
	if loc.Size == 0 {
		return nil, nil
	}
	end := loc.Offset + int64(loc.Size)
	if loc.Size > audioScanReadWindow {
		pkt := make([]byte, loc.Size)
		if _, err := w.r.ReadAt(pkt, loc.Offset); err != nil {
			return nil, err
		}
		return pkt, nil
	}
	if w.buf == nil {
		w.buf = make([]byte, audioScanReadWindow)
	}
	if loc.Offset < w.start || end > w.end {
		readLen := int64(len(w.buf))
		if readLen > w.size-loc.Offset {
			readLen = w.size - loc.Offset
		}
		n, err := w.r.ReadAt(w.buf[:readLen], loc.Offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		w.start = loc.Offset
		w.end = loc.Offset + int64(n)
		if end > w.end {
			return nil, io.ErrUnexpectedEOF
		}
	}
	rel := loc.Offset - w.start
	return w.buf[rel : rel+int64(loc.Size)], nil
}

func normalizeNonALACCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "":
		return ""
	case "ec-3", "ec3":
		return "ec-3"
	case "ac-3", "ac3":
		return "ac-3"
	case "mp4a", "aac", "aac-lc", "aac-he", "he-aac":
		return "mp4a"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

// ScanNonALACPackets verifies every ec-3, ac-3, and mp4a (AAC) sample listed in
// r's sample tables using a sliding 1 MiB ReadAt window without external
// decoders. When codec is empty, all non-ALAC audio tracks are scanned;
// otherwise only tracks matching codec ("ec-3"/"ec3", "ac-3"/"ac3", or
// "mp4a"/"aac") are scanned. For mp4a tracks, if cfg is zero-valued, each
// track's AACAudioConfig is automatically extracted from moov.
func ScanNonALACPackets(ctx context.Context, r io.ReaderAt, fileSize int64, codec string, cfg AACAudioConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	layout, err := InspectMP4Layout(r, fileSize)
	if err != nil {
		return err
	}

	filter := normalizeNonALACCodec(codec)
	hasCustomAAC := cfg.IsAAC || cfg.ChannelConfig > 0 || cfg.ObjectType > 0

	hasTarget := false
	needMoovAAC := false
	for _, tr := range layout.Tracks {
		if filter != "" && tr.Format != filter {
			continue
		}
		switch tr.Format {
		case "ec-3", "ac-3":
			hasTarget = true
		case "mp4a":
			hasTarget = true
			if !hasCustomAAC {
				needMoovAAC = true
			}
		}
	}
	if !hasTarget {
		return nil
	}

	var aacConfigs []AACAudioConfig
	if needMoovAAC {
		moovBytes := make([]byte, layout.Moov.End-layout.Moov.Start)
		if _, err := r.ReadAt(moovBytes, layout.Moov.Start); err != nil {
			return fmt.Errorf("mp4: read moov box: %w", err)
		}
		aacConfigs = readAACTrackConfigsFromMoov(moovBytes)
	}

	win := &audioSampleWindow{r: r, size: fileSize}
	for ti, tr := range layout.Tracks {
		if filter != "" && tr.Format != filter {
			continue
		}
		switch tr.Format {
		case "ec-3", "ac-3":
			for i, loc := range tr.Samples {
				if i&63 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				pkt, err := win.readSample(loc)
				if err != nil {
					return fmt.Errorf("mp4: read %s packet %d of %d: %w", tr.Format, i+1, len(tr.Samples), err)
				}
				if err := verifyDolbyPacket(tr.Format, pkt); err != nil {
					return fmt.Errorf("mp4: %s packet %d of %d: %w", tr.Format, i+1, len(tr.Samples), err)
				}
			}
		case "mp4a":
			trackCfg := cfg
			if !hasCustomAAC {
				if ti < len(aacConfigs) {
					trackCfg = aacConfigs[ti]
				} else {
					trackCfg.IsAAC = true
				}
				if !trackCfg.IsAAC {
					continue
				}
			}
			for i, loc := range tr.Samples {
				if i&63 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				pkt, err := win.readSample(loc)
				if err != nil {
					return fmt.Errorf("mp4: read mp4a packet %d of %d: %w", i+1, len(tr.Samples), err)
				}
				if err := VerifyAACPacket(pkt, trackCfg); err != nil {
					return fmt.Errorf("mp4: mp4a packet %d of %d: %w", i+1, len(tr.Samples), err)
				}
			}
		}
	}
	return nil
}
