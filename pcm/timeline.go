package pcm

import "math"

// Timeline keeps ten seconds of mono preview for a stream of planar PCM.
// Its zero value starts at time zero. Callers synchronize access.
type Timeline struct {
	startSec float64
	samples  []float32
	accum    float64
}

// Reset starts a new preview at baseSec, reusing any allocated storage.
func (p *Timeline) Reset(baseSec float64) {
	p.startSec = max(0, baseSec)
	p.samples = p.samples[:0]
	p.accum = 0
}

// AppendPlanar downsamples planar float32 PCM at srcRate to 4 kHz mono with
// boxcar averaging of the first two channels (or the only channel).
func (p *Timeline) AppendPlanar(planes [][]float32, srcRate int) {
	if len(planes) == 0 || len(planes[0]) == 0 || srcRate <= 0 {
		return
	}
	n := len(planes[0])
	step := float64(srcRate) / PreviewHz
	if step < 1 {
		step = 1
	}
	win := max(1, int(math.Round(step)))
	l := planes[0]
	var r []float32
	if len(planes) > 1 && len(planes[1]) >= n {
		r = planes[1]
	}
	pos := p.accum
	for pos < float64(n) {
		idx := int(pos)
		end := min(n, idx+win)
		var sum float32
		if r != nil {
			for k := idx; k < end; k++ {
				sum += 0.5 * (l[k] + r[k])
			}
		} else {
			for k := idx; k < end; k++ {
				sum += l[k]
			}
		}
		p.samples = append(p.samples, sum/float32(end-idx))
		pos += step
	}
	p.accum = pos - float64(n)
	maxLen := PreviewHz * 10
	if len(p.samples) > maxLen {
		drop := len(p.samples) - maxLen
		copy(p.samples, p.samples[drop:])
		p.samples = p.samples[:maxLen]
		p.startSec += float64(drop) / PreviewHz
	}
}

// Shift moves the preview's time origin without resampling its PCM.
func (p *Timeline) Shift(deltaSec float64) {
	p.startSec += deltaSec
}

func (p *Timeline) endSec() float64 {
	return p.startSec + float64(len(p.samples))/PreviewHz
}

// MasterOffset estimates how much later the same music occurs in to than
// in from, near centerSec. After a successful handoff at centerSec+deltaSec,
// call to.Shift(-deltaSec) to keep subsequent switches on the same clock.
func MasterOffset(from, to *Timeline, centerSec float64) (deltaSec, correlation float64, ok bool) {
	if from == nil || to == nil || len(from.samples) < Window || len(to.samples) < Window {
		return 0, 0, false
	}
	const (
		windowSec = float64(Window) / PreviewHz
		lagSec    = float64(MaxLag) / PreviewHz
	)
	// Prefer a little history and keep room for both signs of delay.
	start := min(centerSec-0.05, from.endSec()-windowSec, to.endSec()-lagSec-windowSec)
	start = max(start, to.startSec+lagSec)
	if start < from.startSec || start+windowSec > from.endSec() {
		return 0, 0, false
	}
	i := int(math.Round((start - from.startSec) * PreviewHz))
	if i < 0 || i > len(from.samples)-Window {
		return 0, 0, false
	}
	center := int(math.Round((start - to.startSec) * PreviewHz))
	index, corr, ok := Match(from.samples[i:], to.samples, center)
	if !ok {
		return 0, corr, false
	}
	return (index - float64(center)) / PreviewHz, corr, true
}
