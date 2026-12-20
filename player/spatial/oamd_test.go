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
	for _, mask := range []int{2, 4} {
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

func TestOAMDFlagArrayBitOrder(t *testing.T) {
	// Real 4-byte Dolby Atmos custom trim element (discard=0, warp=0, mode=2):
	// cfg[0]=default, cfg[1]=custom with trim_balance_presence=0b00110
	// (surround=-4.5 dB, height=-6.0 dB), cfg[2..8]=default, per_obj=false,
	// 1 zero padding bit. Reversing the presence mask misreads 0b00110 as 9
	// bits (height + balance) instead of 8 bits and truncates cfg[8].
	trimPayload := []byte{0x05, 0x0c, 0xf1, 0xfc}
	tb := bits{data: trimPayload, pos: 1, end: len(trimPayload) * 8} // skip discard bit
	var tm Metadata
	if err := tm.trimElement(&tb); err != nil {
		t.Fatalf("trimElement real custom payload: %v", err)
	}
	if err := oamdPadding(&tb); err != nil {
		t.Fatalf("trimElement padding: %v", err)
	}
	if tm.Trim.Mode != 2 || !tm.Trim.Config[0].Default || !tm.Trim.Config[8].Default {
		t.Fatalf("unexpected trim header/defaults: %+v", tm.Trim)
	}
	wantCfg1 := TrimConfig{SurroundDB: -4.5, HeightDB: -6}
	if tm.Trim.Config[1] != wantCfg1 {
		t.Fatalf("trim cfg[1] = %+v, want %+v", tm.Trim.Config[1], wantCfg1)
	}

	// obj_basic_info[1] (gain) is bit 0; obj_basic_info[0] (priority) is bit 1.
	var bw writer
	bw.put(0b01, 2) // gain only
	bw.put(1, 2)    // gain = -inf (0)
	bb := bits{data: bw.buf, end: bw.n}
	var u Update
	o := Object{Active: true, Gain: 1, Priority: 0.75}
	o.basic(&bb, 3, &u, 0)
	if bb.bad || bb.pos != bb.end || o.Gain != 0 || o.Priority != 0.75 {
		t.Fatalf("obj_basic_info gain-only: pos=%d/%d bad=%v o=%+v", bb.pos, bb.end, bb.bad, o)
	}

	// ext_prec_pos_presence[2] (X) is bit 0; ext_prec_pos_presence[0] (Z) is bit 2.
	var ew writer
	ew.put(0, 1)     // no divergence
	ew.put(1, 1)     // ext_prec_pos_block
	ew.put(1, 1)     // b_ext_prec_pos
	ew.put(0b001, 3) // X only (+1/310)
	ew.put(0, 2)     // delta +1
	eb := bits{data: ew.buf, end: ew.n}
	em := Metadata{Objects: 1, Dynamic: 1, Updates: 1}
	em.Update[0].Object[0] = Object{Active: true, X: 0.5, Y: 0.5, Z: 0}
	if err := em.extended(&eb); err != nil {
		t.Fatalf("extended X-only: %v", err)
	}
	gotObj := em.Update[0].Object[0]
	if abs(gotObj.X-(0.5+1.0/310)) > 1e-7 || gotObj.Y != 0.5 || gotObj.Z != 0 {
		t.Fatalf("extended X-only got (%g,%g,%g), want (%g,0.5,0)", gotObj.X, gotObj.Y, gotObj.Z, 0.5+1.0/310)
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
