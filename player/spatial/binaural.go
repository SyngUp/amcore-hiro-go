package spatial

import (
	"io"
	"sync/atomic"
)

const (
	taps       = 256
	partitions = taps / subbands
	earDelay   = 108 // nominal frontal arrival, preserving interaural delay
)

// Indices into WAVE-order 7.1.4. The LFE does not represent a direction.
var virtualSpeakers = [...]int{0, 1, 2, 4, 5, 6, 7, 8, 9, 10, 11}

type filterBank [len(virtualSpeakers)][2][partitions][subbands + 1]complex64

type binaural struct {
	h       atomic.Pointer[filterBank]
	room    *binauralRoom
	dyn     *binauralDynamics
	virtual [Samples * maxSpeakers]float32
	hist    [len(virtualSpeakers)][partitions][subbands + 1]complex64
	overlap [2]block
	pos     int
	lfe     [earDelay]float32
	lfePos  int
}

func newBinaural(opts BinauralOptions) (*binaural, error) {
	norm, err := opts.Validate()
	if err != nil {
		return nil, err
	}
	var h *filterBank
	if len(norm.CustomIR) > 0 {
		h = compileFilterBankFloats(norm.CustomIR)
	} else {
		h, err = loadHeadFilterBank(norm.Head)
		if err != nil {
			return nil, err
		}
	}
	b := &binaural{
		room: newBinauralRoom(norm.Room),
	}
	b.h.Store(h)
	if norm.Dynamics {
		b.dyn = newBinauralDynamics()
	}
	return b, nil
}

func (b *binaural) reset() {
	b.hist = [len(virtualSpeakers)][partitions][subbands + 1]complex64{}
	b.overlap = [2]block{}
	b.pos = 0
	b.lfe = [earDelay]float32{}
	b.lfePos = 0
	b.room.reset()
	b.dyn.reset()
}

func (b *binaural) latency() int {
	n := earDelay
	if b.dyn != nil {
		n += dynLookahead
	}
	return n
}

// Uniform partitioned convolution. Share each input transform across both
// ears, accumulate the positive half spectrum, and transform once per ear.
func (b *binaural) process(src, dst []float32) {
	frames := min(len(src)/maxSpeakers, len(dst)/2)
	frames -= frames % subbands
	if frames <= 0 {
		return
	}
	if b.room != nil {
		b.room.injectEarly(src[:frames*maxSpeakers], frames)
	}
	out := dst[:frames*2]
	bank := b.h.Load()
	curSrc, curDst := src[:frames*maxSpeakers], out
	for len(curDst) >= subbands*2 {
		var sum [2]spectrum
		for ch, index := range virtualSpeakers {
			var f spectrum
			for j := range subbands {
				f[j] = complex(curSrc[j*maxSpeakers+index], 0)
			}
			f.transform()
			copy(b.hist[ch][b.pos][:], f[:])
			for part := range partitions {
				x := &b.hist[ch][(b.pos+partitions-part)%partitions]
				for ear := range 2 {
					h := &bank[ch][ear][part]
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
				curDst[2*j+ear] = real(f[j])/fftSize + b.overlap[ear][j]
				b.overlap[ear][j] = real(f[j+subbands]) / fftSize
			}
		}
		for j := range subbands {
			// LFE is already low-passed. Center it and delay it to match the
			// virtual center. Leave headroom for summing correlated directions.
			low := b.lfe[b.lfePos] * .5
			b.lfe[b.lfePos] = curSrc[j*maxSpeakers+3]
			b.lfePos = (b.lfePos + 1) % earDelay
			curDst[j*2] = (curDst[j*2] + low) * .70710678
			curDst[j*2+1] = (curDst[j*2+1] + low) * .70710678
		}
		curSrc = curSrc[subbands*maxSpeakers:]
		curDst = curDst[subbands*2:]
	}
	if b.room != nil {
		b.room.addLate(out)
	}
	if b.dyn != nil {
		b.dyn.process(out)
	}
}

// Drain writes the remaining headphone convolution (and dynamics lookahead, if
// enabled) tail to dst after the final Render. It returns the number of
// interleaved float values, not frame count. Speaker layouts have no tail.
// Repeated calls return zero.
func (r *Renderer) Drain(dst []float32) (int, error) {
	// A first update scheduled past EOF still accounts for the latency
	// of the silent input already processed by the headphone filter bank.
	if r.ears == nil || !r.started && r.count == 0 {
		return 0, nil
	}
	extra := 0
	if r.ears.dyn != nil {
		extra = dynLookahead
	}
	n := 2 * (taps - 1 + extra)
	if len(dst) < n {
		return 0, io.ErrShortBuffer
	}
	drainFrames := taps
	if extra > 0 {
		// Round up to a multiple of subbands (64) to flush lookahead cleanly.
		drainFrames = ((taps + extra + subbands - 1) / subbands) * subbands
	}
	var tail [2 * (taps + 2*subbands)]float32
	clear(r.ears.virtual[:drainFrames*maxSpeakers])
	r.ears.process(r.ears.virtual[:drainFrames*maxSpeakers], tail[:2*drainFrames])
	copy(dst, tail[:n])
	r.Reset()
	return n, nil
}
