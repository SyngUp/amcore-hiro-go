package cloudlibrary

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
)

var errMP4 = fmt.Errorf("%w: malformed or unsupported MP4", ErrInvalidRequest)

type box struct {
	tag                 string
	start, payload, end int
}

func nextBox(b []byte, off int) (box, error) {
	p := b[off:]
	if len(p) < 8 {
		return box{}, errMP4
	}
	n, h := uint64(binary.BigEndian.Uint32(p)), 8
	switch n {
	case 0:
		n = uint64(len(p))
	case 1:
		if len(p) < 16 {
			return box{}, errMP4
		}
		n, h = binary.BigEndian.Uint64(p[8:]), 16
	}
	if n < uint64(h) || n > uint64(len(p)) {
		return box{}, errMP4
	}
	return box{string(p[4:8]), off, off + h, off + int(n)}, nil
}

// ExtractMP4MdatPayload returns a view of the first top-level mdat, excluding its header.
func ExtractMP4MdatPayload(b []byte) ([]byte, error) {
	for off := 0; off < len(b); {
		x, err := nextBox(b, off)
		if err != nil {
			return nil, err
		}
		if x.tag == "mdat" {
			return b[x.payload:x.end], nil
		}
		off = x.end
	}
	return nil, errMP4
}

func atom(tag string, parts ...[]byte) []byte {
	size := 8
	for _, p := range parts {
		size += len(p)
	}
	out := make([]byte, 8, size)
	binary.BigEndian.PutUint32(out, uint32(size))
	copy(out[4:], tag)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func appendCleanUserData(out []byte, delay, drain uint32, total uint64) []byte {
	flags := make([]byte, 4)
	hdlr := atom("hdlr", flags, flags, []byte("mdirappl"), make([]byte, 9))
	data := func(s string) []byte { return atom("data", []byte{0, 0, 0, 1}, flags, []byte(s)) }
	smpb := fmt.Sprintf(" 00000000 %08X %08X %016X", delay, drain, total) + strings.Repeat(" 00000000", 8)
	ilst := atom("ilst", atom("\xa9too", data("Music "+DefaultDesktopVersion)),
		atom("----", atom("mean", flags, []byte("com.apple.iTunes")), atom("name", flags, []byte("iTunSMPB")), data(smpb)))
	// Write the 512 KiB slot directly into the reserved space in the output.
	end := len(out) + 8 + AppleStrictMetaSize
	out = binary.BigEndian.AppendUint32(out, 8+AppleStrictMetaSize)
	out = append(out, "udta"...)
	out = binary.BigEndian.AppendUint32(out, AppleStrictMetaSize)
	out = append(out, "meta"...)
	out = append(out, flags...)
	out = append(out, hdlr...)
	out = append(out, ilst...)
	out = binary.BigEndian.AppendUint32(out, uint32(end-len(out)))
	out = append(out, "free"...)
	return append(out, make([]byte, end-len(out))...)
}

// PadAppleStrictMP4 replaces moov/udta in a progressive M4A without modifying
// the source. Only chunks in mdat boxes following moov move with the new metadata.
func PadAppleStrictMP4(b []byte, delay, drain uint32, totalPCM uint64) ([]byte, error) {
	var moov box
	var media []box
	for off := 0; off < len(b); {
		x, err := nextBox(b, off)
		if err != nil {
			return nil, err
		}
		switch x.tag {
		case "moov":
			if moov.end != 0 {
				return nil, errMP4
			}
			moov = x
		case "mdat":
			media = append(media, x)
		case "moof":
			return nil, errMP4
		}
		off = x.end
	}
	if len(media) == 0 || moov.payload == moov.end {
		return nil, errMP4
	}
	var children [][]byte
	size := 8 + 8 + AppleStrictMetaSize
	for off := moov.payload; off < moov.end; {
		x, err := nextBox(b[:moov.end], off)
		if err != nil {
			return nil, err
		}
		if x.tag != "udta" {
			if binary.BigEndian.Uint32(b[off:]) == 0 {
				return nil, errMP4
			}
			children = append(children, b[off:x.end])
			size += x.end - off
		}
		off = x.end
	}
	if uint64(size) > math.MaxUint32 || len(children) == 0 {
		return nil, errMP4
	}
	delta := size - (moov.end - moov.start)
	out := make([]byte, moov.start+8, len(b)+delta)
	copy(out, b[:moov.start])
	binary.BigEndian.PutUint32(out[moov.start:], uint32(size))
	copy(out[moov.start+4:], "moov")
	for _, p := range children {
		out = append(out, p...)
	}
	if err := shiftChunks(out[moov.start+8:], media, moov.end, delta, 0); err != nil {
		return nil, err
	}
	out = appendCleanUserData(out, delay, drain, totalPCM)
	return append(out, b[moov.end:]...), nil
}

func shiftChunks(b []byte, media []box, boundary, delta, depth int) error {
	if depth > 16 {
		return errMP4
	}
	for off := 0; off < len(b); {
		x, err := nextBox(b, off)
		if err != nil {
			return err
		}
		p := b[x.payload:x.end]
		off = x.end
		switch x.tag {
		case "trak", "mdia", "minf", "stbl":
			if err := shiftChunks(p, media, boundary, delta, depth+1); err != nil {
				return err
			}
		case "stco", "co64":
			width := 4
			if x.tag == "co64" {
				width = 8
			}
			if len(p) < 8 || uint64(binary.BigEndian.Uint32(p[4:]))*uint64(width) != uint64(len(p)-8) {
				return errMP4
			}
			for p = p[8:]; len(p) > 0; p = p[width:] {
				pos := uint64(binary.BigEndian.Uint32(p))
				if width == 8 {
					pos = binary.BigEndian.Uint64(p)
				}
				i := sort.Search(len(media), func(i int) bool { return uint64(media[i].end) > pos })
				if i == len(media) || pos < uint64(media[i].payload) {
					return errMP4
				}
				if pos < uint64(boundary) {
					continue
				}
				pos = uint64(int(pos) + delta)
				if width == 8 {
					binary.BigEndian.PutUint64(p, pos)
				} else if pos <= math.MaxUint32 {
					binary.BigEndian.PutUint32(p, uint32(pos))
				} else {
					return errMP4
				}
			}
		}
	}
	return nil
}
