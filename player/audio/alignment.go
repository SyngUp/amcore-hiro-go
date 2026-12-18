package audio

import (
	"math"
	"time"

	"github.com/SyngUp/amcore-hiro-go/pcm"
)

// Alignment returns the target-frame offset for ReplaceBuffered. If the
// target has fallen behind, reposition it and wait for the decoder to catch
// up. Correlation never holds the mixer or decoder locks.
func (p *Player) Alignment(next *Player) (offset int64, ready bool, err error) {
	a, b := p.v, next.v
	from, ok := a.src.(*stream)
	to, staged := b.src.(*stream)
	if !ok || !staged {
		return 0, true, nil
	}
	// Include a full decoder block of slack even at low sample rates.
	to.reserveTail(2.5*b.rate + decodeBlockFrames)
	base, target, eof, err := to.preview(int(b.rate), pcm.PreviewHz*5/2)
	if err != nil {
		return 0, false, err
	}
	if len(target) == 0 && !eof {
		return 0, false, nil
	}
	start, ref, end, _ := from.preview(int(a.rate), pcm.Window)
	if len(ref) == 0 && !end {
		return 0, false, nil
	}
	// Leave enough room for either sign of the offset. A user seek or a
	// slow initial download can move the entire window outside the ring.
	at := (start - base) * pcm.PreviewHz
	if at > 1.75*pcm.PreviewHz || at < -1 || at < pcm.MaxLag-1 && base > 0 {
		// Seek against the unread range too: the device may have queued
		// more than the entire alignment window ahead of Position().
		next.Seek(max(0, time.Duration(start*float64(time.Second))-220*time.Millisecond))
		return 0, false, nil
	}
	center := int(math.Round(at))
	if len(target) < center+pcm.MaxLag+pcm.Window && !eof {
		return 0, false, nil
	}
	if len(ref) < pcm.Window {
		return 0, true, nil
	}
	index, _, matched := pcm.Match(ref, target, center)
	if !matched {
		return 0, true, nil
	}
	return int64(math.Round((index - at) * b.rate / pcm.PreviewHz)), true, nil
}

// preview averages channels and bins at their source rate. The timestamps
// are the ring's actual unread frame range, not the audible playhead.
func (s *stream) preview(rate, count int) (float64, []float32, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seekTo >= 0 {
		return float64(s.seekTo) / float64(rate), nil, false, nil
	}
	available := s.n / s.keep
	start := float64(s.pos-int64(available)) / float64(rate)
	if available == 0 && !s.atEOF {
		return start, nil, false, s.err
	}
	if rate < pcm.PreviewHz || s.maxAhead != 0 {
		return start, nil, true, s.err
	}
	data := make([]float32, min(count, available*pcm.PreviewHz/rate))
	for i := range data {
		lo, hi := i*rate/pcm.PreviewHz*s.keep, (i+1)*rate/pcm.PreviewHz*s.keep
		var sum float32
		for j := lo; j < hi; j++ {
			sum += s.ring[(s.r+j)%len(s.ring)]
		}
		data[i] = sum / float32(hi-lo)
	}
	return start, data, s.atEOF, s.err
}
