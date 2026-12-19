package player

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
)

// PrepareSeek hints where the given activation may be sought next. It neither
// moves the cursor nor waits for I/O. A negative position withdraws the hint.
// Only indexed, still-downloading AAC and ALAC tracks need a second reader.
func (e *Engine) PrepareSeek(token uint64, position time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.cur
	if e.closed || token != e.curToken || h == nil || h.Download == nil {
		return
	}
	if e.failed != nil || starved(h) {
		position = -1
	}
	h.Download.seeks.prepare(position, false)
}

// commitSeek also runs for seeks fully satisfied by the mixer's ring. Those
// never call SetPosition, but should still supersede a stale drag target.
func (h *TrackHandle) commitSeek(position time.Duration) {
	if h.Download != nil {
		h.Download.seeks.prepare(position, true)
	}
}

// The primary decoder belongs to the mixer goroutine. Snapshot only immutable
// format data here; even Len may change while parsing a fragmented stream.
type seekFormat struct {
	rate, channels int
	trim, preroll  int64
	length         int64
}

type seekCache struct {
	mu   sync.Mutex
	main *stream.Index // only while the indexed response is live
	seekFormat
	hint, recent *heldWindow
	active       *seekWindow // owned by the mixer; only its key and cancel are shared
}

func (c *seekCache) configure(s *DecodedStream) {
	f := seekFormat{rate: s.SampleRate(), channels: s.ch, length: s.Len()}
	if s.header.Codec == "mp4a" {
		f.preroll = 4096
	}
	if trim, ok := s.Decoder.(*pcmWindow); ok {
		f.trim = trim.start
	}
	c.mu.Lock()
	c.seekFormat = f
	c.mu.Unlock()
}

// A held window is either one prediction (possibly still opening) or the
// previous decoder. A fresh lease on each return prevents an old expiry from
// closing a decoder that has since been claimed and returned again.
type heldWindow struct {
	*seekWindow
	timer *time.Timer
}

func takeWindow(slot **heldWindow) *seekWindow {
	h := *slot
	if h == nil {
		return nil
	}
	*slot = nil
	h.timer.Stop()
	return h.seekWindow
}

func discardWindow(slot **heldWindow) {
	if w := takeWindow(slot); w != nil {
		w.cancel()
	}
}

func (c *seekCache) hold(slot **heldWindow, w *seekWindow) {
	discardWindow(slot)
	h := &heldWindow{seekWindow: w}
	*slot = h
	h.timer = time.AfterFunc(3*time.Second, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if *slot == h {
			discardWindow(slot)
		}
	})
}

func (c *seekCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.main = nil
	discardWindow(&c.hint)
	discardWindow(&c.recent)
	if c.active != nil {
		c.active.cancel()
		c.active = nil
	}
}

func (c *seekCache) prepare(position time.Duration, commit bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	main := c.main
	if main == nil || c.rate == 0 || position < 0 {
		discardWindow(&c.hint)
		return
	}
	if commit && c.hint == nil {
		return
	}
	frame := int64(math.Round(position.Seconds() * float64(c.rate)))
	offset, base := main.Locate(frame, c.preroll, c.rate)
	if c.hint != nil && c.hint.offset == offset {
		c.hint.target.Store(frame - base + c.trim)
		if commit {
			c.hint.start()
		}
		return
	}
	discardWindow(&c.hint)
	if commit || base == 0 || (c.active != nil && c.active.offset == offset) ||
		(c.recent != nil && c.recent.offset == offset) {
		return
	}
	// This is only admission control. The real seek always asks the packet
	// index, since byte progress need not match presentation time.
	if c.length > 0 && (frame >= c.length || float64(frame) <= main.Progress()*float64(c.length)) {
		return
	}
	w := newSeekWindow(main, offset)
	w.target.Store(frame - base + c.trim)
	start := make(chan struct{})
	w.startNow, w.start = start, sync.OnceFunc(func() { close(start) })
	w.ready = make(chan struct{})
	c.hold(&c.hint, w)
	go w.prepare(c.seekFormat)
}

func (w *seekWindow) prepare(f seekFormat) {
	defer close(w.ready)
	// Don't interrupt ordinary range read-ahead for every pointer event.
	// A matching commit bypasses the debounce and joins this same opener.
	select {
	case <-w.ctx.Done():
		w.err = w.ctx.Err()
		return
	case <-w.startNow:
	case <-time.After(45 * time.Millisecond):
	}
	w.err = w.open(f, 0, true)
	if w.err != nil {
		w.cancel()
	}
}

// switchWindow transfers exclusive decoder ownership on the mixer goroutine.
// Take the requested window before parking the old one, so A-B-A can hit A.
func (c *seekCache) switchWindow(main *stream.Index, offset int64, old *seekWindow) *seekWindow {
	c.mu.Lock()
	defer c.mu.Unlock()
	var w *seekWindow
	if offset != 0 && c.main == main {
		switch {
		case old != nil && old.main == main && old.offset == offset && old.reusable():
			w, old = old, nil
		case c.hint != nil && c.hint.offset == offset:
			w = takeWindow(&c.hint)
			w.start()
		case c.recent != nil && c.recent.offset == offset:
			w = takeWindow(&c.recent)
		default:
			w = newSeekWindow(main, offset)
		}
	}
	if old != nil {
		if c.main == old.main && old.reusable() {
			c.hold(&c.recent, old)
		} else {
			old.cancel()
		}
	}
	c.active = w
	return w
}

func newSeekWindow(main *stream.Index, offset int64) *seekWindow {
	ctx, cancel := context.WithCancel(context.Background())
	return &seekWindow{main: main, offset: offset, ctx: ctx, cancel: cancel}
}
