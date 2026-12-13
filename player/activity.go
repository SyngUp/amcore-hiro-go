package player

import (
	"time"

	"github.com/SyngUp/amcore-hiro-go/activity"
)

// Activity receives ordered, non-speculative events. *activity.Reporter is
// the Apple Music implementation. A host can supply a local history instead.
// Implementations must not block indefinitely or call Close on their player.
type Activity interface {
	Start(activity.Song, time.Duration, bool)
	End(string, time.Duration, int, time.Duration)
	Seek(string, time.Duration, time.Duration, time.Duration)
}

// WithActivity opts into reporting. Do not also report the same stream from
// the host. Close waits for delivery to the sink, not for its network flush.
func WithActivity(sink Activity) Option {
	return func(o *options) { o.activity = sink }
}

// The reporter may need credentials. Never call it on the mixer thread
// or with the player lock held. Only create a worker when there is work.
func (p *Player) reportLocked(event func(Activity)) {
	if p.opts.activity == nil {
		return
	}
	p.events = append(p.events, event)
	if p.draining != nil {
		return
	}
	p.draining = make(chan struct{})
	go func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for len(p.events) > 0 && p.session.Ready() {
			next := p.events[0]
			p.events = p.events[1:]
			p.mu.Unlock()
			next(p.opts.activity)
			p.mu.Lock()
		}
		p.events = nil
		close(p.draining)
		p.draining = nil
	}()
}

func (p *Player) startActivityLocked(pos, duration time.Duration, resumed bool) {
	if p.opts.activity == nil || p.queue.pos < 0 || p.reporting.ID != "" {
		return
	}
	s := p.queue.song(p.queue.pos)
	if s.CatalogID == "" {
		return
	}
	if duration == 0 {
		duration = s.Duration
	}
	mode := activity.Mode{Shuffle: p.queue.shuffle}
	switch p.queue.repeat {
	case RepeatOne:
		mode.Repeat = 2
	case RepeatAll:
		mode.Repeat = 1
	}
	song := activity.Song{ID: s.CatalogID, Duration: duration, Mode: mode}
	p.reporting = song
	p.reportLocked(func(a Activity) { a.Start(song, pos, resumed) })
}

func (p *Player) endActivityLocked(pos time.Duration, why int) {
	s := p.reporting
	if s.ID != "" {
		p.reporting = activity.Song{}
		p.reportLocked(func(a Activity) { a.End(s.ID, pos, why, s.Duration) })
	}
}
