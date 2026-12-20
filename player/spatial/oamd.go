package spatial

import "math"

func parseOAMD(b bits, offset int, m *Metadata) error {
	if version := b.read(2); version != 0 {
		return unsupported("OAMD version %d", version)
	}
	m.Objects = b.read(5) + 1
	if m.Objects > MaxObjects {
		return invalid("object count %d exceeds %d", m.Objects, MaxObjects)
	}
	if err := m.program(&b); err != nil {
		return err
	}
	alternate := b.flag()
	count := b.read(4)
	if count == 15 {
		count += b.read(5)
	}
	var extended bits
	var trim bool
	for range count {
		id := b.read(4)
		n := b.variable(4, 4) + 1
		e := b.region(n * 8)
		if b.bad {
			return invalid("OAMD element %d exceeds payload", id)
		}
		if alternate && e.read(4) != 0 {
			continue
		}
		e.read(1) // discard flag applies to transcoders
		switch id {
		case 1:
			if m.Updates != 0 {
				return invalid("duplicate object element")
			}
			if err := m.objectElement(&e, offset); err != nil {
				return err
			}
		case 2:
			if trim {
				return invalid("duplicate trim element")
			}
			trim = true
			if err := m.trimElement(&e); err != nil {
				return err
			}
		case 5:
			if extended.data != nil {
				return invalid("duplicate extended element")
			}
			extended = e // needs the active mask, even if it precedes the object element
			continue
		default:
			continue
		}
		if err := oamdPadding(&e); err != nil {
			return err
		}
	}
	if m.Updates == 0 {
		return invalid("missing object element")
	}
	if extended.data != nil {
		if err := m.extended(&extended); err != nil {
			return err
		}
	}
	return oamdPadding(&b)
}

// OAMD padding fills the declared block size (5.6.4.14). Unlike the JOC
// byte-alignment field, it may include whole bytes, all of which must be zero.
func oamdPadding(b *bits) error {
	for !b.bad && b.end-b.pos >= 8 {
		if b.read(8) != 0 {
			return invalid("non-zero OAMD padding")
		}
	}
	return b.padding()
}

// Flag arrays in ETSI TS 103 420 V1.2.1 are transmitted from element 0 (MSB)
// to element N-1 (LSB), so array index k sits at bit N-1-k of an N-bit read.
// Tables 12 and 13 list channel labels in descending array-index order, so
// bit 0 is L/R (or L) and object order starts with bit 0.
var standardBed = [...][]string{
	{"L", "R"}, {"C"}, {"LFE"}, {"Ls", "Rs"}, {"Lb", "Rb"},
	{"Tfl", "Tfr"}, {"Tsl", "Tsr"}, {"Tbl", "Tbr"}, {"Lw", "Rw"}, {"LFE2"},
}
var nonstandardBed = [...]string{"L", "R", "C", "LFE", "Ls", "Rs", "Lb", "Rb", "Tfl", "Tfr", "Tsl", "Tsr", "Tbl", "Tbr", "Lw", "Rw", "LFE2"}

func (m *Metadata) addBed(label string) error {
	if m.Beds >= m.Objects {
		return invalid("too many bed channels")
	}
	if label == "LFE2" || label == "LFE" && m.LFE >= 0 {
		return unsupported("multiple LFE channels")
	}
	if label == "LFE" {
		m.LFE = m.Beds
	}
	m.Bed[m.Beds] = label
	m.Beds++
	return nil
}

func (m *Metadata) program(b *bits) error {
	if b.flag() {
		if b.flag() {
			if err := m.addBed("LFE"); err != nil {
				return err
			}
		}
		m.Dynamic = m.Objects - m.Beds
		if m.Dynamic == 0 {
			return invalid("empty dynamic program")
		}
		return nil
	}
	flags := b.read(4)
	if flags&1 != 0 {
		m.Distribute = b.flag()
		beds := 1
		if b.flag() {
			beds = b.read(3) + 2
		}
		for range beds {
			switch {
			case b.flag():
				if err := m.addBed("LFE"); err != nil {
					return err
				}
			case b.flag():
				mask := b.read(10)
				for bit, labels := range standardBed {
					if mask&(1<<bit) == 0 {
						continue
					}
					for _, label := range labels {
						if err := m.addBed(label); err != nil {
							return err
						}
					}
				}
			default:
				mask := b.read(17)
				for bit, label := range nonstandardBed {
					if mask&(1<<bit) != 0 {
						if err := m.addBed(label); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	if flags&2 != 0 {
		idx := b.read(3)
		if idx > 5 {
			return invalid("reserved ISF index %d", idx)
		}
		m.ISF = [...]int{4, 8, 10, 14, 15, 30}[idx]
	}
	if flags&4 != 0 {
		m.Dynamic = b.read(5) + 1
		if m.Dynamic == 32 {
			m.Dynamic += b.read(7)
		}
	}
	if flags&8 != 0 {
		b.region((b.read(4) + 1) * 8)
	}
	if m.Beds+m.ISF+m.Dynamic != m.Objects {
		return invalid("program assignment does not match %d objects", m.Objects)
	}
	return nil
}

func (m *Metadata) objectElement(b *bits, offset int) error {
	switch b.read(2) {
	case 1:
		offset += [...]int{8, 16, 18, 24}[b.read(2)]
	case 2:
		offset += b.read(5)
	case 3:
		return invalid("reserved sample offset")
	}
	m.Updates = b.read(3) + 1
	for i := range m.Updates {
		u := &m.Update[i]
		u.Start = offset + 32*b.read(6)
		if i > 0 && u.Start <= m.Update[i-1].Start {
			return invalid("unordered metadata updates")
		}
		switch b.read(2) {
		case 1:
			u.Ramp = 512
		case 2:
			u.Ramp = 1536
		case 3:
			if b.flag() {
				u.Ramp = [...]int{32, 64, 128, 256, 320, 480, 1000, 1001, 1024, 1600, 1601, 1602, 1920, 2000, 2002, 2048}[b.read(4)]
			} else {
				u.Ramp = b.read(11)
			}
		}
	}
	if !b.flag() {
		b.read(5)
	}
	for j := range m.Objects {
		var o Object
		for i := range m.Updates {
			u := &m.Update[i]
			o.Active = !b.flag()
			status := func(present bool) int {
				if !present {
					return 0
				}
				if i == 0 {
					return 1
				}
				return b.read(2)
			}
			o.basic(b, status(o.Active), u, j)
			if err := o.renderInfo(b, status(o.Active && j >= m.Beds+m.ISF), i); err != nil {
				return err
			}
			if b.flag() {
				b.region((b.read(4) + 1) * 8)
			}
			if b.bad {
				return invalid("truncated object %d block %d", j, i)
			}
			u.Object[j] = o
		}
	}
	return nil
}

func (o *Object) basic(b *bits, status int, u *Update, index int) {
	mask := 3
	switch status {
	case 0:
		o.Gain, o.Priority = 0, 0
		return
	case 2:
		return
	case 3:
		mask = b.read(2)
	}
	if mask&1 != 0 {
		o.Gain = 1
		switch b.read(2) {
		case 1:
			o.Gain = 0
		case 2:
			db := 15 - b.read(6)
			if db <= 0 {
				db--
			}
			o.Gain = float32(math.Pow(10, float64(db)/20))
		case 3:
			// The previous object in this block, not the previous block.
			if index > 0 {
				o.Gain = u.Object[index-1].Gain
			}
		}
	}
	if mask&2 != 0 {
		o.Priority = 1
		if !b.flag() {
			o.Priority = float32(b.read(5)) / 32
		}
	}
}

func (o *Object) renderInfo(b *bits, status, block int) error {
	mask := 15
	switch status {
	case 0:
		*o = Object{Active: o.Active, Gain: o.Gain, Priority: o.Priority, X: .5, Y: .5, Distance: 1, Elevation: true}
		return nil
	case 2:
		return nil
	case 3:
		mask = b.read(4)
	}
	// Table 31 places position at array index 3 (bit 0) and screen reference at
	// array index 0 (bit 3).
	if mask&1 != 0 {
		if block > 0 && b.flag() {
			o.X = clamp(o.X+float32(b.signed3())/62, 0, 1)
			o.Y = clamp(o.Y+float32(b.signed3())/62, 0, 1)
			o.Z = clamp(o.Z+float32(b.signed3())/15, -1, 1)
		} else {
			o.X = float32(min(62, b.read(6))) / 62
			o.Y = float32(min(62, b.read(6))) / 62
			sign := 2*b.read(1) - 1
			o.Z = float32(sign*b.read(4)) / 15
		}
		o.Distance = 1
		if b.flag() {
			if b.flag() {
				o.Distance = float32(math.Inf(1))
			} else {
				o.Distance = [...]float32{1.1, 1.3, 1.6, 2, 2.5, 3.2, 4, 5, 6.3, 7.9, 10, 12.6, 15.8, 20, 25.1, 50.1}[b.read(4)]
			}
		}
	}
	if mask&2 != 0 {
		o.Zone = b.read(3)
		if o.Zone > 5 {
			return invalid("reserved zone %d", o.Zone)
		}
		o.Elevation = b.flag()
	}
	if mask&4 != 0 {
		switch b.read(2) {
		case 0:
			o.Width, o.Depth, o.Height = 0, 0, 0
		case 1:
			v := float32(b.read(5)) / 31
			o.Width, o.Depth, o.Height = v, v, v
		case 2:
			o.Width = float32(b.read(5)) / 31
			o.Depth = float32(b.read(5)) / 31
			o.Height = float32(b.read(5)) / 31
		case 3:
			return invalid("reserved object size")
		}
	}
	if mask&8 != 0 {
		o.ScreenFactor, o.DepthFactor = 0, 0
		if b.flag() {
			o.ScreenFactor = float32(b.read(3)+1) / 8
			o.DepthFactor = [...]float32{.25, .5, 1, 2}[b.read(2)]
		}
	}
	o.Snap = b.flag()
	return nil
}

func clamp(v, lo, hi float32) float32 { return min(hi, max(lo, v)) }

func (m *Metadata) trimElement(b *bits) error {
	t := &m.Trim
	t.Warp = b.read(2)
	b.read(2)
	t.Mode = b.read(2)
	if t.Mode == 3 {
		return invalid("reserved global trim mode")
	}
	if t.Mode == 2 {
		db := [...]float32{6, 3, 1.5, .75, -.75, -1.5, -3, -4.5, -6, -7.5, -9, -10.5, -12, -13.5, -16, -36}
		balance := func() float32 { sign := 2*b.read(1) - 1; return float32(sign*(b.read(4)+1)) / 16 }
		for i := range t.Config {
			c := &t.Config[i]
			if c.Default = b.flag(); c.Default {
				continue
			}
			if c.Disabled = b.flag(); c.Disabled {
				continue
			}
			mask := b.read(5)
			if mask&1 != 0 {
				c.CenterDB = db[b.read(4)]
			}
			if mask&2 != 0 {
				code := b.read(4)
				if code < 4 {
					return invalid("reserved surround trim %d", code)
				}
				c.SurroundDB = db[code]
			}
			if mask&4 != 0 {
				code := b.read(4)
				if code < 4 {
					return invalid("reserved height trim %d", code)
				}
				c.HeightDB = db[code]
			}
			if mask&8 != 0 {
				c.HeightBalance = balance()
			}
			if mask&16 != 0 {
				c.SurroundBalance = balance()
			}
		}
	}
	if b.flag() {
		for i := range m.Objects {
			t.Disabled[i] = b.flag()
		}
	}
	return nil
}

// TS 103 420 tables 41-46. Extended precision is applied only after all
// standard-precision position deltas have been decoded.
var divergence = [64]float32{
	0, 0, .004026, .00716, .012731, .020173, .028485, .04021, .050582, .063601, .079914, .100299, .125666, .140532, .157027, .175282,
	.195417, .217536, .241718, .268002, .296377, .326766, .359017, .392895, .428081, .464184, .500755, .537316, .573389, .608529, .642346, .674524,
	.704833, .733123, .75932, .783416, .805451, .825506, .843686, .860112, .874914, .888222, .900168, .910875, .920461, .929035, .936698, .943544,
	.949656, .955112, .95998, .964322, .968195, .974729, .979923, .98405, .98733, .989935, .992874, .994955, .996817, .99821, .998993, 1,
}

func (m *Metadata) extended(b *bits) error {
	for kind := range 2 {
		if !b.flag() {
			continue
		}
		for j := m.Beds + m.ISF; j < m.Objects; j++ {
			for i := range m.Updates {
				o := &m.Update[i].Object[j]
				if !o.Active || !b.flag() {
					continue
				}
				if kind == 0 {
					switch b.read(2) {
					case 0:
						o.Divergence = divergence[[...]int{26, 29, 32, 63}[b.read(2)]]
					case 1:
						if i == 0 {
							return unsupported("divergence reuse before first update")
						}
						o.Divergence = m.Update[i-1].Object[j].Divergence
					case 2:
						code := b.read(6)
						if code == 0 {
							return invalid("reserved divergence code")
						}
						o.Divergence = divergence[code]
					case 3:
						return invalid("reserved divergence mode")
					}
				} else {
					mask := b.read(3)
					delta := func() float32 { return [...]float32{1, 2, -1, -2}[b.read(2)] }
					if mask&1 != 0 {
						o.X = clamp(o.X+delta()/310, 0, 1)
					}
					if mask&2 != 0 {
						o.Y = clamp(o.Y+delta()/310, 0, 1)
					}
					if mask&4 != 0 {
						o.Z = clamp(o.Z+delta()/75, -1, 1)
					}
				}
			}
		}
	}
	return oamdPadding(b)
}
