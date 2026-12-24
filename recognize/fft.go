package recognize

import "math"

const (
	fftSize = 2048
	fftBins = fftSize/2 + 1 // 1025
)

var (
	hannWindow2048 [fftSize]float32
	fftBitRev      [fftSize]uint16
	fftCosTable    [fftSize / 2]float64
	fftSinTable    [fftSize / 2]float64
)

func init() {
	// Hann window over 2048 samples with leading and trailing zeros omitted:
	// w[i] = 0.5 * (1 - cos(2*pi*(i+1)/2049)) = sin^2(pi*(i+1)/2049).
	for i := range fftSize {
		s := math.Sin(math.Pi * float64(i+1) / float64(fftSize+1))
		hannWindow2048[i] = float32(s * s)
	}
	const bits = 11 // 2^11 = 2048
	for i := range fftSize {
		var rev uint16
		x := i
		for range bits {
			rev = (rev << 1) | uint16(x&1)
			x >>= 1
		}
		fftBitRev[i] = rev
	}
	for k := range fftSize / 2 {
		angle := -2 * math.Pi * float64(k) / float64(fftSize)
		fftCosTable[k] = math.Cos(angle)
		fftSinTable[k] = math.Sin(angle)
	}
}

// realFFT2048 computes the forward 2048-point DFT of real input x using
// iterative radix-2 Cooley-Tukey FFT and writes the first 1025 scaled power
// bins (re^2 + im^2) / 2^17 into dst.
func realFFT2048(x *[fftSize]float32, re, im *[fftSize]float64, dst *[fftBins]float32) {
	for i := range fftSize {
		r := fftBitRev[i]
		re[r] = float64(x[i])
		im[r] = 0
	}

	for size := 2; size <= fftSize; size <<= 1 {
		half := size >> 1
		step := fftSize / size
		for start := 0; start < fftSize; start += size {
			twIdx := 0
			for j := range half {
				wr := fftCosTable[twIdx]
				wi := fftSinTable[twIdx]
				twIdx += step

				uIdx := start + j
				vIdx := uIdx + half

				vr := re[vIdx]*wr - im[vIdx]*wi
				vi := re[vIdx]*wi + im[vIdx]*wr

				ur := re[uIdx]
				ui := im[uIdx]

				re[uIdx] = ur + vr
				im[uIdx] = ui + vi
				re[vIdx] = ur - vr
				im[vIdx] = ui - vi
			}
		}
	}

	const scale = 1.0 / float64(1<<17)
	const floorVal = float32(1e-10)
	for k := range fftBins {
		p := float32((re[k]*re[k] + im[k]*im[k]) * scale)
		if p < floorVal {
			p = floorVal
		}
		dst[k] = p
	}
}
