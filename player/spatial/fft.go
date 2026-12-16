package spatial

import (
	"math"
	mathbits "math/bits"
)

// The modulated 64-band QMF and a 64-sample convolution partition both
// reduce to the same 128-point complex transform. Use a positive exponent
// throughout. The inverse conjugates its input and scales by 1/128.
const fftSize = 2 * subbands

type spectrum [fftSize]complex64

var roots, reverse = func() ([fftSize / 2]complex64, [fftSize]int) {
	var roots [fftSize / 2]complex64
	var reverse [fftSize]int
	for i := range roots {
		roots[i] = phasor(2 * math.Pi * float64(i) / fftSize)
	}
	for i := range reverse {
		reverse[i] = int(mathbits.Reverse8(uint8(i)) >> 1)
	}
	return roots, reverse
}()

func phasor(a float64) complex64 {
	s, c := math.Sincos(a)
	return complex(float32(c), float32(s))
}

func (x *spectrum) transform() {
	for i, j := range reverse {
		if i < j {
			x[i], x[j] = x[j], x[i]
		}
	}
	for half := 1; half < fftSize; half *= 2 {
		stride := fftSize / (2 * half)
		for base := 0; base < fftSize; base += 2 * half {
			for i := range half {
				a, b := x[base+i], x[base+i+half]*roots[i*stride]
				x[base+i], x[base+i+half] = a+b, a-b
			}
		}
	}
}
