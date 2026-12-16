package spatial

import (
	"bytes"
	"encoding/binary"
)

// bits is an MSB-first view. Payload and element sizes are expressed in
// bytes even when the region itself starts in the middle of a byte.
type bits struct {
	data     []byte
	pos, end int
	bad      bool
}

func (b *bits) read(n int) int {
	if n > b.end-b.pos || b.bad {
		b.bad = true
		return 0
	}
	v := 0
	for n > 0 {
		k := min(8-(b.pos&7), n)
		v = v<<k | (int(b.data[b.pos>>3])>>(8-(b.pos&7)-k))&((1<<k)-1)
		n -= k
		b.pos += k
	}
	return v
}
func (b *bits) flag() bool   { return b.read(1) != 0 }
func (b *bits) signed3() int { return (b.read(3) ^ 4) - 4 }

func (b *bits) region(n int) bits {
	if b.bad || n < 0 || n > b.end-b.pos {
		b.bad = true
		return bits{bad: true}
	}
	r := bits{data: b.data, pos: b.pos, end: b.pos + n}
	b.pos += n
	return r
}

// TS 102 366 H.2.1.2.1. Bound the accumulator even on 32-bit systems.
func (b *bits) variable(width, groups int) int {
	v := 0
	for range groups {
		v += b.read(width)
		if !b.flag() {
			return v
		}
		if v >= (1<<(30-width))-1 {
			break
		}
		v = (v + 1) << width
	}
	b.bad = true
	return 0
}

func (b *bits) padding() error {
	if b.bad {
		return invalid("truncated field at bit %d", b.pos)
	}
	if n := b.end - b.pos; n > 7 || b.read(n) != 0 {
		return invalid("invalid padding (%d bits)", n)
	}
	return nil
}

type payload struct {
	bits          bits
	group, offset int
	codec         bool
}
type payloads struct{ joc, oamd payload }

// TS 102 366 annex H. Once a container has been recognized, advance over
// its entire extent. Payload bytes (including another 0x5838) are not syncs.
func findPayloads(aux []byte) (payloads, error) {
	var out payloads
	for len(aux) > 0 {
		i := bytes.Index(aux, []byte{0x58, 0x38})
		if i < 0 {
			break
		}
		aux = aux[i:]
		if len(aux) < 4 {
			return out, invalid("truncated EMDF header")
		}
		n := int(binary.BigEndian.Uint16(aux[2:]))
		aux = aux[4:]
		if n > len(aux) {
			return out, invalid("EMDF length %d exceeds %d bytes", n, len(aux))
		}
		b := bits{data: aux[:n], end: n * 8}
		if err := out.container(&b); err != nil {
			return out, err
		}
		aux = aux[n:]
	}
	if out.joc.bits.data == nil && out.oamd.bits.data == nil {
		return out, ErrNoJOC
	}
	if out.joc.bits.data == nil || out.oamd.bits.data == nil {
		return out, invalid("incomplete OAMD/JOC pair")
	}
	if out.joc.group != out.oamd.group {
		return out, invalid("OAMD and JOC have different EMDF groups")
	}
	if out.joc.offset != 0 {
		return out, unsupported("JOC sample offset %d", out.joc.offset)
	}
	return out, nil
}

func (out *payloads) container(b *bits) error {
	if version := b.read(2); version != 0 {
		return unsupported("EMDF version %d", version)
	}
	if b.read(3) == 7 {
		b.variable(3, 10)
	}
	for {
		id := b.read(5)
		if id == 0 {
			break
		}
		if id == 31 {
			id += b.variable(5, 6)
		}
		var p payload
		hasOffset := b.flag()
		if hasOffset {
			p.offset = b.read(11)
			b.read(1)
		}
		duration := b.flag()
		if duration {
			b.variable(11, 2)
		}
		hasGroup := b.flag()
		if hasGroup {
			p.group = b.variable(2, 15)
		}
		p.codec = b.flag()
		if p.codec {
			b.read(8)
		}
		discard := b.flag()
		var control int
		if !discard {
			aligned := hasOffset || b.flag()
			if !hasOffset && aligned {
				control = b.read(2)
			}
			if aligned {
				control |= b.read(7)
			}
		}
		size := b.variable(8, 3)
		if size > (b.end-b.pos)/8 || b.bad {
			return invalid("truncated EMDF payload %d", id)
		}
		p.bits = b.region(8 * size)
		if id != 11 && id != 14 {
			continue
		}
		if !hasGroup || duration || discard || control != 0 {
			return unsupported("EMDF payload %d configuration", id)
		}
		target := &out.oamd
		if id == 14 {
			target = &out.joc
		}
		if target.bits.data != nil {
			return invalid("duplicate EMDF payload %d", id)
		}
		*target = p
	}
	lengths := [...]int{0, 8, 32, 128}
	primary, secondary := b.read(2), b.read(2)
	if primary == 0 {
		return invalid("missing EMDF protection length")
	}
	b.region(lengths[primary] + lengths[secondary])
	return b.padding()
}
