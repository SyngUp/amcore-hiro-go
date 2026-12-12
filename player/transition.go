package player

import (
	"context"
	"errors"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

// TransitionEvent replaces Ended for a scheduled handoff. Previous.Token
// identifies the outgoing activation. Token is the new activation, even on
// repeat. The application can commit its own queue selection exactly once.
type TransitionEvent struct {
	// Player is borrowed for UI bindings and remains owned by the engine.
	Player                      *audio.Player `json:"-"`
	Previous                    EndedEvent
	Token                       uint64
	Key, TrackID                string
	Position, Duration, Overlap time.Duration
	Format                      Format
	Info                        *StreamInfo
}

type queuedTransition struct {
	overlap   time.Duration
	link      *audio.Transition
	off       func()
	announced chan struct{}
	adopted   bool // published by closing announced
}

// QueueAhead schedules an already completed Prefetch. Applications decide
// which track is next. A zero overlap joins tracks gaplessly. Use the Token
// from the current Activation or Snapshot to reject stale queue decisions.
// ClaimAhead and ClearAhead still work until the handoff.
func (e *Engine) QueueAhead(token uint64, key string, overlap time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.ahead
	if s == nil || s.key != key || !s.complete {
		return ErrCacheMiss
	}
	return e.queueLocked(token, s, overlap)
}

// QueueNext takes ownership of an opened handle on success. The one ahead
// slot must be empty. ClearAhead cancels a pending handoff.
func (e *Engine) QueueNext(token uint64, h *TrackHandle, overlap time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if h == nil || e.ahead != nil {
		return errors.New("player: missing track or occupied ahead slot")
	}
	slot := &aheadSlot{key: h.Key, handle: h, complete: true}
	if err := e.queueLocked(token, slot, overlap); err != nil {
		return err
	}
	e.ahead = slot
	return nil
}

func (e *Engine) queueLocked(token uint64, s *aheadSlot, overlap time.Duration) error {
	if e.closed || e.cur == nil || e.curToken != token || e.ended || e.failed != nil {
		return context.Canceled
	}
	h := s.handle
	if h == nil || h == e.cur || h.Player == nil || h.Player == e.cur.Player || s.next != nil || overlap < 0 {
		return errors.New("player: invalid queued track")
	}
	if h.liveStream() || e.cur.liveStream() {
		return ErrLiveStream
	}
	if h.Download != nil && h.Download.Err() != nil {
		return h.Download.Err()
	}
	if h.done == nil {
		h.done = make(chan struct{})
	}
	if e.directID != "" && (!h.directEligible() || h.decoded != e.cur.decoded || overlap != 0) {
		return ErrBitPerfect
	}
	e.output.Bind(h.Player, h.decoded.BitDepth)
	e.dsp.attach(h.Player)
	h.Player.SetVolume(e.gainLocked(h))
	q := &queuedTransition{overlap: overlap, announced: make(chan struct{})}
	// A very short successor can also finish within this device write. Deliver
	// its end only after the host knows the new token.
	q.off = h.Player.OnEnd(func() {
		<-q.announced
		if q.adopted {
			e.handleEnd(token + 1)
		}
	})
	link, err := e.cur.Player.QueueNext(h.Player, overlap)
	if err != nil {
		q.off()
		close(q.announced)
		return err
	}
	q.link = link
	s.next = q
	return nil
}

func (s *aheadSlot) unqueue() {
	if s == nil || s.next == nil {
		return
	}
	q := s.next
	s.next = nil
	if !q.link.Cancel() {
		// A manual skip or stop raced a device write before its event arrived.
		s.handle.Player.Stop()
	}
	q.off()
	close(q.announced)
}

// releaseQueuedLocked leaves an ordinary speculative prefetch intact.
func (e *Engine) releaseQueuedLocked() *aheadSlot {
	if e.ahead == nil || e.ahead.next == nil {
		return nil
	}
	s := e.ahead
	e.ahead = nil
	s.unqueue()
	return s
}

// adoptLocked transfers the existing mixer voice without calling Play or
// Seek. The returned continuation runs callbacks outside the engine lock.
func (e *Engine) adoptLocked(previous EndedEvent) func() {
	s := e.ahead
	if s == nil || s.next == nil {
		return nil
	}
	q, h := s.next, s.handle
	ok, overlap := q.link.Promoted()
	if !ok {
		return nil
	}
	old, off := e.cur, e.curOffEnd
	e.cur, e.curOffEnd, e.ahead = h, q.off, nil
	e.curToken++
	e.pauseGen++
	e.seekGen++
	e.seeking, e.ended, e.atOnce = false, false, false
	if !e.playing {
		h.Player.Pause()
	}
	if e.fades && e.directID == "" {
		e.fade.Attach(h.Player, 1)
		e.fade.SetGain(e.gainLocked(h))
	}
	ev := TransitionEvent{Player: h.Player, Previous: previous, Token: e.curToken, Key: h.Key, TrackID: h.TrackID,
		Duration: durationOf(h), Position: positionOf(h), Overlap: overlap, Format: h.Format}
	if h.Info != nil {
		info := *h.Info
		info.URL = ""
		ev.Info = &info
	}
	q.adopted = true
	return func() {
		defer close(q.announced)
		if off != nil {
			off()
		}
		old.Close()
		if fn := e.events.Transitioned; fn != nil {
			fn(ev)
		}
		e.mu.Lock()
		current, playing := e.cur == h && e.curToken == ev.Token, e.playing
		e.mu.Unlock()
		if !current {
			return
		}
		e.emitFormat(FormatEvent{TrackID: h.TrackID, Format: h.Format})
		if playing {
			e.emitStarted(StartedEvent{TrackID: h.TrackID, Position: ev.Position, Duration: ev.Duration, Format: h.Format})
		}
		e.monitorStarvation(h, ev.Token)
	}
}
