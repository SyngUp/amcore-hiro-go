package spatial

import (
	"errors"
	"math"
	"testing"
)

func testPlanes(n int) [][]float32 {
	channels := make([][]float32, n)
	for i := range channels {
		channels[i] = make([]float32, Samples)
	}
	return channels
}

func TestObjectTiming(t *testing.T) {
	for _, dmx := range []int{0, 1, 2, 3, 4} {
		n := 5
		if dmx != 0 && dmx != 3 {
			n = 7
		}
		for ch := range n {
			var d Decoder
			pcm := testPlanes(n)
			lfe := make([]float32, Samples)
			aux := func(seq int) []byte { return testAux(objectPayload(31, 0, 0), jocPayload(dmx, seq, ch)) }
			if f, err := d.DecodePCM(aux(1023), pcm, lfe); err != nil || f != nil {
				t.Fatalf("initial frame %v", err)
			}
			// The second impulse must survive the end-of-stream flush.
			for _, k := range []int{4, Samples - 3} {
				pcm[ch][k] = .5
				lfe[k] = .125
			}
			f, err := d.DecodePCM(aux(1), pcm, lfe)
			if err != nil || f == nil || !f.Discontinuity || f.Metadata.Sequence != 1023 {
				t.Fatalf("counter wrap %v", err)
			}
			f = d.Flush()
			if f == nil || f.Metadata.Sequence != 1 || f.Discontinuity {
				t.Fatal("missing tail")
			}
			for _, k := range []int{4, Samples - 3} {
				if f.PCM[0][k] != .125 {
					t.Fatalf("LFE delayed at %d", k)
				}
				if (dmx == 3 || dmx == 4) && (ch == 3 || ch == 4) {
					// The phase-rotated impulse is anti-symmetric about the LFE
					// impulse, with small low-band corrections.
					if a, b := f.PCM[1][k-1], f.PCM[1][k+1]; a*b > -.08 || math.Abs(float64(a+b)) > .03 {
						t.Fatalf("phase correction: %g %g", a, b)
					}
				} else if math.Abs(float64(f.PCM[1][k])-float64(5*820)/8192) > 1e-5 {
					t.Fatalf("downmix %d, channel %d, sample %d got %v", dmx, ch, k, f.PCM[1][k])
				}
			}
			if d.Flush() != nil {
				t.Fatal("duplicate tail")
			}
		}
	}
}

func TestSurroundPhaseDirection(t *testing.T) {
	// The opposite rotation has the same impulse symmetry and power.
	// A cosine should become a positive sine, including below 375 Hz
	// where the lowest QMF band needs both sides of the spectrum.
	for _, cycles := range []int{4, 12, 32, 320, 640} {
		var d Decoder
		pcm, lfe := testPlanes(5), make([]float32, Samples)
		step := 2 * math.Pi * float64(cycles) / Samples
		for i := range pcm[3] {
			pcm[3][i] = float32(math.Cos(step * float64(i)))
		}
		for seq := range 5 {
			f, err := d.DecodePCM(testAux(objectPayload(31, 0, 0), jocPayload(3, seq, 3)), pcm, lfe)
			if err != nil {
				t.Fatal(err)
			}
			if seq < 4 {
				continue // steady state after filter and matrix warmup
			}
			var noise float64
			for i, v := range f.PCM[1] {
				diff := float64(v) - (5*820.0/4096)*math.Sin(step*float64(i))
				noise += diff * diff
			}
			if rms := math.Sqrt(noise / Samples); rms > .005 {
				t.Errorf("%d Hz: quadrature RMS error %g", cycles*48000/Samples, rms)
			}
		}
	}
}

func TestSpliceAndFailedPacket(t *testing.T) {
	var d Decoder
	pcm := testPlanes(5)
	lfe := make([]float32, Samples)
	push := func(seq int) *Frame {
		t.Helper()
		f, err := d.DecodePCM(testAux(objectPayload(seq, 31, 0), jocPayload(0, seq, 0)), pcm, lfe)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	lfe[Samples-1] = .5
	push(5)
	clear(lfe)
	if _, err := d.DecodePCM(nil, pcm, lfe); !errors.Is(err, ErrNoJOC) {
		t.Fatal(err)
	}
	if _, err := d.DecodePCM(testAux(objectPayload(1, 0, 0), jocPayload(1, 6, 0)), pcm, lfe); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if f := push(6); f.Metadata.Sequence != 5 || f.PCM[0][Samples-1] != .5 {
		t.Fatal("lost queued unit on error")
	}
	pcm[0][0] = .5
	f := push(0)
	if f.Metadata.Sequence != 6 || f.Discontinuity || f.PCM[1] != [Samples]float32{} {
		t.Fatal("splice leaked future samples")
	}
	clear(pcm[0])
	if f := push(1); !f.Discontinuity || f.Metadata.Sequence != 0 {
		t.Fatal("splice not signalled")
	}
	d.Reset()
	if push(2) != nil {
		t.Fatal("pending samples survived reset")
	}
	if f := d.Flush(); f.PCM[1] != [Samples]float32{} || !f.Discontinuity {
		t.Fatal("filter history survived reset")
	}
}

func TestDataPoints(t *testing.T) {
	var prev matrix
	var p [2]matrix
	prev[0][0] = 1
	p[0][0][0], p[1][0][0] = 2, 4
	for _, tt := range []struct {
		r    Row
		ts   int
		want float32
	}{
		{Row{Points: 1}, 11, 1.5}, {Row{Points: 1}, 23, 2},
		{Row{Points: 2}, 5, 1.5}, {Row{Points: 2}, 11, 2}, {Row{Points: 2}, 17, 3}, {Row{Points: 2}, 23, 4},
		{Row{Points: 1, Steep: true, Offset: [2]int{6}}, 4, 1},
		{Row{Points: 1, Steep: true, Offset: [2]int{6}}, 5, 2},
		{Row{Points: 2, Steep: true, Offset: [2]int{6, 12}}, 6, 2},
		{Row{Points: 2, Steep: true, Offset: [2]int{6, 12}}, 10, 2},
		{Row{Points: 2, Steep: true, Offset: [2]int{6, 12}}, 11, 4},
	} {
		a, b, tau := coefficients(&tt.r, tt.ts, &prev, &p)
		v := a[0][0]
		if b != nil {
			v += (b[0][0] - v) * tau
		}
		if v != tt.want {
			t.Errorf("slot %d: got %f want %f", tt.ts, v, tt.want)
		}
	}
}

func TestSteepFirstAndLastSlot(t *testing.T) {
	// One dense row, two data points at the outermost coded positions.
	var w writer
	w.put(0, 12)
	w.put(128, 8)
	w.put(1, 10)
	w.put(0b10000011, 8)
	w.put(0, 5)
	w.put(23, 5)
	for value := 1; value <= 2; value++ {
		for range 5 {
			w.symbol(denseCoarse, value)
		}
	}
	var m Metadata
	var p parameters
	if err := parseMetadata(testAux(objectPayload(0, 0, 0), w.buf), &m, &p); err != nil {
		t.Fatal(err)
	}
	if m.Row[0].Offset != [2]int{1, 24} {
		t.Fatal(m.Row[0])
	}
	for ts := range slots {
		want := float32(820.0 / 4096)
		if ts == slots-1 {
			want *= 2
		}
		a, b, _ := coefficients(&m.Row[0], ts, &matrix{}, &p[0])
		if a[0][0] != want || b != nil {
			t.Fatalf("coded slot %d: %g, want %g", ts, a[0][0], want)
		}
	}
}

func TestSteadyDecoderAllocations(t *testing.T) {
	var d Decoder
	pcm := testPlanes(5)
	lfe := make([]float32, Samples)
	aux := testAux(objectPayload(0, 0, 0), jocPayload(3, 1, 4))
	if n := testing.AllocsPerRun(10, func() {
		if _, err := d.DecodePCM(aux, pcm, lfe); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("got %v allocations per frame", n)
	}
}
