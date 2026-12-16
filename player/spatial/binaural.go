package spatial

import (
	_ "embed"
	"encoding/binary"
	"io"
	"math"
	"sync"
)

const (
	taps       = 256
	partitions = taps / subbands
	earDelay   = 108 // nominal frontal arrival, preserving interaural delay
)

//go:embed hrir/d2.f32
var impulseData []byte

// Indices into WAVE-order 7.1.4. The LFE does not represent a direction.
var virtualSpeakers = [...]int{0, 1, 2, 4, 5, 6, 7, 8, 9, 10, 11}

type filterBank [len(virtualSpeakers)][2][partitions][subbands + 1]complex64

var impulses = sync.OnceValue(func() *filterBank {
	if len(impulseData) != len(virtualSpeakers)*2*taps*4 {
		panic("spatial: invalid embedded HRIR dimensions")
	}
	h := new(filterBank)
	at := 0
	for ch := range h {
		for ear := range h[ch] {
			for p := range partitions {
				var f spectrum
				for i := range subbands {
					f[i] = complex(math.Float32frombits(binary.LittleEndian.Uint32(impulseData[at:])), 0)
					at += 4
				}
				f.transform()
				copy(h[ch][ear][p][:], f[:])
			}
		}
	}
	return h
})

type binaural struct {
	h       *filterBank
	virtual [Samples * maxSpeakers]float32
	hist    [len(virtualSpeakers)][partitions][subbands + 1]complex64
	overlap [2]block
	pos     int
	lfe     [earDelay]float32
	lfePos  int
}

func newBinaural() *binaural { return &binaural{h: impulses()} }
func (b *binaural) reset()   { *b = binaural{h: b.h} }

// Uniform partitioned convolution. Share each input transform across both
// ears, accumulate the positive half spectrum, and transform once per ear.
func (b *binaural) process(src, dst []float32) {
	for len(dst) >= subbands*2 {
		var sum [2]spectrum
		for ch, index := range virtualSpeakers {
			var f spectrum
			for j := range subbands {
				f[j] = complex(src[j*maxSpeakers+index], 0)
			}
			f.transform()
			copy(b.hist[ch][b.pos][:], f[:])
			for part := range partitions {
				x := &b.hist[ch][(b.pos+partitions-part)%partitions]
				for ear := range 2 {
					h := &b.h[ch][ear][part]
					for k, v := range x {
						sum[ear][k] += v * h[k]
					}
				}
			}
		}
		b.pos = (b.pos + 1) % partitions
		for ear := range 2 {
			f := &sum[ear]
			for k := 1; k < subbands; k++ {
				v := f[k]
				f[k] = complex(real(v), -imag(v))
				f[fftSize-k] = v
			}
			f.transform()
			for j := range subbands {
				dst[2*j+ear] = real(f[j])/fftSize + b.overlap[ear][j]
				b.overlap[ear][j] = real(f[j+subbands]) / fftSize
			}
		}
		for j := range subbands {
			// LFE is already low-passed. Center it and delay it to match the
			// virtual center. Leave headroom for summing correlated directions.
			low := b.lfe[b.lfePos] * .5
			b.lfe[b.lfePos] = src[j*maxSpeakers+3]
			b.lfePos = (b.lfePos + 1) % earDelay
			dst[j*2] = (dst[j*2] + low) * .70710678
			dst[j*2+1] = (dst[j*2+1] + low) * .70710678
		}
		src = src[subbands*maxSpeakers:]
		dst = dst[subbands*2:]
	}
}

// Drain writes the unclipped convolution tail to dst after the final Render.
// It returns the number of interleaved float values, not frame count.
// Speaker layouts have no tail. Repeated calls return zero.
func (r *Renderer) Drain(dst []float32) (int, error) {
	// A first update scheduled past EOF still accounts for the latency
	// of the silent input already processed by the headphone filter bank.
	if r.ears == nil || !r.started && r.count == 0 {
		return 0, nil
	}
	const n = 2 * (taps - 1)
	if len(dst) < n {
		return 0, io.ErrShortBuffer
	}
	var tail [2 * taps]float32
	clear(r.ears.virtual[:taps*maxSpeakers])
	r.ears.process(r.ears.virtual[:taps*maxSpeakers], tail[:])
	copy(dst, tail[:n])
	r.Reset()
	return n, nil
}
