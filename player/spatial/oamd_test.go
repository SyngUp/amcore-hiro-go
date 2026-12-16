package spatial

import (
	"errors"
	"math"
	"testing"
)

func TestTrimAndPrecision(t *testing.T) {
	var w, tr, ext writer
	w.put(0, 2)
	w.put(1, 5)
	w.put(3, 2) // LFE + one dynamic
	w.put(0, 1)
	w.put(3, 4)
	ext.put(0, 1)
	ext.put(1, 1) // divergence
	ext.put(1, 1)
	ext.put(2, 2)
	ext.put(32, 6)
	ext.put(1, 1) // high-resolution coordinates
	ext.put(1, 1)
	ext.put(7, 3)
	ext.put(1, 2)
	ext.put(2, 2)
	ext.put(3, 2)
	w.element(5, ext) // requires the later object element's active mask
	tr.put(0, 1)
	tr.put(1, 2) // warp
	tr.put(0, 2)
	tr.put(2, 2)
	tr.put(0, 2)
	tr.put(31, 5)
	tr.put(0, 4)
	tr.put(4, 4)
	tr.put(15, 4)
	tr.put(31, 5)
	tr.put(0, 5)
	tr.put(1, 2)   // disabled
	tr.put(127, 7) // default
	tr.put(1, 1)
	tr.put(2, 2)
	w.element(2, tr)
	obj := objectElement(31, 31, 7, 1)
	obj.put(0, 32) // legal stuffing inside the element
	w.element(1, obj)
	m, err := ParseMetadata(testAux(w.buf, jocPayload(3, 1, 1)))
	if err != nil {
		t.Fatal(err)
	}
	c := m.Trim.Config
	if m.Trim.Mode != 2 || m.Trim.Warp != 1 || !m.Trim.Disabled[0] || m.Trim.Disabled[1] || !c[1].Disabled || !c[8].Default ||
		c[0] != (TrimConfig{CenterDB: 6, SurroundDB: -.75, HeightDB: -36, HeightBalance: 1, SurroundBalance: -.0625}) {
		t.Fatal(m.Trim)
	}
	o := m.Update[0].Object[1]
	if abs(o.X-157.0/310) > 1e-7 || abs(o.Y-154.0/310) > 1e-7 || abs(o.Z-33.0/75) > 1e-7 || o.Divergence != .704833 {
		t.Fatal(o)
	}
}

func TestReservedTrimAndDivergence(t *testing.T) {
	for _, mask := range []int{4, 8} {
		var w writer
		w.put(0, 4)
		w.put(2, 2)
		w.put(0, 2)
		w.put(mask, 5)
		w.put(3, 4)
		b := bits{data: w.buf, end: w.n}
		var m Metadata
		if err := m.trimElement(&b); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	for _, code := range []int{0, 1, 2, 3} {
		var w writer
		w.put(3, 2)
		w.put(code, 2)
		w.put(0, 6)
		w.put(0, 1)
		b := bits{data: w.buf, end: w.n}
		m := Metadata{Objects: 1, Updates: 1}
		m.Update[0].Object[0].Active = true
		err := m.extended(&b)
		switch code {
		case 0:
			if err != nil || m.Update[0].Object[0].Divergence != .500755 {
				t.Fatal(err)
			}
		case 1:
			if !errors.Is(err, ErrUnsupported) {
				t.Fatal(err)
			}
		default:
			if !errors.Is(err, ErrInvalid) {
				t.Fatal(err)
			}
		}
	}
}

func TestOAMDGainAndScreenReference(t *testing.T) {
	var u Update
	for _, code := range []int{0, 14, 15, 63} {
		var w writer
		w.put(2, 2)
		w.put(code, 6)
		w.put(0, 1)
		w.put(7, 5)
		b := bits{data: w.buf, end: w.n}
		o := &u.Object[0]
		o.basic(&b, 1, &u, 0)
		db := 15 - code
		if code >= 15 {
			db--
		}
		if math.Abs(20*math.Log10(float64(o.Gain))-float64(db)) > 1e-5 || o.Priority != 7.0/32 {
			t.Fatal(code, o)
		}
	}
	var w writer
	w.put(7, 3) // previous gain, default priority
	w.put(62, 6)
	w.put(0, 6)
	w.put(15, 5)
	w.put(3, 2)  // distance at infinity
	w.put(11, 4) // zone 5, elevation enabled
	w.put(2, 2)
	w.put(1, 5)
	w.put(15, 5)
	w.put(31, 5)
	w.put(1, 1)
	w.put(7, 3)
	w.put(3, 2)
	w.put(1, 1)
	b := bits{data: w.buf, end: w.n}
	o := &u.Object[1]
	o.basic(&b, 1, &u, 1)
	if err := o.renderInfo(&b, 1, 0); err != nil || b.bad || b.pos != w.n {
		t.Fatal(err)
	}
	if o.Gain != u.Object[0].Gain || o.Zone != 5 || !o.Elevation || !o.Snap || o.Z != -1 || !math.IsInf(float64(o.Distance), 1) || o.ScreenFactor != 1 || o.DepthFactor != 2 || o.Width != 1.0/31 || o.Depth != 15.0/31 || o.Height != 1 {
		t.Fatal(o)
	}
}

func TestNoUpdateBeforeDrain(t *testing.T) {
	r, err := NewRenderer(Binaural, 48000)
	if err != nil {
		t.Fatal(err)
	}
	f := pointFrame(0, 0, 1)
	f.Metadata.Update[0].Start = Samples + 1
	f.PCM[0][0] = 1
	var dst [Samples * 2]float32
	if err := r.Render(f, dst[:]); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Drain(dst[:]); err != nil || n != 2*(taps-1) || dst != [Samples * 2]float32{} {
		t.Fatalf("silent tail length %d: %v", n, err)
	}
	if n, err := r.Drain(dst[:]); err != nil || n != 0 {
		t.Fatal("repeated drain", n, err)
	}
}
