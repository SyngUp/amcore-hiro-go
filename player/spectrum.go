package player

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// The spectrum of a song, captured in chunks of fftSize frames as it decodes,
// a second ahead of what plays: visualizers look up the chunk playing and
// analyze it lazily on demand, so hidden windows or idle listeners pay zero
// FFT cost. It keeps only the chunks of the last SpectrumKeep decoded, in a
// ring, so that an audiobook of hours holds no more than a song does; a seek
// decodes, and so captures, again from where it lands.
const (
	fftSize      = 1024
	Bands        = 24
	SpectrumKeep = 10 * time.Second
)

const (
	int16Scale    = float32(32767)
	invInt16Scale = float32(1.0 / 32767.0)
)

var (
	fftBitRev [fftSize]uint16
	fftCos    [fftSize]float32
	fftSin    [fftSize]float32
	fftWindow [fftSize]float32
)

func init() {
	for i := range fftSize {
		var rev uint16
		x := i
		for range 10 {
			rev = (rev << 1) | uint16(x&1)
			x >>= 1
		}
		fftBitRev[i] = rev
		fftWindow[i] = float32(0.5-0.5*math.Cos(2*math.Pi*float64(i)/float64(fftSize-1))) * invInt16Scale
	}
	for half := 1; half < fftSize; half <<= 1 {
		step := half << 1
		for k := range half {
			angle := -2 * math.Pi * float64(k) / float64(step)
			fftCos[half+k] = float32(math.Cos(angle))
			fftSin[half+k] = float32(math.Sin(angle))
		}
	}
}

// Spectrum is the measured frequency bands of a decoded stream.
type Spectrum struct {
	mu      sync.Mutex
	enabled *atomic.Bool // nil means always active
	rate    int
	ring    []measured // chunk c in ring[c%len(ring)], if it's still there
	pcm     []int16    // lazily allocated mono chunk store, len(ring)*fftSize
	acc     [fftSize]int16
	accLen  int
	accAt   int64 // its first frame, or -1
	edges   [Bands + 1]int
	re      [fftSize]float32
	im      [fftSize]float32
}

// measured is a captured chunk and its lazily computed bands: chunk < 0 for none yet.
type measured struct {
	chunk int64
	done  bool
	bands [Bands]float32
}

func newSpectrum(rate int) *Spectrum {
	return newSpectrumGated(rate, nil)
}

func newSpectrumGated(rate int, enabled *atomic.Bool) *Spectrum {
	n := max(16, int(int64(rate)*int64(SpectrumKeep/time.Second)/fftSize)+1)
	s := &Spectrum{enabled: enabled, rate: rate, ring: make([]measured, n), accAt: -1}
	for i := range s.ring {
		s.ring[i].chunk = -1
	}
	// Bands spaced evenly in pitch, from 40 Hz to 14 kHz.
	lo, hi := math.Log(40), math.Log(14000)
	for i := range s.edges {
		f := math.Exp(lo + (hi-lo)*float64(i)/Bands)
		s.edges[i] = max(1, min(fftSize/2-1, int(f*fftSize/float64(rate))))
	}
	for i := 1; i < len(s.edges); i++ {
		s.edges[i] = max(s.edges[i], s.edges[i-1]+1)
	}
	return s
}

func (s *Spectrum) active() bool {
	return s != nil && (s.enabled == nil || s.enabled.Load())
}

// feed takes interleaved stereo samples decoded from frame at.
func (s *Spectrum) feed(at int64, stereo []float32) {
	s.feedSamples(at, stereo, 2)
}

// feedSamples captures mono or stereo samples decoded from frame at without
// running FFT work; bands are computed lazily when At is called.
func (s *Spectrum) feedSamples(at int64, samples []float32, ch int) {
	if !s.active() || ch < 1 || len(samples) < ch {
		if s != nil {
			s.accAt = -1
			s.accLen = 0
		}
		return
	}
	if s.accAt < 0 || at != s.accAt+int64(s.accLen) {
		// The start, a seek, or resuming from inactive: begin at a chunk boundary.
		s.accLen = 0
		skip := (fftSize - at%fftSize) % fftSize
		if int(skip)*ch >= len(samples) {
			s.accAt = -1
			return
		}
		samples = samples[int(skip)*ch:]
		at += skip
		s.accAt = at
	}
	if ch == 2 {
		halfScale := int16Scale * 0.5
		for i := 0; i+1 < len(samples); i += 2 {
			v := (samples[i] + samples[i+1]) * halfScale
			if v > int16Scale {
				v = int16Scale
			} else if v < -int16Scale {
				v = -int16Scale
			}
			s.acc[s.accLen] = int16(v)
			s.accLen++
			if s.accLen == fftSize {
				s.store(s.accAt / fftSize)
				s.accAt += fftSize
				s.accLen = 0
			}
		}
		return
	}
	if ch > 2 {
		invCh := int16Scale / float32(ch)
		for i := 0; i+ch <= len(samples); i += ch {
			var sum float32
			for c := range ch {
				sum += samples[i+c]
			}
			v := sum * invCh
			if v > int16Scale {
				v = int16Scale
			} else if v < -int16Scale {
				v = -int16Scale
			}
			s.acc[s.accLen] = int16(v)
			s.accLen++
			if s.accLen == fftSize {
				s.store(s.accAt / fftSize)
				s.accAt += fftSize
				s.accLen = 0
			}
		}
		return
	}
	for _, sample := range samples {
		v := sample * int16Scale
		if v > int16Scale {
			v = int16Scale
		} else if v < -int16Scale {
			v = -int16Scale
		}
		s.acc[s.accLen] = int16(v)
		s.accLen++
		if s.accLen == fftSize {
			s.store(s.accAt / fftSize)
			s.accAt += fftSize
			s.accLen = 0
		}
	}
}

func (s *Spectrum) store(chunk int64) {
	if chunk < 0 {
		return
	}
	s.mu.Lock()
	if s.pcm == nil {
		s.pcm = make([]int16, len(s.ring)*fftSize)
	}
	idx := int(chunk % int64(len(s.ring)))
	copy(s.pcm[idx*fftSize:(idx+1)*fftSize], s.acc[:])
	s.ring[idx] = measured{chunk: chunk}
	s.mu.Unlock()
}

func (s *Spectrum) analyzeLocked(idx int) [Bands]float32 {
	src := s.pcm[idx*fftSize : (idx+1)*fftSize]
	_ = src[fftSize-1]
	for i := range fftSize {
		s.re[fftBitRev[i]] = float32(src[i]) * fftWindow[i]
		s.im[i] = 0
	}
	fftFloat32(&s.re, &s.im)
	var bands [Bands]float32
	for b := range Bands {
		var sum float64
		for k := s.edges[b]; k < s.edges[b+1]; k++ {
			re, im := float64(s.re[k]), float64(s.im[k])
			sum += math.Sqrt(re*re + im*im)
		}
		mag := sum / float64(s.edges[b+1]-s.edges[b]) / (fftSize / 4)
		// Higher bands carry less energy: tilt them up, as the ear hears.
		mag *= 1 + float64(b)/6
		db := 20 * math.Log10(mag+1e-9)
		bands[b] = float32(math.Max(0, math.Min(1, (db+60)/52)))
	}
	return bands
}

// At returns the bands of frame, or false if not captured.
func (s *Spectrum) At(frame int64) ([Bands]float32, bool) {
	if s == nil {
		return [Bands]float32{}, false
	}
	c := frame / fftSize
	if c < 0 {
		return [Bands]float32{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := int(c % int64(len(s.ring)))
	m := &s.ring[idx]
	if m.chunk != c {
		return [Bands]float32{}, false
	}
	if !m.done {
		if s.pcm == nil {
			return [Bands]float32{}, false
		}
		m.bands = s.analyzeLocked(idx)
		m.done = true
	}
	return m.bands, true
}

// fftFloat32 transforms bit-reversed (re, im) in place using precomputed twiddles.
func fftFloat32(re, im *[fftSize]float32) {
	for half := 1; half < fftSize; half <<= 1 {
		step := half << 1
		cosT := fftCos[half : half+half]
		sinT := fftSin[half : half+half]
		for start := 0; start < fftSize; start += step {
			for k := range half {
				u := start + k
				v := u + half
				wr, wi := cosT[k], sinT[k]
				vr, vi := re[v], im[v]
				tr := vr*wr - vi*wi
				ti := vr*wi + vi*wr
				ur, ui := re[u], im[u]
				re[u], im[u] = ur+tr, ui+ti
				re[v], im[v] = ur-tr, ui-ti
			}
		}
	}
}
