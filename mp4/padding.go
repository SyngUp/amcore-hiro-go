package mp4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

// Only the movie's iTunes metadata participates in the slot, never trak/udta
// or lookalike fourCCs inside opaque boxes (notably artwork).
type metadataSlot struct {
	udta, udtaEnd, meta, children, metaEnd, ilst, ilstEnd int
	udtaTrailingNull                                      bool
}

func findMetadataSlot(moov []byte) (metadataSlot, error) {
	return findMetadataSlotAt(bytes.NewReader(moov), len(moov))
}

// The reader is relative to the beginning of moov. Library scans must not
// load embedded artwork or padding just to decide if the file is eligible.
func findMetadataSlotAt(moov io.ReaderAt, size int) (s metadataSlot, err error) {
	start, end := 8, size
	for _, name := range []string{"udta", "meta", "ilst"} {
		var (
			a, b, hdr    int64
			ok, nullTerm bool
			err          error
		)
		if name == "meta" {
			a, b, hdr, ok, nullTerm, err = findMP4UdtaChildBoxAt(moov, int64(start), int64(end), name)
			s.udtaTrailingNull = nullTerm
		} else {
			a, b, hdr, ok, err = findMP4ChildBoxAt(moov, int64(start), int64(end), name)
		}
		if err != nil || !ok {
			return s, err
		}
		if hdr != 8 {
			return metadataSlot{}, fmt.Errorf("%w: non-32-bit %s", errUnsupportedMP4TagLayout, name)
		}
		off, next := int(a), int(b)
		start, end = off+8, next
		switch name {
		case "udta":
			s.udta, s.udtaEnd = off, next
		case "meta":
			s.meta, s.metaEnd = off, next
			// QuickTime metadata starts directly with hdlr, without the
			// FullBox version/flags. Migration preserves either encoding.
			var typ [4]byte
			if end-start >= 8 {
				if _, err := moov.ReadAt(typ[:], int64(start+4)); err != nil {
					return metadataSlot{}, err
				}
			}
			if string(typ[:]) != "hdlr" {
				start += 4
			}
			if start > end {
				return metadataSlot{}, fmt.Errorf("%w: truncated meta flags", errUnsupportedMP4TagLayout)
			}
			s.children = start
		case "ilst":
			s.ilst, s.ilstEnd = off, next
		}
	}
	return s, nil
}

// resize updates an owned moov. The ilst size must be explicit before it can
// have a sibling (size zero would swallow the new box).
func (s metadataSlot) resize(moov []byte, delta int) {
	binary.BigEndian.PutUint32(moov, uint32(len(moov)+delta))
	binary.BigEndian.PutUint32(moov[s.udta:], uint32(s.udtaEnd-s.udta+delta))
	binary.BigEndian.PutUint32(moov[s.meta:], uint32(s.metaEnd-s.meta+delta))
	binary.BigEndian.PutUint32(moov[s.ilst:], uint32(s.ilstEnd-s.ilst))
}

// A migration must not re-encode tags or add a second cushion to an already
// padded movie. Compact direct free/skip children in the owned buffer only.
func (s metadataSlot) compact(moov []byte) ([]byte, error) {
	if s.ilst == 0 {
		return moov, nil
	}
	dst := s.children
	for off := dst; off < s.metaEnd; {
		typ, end, _, err := nextMP4Box(moov, off, s.metaEnd)
		if err != nil {
			return nil, err
		}
		if typ != "free" && typ != "skip" {
			if off == s.ilst {
				s.ilst, s.ilstEnd = dst, dst+(end-off)
			}
			dst += copy(moov[dst:], moov[off:end])
		}
		off = end
	}
	s.resize(moov, dst-s.metaEnd)
	dst += copy(moov[dst:], moov[s.metaEnd:])
	return moov[:dst], nil
}

// openPadding patches parent sizes in a compact, owned moov and returns the
// insertion point. Without ilst, retain the legacy top-level free box.
func openPadding(moov []byte, size int) (int, error) {
	if size < minMP4FreeBoxBytes || int64(len(moov))+int64(size) > min(int64(math.MaxUint32), int64(math.MaxInt)) {
		return 0, fmt.Errorf("%w: invalid moov padding %d", errUnsupportedMP4TagLayout, size)
	}
	slot, err := findMetadataSlot(moov)
	if err != nil {
		return 0, err
	}
	if slot.ilst == 0 {
		return len(moov), nil
	}
	slot.resize(moov, size)
	return slot.ilstEnd, nil
}

func putFreeHeader(b []byte, size int) {
	binary.BigEndian.PutUint32(b, uint32(size))
	copy(b[4:8], "free")
}

func paddedMoov(moov []byte, size int) ([]byte, error) {
	at, err := openPadding(moov, size)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(moov)+size)
	copy(out, moov[:at])
	putFreeHeader(out[at:], size)
	copy(out[at+size:], moov[at:])
	return out, nil
}
