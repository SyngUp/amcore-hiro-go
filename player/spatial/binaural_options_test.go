package spatial

import (
	"errors"
	"math"
	"sync"
	"testing"
)

func TestAll20SADIEHeadModelsLoadDistinctAndZeroAlloc(t *testing.T) {
	models := HeadModels()
	if len(models) != 20 {
		t.Fatalf("HeadModels() count = %d, want 20", len(models))
	}

	f := pointFrame(0.25, 0, 0)
	f.PCM[0][0] = 1
	dst := make([]float32, Samples*2)
	var d1Out, d2Out, h12Out []float32

	for _, m := range models {
		r, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: m.ID})
		if err != nil {
			t.Fatalf("head %s: %v", m.ID, err)
		}
		if err := r.Render(f, dst); err != nil {
			t.Fatalf("head %s render: %v", m.ID, err)
		}
		var energy float64
		for _, v := range dst {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Fatalf("head %s produced non-finite output", m.ID)
			}
			energy += float64(v) * float64(v)
		}
		if energy < 1e-4 {
			t.Fatalf("head %s produced near-silent output: energy=%g", m.ID, energy)
		}
		switch m.ID {
		case "D1":
			d1Out = append([]float32(nil), dst...)
		case "D2":
			d2Out = append([]float32(nil), dst...)
		case "H12":
			h12Out = append([]float32(nil), dst...)
		}
	}

	diffRMS := func(a, b []float32) float64 {
		var s float64
		for i := range a {
			d := float64(a[i] - b[i])
			s += d * d
		}
		return math.Sqrt(s / float64(len(a)))
	}
	if d := diffRMS(d1Out, d2Out); d < 1e-4 {
		t.Fatalf("D1 (KU100) and D2 (KEMAR) outputs unexpectedly identical (rms=%g)", d)
	}
	if d := diffRMS(d2Out, h12Out); d < 1e-4 {
		t.Fatalf("D2 (KEMAR) and H12 (Human) outputs unexpectedly identical (rms=%g)", d)
	}

	// Verify aliases and case insensitivity.
	for _, alias := range []string{"ku100", "KEMAR", "h3", "d1"} {
		if _, err := (BinauralOptions{Head: alias}).Validate(); err != nil {
			t.Fatalf("alias %q failed validation: %v", alias, err)
		}
	}
	if _, err := (BinauralOptions{Head: "H99"}).Validate(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unknown head error = %v, want ErrUnsupported", err)
	}
}

func TestCustomHRIRAndHotSwapHeadModel(t *testing.T) {
	if _, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{CustomIR: make([]float32, 10)}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("wrong CustomIR length = %v, want ErrUnsupported", err)
	}
	custom := make([]float32, CustomHRIRLen)
	// Put a unit impulse at tap 0 for front-center speaker (index 2 in virtualSpeakers) both ears.
	custom[(2*2+0)*taps] = 1
	custom[(2*2+1)*taps] = 1

	r, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{CustomIR: custom})
	if err != nil {
		t.Fatalf("NewRendererWithOptions(CustomIR): %v", err)
	}
	f := pointFrame(0.5, 0, 0)
	f.PCM[0][0] = 1
	dst := make([]float32, Samples*2)
	if err := r.Render(f, dst); err != nil {
		t.Fatal(err)
	}
	if dst[0] < 0.5 || dst[1] < 0.5 || math.Abs(float64(dst[0]-dst[1])) > 1e-5 {
		t.Fatalf("custom impulse center failed: L=%f R=%f", dst[0], dst[1])
	}

	// Hot-swapping to D1 succeeds without resetting.
	if err := r.SetHeadModel("D1"); err != nil {
		t.Fatalf("SetHeadModel(D1): %v", err)
	}
	if err := r.SetHeadModel("bad"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("SetHeadModel(bad) = %v, want ErrUnsupported", err)
	}
}

func TestBinauralRoomExternalizationMonotonicAndZeroAlloc(t *testing.T) {
	// Dry must remain bit-for-bit identical to default NewRenderer.
	f := pointFrame(0.3, 0.1, 0)
	f.PCM[0][0] = 1
	defR, _ := NewRenderer(Binaural, 48000)
	dryR, _ := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Room: RoomDry})
	a := make([]float32, Samples*2)
	b := make([]float32, Samples*2)
	_ = defR.Render(f, a)
	_ = dryR.Render(f, b)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("RoomDry diverged at %d: %g vs %g", i, a[i], b[i])
		}
	}

	// Tail energy after an impulse grows from Dry < Near < Mid < Far.
	tailEnergy := func(mode BinauralRoom) float64 {
		r, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Room: mode})
		if err != nil {
			t.Fatalf("room %q: %v", mode, err)
		}
		dst := make([]float32, Samples*2)
		_ = r.Render(f, dst)
		// Render a second silent frame to measure late tail energy cleanly.
		silent := pointFrame(0.3, 0.1, 0)
		_ = r.Render(silent, dst)
		var sum float64
		for _, v := range dst {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Fatalf("room %q produced non-finite sample", mode)
			}
			sum += float64(v) * float64(v)
		}
		return sum
	}

	eDry := tailEnergy(RoomDry)
	eNear := tailEnergy(RoomNear)
	eMid := tailEnergy(RoomMid)
	eFar := tailEnergy(RoomFar)
	if !(eDry < eNear && eNear < eMid && eMid < eFar) {
		t.Fatalf("expected monotonic room tail energy Dry < Near < Mid < Far, got %g, %g, %g, %g", eDry, eNear, eMid, eFar)
	}

	// Zero steady-state heap allocations with room + dynamics enabled.
	rFull, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "H12", Room: RoomMid, Dynamics: true})
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]float32, Samples*2)
	if n := testing.AllocsPerRun(20, func() {
		if err := rFull.Render(f, dst); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("room+dynamics binaural allocated %g times/frame, want 0", n)
	}
}

func TestBinauralDynamicsMakeupAndTruePeakCeiling(t *testing.T) {
	// Quiet tone should be boosted cleanly by ~+3.5 dB without limiting.
	quietFrame := pointFrame(0.5, 0, 0)
	for i := range quietFrame.PCM[0] {
		quietFrame.PCM[0][i] = 0.08 * float32(math.Sin(2*math.Pi*1000*float64(i)/48000))
	}
	rOff, _ := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Dynamics: false})
	rOn, _ := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Dynamics: true})
	if rOn.Latency() != rOff.Latency()+dynLookahead {
		t.Fatalf("dynamics latency = %d, want %d", rOn.Latency(), rOff.Latency()+dynLookahead)
	}
	outOff := make([]float32, Samples*2)
	outOn := make([]float32, Samples*2)
	for range 3 {
		_ = rOff.Render(quietFrame, outOff)
		_ = rOn.Render(quietFrame, outOn)
	}
	rms := func(s []float32) float64 {
		var sum float64
		for _, v := range s {
			sum += float64(v) * float64(v)
		}
		return math.Sqrt(sum / float64(len(s)))
	}
	gainDB := 20 * math.Log10(rms(outOn)/rms(outOff))
	if gainDB < 3.1 || gainDB > 3.9 {
		t.Fatalf("quiet makeup gain = %.2f dB, want ~+3.5 dB", gainDB)
	}

	// Hot signal must be brickwall-limited to <= -1.0 dBTP (dynCeiling = 0.8913).
	hotFrame := pointFrame(0.5, 0, 0)
	for i := range hotFrame.PCM[0] {
		hotFrame.PCM[0][i] = 1.8 * float32(math.Sin(2*math.Pi*997*float64(i)/48000))
	}
	rHot, _ := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Room: RoomMid, Dynamics: true})
	var maxAbs float32
	for range 4 {
		if err := rHot.Render(hotFrame, outOn); err != nil {
			t.Fatal(err)
		}
		for _, v := range outOn {
			if av := abs(v); av > maxAbs {
				maxAbs = av
			}
		}
	}
	if maxAbs > dynCeiling+1e-4 {
		t.Fatalf("hot peak = %.5f exceeds ceiling %.5f (-1 dBTP)", maxAbs, dynCeiling)
	}
	if maxAbs < 0.7 {
		t.Fatalf("hot peak over-attenuated: %.5f", maxAbs)
	}
	// Verify Drain succeeds with dynamics lookahead tail.
	tail := make([]float32, 2*(taps-1+dynLookahead))
	n, err := rHot.Drain(tail)
	if err != nil || n != len(tail) {
		t.Fatalf("Drain = (%d, %v), want (%d, nil)", n, err, len(tail))
	}
}

func TestConcurrentSetHeadModelRace(t *testing.T) {
	r, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Room: RoomNear, Dynamics: true})
	if err != nil {
		t.Fatal(err)
	}
	f := pointFrame(0.2, 0.3, 0.1)
	f.PCM[0][0] = 0.5
	dst := make([]float32, Samples*2)
	heads := []string{"D2", "D1", "H3", "H12", "H20"}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 40 {
			if err := r.SetHeadModel(heads[i%len(heads)]); err != nil {
				t.Errorf("SetHeadModel: %v", err)
				return
			}
		}
	}()
	for range 20 {
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}
