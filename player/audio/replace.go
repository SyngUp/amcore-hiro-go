package audio

import (
	"errors"
	"io"
	"math"
)

// ReplaceBuffered hands the next mixer frame to an idle decoder of the same
// timeline. False without an error means to retry while p continues playing.
// Neither decoder does I/O on this path. Keep p alive through its pause ramp.
func (p *Player) ReplaceBuffered(next *Player, playing bool, offset int64) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	a, b := p.v, next.v
	s, ok := b.src.(*stream)
	if !ok || a == b || a.closed || b.closed || a.queued != nil || b.queued != nil ||
		b.link != nil || b.active || b.playing || a.loop || b.loop || !a.seekable() || s.linear ||
		a.speed != 1 || b.speed != 1 {
		return false, errors.New("audio: incompatible rendition")
	}
	if exclusiveRoute().owner != nil {
		return false, ErrExclusive
	}
	if a.ended() || a.link != nil && a.link.played != 0 {
		return false, io.EOF
	}
	// Wait out a pause or seek ramp rather than accidentally restarting it.
	if a.playing != playing || !playing && a.active ||
		playing && (a.fadeIn || a.fadeFrames > 0 || a.rampLeft > 0) {
		return false, nil
	}
	// Position() is what was heard, not what must be mixed next. The
	// difference can be hundreds of milliseconds on a queued device.
	ratio := b.rate / a.rate
	frame := max(0, int64(math.Round(a.at()*ratio))+offset)
	start := int64(math.Round(b.at()))
	ready, rebase, err := s.trimTo(frame-start, int(b.rate*.35))
	if rebase {
		b.src.seek(frame)
		b.reset(frame)
		return false, nil
	}
	if !ready {
		return false, err
	}
	b.reset(frame)
	b.pinnedRate = a.outputRate()
	// Route through the existing speaker map, even for local 5.1 ↔ stereo.
	// Changing device format here would drain/reopen the live output.
	b.pinnedLayout = a.outputLayout()
	for _, m := range a.marks {
		b.marks = append(b.marks, mark{m.out, m.pos*ratio + float64(offset)})
	}
	if t := a.link; t != nil {
		// A scheduled successor belongs to the occurrence, not the codec.
		t.from, b.link, a.link = b, t, nil
		if t.overlap > 0 {
			t.waitForTail = s.reserveTail(math.Ceil(t.overlap.Seconds()*b.rate) + max(b.rate, 4096))
		}
	}
	if playing {
		// Complementary linear gain ramps start on the very same frame.
		// Pin the device clock as for QueueNext, including across rates.
		a.playing, a.fadeInDur = false, 0
		b.active, b.playing, b.fadeIn = true, true, true
		a.joinRamp, b.joinRamp = sampleRate*35/1000, sampleRate*35/1000
		voices = append(voices, b)
	}
	b.syncMinWriteLocked()
	return true, nil
}

// trimTo consumes only already-decoded frames. Seeking again on every poll
// would continually invalidate a slow network read.
func (s *stream) trimTo(skip int64, ahead int) (ready, rebase bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, false, s.err
	}
	limit, block := s.readLimit()
	capacity := limit/s.keep - block
	need := min(ahead, capacity)
	if skip < 0 || !s.atEOF && skip > int64(capacity-need) {
		return false, true, nil
	}
	have := s.n/s.keep - int(skip)
	if have <= 0 && s.atEOF {
		return false, false, io.EOF
	}
	if have < need && !s.atEOF {
		return false, false, nil
	}
	drop := int(skip) * s.keep
	s.r, s.n = (s.r+drop)%len(s.ring), s.n-drop
	s.priming = false
	s.cond.Signal()
	return true, false, nil
}
