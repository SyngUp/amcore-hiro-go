package player

import (
	"context"
	"time"

	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// Rendition selects another encoding of the current song. Store, if set,
// scopes a local-copy selection or online-only lookup to this request.
type Rendition struct {
	Quality string
	Policy  playback.QualityPolicy
	Store   AudioStore
}

func (p *Player) cancelSwitchLocked() {
	if p.switchCancel != nil {
		p.switchCancel()
		p.switchCancel = nil
	}
}

// SwitchRendition prepares and aligns another rendition without stopping
// playback. Pass the current PlayerState.Token. A new switch, navigation or
// Close cancels preparation. The context bounds preparation only. On success
// the occurrence, token, scheduled successor and listening activity survive.
func (p *Player) SwitchRendition(ctx context.Context, token uint64, r Rendition) error {
	p.mu.Lock()
	if err := p.checkLocked(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.syncLocked()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	if token == 0 || token != p.token || p.finished || p.err != nil {
		p.mu.Unlock()
		return context.Canceled
	}
	req, err := p.queue.song(p.queue.pos).Request(r.Quality, r.Policy)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	p.cancelSwitchLocked()
	ctx, cancel := context.WithCancel(ctx)
	p.switchCancel = cancel
	p.mu.Unlock()
	defer cancel()

	e := p.engine
	h, err := e.prepareSong(ctx, p.life, p.session, "rendition", req, p.opts.recovery, r.Store)
	if err != nil {
		return err
	}
	defer func() {
		if h != nil {
			h.Close()
		}
	}()
	e.mu.Lock()
	old := e.cur
	valid := old != nil && e.curToken == token
	e.mu.Unlock()
	if !valid {
		return context.Canceled
	}
	if old.liveStream() || h.liveStream() {
		return ErrLiveStream
	}
	// Only an audible binaural decoder needs the head-tracking latency cap.
	// The staging decoder needs the whole correlation window.
	h.Player.SetMaxAhead(0)
	h.Player.Seek(max(0, old.Player.Position()-220*time.Millisecond))
	// No network, decoding or correlation under the queue or mixer locks.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var offset int64
	var aligned bool
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		// The difference between the two masters survives a rebuffer or
		// user seek. Don't undo a mixer's rebase by seeking back again.
		if !aligned {
			offset, aligned, err = old.Player.Alignment(h.Player)
			if err != nil {
				return err
			}
			if !aligned {
				continue
			}
		}
		p.mu.Lock()
		if ctx.Err() != nil || p.checkLocked() != nil || token != p.token {
			p.mu.Unlock()
			return context.Canceled
		}
		ok, err := e.replaceRendition(old, h, token, offset)
		current := h
		if ok {
			h = nil // ownership transferred to the engine
			p.notifyLocked()
		}
		p.mu.Unlock()
		if ok {
			e.emitFormat(FormatEvent{TrackID: current.TrackID, Format: current.Format})
			e.monitorStarvation(current, token)
		}
		if err != nil || ok {
			return err
		}
	}
}

func (e *Engine) replaceRendition(old, h *TrackHandle, token uint64, offset int64) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur != old || e.curToken != token || e.ended || e.failed != nil || e.closed {
		return false, context.Canceled
	}
	if e.directID != "" {
		return false, ErrBitPerfect
	}
	if e.seeking {
		return false, nil
	}
	e.output.Bind(h.Player, h.decoded.BitDepth)
	e.dsp.attach(h.Player)
	gain := e.gainLocked(h)
	h.Player.SetVolume(gain)
	off := h.Player.OnEnd(func() { e.handleEnd(token) })
	if ok, err := old.Player.ReplaceBuffered(h.Player, e.playing, offset); !ok {
		off()
		return false, err
	}
	e.curOffEnd()
	e.cur, e.curOffEnd = h, off
	if h.spatial != nil {
		h.spatial.SetObjectMix(e.spatialMix)
		_ = h.spatial.SetTuning(e.spatialTuning)
		h.spatial.SetTelemetry(e.telemetryActiveLocked())
	}
	if e.lowLatencySpatialLocked() && h.decoded.Spatial == spatial.Binaural {
		h.Player.SetMaxAhead(headtrackMaxAheadFrames(h.decoded.SampleRate))
	}
	e.pauseGen++
	e.seekGen++
	e.atOnce = false
	if e.fades {
		level := 1.0
		if !e.playing {
			level = 0
		}
		e.fade.attachGain(h.Player, level, gain)
	}
	// ReplaceBuffered has already started the outgoing ramp. Allow a
	// whole queued output period plus the ramp before closing its source.
	time.AfterFunc(500*time.Millisecond, old.Close)
	return true, nil
}
