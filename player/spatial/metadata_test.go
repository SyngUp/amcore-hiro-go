package spatial

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

// Build synthetic payloads independently of the reader. No catalog media,
// decryption keys or captured metadata are needed for the regression suite.
type writer struct {
	buf []byte
	n   int
}

func (w *writer) put(v, width int) {
	for i := width - 1; i >= 0; i-- {
		if w.n&7 == 0 {
			w.buf = append(w.buf, 0)
		}
		w.buf[w.n>>3] |= byte(v>>i&1) << uint(7-w.n%8)
		w.n++
	}
}
func (w *writer) variable(v, k int) {
	if v >= 1<<k {
		w.put((v>>k)-1, k)
		w.put(1, 1)
	}
	w.put(v, k)
	w.put(0, 1)
}
func (w *writer) append(p []byte) {
	for _, x := range p {
		w.put(int(x), 8)
	}
}
func (w *writer) element(id int, e writer) {
	w.put(id, 4)
	w.variable(len(e.buf)-1, 4)
	w.append(e.buf)
}
func (w *writer) payload(id, group int, p []byte, codec bool) {
	w.put(id, 5)
	w.put(0, 2)
	w.put(1, 1)
	w.variable(group, 2)
	if codec {
		w.put(1, 1)
		w.put(0, 8)
	} else {
		w.put(0, 1)
	}
	w.put(0, 1)
	if id == 14 {
		w.put(1, 1)
		w.put(0, 9)
	} else {
		w.put(0, 1)
	}
	w.variable(len(p), 8)
	w.append(p)
}
func (w *writer) finish() []byte {
	w.put(0, 5)
	w.put(0b1001, 4)
	w.put(0, 32)
	w.put(0, 8)
	return append(binary.BigEndian.AppendUint16([]byte{0x58, 0x38}, uint16(len(w.buf))), w.buf...)
}
func (w *writer) symbol(tree [][2]int16, want int) {
	var walk func(int, int, int) bool
	walk = func(n, path, depth int) bool {
		if n < 0 {
			if -n-1 != want {
				return false
			}
			w.put(path, depth)
			return true
		}
		for i, v := range tree[n] {
			if walk(int(v), path<<1|i, depth+1) {
				return true
			}
		}
		return false
	}
	if !walk(0, 0, 0) {
		panic("symbol missing")
	}
}

// One LFE and one full-band object with a 0 dB gain in an authored position.
func objectPayload(x, y, z int) []byte {
	return singleObject(objectElement(x, y, z, 1))
}

func singleObject(e writer) []byte {
	var w writer
	w.put(0, 2)
	w.put(1, 5)
	w.put(3, 2)
	w.put(0, 1)
	w.put(1, 4)
	w.element(1, e)
	return w.buf
}

func objectElement(x, y, z, rows int) writer {
	return objectRamp(x, y, z, rows, 1536)
}

func objectRamp(x, y, z, rows, ramp int) writer {
	var e writer
	e.put(0, 1)
	e.put(0, 2)
	e.put(0, 3)
	e.put(0, 6)
	switch ramp {
	case 1536:
		e.put(2, 2)
	case 2048:
		e.put(3, 2)
		e.put(1, 1)
		e.put(15, 4)
	default:
		panic("unsupported test ramp")
	}
	e.put(1, 1)
	e.put(0, 1)
	e.put(0, 2)
	e.put(1, 1)
	e.put(0, 1)
	for i := range rows {
		e.put(0, 1)
		e.put(3, 2)
		e.put(1, 1)
		e.put((x+i*13)%63, 6)
		e.put((y+i*17)%63, 6)
		e.put(1, 1)
		e.put((z+i*9)%16, 4)
		e.put(0, 1)
		e.put(0, 3)
		e.put(1, 1)
		e.put(0, 2)
		e.put(0, 3)
	}
	return e
}

func jocPayload(dmx, seq, input int) []byte {
	var w writer
	w.put(dmx, 3)
	w.put(0, 6)
	w.put(0, 3)
	w.put(128, 8)
	w.put(seq, 10)
	w.put(1, 1)
	w.put(0, 3)
	w.put(0, 4)
	n := 5
	if dmx != 0 && dmx != 3 {
		n = 7
	}
	for ch := range n {
		if ch == input {
			w.symbol(denseCoarse, 5)
		} else {
			w.symbol(denseCoarse, 0)
		}
	}
	return w.buf
}

func testAux(oamd, joc []byte) []byte {
	var w writer
	w.put(0, 5)
	w.payload(11, 0, oamd, true)
	w.payload(14, 0, joc, true)
	return w.finish()
}

func TestEMDF(t *testing.T) {
	var w writer
	w.put(0, 5)
	w.payload(30, 0, bytes.Repeat([]byte{0x58, 0x38}, 140), true)
	w.payload(14, 2, jocPayload(3, 1023, 4), false)
	w.payload(11, 2, objectPayload(31, 62, 15), false)
	aux := append([]byte{0x13, 0xac}, w.finish()...)
	m, err := ParseMetadata(aux)
	if err != nil {
		t.Fatal(err)
	}
	if m.Objects != 2 || m.Dynamic != 1 || m.Beds != 1 || m.LFE != 0 || m.Rows != 1 || m.Inputs != 5 || m.Sequence != 1023 || m.ClipGain != 1 || m.Downmix != 3 {
		t.Fatalf("invalid mapping %+v", m)
	}
	u := m.Update[0]
	if o := u.Object[1]; o.Gain != 1 || !o.Active || !o.Elevation || o.X != .5 || o.Y != 1 || o.Z != 1 || u.Ramp != 1536 || u.Start != 0 {
		t.Fatal(o, u.Start, u.Ramp)
	}
	if !m.MissingCodecData || !errors.Is(m.CheckProfile(), ErrInvalid) {
		t.Fatal("non-conformance lost")
	}
	for i := range len(aux) {
		if _, err := ParseMetadata(aux[:i]); err == nil {
			t.Fatalf("accepted %d/%d", i, len(aux))
		}
	}
	if _, err := ParseMetadata(nil); !errors.Is(err, ErrNoJOC) {
		t.Fatal(err)
	}
	if _, err := ParseMetadata(append(aux, aux...)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestRejectInconsistentMetadata(t *testing.T) {
	o, j := objectPayload(0, 0, 0), jocPayload(0, 7, 0)
	m, err := ParseMetadata(testAux(o, j))
	if err != nil || m.CheckProfile() != nil {
		t.Fatal(err, m.CheckProfile())
	}
	if _, err := ParseMetadata(testAux(append(o, 0, 0), j)); err != nil {
		t.Fatal("zero OAMD padding", err)
	}
	var groups writer
	groups.put(0, 5)
	groups.payload(11, 1, o, true)
	groups.payload(14, 0, j, true)
	for _, aux := range [][]byte{
		groups.finish(), testAux(o[:len(o)-1], j), testAux(o, j[:len(j)-1]),
		testAux(o, append(j, 0)), testAux(append(o, 0, 1, 0), j),
		testAux(o, []byte{0xff}), testAux([]byte{0x3f}, j),
		testAux(o, []byte{0x1f, 0xff}), testAux(append([]byte{0x05}, o[1:]...), j),
	} {
		if _, err := ParseMetadata(aux); err == nil {
			t.Fatalf("accepted %x", aux)
		}
	}
}

// TS 102 366 H.2.2.3.2 permits an offset beyond the current syncframe.
// OAMD can schedule that event. Moving a JOC matrix by the same number
// of arbitrary samples is a different operation, unsupported here.
func TestEMDFPayloadTiming(t *testing.T) {
	aux := func(oa, joc int) []byte {
		var w writer
		w.put(0, 5)
		put := func(id, offset int, data []byte) {
			w.put(id, 5)
			w.put(1, 1)
			w.put(offset, 11)
			w.put(0, 2) // reserved, no duration
			w.put(1, 1)
			w.variable(0, 2)
			w.put(1, 1)
			w.put(0, 8+1+7) // codec data, discard, priority and processing
			w.variable(len(data), 8)
			w.append(data)
		}
		put(11, oa, objectPayload(31, 0, 0))
		put(14, joc, jocPayload(3, 1, 0))
		return w.finish()
	}
	m, err := ParseMetadata(aux(1600, 0))
	if err != nil || m.Update[0].Start != 1600 {
		t.Fatalf("deferred OAMD start %d, error %v", m.Update[0].Start, err)
	}
	if _, err := ParseMetadata(aux(0, 31)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("nonaligned JOC: %v", err)
	}
}

func TestObjectUpdates(t *testing.T) {
	var e writer
	e.put(2, 2)
	e.put(13, 5)
	e.put(2, 3) // three updates, 13 sample offset
	e.put(0, 6)
	e.put(0, 2)
	e.put(4, 6)
	e.put(3, 2)
	e.put(1, 1)
	e.put(8, 4)
	e.put(20, 6)
	e.put(3, 2)
	e.put(0, 1)
	e.put(300, 11)
	e.put(1, 1)
	// Absolute position and explicit gain (-1 dB).
	e.put(0, 1)
	e.put(2, 2)
	e.put(15, 6)
	e.put(1, 1)
	e.put(31, 6)
	e.put(31, 6)
	e.put(0, 1)
	e.put(2, 4)
	e.put(0, 1)
	e.put(0, 3)
	e.put(1, 1)
	e.put(1, 2)
	e.put(15, 5)
	e.put(0, 3)
	// Reuse gain, delta position, keep size. Skip the extra table.
	e.put(0, 1)
	e.put(2, 2)
	e.put(3, 2)
	e.put(1, 4) // obj_render_info[3] (position) is bit 0
	e.put(1, 1)
	e.put(-2, 3)
	e.put(1, 3)
	e.put(3, 3)
	e.put(0, 1)
	e.put(1, 1)
	e.put(1, 1)
	e.put(0, 4)
	e.put(0x58, 8)
	e.put(1, 1)
	e.put(0, 1) // inactive defaults
	b := bits{data: e.buf, end: e.n}
	m := Metadata{Objects: 1, Dynamic: 1}
	if err := m.objectElement(&b, 17); err != nil || b.pos != b.end {
		t.Fatal(err, b.pos, b.end)
	}
	a, c, d := m.Update[0], m.Update[1], m.Update[2]
	if a.Start != 30 || c.Start != 158 || d.Start != 670 || c.Ramp != 1024 || d.Ramp != 300 {
		t.Fatal(a.Start, c.Start, d.Start)
	}
	o := c.Object[0]
	if math.Abs(float64(o.Gain)-math.Pow(10, -.05)) > 1e-6 || o.Gain != a.Object[0].Gain || !o.Snap || o.Width != float32(15.0/31) || math.Abs(float64(o.X)-29.0/62) > 1e-6 || math.Abs(float64(o.Z)-1.0/15) > 1e-6 {
		t.Fatal(o)
	}
	if o := d.Object[0]; o.Active || o.Gain != 0 || o.X != .5 || o.Z != 0 || o.Width != 0 {
		t.Fatal(o)
	}
}

func TestMixedBedAssignments(t *testing.T) {
	var e writer
	e.put(0, 1)
	e.put(5, 4) // content_description[3] (bed)=bit 0 | content_description[1] (dynamic)=bit 2
	e.put(1, 1)
	e.put(1, 1)
	e.put(0, 3)
	e.put(0, 1)
	e.put(1, 1)
	e.put(0b0000001111, 10) // bits 0..3: L/R, C, LFE, Ls/Rs
	e.put(0, 2)
	e.put(1<<8, 17) // bit 8: Tfl
	e.put(1, 5)
	b := bits{data: e.buf, end: e.n}
	m := Metadata{Objects: 9, LFE: -1}
	if err := m.program(&b); err != nil {
		t.Fatal(err)
	}
	if m.Beds != 7 || !m.Distribute || m.LFE != 3 || m.Dynamic != 2 || m.Bed != [16]string{"L", "R", "C", "LFE", "Ls", "Rs", "Tfl"} {
		t.Fatal(m.Bed, m.LFE, m.Beds, m.Dynamic)
	}
}

func TestJOCSparseAndDense(t *testing.T) {
	for _, n := range []int{5, 7} {
		for _, fine := range []bool{false, true} {
			for _, sparse := range []bool{false, true} {
				var w writer
				cols, tree, idx, step := n, denseCoarse, index5, float32(820.0/4096)
				if fine {
					tree = denseFine
					step /= 2
				}
				if n == 7 {
					idx = index7
				}
				if sparse {
					cols = 1
					tree = sparseCoarse
					if fine {
						tree = sparseFine
					}
					w.put(n-1, 3)
					w.symbol(idx, 1)
					w.symbol(idx, 1)
				}
				for range cols {
					w.symbol(tree, 1)
					w.symbol(tree, 0)
					w.symbol(tree, 2)
				}
				b := bits{data: w.buf, end: w.n}
				var mat matrix
				r := Row{Bands: 3, Sparse: sparse, Fine: fine}
				if err := readMatrix(&b, &r, bandStarts[1], n, &mat); err != nil || b.pos != w.n {
					t.Fatal(err)
				}
				if !sparse {
					if mat[n-1][0] != step || mat[0][13] != step || mat[0][14] != 3*step {
						t.Fatal(mat[0])
					}
				} else {
					seed := float32(2)
					if fine {
						seed = 4
					}
					if mat[n-1][0] != (seed+1)*step || mat[0][3] != (seed+1)*step || mat[1][14] != (seed+3)*step || mat[0][14] != 0 {
						t.Fatal(mat[0])
					}
				}
			}
		}
	}
}

func TestHuffmanTables(t *testing.T) {
	for _, tree := range [][][2]int16{denseCoarse, denseFine, sparseCoarse, sparseFine, index5, index7} {
		for i := 0; i <= len(tree); i++ {
			var w writer
			w.symbol(tree, i)
			b := bits{data: w.buf, end: w.n}
			if v := b.symbol(tree); v != i || b.bad || b.pos != w.n {
				t.Fatalf("symbol %d got %d", i, v)
			}
		}
	}
}

func FuzzMetadata(f *testing.F) {
	f.Add(testAux(objectPayload(15, 31, 2), jocPayload(3, 1, 4)))
	f.Add([]byte{0x58, 0x38, 0, 1, 255})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseMetadata(data)
		var p parameters
		var m Metadata
		_ = parseJOC(bits{data: data, end: len(data) * 8}, &m, &p)
		m = Metadata{LFE: -1}
		_ = parseOAMD(bits{data: data, end: len(data) * 8}, 0, &m)
	})
}

func TestClipGainCodes(t *testing.T) {
	for code := range 256 {
		j := jocPayload(3, 15, 0)
		j[1] = j[1]&0xf0 | byte(code>>4)
		j[2] = j[2]&0x0f | byte(code<<4)
		m, err := ParseMetadata(testAux(objectPayload(0, 0, 0), j))
		want := math.Ldexp(1+float64(code&31)/32, (code>>5)-4)
		if err != nil || float64(m.ClipGain) != want {
			t.Fatalf("code %#02x: %g, want %g (%v)", code, m.ClipGain, want, err)
		}
	}
}

func TestParameterBandMapping(t *testing.T) {
	for idx, count := range [...]int{1, 3, 5, 7, 9, 12, 15, 23} {
		var w writer
		for ch := range 5 {
			for range count {
				w.symbol(denseCoarse, ch+1)
			}
		}
		b := bits{data: w.buf, end: w.n}
		var mat matrix
		if err := readMatrix(&b, &Row{Bands: count}, bandStarts[idx], 5, &mat); err != nil || b.pos != w.n {
			t.Fatal(count, err)
		}
		for ch := range 5 {
			band := 0
			for k, v := range mat[ch] {
				if band < count && k == bandStarts[idx][band] {
					band++
				}
				want := float32((48+(ch+1)*band)%96-48) * (820.0 / 4096)
				if v != want {
					t.Fatalf("%d bands, ch %d, bin %d: %g, want %g", count, ch, k, v, want)
				}
			}
		}
	}
}
