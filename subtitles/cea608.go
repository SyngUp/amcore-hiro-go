package subtitles

import (
	"bytes"
	"encoding/binary"
	"sort"
	"strings"
	"time"
)

// CEA608Packet holds one NTSC Field-1 (CC1) CEA-608 byte pair tagged with its
// presentation timestamp (PTS) and decode/appearance sequence number.
type CEA608Packet struct {
	PTS time.Duration
	Seq int
	B1  byte
	B2  byte
}

// ExtractCC1FromSample scans length-prefixed MP4 NAL units inside a video
// sample (H.264 avc1/avc3 or HEVC hvc1/hev1/dvh1/dvhe) and returns any
// embedded ATSC A/53 GA94 Field-1 (CC1) CEA-608 byte pairs.
func ExtractCC1FromSample(sample []byte, nalLenSize int, isHEVC bool) [][2]byte {
	if nalLenSize <= 0 || nalLenSize > 4 {
		nalLenSize = 4
	}
	var out [][2]byte
	pos := 0
	for pos+nalLenSize <= len(sample) {
		var n int
		for i := range nalLenSize {
			n = (n << 8) | int(sample[pos+i])
		}
		pos += nalLenSize
		if n <= 0 || pos+n > len(sample) {
			break
		}
		nal := sample[pos : pos+n]
		pos += n
		if pairs := ExtractCC1FromNALUnit(nal, isHEVC); len(pairs) > 0 {
			out = append(out, pairs...)
		}
	}
	return out
}

// ExtractCC1FromNALUnit inspects a single H.264 or HEVC NAL unit (without
// length prefix or Annex-B start code) and returns embedded CEA-608 CC1 pairs.
func ExtractCC1FromNALUnit(nal []byte, isHEVC bool) [][2]byte {
	if len(nal) < 3 {
		return nil
	}
	var payload []byte
	if isHEVC {
		nalType := (nal[0] >> 1) & 0x3F
		// PREFIX_SEI_NUT (39) or SUFFIX_SEI_NUT (40)
		if nalType != 39 && nalType != 40 {
			return nil
		}
		payload = nal[2:]
	} else {
		nalType := nal[0] & 0x1F
		// H.264 SEI (6)
		if nalType != 6 {
			return nil
		}
		payload = nal[1:]
	}
	rbsp := removeEmulationPrevention(payload)
	return parseSEIMessagesForCC1(rbsp)
}

// ExtractCC1FromClcpSample extracts CEA-608 CC1 pairs from a QuickTime/Apple
// Classic clcp (c608) sample payload containing cdat / cdt2 atoms.
func ExtractCC1FromClcpSample(sample []byte) [][2]byte {
	var out [][2]byte
	pos := 0
	for pos+8 <= len(sample) {
		sz := int(binary.BigEndian.Uint32(sample[pos : pos+4]))
		typ := string(sample[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(sample) {
			break
		}
		body := sample[pos+8 : pos+sz]
		pos += sz
		if typ == "cdat" {
			for i := 0; i+1 < len(body); i += 2 {
				b1, b2 := body[i]&0x7F, body[i+1]&0x7F
				if b1 == 0 && b2 == 0 {
					continue
				}
				out = append(out, [2]byte{b1, b2})
			}
		}
	}
	return out
}

func removeEmulationPrevention(in []byte) []byte {
	if !bytes.Contains(in, []byte{0x00, 0x00, 0x03}) {
		return in
	}
	out := make([]byte, 0, len(in))
	zeros := 0
	for _, b := range in {
		if zeros >= 2 && b == 0x03 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func parseSEIMessagesForCC1(rbsp []byte) [][2]byte {
	var out [][2]byte
	pos := 0
	for pos < len(rbsp) {
		if rbsp[pos] == 0x80 && pos == len(rbsp)-1 {
			break
		}
		payloadType := 0
		for pos < len(rbsp) && rbsp[pos] == 0xFF {
			payloadType += 255
			pos++
		}
		if pos >= len(rbsp) {
			break
		}
		payloadType += int(rbsp[pos])
		pos++

		payloadSize := 0
		for pos < len(rbsp) && rbsp[pos] == 0xFF {
			payloadSize += 255
			pos++
		}
		if pos >= len(rbsp) {
			break
		}
		payloadSize += int(rbsp[pos])
		pos++
		if payloadSize < 0 || pos+payloadSize > len(rbsp) {
			break
		}
		msg := rbsp[pos : pos+payloadSize]
		pos += payloadSize

		// payloadType == 4: user_data_registered_itu_t_t35
		if payloadType == 4 {
			if pairs := parseT35CC1(msg); len(pairs) > 0 {
				out = append(out, pairs...)
			}
		}
	}
	return out
}

// parseT35CC1 parses ITU-T T.35 ATSC A/53 user_data carrying CEA-608 CC1 pairs.
func parseT35CC1(msg []byte) [][2]byte {
	// country_code (0xB5 = USA) + provider_code (0x0031 = ATSC) + "GA94" + user_data_type_code (0x03)
	if len(msg) < 10 {
		return nil
	}
	if msg[0] != 0xB5 || msg[1] != 0x00 || msg[2] != 0x31 {
		return nil
	}
	if msg[3] != 'G' || msg[4] != 'A' || msg[5] != '9' || msg[6] != '4' {
		return nil
	}
	if msg[7] != 0x03 {
		return nil
	}
	ccFlags := msg[8]
	processCCData := (ccFlags & 0x40) != 0
	if !processCCData {
		return nil
	}
	ccCount := int(ccFlags & 0x1F)
	// msg[9] is em_data (reserved/0xFF), followed by ccCount 3-byte triplets.
	pos := 10
	if pos+ccCount*3 > len(msg) {
		ccCount = (len(msg) - pos) / 3
	}
	var out [][2]byte
	for range ccCount {
		flags := msg[pos]
		b1 := msg[pos+1] & 0x7F
		b2 := msg[pos+2] & 0x7F
		pos += 3
		ccValid := (flags & 0x04) != 0
		ccType := flags & 0x03
		// ccType == 0 is NTSC Field 1 (CC1/CC2).
		if !ccValid || ccType != 0 {
			continue
		}
		if b1 == 0 && b2 == 0 {
			continue
		}
		out = append(out, [2]byte{b1, b2})
	}
	return out
}

const (
	ceaRows = 15
	ceaCols = 32
)

type ceaScreen [ceaRows][ceaCols]rune

func (s *ceaScreen) clear() {
	*s = ceaScreen{}
}

func (s *ceaScreen) text() string {
	var lines []string
	for r := range ceaRows {
		var row strings.Builder
		for c := range ceaCols {
			ch := s[r][c]
			if ch == 0 {
				row.WriteByte(' ')
			} else {
				row.WriteRune(ch)
			}
		}
		trimmed := strings.TrimSpace(row.String())
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, "\n")
}

// DecodeCEA608 sorts packets by presentation timestamp (PTS) and decodes
// Channel 1 (CC1) Pop-on, Paint-on, and Roll-up closed captions into timed Cues.
func DecodeCEA608(packets []CEA608Packet) []Cue {
	return decodeCEA608Bounded(packets, 0, false)
}

func decodeCEA608Bounded(packets []CEA608Packet, maxEnd time.Duration, hasMaxEnd bool) []Cue {
	if len(packets) == 0 {
		return nil
	}
	sorted := make([]CEA608Packet, len(packets))
	copy(sorted, packets)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].PTS != sorted[j].PTS {
			return sorted[i].PTS < sorted[j].PTS
		}
		return sorted[i].Seq < sorted[j].Seq
	})

	dec := NewCEA608Decoder()
	for _, pkt := range sorted {
		dec.Feed(pkt.PTS, pkt.B1, pkt.B2)
	}
	lastPTS := sorted[len(sorted)-1].PTS
	if !hasMaxEnd {
		return dec.Flush(lastPTS + 3*time.Second)
	}
	// Non-contiguous run before a seek gap: truncate unclosed tail captions at
	// the known run/gap time boundary instead of fabricating a +3s/+2s tail.
	if dec.activeText != "" {
		end := lastPTS
		if end <= dec.activeStart {
			if maxEnd > dec.activeStart {
				end = min(maxEnd, lastPTS+3*time.Second)
			}
		} else if maxEnd > 0 && end > maxEnd {
			end = maxEnd
		}
		if end > dec.activeStart {
			dec.cues = append(dec.cues, Cue{
				Start: dec.activeStart,
				End:   end,
				Text:  dec.activeText,
			})
		}
		dec.activeText = ""
	}
	return NormalizeCues(dec.cues)
}

type ceaMode uint8

const (
	ceaModePopOn ceaMode = iota
	ceaModePaintOn
	ceaModeRollUp
)

// CEA608Decoder incrementally decodes PTS-ordered CEA-608 CC1 byte pairs.
type CEA608Decoder struct {
	displayed    ceaScreen
	nonDisplayed ceaScreen
	mode         ceaMode
	rollRows     int
	row          int
	col          int
	channel      int // 0 = CC1, 1 = CC2

	lastCtrlB1 byte
	lastCtrlB2 byte
	hasLastCtl bool

	activeText  string
	activeStart time.Duration
	cues        []Cue
}

// NewCEA608Decoder returns a fresh CEA-608 Channel 1 decoder.
func NewCEA608Decoder() *CEA608Decoder {
	return &CEA608Decoder{
		mode:     ceaModePopOn,
		rollRows: 2,
		row:      ceaRows - 1,
	}
}

func (d *CEA608Decoder) targetScreen() *ceaScreen {
	if d.mode == ceaModePopOn {
		return &d.nonDisplayed
	}
	return &d.displayed
}

func (d *CEA608Decoder) syncDisplayed(pts time.Duration) {
	next := d.displayed.text()
	if next == d.activeText {
		return
	}
	if d.activeText != "" && pts > d.activeStart {
		d.cues = append(d.cues, Cue{
			Start: d.activeStart,
			End:   pts,
			Text:  d.activeText,
		})
	}
	d.activeText = next
	d.activeStart = pts
}

// Feed processes one 7-bit-masked CEA-608 Field-1 byte pair at presentation time pts.
func (d *CEA608Decoder) Feed(pts time.Duration, b1, b2 byte) {
	b1 &= 0x7F
	b2 &= 0x7F
	if b1 == 0 && b2 == 0 {
		return
	}

	// XDS data packets (0x01..0x0F): ignore.
	if b1 >= 0x01 && b1 <= 0x0F {
		d.hasLastCtl = false
		return
	}

	// Control codes (0x10..0x1F) are transmitted twice for error resilience;
	// ignore an immediate identical repeat.
	if b1 >= 0x10 && b1 <= 0x1F {
		if d.hasLastCtl && d.lastCtrlB1 == b1 && d.lastCtrlB2 == b2 {
			d.hasLastCtl = false
			return
		}
		d.lastCtrlB1, d.lastCtrlB2, d.hasLastCtl = b1, b2, true
		d.handleControl(pts, b1, b2)
		return
	}

	d.hasLastCtl = false
	if d.channel != 0 {
		return
	}
	if b1 >= 0x20 {
		d.writeRune(ceaBasicChar(b1))
	}
	if b2 >= 0x20 {
		d.writeRune(ceaBasicChar(b2))
	}
	if d.mode != ceaModePopOn {
		d.syncDisplayed(pts)
	}
}

// Flush closes any currently displayed cue at endTime and returns all normalized cues.
func (d *CEA608Decoder) Flush(endTime time.Duration) []Cue {
	if d.activeText != "" {
		end := endTime
		if end <= d.activeStart {
			end = d.activeStart + 2*time.Second
		}
		d.cues = append(d.cues, Cue{
			Start: d.activeStart,
			End:   end,
			Text:  d.activeText,
		})
		d.activeText = ""
	}
	return NormalizeCues(d.cues)
}

func (d *CEA608Decoder) writeRune(r rune) {
	if r == 0 {
		return
	}
	if d.row < 0 {
		d.row = 0
	} else if d.row >= ceaRows {
		d.row = ceaRows - 1
	}
	if d.col < 0 {
		d.col = 0
	}
	if d.col >= ceaCols {
		d.col = ceaCols - 1
	}
	d.targetScreen()[d.row][d.col] = r
	if d.col < ceaCols-1 {
		d.col++
	}
}

func (d *CEA608Decoder) handleControl(pts time.Duration, b1, b2 byte) {
	// Channel bit is bit 3 of b1 (0x08): 0 = CC1, 1 = CC2.
	ch := 0
	if (b1 & 0x08) != 0 {
		ch = 1
	}
	d.channel = ch
	if ch != 0 {
		return
	}
	b1Base := b1 &^ 0x08

	// Preamble Address Codes (PAC): b2 in 0x40..0x7F.
	if b2 >= 0x40 && b2 <= 0x7F {
		if row, ok := ceaPACRow(b1Base, b2); ok {
			d.row = row
			if (b2 & 0x10) != 0 {
				// Indent address code (0, 4, 8, ..., 28).
				indent := int((b2>>1)&0x07) * 4
				d.col = indent
			} else {
				d.col = 0
			}
		}
		return
	}

	switch b1Base {
	case 0x11:
		switch {
		case b2 >= 0x20 && b2 <= 0x2F:
			// Mid-row style code occupies a space on screen.
			d.writeRune(' ')
		case b2 >= 0x30 && b2 <= 0x3F:
			// Special North American character set.
			if r := ceaSpecialChar(b2); r != 0 {
				d.writeRune(r)
				if d.mode != ceaModePopOn {
					d.syncDisplayed(pts)
				}
			}
		}
	case 0x12, 0x13:
		// Extended Western European characters replace the preceding fallback char.
		if b2 >= 0x20 && b2 <= 0x3F {
			if r := ceaExtendedChar(b1Base, b2); r != 0 {
				if d.col > 0 {
					d.col--
				}
				d.writeRune(r)
				if d.mode != ceaModePopOn {
					d.syncDisplayed(pts)
				}
			}
		}
	case 0x14:
		switch b2 {
		case 0x20: // RCL - Resume Caption Loading (Pop-on)
			d.mode = ceaModePopOn
		case 0x21: // BS - Backspace
			if d.col > 0 {
				d.col--
				d.targetScreen()[d.row][d.col] = 0
			}
		case 0x24: // DER - Delete to End of Row
			scr := d.targetScreen()
			for c := d.col; c < ceaCols; c++ {
				scr[d.row][c] = 0
			}
			if d.mode != ceaModePopOn {
				d.syncDisplayed(pts)
			}
		case 0x25, 0x26, 0x27: // RU2, RU3, RU4 - Roll-up captions
			d.mode = ceaModeRollUp
			d.rollRows = int(b2 - 0x23)
			if d.row < d.rollRows-1 {
				d.row = ceaRows - 1
			}
			d.col = 0
		case 0x29: // RDC - Resume Direct Captioning (Paint-on)
			d.mode = ceaModePaintOn
		case 0x2C: // EDM - Erase Displayed Memory
			d.displayed.clear()
			d.syncDisplayed(pts)
		case 0x2D: // CR - Carriage Return (Roll-up)
			if d.mode == ceaModeRollUp {
				d.rollUp()
				d.col = 0
				d.syncDisplayed(pts)
			}
		case 0x2E: // ENM - Erase Non-Displayed Memory
			d.nonDisplayed.clear()
		case 0x2F: // EOC - End of Caption (flip Pop-on buffer to display)
			d.mode = ceaModePopOn
			d.displayed, d.nonDisplayed = d.nonDisplayed, d.displayed
			d.syncDisplayed(pts)
		}
	case 0x17:
		// Tab offsets 1..3 columns.
		if b2 >= 0x21 && b2 <= 0x23 {
			d.col = min(ceaCols-1, d.col+int(b2-0x20))
		}
	}
}

func (d *CEA608Decoder) rollUp() {
	base := d.row
	top := max(0, base-d.rollRows+1)
	for r := top; r < base; r++ {
		d.displayed[r] = d.displayed[r+1]
	}
	d.displayed[base] = [ceaCols]rune{}
	for r := 0; r < top; r++ {
		d.displayed[r] = [ceaCols]rune{}
	}
}

func ceaPACRow(b1Base, b2 byte) (int, bool) {
	hi := (b2 & 0x20) != 0
	switch b1Base {
	case 0x11:
		if !hi {
			return 0, true // Row 1
		}
		return 1, true // Row 2
	case 0x12:
		if !hi {
			return 2, true // Row 3
		}
		return 3, true // Row 4
	case 0x15:
		if !hi {
			return 4, true // Row 5
		}
		return 5, true // Row 6
	case 0x16:
		if !hi {
			return 6, true // Row 7
		}
		return 7, true // Row 8
	case 0x17:
		if !hi {
			return 8, true // Row 9
		}
		return 9, true // Row 10
	case 0x10:
		if !hi {
			return 10, true // Row 11
		}
		return 0, false
	case 0x13:
		if !hi {
			return 11, true // Row 12
		}
		return 12, true // Row 13
	case 0x14:
		if !hi {
			return 13, true // Row 14
		}
		return 14, true // Row 15
	}
	return 0, false
}

func ceaBasicChar(b byte) rune {
	switch b {
	case 0x2A:
		return 'á'
	case 0x5C:
		return 'é'
	case 0x5E:
		return 'í'
	case 0x5F:
		return 'ó'
	case 0x60:
		return 'ú'
	case 0x7B:
		return 'ç'
	case 0x7C:
		return '÷'
	case 0x7D:
		return 'Ñ'
	case 0x7E:
		return 'ñ'
	case 0x7F:
		return '█'
	default:
		if b >= 0x20 && b <= 0x7E {
			return rune(b)
		}
		return 0
	}
}

func ceaSpecialChar(b2 byte) rune {
	tbl := [16]rune{
		'®', '°', '½', '¿', '™', '¢', '£', '♪',
		'à', ' ', 'è', 'â', 'ê', 'î', 'ô', 'û',
	}
	if b2 >= 0x30 && b2 <= 0x3F {
		return tbl[b2-0x30]
	}
	return 0
}

func ceaExtendedChar(b1Base, b2 byte) rune {
	if b2 < 0x20 || b2 > 0x3F {
		return 0
	}
	idx := int(b2 - 0x20)
	if b1Base == 0x12 {
		tbl := [32]rune{
			'Á', 'É', 'Ó', 'Ú', 'Ü', 'ü', '‘', '¡',
			'*', '\'', '—', '©', '℠', '•', '“', '”',
			'À', 'Â', 'Ç', 'È', 'Ê', 'Ë', 'ë', 'Î',
			'Ï', 'ï', 'Ô', 'Ù', 'ù', 'Û', '«', '»',
		}
		return tbl[idx]
	}
	tbl := [32]rune{
		'Ã', 'ã', 'Í', 'Ì', 'ì', 'Ò', 'ò', 'Õ',
		'õ', '{', '}', '\\', '^', '_', '|', '~',
		'Ä', 'ä', 'Ö', 'ö', 'ß', '¥', '¤', '│',
		'Å', 'å', 'Ø', 'ø', '┌', '┐', '└', '┘',
	}
	return tbl[idx]
}
