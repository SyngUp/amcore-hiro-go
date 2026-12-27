package audio

import (
	"math"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

// resolveTapSampleRate chooses the effective Core Audio Process Tap delivery
// sample rate. Core Audio's kAudioTapPropertyFormat (and even the aggregate
// device's input stream format) commonly reports 48 kHz while the aggregate
// device actually delivers frames at its clock master's nominal sample rate
// (for example 44.1 kHz or 96 kHz when match_rate is active).
func resolveTapSampleRate(aggNominal, outNominal int, asbdRate float64) int {
	if aggNominal > 0 {
		return aggNominal
	}
	if outNominal > 0 {
		return outNominal
	}
	if r := int(math.Round(asbdRate)); r > 0 {
		return r
	}
	return 48000
}

// selectTapBufferOffset returns how many leading input AudioBuffers belong to
// a duplex output sub-device (such as a USB interface or virtual audio device)
// before the process tap's own input buffer(s) in an aggregate device callback.
func selectTapBufferOffset(outDevInBufs, aggInBufs int) int {
	if outDevInBufs > 0 && aggInBufs > outDevInBufs {
		return outDevInBufs
	}
	return 0
}

// tapResampler is a streaming, phase-continuous windowed-sinc resampler from
// an arbitrary mono float32 capture rate to recognize.TargetSampleRate (16 kHz)
// signed 16-bit PCM. Retaining filter history and exact fractional phase across
// callbacks eliminates both sample drift and chunk-boundary clicks.
type tapResampler struct {
	srcRate   int
	ratio     float64
	cutoff    float64
	halfWidth int
	buf       []float32
	phase     float64
}

func newTapResampler(srcRate int) *tapResampler {
	r := &tapResampler{}
	r.SetRate(srcRate)
	return r
}

// SetRate switches the input sample rate and clears buffered pre-switch audio
// so mid-capture hardware rate changes take effect cleanly.
func (r *tapResampler) SetRate(srcRate int) {
	if srcRate <= 0 {
		srcRate = 48000
	}
	if r.srcRate == srcRate && r.ratio > 0 {
		return
	}
	r.srcRate = srcRate
	r.ratio = float64(srcRate) / float64(recognize.TargetSampleRate)
	const halfLobes = 8
	r.cutoff = 0.95
	if r.ratio > 1.0 {
		r.cutoff = 0.95 / r.ratio
	}
	r.halfWidth = int(math.Ceil(float64(halfLobes) / r.cutoff))
	if r.halfWidth > 64 {
		r.halfWidth = 64
	}
	r.buf = r.buf[:0]
	r.phase = 0
}

// Push appends mono float32 samples at the configured source rate and returns
// all newly available 16 kHz mono int16 samples.
func (r *tapResampler) Push(in []float32) []int16 {
	if len(in) == 0 || r.srcRate <= 0 {
		return nil
	}
	if r.srcRate == recognize.TargetSampleRate {
		out := make([]int16, len(in))
		for i, s := range in {
			out[i] = tapFloatToInt16(float64(s))
		}
		return out
	}

	r.buf = append(r.buf, in...)
	return r.emit(len(r.buf) - r.halfWidth)
}

// emit filters through the requested source boundary. Live capture waits
// for lookahead. A finite file can drain the final half-window at EOF.
func (r *tapResampler) emit(endFrame int) []int16 {
	limit := float64(endFrame)
	if r.phase >= limit {
		return nil
	}

	est := int((limit-r.phase)/r.ratio) + 1
	out := make([]int16, 0, max(est, 1))
	invHalfWidth := 1.0 / float64(r.halfWidth)

	for r.phase < limit {
		cIdx := int(math.Floor(r.phase))
		start := cIdx - r.halfWidth
		if start < 0 {
			start = 0
		}
		end := cIdx + r.halfWidth
		if end >= len(r.buf) {
			end = len(r.buf) - 1
		}

		var acc, norm float64
		for j := start; j <= end; j++ {
			d := float64(j) - r.phase
			u := d * invHalfWidth
			if u <= -1.0 || u >= 1.0 {
				continue
			}
			win := 0.5 * (1.0 + math.Cos(math.Pi*u))
			x := math.Pi * r.cutoff * d
			var sinc float64
			if math.Abs(x) < 1e-8 {
				sinc = 1.0
			} else {
				sinc = math.Sin(x) / x
			}
			w := sinc * win
			acc += float64(r.buf[j]) * w
			norm += w
		}
		if norm > 0 {
			acc /= norm
		}
		out = append(out, tapFloatToInt16(acc))
		r.phase += r.ratio
	}

	if drop := int(math.Floor(r.phase)) - r.halfWidth; drop > 0 {
		if drop >= len(r.buf) {
			r.buf = r.buf[:0]
			r.phase = 0
		} else {
			copy(r.buf, r.buf[drop:])
			r.buf = r.buf[:len(r.buf)-drop]
			r.phase -= float64(drop)
		}
	}
	return out
}

func tapFloatToInt16(v float64) int16 {
	if v > 1.0 {
		v = 1.0
	} else if v < -1.0 {
		v = -1.0
	}
	return int16(math.Round(v * 32767.0))
}
