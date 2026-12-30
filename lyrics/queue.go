package lyrics

import (
	"context"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// Lookup loads one song in the requested language. Bind it to the playback
// account and honor ctx, including its scheduling priority and retry budget.
type Lookup func(ctx context.Context, songID, language string) ([]ResolvedLine, error)

// Playback describes one selection. AheadID is the actual successor admitted
// by the audio prefetcher, not an index guessed from the original playlist.
// Loading delays cold reads but never prevents claiming an existing request.
type Playback struct {
	SongID, AheadID, Language string
	Loading                   bool
}

// Queue follows one playback session. It owns at most one current selection
// and one speculative slot. Neither the data nor requests cross sessions.
type Queue struct {
	ctx     context.Context
	lookup  Lookup
	notify  func()
	workers sync.WaitGroup
	remote  bool

	mu             sync.Mutex
	current, ahead *request
}

type request struct {
	id, language string
	cancel       context.CancelFunc
	promoter     *schedule.PriorityPromoter
	lines        []ResolvedLine // nil while pending, non-nil even for an empty answer
	err          error
}

func (r *request) matches(id, language string) bool {
	return r != nil && r.id == id && r.language == language
}

// NewQueue creates a queue for the lifetime of ctx. On asynchronous completion
// notify wakes the host to read Current; it may run on a worker. Speculative
// completions never notify. Cancel ctx and call Wait before releasing lookup.
func NewQueue(ctx context.Context, lookup Lookup, notify func()) *Queue {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Queue{ctx: ctx, lookup: lookup, notify: notify}
}

// NewRemoteQueue is for transports where priority is fixed when a request
// is sent. Claiming a pending prediction cancels and reissues it in the
// foreground; a completed prediction is still reused synchronously.
func NewRemoteQueue(ctx context.Context, lookup Lookup, notify func()) *Queue {
	q := NewQueue(ctx, lookup, notify)
	q.remote = true
	return q
}

// Update follows the latest player state. A warm hit is returned immediately
// for presentation alongside the track change, without an extra notification.
// Repeated snapshots are cheap. An empty SongID retires both slots.
func (q *Queue) Update(s Playback) []ResolvedLine {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		s = Playback{}
	}
	var hit []ResolvedLine
	if !q.current.matches(s.SongID, s.Language) {
		if q.current != nil {
			q.current.cancel()
			q.current = nil
		}
		if q.ahead.matches(s.SongID, s.Language) {
			q.current, q.ahead = q.ahead, nil
			switch {
			case q.current.lines == nil && !q.remote:
				q.current.promoter.PromoteFromContext(q.ctx)
			case len(q.current.lines) > 0:
				hit = q.current.lines
			default:
				q.current.cancel()
				q.current = q.start(s.SongID, s.Language, false)
			}
		} else if s.SongID != "" && !s.Loading {
			q.current = q.start(s.SongID, s.Language, false)
		}
	}
	if s.SongID == "" || s.AheadID == s.SongID {
		s.AheadID = ""
	}
	if !q.ahead.matches(s.AheadID, s.Language) {
		if q.ahead != nil {
			q.ahead.cancel()
			q.ahead = nil
		}
		if s.AheadID != "" && q.current != nil {
			q.ahead = q.start(s.AheadID, s.Language, true)
		}
	}
	return hit
}

// Current returns a read-only snapshot. A nil slice means no answer yet.
func (q *Queue) Current() (string, []ResolvedLine, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.current == nil || q.ctx.Err() != nil {
		return "", nil, nil
	}
	return q.current.id, q.current.lines, q.current.err
}

// Wait drains reads and notifications. Stop sending updates before waiting.
func (q *Queue) Wait() { q.workers.Wait() }

func (q *Queue) start(id, language string, ahead bool) *request {
	if q.lookup == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(q.ctx)
	r := &request{id: id, language: language, cancel: cancel}
	work := ctx
	if ahead {
		r.promoter, work = schedule.NewPriorityPromoter(schedule.WithPrefetch(ctx))
	}
	q.workers.Go(func() {
		defer cancel()
		lines, err := q.read(work, r)
		q.mu.Lock()
		// Some sources return empty lyrics even on a transient catalog miss.
		// Retry only after promotion, this time at foreground priority.
		if ahead && q.current == r && len(lines) == 0 && ctx.Err() == nil {
			q.mu.Unlock()
			lines, err = q.read(ctx, r)
			q.mu.Lock()
		}
		if ctx.Err() != nil || (q.current != r && q.ahead != r) {
			q.mu.Unlock()
			return
		}
		r.lines, r.err = lines, err
		notify := q.current == r && q.notify != nil
		q.mu.Unlock()
		if notify {
			q.notify()
		}
	})
	return r
}

func (q *Queue) read(ctx context.Context, r *request) ([]ResolvedLine, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lines, err := q.lookup(ctx, r.id, r.language)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil || lines == nil {
		lines = []ResolvedLine{}
	}
	return lines, err
}
