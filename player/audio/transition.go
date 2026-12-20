package audio

import (
	"errors"
	"math"
	"time"
)

// Transition joins two players on the output frame clock. Its methods are
// safe to call while the device mixes. The outgoing player's OnEnd runs after
// the mixer has committed the handoff.
type Transition struct {
	from        *voice
	next        *Player // keep the player (and its decoder) alive while queued
	overlap     time.Duration
	played      int64
	elapsed     time.Duration
	promoted    bool
	waitForTail bool
	scratch     *overlapBuffer
}

const transitionBlock = 512

type overlapBuffer struct {
	a, b [MaxChannels * transitionBlock]float32
}

// QueueNext starts next on the frame after this player's last sample. A
// positive overlap applies complementary cosine gains during the final
// frames. If the end is unknown or next is still buffering, the overlap
// shortens. A late decoder never fades the outgoing track into silence.
// Next must be an idle player at its start and stays owned by the transition
// until it is canceled or promoted.
func (p *Player) QueueNext(next *Player, overlap time.Duration) (*Transition, error) {
	if p == nil || next == nil || p.v == nil || next.v == nil || p.v == next.v || overlap < 0 {
		return nil, errors.New("audio: invalid transition")
	}
	t := &Transition{from: p.v, next: next, overlap: overlap}
	if overlap > 0 {
		t.scratch = new(overlapBuffer)
	}
	mu.Lock()
	defer mu.Unlock()
	v, n := p.v, next.v
	if r := exclusiveRoute(); r.owner != nil && (overlap != 0 || !v.exact(r) || !n.exact(r)) {
		return nil, ErrExclusive
	}
	if v.closed || !v.seekable() || !n.seekable() || v.loop || v.ended() || v.link != nil || v.queued != nil ||
		n.closed || n.active || n.playing || n.loop || n.link != nil || n.queued != nil || n.at() != 0 {
		return nil, errors.New("audio: players unavailable for transition")
	}
	if s, ok := v.src.(*stream); ok && overlap > 0 {
		// A fragment index can be a few frames off in either direction.
		t.waitForTail = s.reserveTail(math.Ceil(overlap.Seconds()*v.rate*v.speed) + max(v.rate, 4096))
	}
	v.link, n.queued = t, t
	n.syncMinWriteLocked()
	return t, nil
}

// Promoted reports whether next now owns the output and how much audio
// overlapped. It stays true after the incoming track ends.
func (t *Transition) Promoted() (bool, time.Duration) {
	mu.Lock()
	defer mu.Unlock()
	return t.promoted, t.elapsed
}

// Cancel detaches and rewinds the incoming player unless it has taken over.
func (t *Transition) Cancel() bool {
	mu.Lock()
	defer mu.Unlock()
	return t.cancel()
}

func (t *Transition) cancel() bool {
	if t.from.link != t {
		return false
	}
	t.rewind()
	t.from.link, t.next.v.queued = nil, nil
	return true
}

func (t *Transition) rewind() {
	n := t.next.v
	if n.playing || t.played > 0 || n.atEnd {
		n.playing, n.atEnd = false, false
		n.src.seek(0)
		n.reset(0)
	}
	t.elapsed, t.played = 0, 0
}

// A decoder with unknown length can still expose an exact tail once its
// read-ahead ring contains the last frame.
func (v *voice) remaining() int64 {
	end := v.length
	if s, ok := v.src.(*stream); ok {
		s.mu.Lock()
		if s.atEOF && s.seekTo < 0 {
			end = s.pos
		} else if v.link != nil && v.link.waitForTail {
			end = -1
		}
		s.mu.Unlock()
	}
	if end < 0 {
		return -1
	}
	return max(0, int64(math.Ceil((float64(end)-v.at())*float64(sampleRate)/(v.rate*v.speed))))
}

func (v *voice) render(out []float32, master float64, at, h int64) (int, bool) {
	v.mark(at, h)
	n, ok := v.process(out, master)
	v.mark(at+int64(n), h)
	return n, ok
}

// mix returns the voice occupying the same mixer slot on the next write.
// A handoff may land anywhere in out, including at its very first frame.
func (t *Transition) mix(out []float32, master float64, at, h int64) *voice {
	a, b := t.from, t.next.v
	oc := outChannels
	for len(out) > 0 {
		blockFrames := len(out) / oc
		start := int64(blockFrames)
		left := int64(-1)
		if t.overlap > 0 {
			blockFrames = min(blockFrames, transitionBlock)
			left = a.remaining()
			if left >= 0 {
				overlap := int64(math.Round(t.overlap.Seconds() * float64(sampleRate)))
				if available := b.remaining(); available >= 0 {
					overlap = min(overlap, t.played+max(available-1, 0))
				}
				start = max(left-overlap, 0)
			}
		}
		block := out[:blockFrames*oc]
		var count int
		var more bool
		if start < int64(blockFrames) && !b.atEnd && a.decodeError() == nil && b.decodeError() == nil {
			x, y := t.scratch.a[:len(block)], t.scratch.b[:len(block)]
			clear(x)
			clear(y)
			count, more = a.render(x, master, at, h)
			first := min(int(start), count)
			end := first
			if first < count {
				b.playing = true
				if t.played == 0 {
					b.snap = true
				}
				m, _ := b.render(y[first*oc:count*oc], master, at+int64(first), h)
				end += m
			}
			// Only advance the envelope over real samples of both tracks.
			total := max(t.played+left-int64(first), 1)
			for i := 0; i < count; i++ {
				w := float32(0)
				if i >= first && i < end {
					t.played++
					w = float32(0.5 - 0.5*math.Cos(math.Pi*min(1, float64(t.played)/float64(total))))
				}
				for j := i * oc; j < (i+1)*oc; j++ {
					block[j] += x[j]*(1-w) + y[j]*w
				}
			}
		} else {
			count, more = a.render(block, master, at, h)
		}
		out = out[count*oc:]
		at += int64(count)
		if !more {
			// A decoder that drained after an error cannot commit the queue.
			if !a.atEnd || b.closed || a.decodeError() != nil || b.decodeError() != nil {
				return nil
			}
			a.link, b.queued = nil, nil
			t.promoted, t.elapsed = true, frames(t.played, sampleRate)
			// Keep the already open output through the join. A differently rated
			// successor resamples against that clock until a fresh activation.
			b.pinnedRate = a.outputRate()
			b.active = true
			if b.atEnd {
				return b
			}
			b.playing = true
			if t.played == 0 {
				b.snap = true
			}
			if len(out) > 0 {
				b.render(out, master, at, h)
			}
			return b
		}
		if count < blockFrames {
			break
		}
	}
	return a
}

func (v *voice) outputRate() int {
	if v.pinnedRate != 0 {
		return v.pinnedRate
	}
	return min(max(int(math.Round(v.rate)), lowestRate), highestRate)
}

func (v *voice) outputLayout() speakerLayout {
	if v.pinnedLayout != 0 {
		return v.pinnedLayout
	}
	return v.layout
}
