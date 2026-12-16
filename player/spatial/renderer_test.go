package spatial

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	mathbits "math/bits"
	"testing"
)

func pointFrame(x, y, z float32) *Frame {
	f := new(Frame)
	f.Metadata = Metadata{LFE: -1, Objects: 1, Updates: 1, Dynamic: 1}
	f.Metadata.Update[0].Object[0] = Object{Active: true, Gain: 1, X: x, Y: y, Z: z, Elevation: true}
	return f
}

func TestPanning(t *testing.T) {
	for _, l := range []Layout{Surround51, Surround71, Surround512, Surround714} {
		r, err := NewRenderer(l, 48000)
		if err != nil {
			t.Fatal(err)
		}
		if mathbits.OnesCount32(l.ChannelMask()) != l.Channels() {
			t.Fatal(l)
		}
		for i, label := range l.Speakers() {
			if label == "LFE" {
				continue
			}
			p := anchors[label]
			o := Object{Active: true, Gain: 1, X: p.x, Y: p.y, Z: p.z, Elevation: true}
			g := r.pan(&Metadata{LFE: -1}, 0, o)
			if g[i] != 1 {
				t.Errorf("%s %s went to %v", l, label, g)
			}
		}
		for i := range 101 {
			o := Object{Active: true, Gain: .8, X: float32(i) / 100, Y: float32(i%33) / 32, Z: float32(i%18) / 17, Elevation: true}
			g := r.pan(&Metadata{LFE: -1}, 0, o)
			power := float32(0)
			for _, v := range g {
				power += v * v
			}
			if math.Abs(float64(power)-.64) > 1e-6 || g[3] != 0 {
				t.Fatalf("%s %v %v", l, power, g)
			}
		}
		f := pointFrame(0, 1, 1)
		f.Metadata.LFE = 0
		f.PCM[0][17] = 1
		out := make([]float32, Samples*l.Channels())
		if err := r.Render(f, out); err != nil {
			t.Fatal(err)
		}
		for k, x := range out {
			if (x != 0) != (k == 17*l.Channels()+3) {
				t.Fatal("LFE leakage")
			}
		}
	}
	if Surround512.ChannelMask() == Surround71.ChannelMask() {
		t.Fatal("height lost")
	}
}

func TestRenderZonesAndBed(t *testing.T) {
	r, _ := NewRenderer(Surround714, 48000)
	m := Metadata{LFE: -1}
	o := Object{Active: true, Gain: 1, X: 0, Y: 1, Z: 1, Elevation: false}
	if g := r.pan(&m, 0, o); g[4] != 1 {
		t.Fatal(g)
	}
	o.Zone = 4
	if g := r.pan(&m, 0, o); g[0] != 1 {
		t.Fatal(g)
	}
	o.Zone = 0
	o.Width = 1
	o.Height = 1
	o.Elevation = true
	if g := r.pan(&m, 0, o); g[11] == 0 || g[10] == 0 || g[4] == 0 {
		t.Fatal(g)
	}
	m.Beds = 1
	m.Bed[0] = "R"
	if g := r.pan(&m, 0, o); g[1] != 1 {
		t.Fatal(g)
	}
}

func TestRampTimingAndDeferredUpdate(t *testing.T) {
	r, _ := NewRenderer(Surround714, 48000)
	f := pointFrame(0, 0, 0)
	for i := range f.PCM[0] {
		f.PCM[0][i] = 1
	}
	f.Metadata.Updates = 2
	u := &f.Metadata.Update[1]
	*u = f.Metadata.Update[0]
	u.Start = Samples - 4
	u.Ramp = 8
	u.Object[0].X = 1
	out := make([]float32, Samples*12)
	if err := r.Render(f, out); err != nil {
		t.Fatal(err)
	}
	if out[(Samples-5)*12] != 1 || out[(Samples-1)*12+1] != .5 {
		t.Fatalf("ramp started at the wrong sample")
	}
	f.Metadata.Updates = 1
	f.Metadata.Update[0].Start = Samples + 8
	if err := r.Render(f, out); err != nil {
		t.Fatal(err)
	}
	if out[1] != .625 || out[3*12+1] != 1 || out[12*40] != 0 {
		t.Fatal("ramp did not cross boundary")
	}
	f.Metadata.Update[0].Start = 500
	if err := r.Render(f, out); err != nil {
		t.Fatal(err)
	}
	if out[7*12+1] != 1 || out[8*12] != 1 {
		t.Fatal("deferred update lost")
	}
}

func TestPartitionedConvolution(t *testing.T) {
	// A pulse in the very last sample forces the FIR and overlap storage
	// across both a partition and an access unit boundary.
	r, err := NewRenderer(Binaural, 48000)
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]float32, Samples*2)
	for k, ch := range virtualSpeakers {
		r.Reset()
		p := anchors[r.labels[ch]]
		f := pointFrame(p.x, p.y, p.z)
		f.PCM[0][Samples-1] = 1
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
		last := [2]float32{dst[len(dst)-2], dst[len(dst)-1]}
		if _, err := r.Drain(dst[:2]); !errors.Is(err, io.ErrShortBuffer) {
			t.Fatal(err)
		}
		if n, err := r.Drain(dst); err != nil || n != 510 {
			t.Fatal(n, err)
		}
		for ear := range 2 {
			for j := range taps {
				idx := ((k*2+ear)*taps + j) * 4
				want := math.Float32frombits(binary.LittleEndian.Uint32(impulseData[idx:])) * .70710678
				got := last[ear]
				if j > 0 {
					got = dst[2*(j-1)+ear]
				}
				if abs(got-want) > 2e-7 {
					t.Fatalf("speaker %d ear %d tap %d: %g want %g", ch, ear, j, got, want)
				}
			}
		}
		if n, err := r.Drain(dst); err != nil || n != 0 {
			t.Fatal("second drain", n, err)
		}
	}
}

func TestHeadTrackingAndEarDelay(t *testing.T) {
	r, _ := NewRenderer(Binaural, 48000)
	dst := make([]float32, Samples*2)
	f := pointFrame(.5, 0, 0)
	f.PCM[0][0] = 1
	for _, yaw := range []float64{90, -90} {
		r.Reset()
		if err := r.SetOrientation(Orientation{Yaw: yaw}); err != nil {
			t.Fatal(err)
		}
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
		var peak, time [2]int
		var power [2]float32
		for i, x := range dst {
			ear := i % 2
			power[ear] += x * x
			if abs(x) > abs(dst[peak[ear]]) {
				peak[ear] = i
				time[ear] = i / 2
			}
		}
		if (yaw > 0) != (power[0] > power[1]) || (yaw > 0) != (time[0] < time[1]) {
			t.Fatalf("yaw %f: energy %v peak %v", yaw, power, time)
		}
	}
	r.Reset()
	f.Metadata.LFE = 0
	if err := r.Render(f, dst); err != nil {
		t.Fatal(err)
	}
	if dst[earDelay*2] != dst[earDelay*2+1] || dst[earDelay*2] < .3 {
		t.Fatal("LFE not centered")
	}
	if _, err := NewRenderer(Binaural, 44100); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := r.SetOrientation(Orientation{Pitch: math.NaN()}); err == nil {
		t.Fatal("accepted NaN")
	}
}

func TestRendererAllocations(t *testing.T) {
	for _, layout := range []Layout{Binaural, Surround714} {
		r, _ := NewRenderer(layout, 48000)
		f := pointFrame(.1, .2, .3)
		dst := make([]float32, Samples*layout.Channels())
		if n := testing.AllocsPerRun(20, func() {
			if err := r.Render(f, dst); err != nil {
				t.Fatal(err)
			}
		}); n != 0 {
			t.Fatalf("%s: %g allocations", layout, n)
		}
	}
}

func TestHeadTrackingImmediateResponseOnDeferredUpdate(t *testing.T) {
	r, _ := NewRenderer(Binaural, 48000)
	dst := make([]float32, Samples*2)

	// Frame 1 establishes a front-center continuous tone (0.5, 0, 0) and queues
	// a deferred update past the end of Frame 2.
	f1 := pointFrame(.5, 0, 0)
	for i := range f1.PCM[0] {
		f1.PCM[0][i] = float32(math.Sin(2 * math.Pi * 1000 * float64(i) / 48000))
	}
	if err := r.Render(f1, dst); err != nil {
		t.Fatal(err)
	}

	// Frame 2 has only a deferred update starting at Samples+500 (none in Frame 2),
	// while the listener turns 90 deg right before Frame 2 renders.
	f2 := pointFrame(.5, 0, 0)
	f2.Metadata.Update[0].Start = Samples + 500
	for i := range f2.PCM[0] {
		f2.PCM[0][i] = float32(math.Sin(2 * math.Pi * 1000 * float64(i) / 48000))
	}
	if err := r.SetOrientation(Orientation{Yaw: 90}); err != nil {
		t.Fatal(err)
	}
	if err := r.Render(f2, dst); err != nil {
		t.Fatal(err)
	}

	// Turning right moves a front-locked source to the left ear (channel 0)
	// within the second half of Frame 2 even without an OAMD update in Frame 2.
	var powerL, powerR float64
	for i := Samples / 2; i < Samples; i++ {
		l, rr := float64(dst[i*2]), float64(dst[i*2+1])
		powerL += l * l
		powerR += rr * rr
	}
	if powerL <= powerR*1.5 {
		t.Fatalf("expected immediate left-ear dominance after yaw=+90, got L=%.4f R=%.4f", powerL, powerR)
	}
}

func TestListenerDynamicSource(t *testing.T) {
	var l Listener
	yaw := 0.0
	l.SetSource(func() Orientation { return Orientation{Yaw: yaw} })
	if got := l.current(); got != (rotation{}) {
		t.Fatalf("zero yaw rotation = %+v, want zero", got)
	}
	yaw = 45
	if got := l.current(); got == (rotation{}) {
		t.Fatal("expected non-zero rotation after source yaw=45")
	}
	// Non-finite source values fall back cleanly to fixed orientation.
	yaw = math.NaN()
	if got := l.current(); got != (rotation{}) {
		t.Fatalf("NaN source should fall back to fixed pose, got %+v", got)
	}
	// SetOrientation clears the dynamic source.
	if err := l.SetOrientation(Orientation{Yaw: -30}); err != nil {
		t.Fatal(err)
	}
	yaw = 90
	want := rotation{}
	_ = want.set(Orientation{Yaw: -30})
	if got := l.current(); got != want {
		t.Fatalf("after SetOrientation got %+v, want %+v", got, want)
	}
}
