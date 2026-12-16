package spatial

import "math"

// ETSI TS 103 420 clauses 7.2-7.4. Factor the half-bin offsets out of
// both modulation matrices so a positive-exponent FFT handles the k*j term.
type bands [subbands]complex64
type block [subbands]float32
type analysis struct{ history [640]float32 }
type synthesis struct{ overlap [640]float32 }

var modulation = func() (t struct{ pre, analysis, synthesis spectrum }) {
	for i := range fftSize {
		t.pre[i] = phasor(math.Pi * float64(i) / fftSize)
		t.analysis[i] = phasor(-math.Pi * (float64(i) + .5) / fftSize)
		// Use the equation in 7.3, j-2n+1/2. Pseudocode 14 disagrees
		// with the equation and does not reconstruct an input impulse.
		t.synthesis[i] = -phasor(math.Pi*(float64(i)+.5)/fftSize) / subbands
	}
	return t
}()

func (a *analysis) process(x *block, dst *bands) {
	h := &a.history
	copy(h[subbands:], h[:])
	for i, v := range x {
		h[subbands-1-i] = v
	}
	var f spectrum
	for j := range f {
		v := h[j] * prototype[j]
		for k := j + fftSize; k < len(h); k += fftSize {
			v += h[k] * prototype[k]
		}
		f[j] = complex(v, 0) * modulation.pre[j]
	}
	f.transform()
	for k := range dst {
		dst[k] = f[k] * modulation.analysis[k]
	}
}

func (s *synthesis) process(x *bands, dst *block) {
	var f spectrum
	for k, v := range x {
		f[k] = v * modulation.pre[k]
	}
	f.transform()
	var time [fftSize]float32
	for j, v := range f {
		time[j] = real(v * modulation.synthesis[j])
	}
	// Scatter the two halves into alternating overlap blocks instead of
	// retaining ten entire inverse transforms (pseudocode 15-17).
	for p := 0; p < len(s.overlap); p += fftSize {
		for i, v := range time {
			s.overlap[p+i] += v * prototype[p+i]
		}
	}
	copy(dst[:], s.overlap[:])
	copy(s.overlap[:], s.overlap[subbands:])
	clear(s.overlap[len(s.overlap)-subbands:])
}

const (
	qmfDelay   = 577
	phaseSlots = 10
	// Keep the same time base when a mix does not request phase rotation.
	pipelineDelay = phaseSlots*subbands + qmfDelay
)

type phaseFilter struct{ low [21]complex64 }

// TS 103 420 table 47 identifies phase-shifted surrounds but does not
// specify a low-band correction filter. The symmetric FIR coefficients below
// are from joc-core, scaled by 2 and folded about tap 10. See NOTICE.md.
var phaseTaps = [11]complex64{
	0.00279920804 - 0.00124851009i,
	0.00767830154 - 0.00384693732i,
	0.0150252851 - 0.00853092968i,
	0.0248387475 - 0.0163366161i,
	0.0367348567 - 0.0286544021i,
	0.0499403253 - 0.0475197211i,
	0.0633580163 - 0.075144656i,
	0.0757000074 - 0.111551389i,
	0.0856682509 - 0.151365533i,
	0.0921512321 - 0.183449447i,
	0.094400242 - 1.19587481i,
}

// The DC subband straddles positive and negative frequencies. Its phase
// correction needs the undelayed sample as well as ten slots of history on
// either side. Other subbands only require a -90 degree rotation.
func (p *phaseFilter) rotate(delayed *bands, current complex64) {
	copy(p.low[:], p.low[1:])
	p.low[20] = current
	y := p.low[10] * phaseTaps[10]
	for i := range 10 {
		y += (p.low[i] + p.low[20-i]) * phaseTaps[i]
	}
	delayed[0] = y
	for i := 1; i < subbands; i++ {
		v := delayed[i]
		delayed[i] = complex(imag(v), -real(v))
	}
}
