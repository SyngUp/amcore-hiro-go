package audio

import (
	"math"
	"time"
)

// Use the upcoming decoded samples, not container timestamps: different
// masters and AAC priming can shift the music even on the same track.
const (
	previewHz = 4000
	window    = previewHz * 400 / 1000
	lag       = previewHz * 180 / 1000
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
	base, target, eof, err := to.preview(int(b.rate), previewHz*5/2)
	if err != nil {
		return 0, false, err
	}
	if len(target) == 0 && !eof {
		return 0, false, nil
	}
	start, ref, end, _ := from.preview(int(a.rate), window)
	if len(ref) == 0 && !end {
		return 0, false, nil
	}
	// Leave enough room for either sign of the offset. A user seek or a
	// slow initial download can move the entire window outside the ring.
	at := (start - base) * previewHz
	if at > 1.75*previewHz || at < -1 || at < lag-1 && base > 0 {
		// Seek against the unread range too: the device may have queued
		// more than the entire alignment window ahead of Position().
		next.Seek(max(0, time.Duration(start*float64(time.Second))-220*time.Millisecond))
		return 0, false, nil
	}
	center := int(math.Round(at))
	if len(target) < center+lag+window && !eof {
		return 0, false, nil
	}
	if len(ref) < window {
		return 0, true, nil
	}
	delta, matched := matchPreview(ref, target, center)
	if !matched {
		return 0, true, nil
	}
	return int64(math.Round((delta - at) * b.rate / previewHz)), true, nil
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
	if rate < previewHz || s.maxAhead != 0 {
		return start, nil, true, s.err
	}
	data := make([]float32, min(count, available*previewHz/rate))
	for i := range data {
		lo, hi := i*rate/previewHz*s.keep, (i+1)*rate/previewHz*s.keep
		var sum float32
		for j := lo; j < hi; j++ {
			sum += s.ring[(s.r+j)%len(s.ring)]
		}
		data[i] = sum / float32(hi-lo)
	}
	return start, data, s.atEOF, s.err
}

// Normalized mono correlation with a parabolic peak, matching the web
// player's ±180 ms search. Silence or unrelated audio keeps timeline sync.
func matchPreview(ref, target []float32, center int) (float64, bool) {
	var power float64
	for _, v := range ref {
		power += float64(v) * float64(v)
	}
	if power < 1e-4 {
		return 0, false
	}
	score := func(start int) float64 {
		var dot, energy float64
		for i, v := range target[start : start+len(ref)] {
			dot += float64(ref[i]) * float64(v)
			energy += float64(v) * float64(v)
		}
		if energy < 1e-6 {
			return 0
		}
		return dot / math.Sqrt(power*energy)
	}
	lo, hi := max(0, center-lag), min(center+lag, len(target)-len(ref))
	best, peak := center, 0.0
	for i := lo; i <= hi; i++ {
		if v := score(i); v > peak {
			best, peak = i, v
		}
	}
	if peak < .45 {
		return 0, false
	}
	result := float64(best)
	if best > lo && best < hi {
		l, r := score(best-1), score(best+1)
		if den := l - 2*peak + r; math.Abs(den) > 1e-9 {
			result += .5 * (l - r) / den
		}
	}
	return result, true
}
