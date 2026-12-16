package spatial

import (
	"math"
	"math/cmplx"
	"testing"
)

func TestQMFIdentity(t *testing.T) {
	for _, at := range []int{0, 1, 31, 63} {
		var a analysis
		var s synthesis
		var q bands
		var input, output block
		input[at] = 1
		var peak, noise float64
		for n := range 20 {
			a.process(&input, &q)
			if n == 0 {
				j := float64(subbands - 1 - at)
				for k, v := range q {
					// Independent literal clause 7.2 analysis.
					want := complex(float64(prototype[int(j)]), 0) * cmplx.Exp(complex(0, math.Pi*(float64(k)+.5)*(j-.5)/subbands))
					if cmplx.Abs(complex128(v)-want) > 1e-8 {
						t.Fatalf("bin %d: %v want %v", k, v, want)
					}
				}
			}
			s.process(&q, &output)
			for j, x := range output {
				if n*subbands+j == at+qmfDelay {
					peak = float64(x)
				} else {
					noise += float64(x * x)
				}
			}
			input = block{}
		}
		if math.Abs(peak-1) > .00001 || noise > 2e-7 {
			t.Fatalf("impulse %d peak %g noise %g", at, peak, noise)
		}
	}
}
