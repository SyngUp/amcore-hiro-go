package player

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/activity"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/lyrics"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

type options struct {
	lyrics     lyrics.Lookup
	language   string
	activity   Activity
	quality    string
	policy     playback.QualityPolicy
	overlap    time.Duration
	engine     []EngineOption
	next       func(current int, queue []amsdk.Song) int
	noAhead    bool
	qualityFor func(amsdk.Song) (string, playback.QualityPolicy)
	recovery   Recovery
}

// Option configures a [Player].
type Option func(*options)

// WithQuality sets the preferred rendition and constraints for all songs.
// The default is high with the resolver's normal fallbacks.
func WithQuality(quality string, policy playback.QualityPolicy) Option {
	return func(o *options) { o.quality, o.policy, o.qualityFor = quality, policy, nil }
}

// WithQualityFor selects quality per song at preparation time, including
// prefetch. The callback may run concurrently for different tracks.
func WithQualityFor(f func(amsdk.Song) (string, playback.QualityPolicy)) Option {
	return func(o *options) { o.qualityFor = f }
}

// WithSpatial enables local JOC rendering and defaults the requested quality
// to EC-3. Explicit WithQuality or WithQualityFor choices take precedence.
// A resolver fallback to AAC or ALAC still plays in its original layout.
func WithSpatial(layout spatial.Layout) Option {
	return func(o *options) {
		o.engine = append(o.engine, WithSpatialOutput(layout))
		if o.quality == "" && o.qualityFor == nil && layout != "" {
			o.quality = AtmosEC3
		}
	}
}

// WithRetry sets the transfer retry budget (negative disables retries) and
// an optional observer. Renewal stays bound to this session and rendition.
func WithRetry(retries int, observe func(RetryEvent)) Option {
	return func(o *options) { o.recovery = Recovery{Retries: retries, OnRetry: observe} }
}

// WithNext replaces automatic advancement only. Return an occurrence index
// in playback order, or -1 to stop. The queue is a copy. Keep the callback
// synchronous and do not call back into Player. Use SetUpcoming for async feeds.
func WithNext(f func(current int, queue []amsdk.Song) int) Option {
	return func(o *options) { o.next = f }
}

// WithoutPrefetch waits for a natural end before resolving the next song.
// This also disables scheduled joins and crossfades.
func WithoutPrefetch() Option { return func(o *options) { o.noAhead = true } }

// WithLyrics follows the selected song and the engine's actual successor.
// The lookup must be scoped to the same session and honor cancellation.
// Read Player.Lyrics on Changes. WithoutPrefetch disables lookahead only.
func WithLyrics(language string, lookup lyrics.Lookup) Option {
	return func(o *options) { o.language, o.lyrics = language, lookup }
}

// WithCrossfade requests a positive overlap instead of gapless playback.
func WithCrossfade(overlap time.Duration) Option {
	return func(o *options) { o.overlap = overlap }
}

// WithEngineOptions forwards WithCache, WithFades and WithSpectrum to NewEngine.
func WithEngineOptions(opts ...EngineOption) Option {
	return func(o *options) { o.engine = append(o.engine, opts...) }
}

// PlayerState includes the selected occurrence, even while loading or after
// failure. Index is zero-based in Queue order, or -1 with no selection.
// Ended means the queue finished. Err includes startup and playback errors;
// AheadErr is speculative and never stops the current song.
type PlayerState struct {
	Snapshot
	Song            amsdk.Song
	Index, Length   int
	Shuffle         bool
	Repeat          RepeatMode
	Loading, Closed bool
	Err, AheadErr   error
	// PrefetchID lets a host providing lyrics across a process boundary
	// follow the admitted successor without predicting the queue again.
	PrefetchID string
}

// Player owns a queue and an Engine. It never changes the account or library.
// History is opt-in. Close it before switching sessions.
type Player struct {
	session Session
	engine  *Engine
	opts    options
	life    context.Context
	cancel  context.CancelFunc
	changes chan struct{}
	lyrics  *lyrics.Queue

	// Serialize commands and engine commits, not resolution or downloads.
	mu            sync.Mutex
	queue         songQueue
	serial        uint64
	loading       context.CancelFunc
	startPos      time.Duration
	switchCancel  context.CancelFunc
	paused        bool
	finished      bool
	token         uint64
	next          *successor
	err, aheadErr error
	closed        bool
	reporting     activity.Song
	events        []func(Activity)
	draining      chan struct{}
}

type successor struct {
	pos      int // -1 records a host decision to stop after this occurrence
	key      string
	admitted bool
}

// New borrows a session. No audio cache is created unless requested.
func New(s Session, opts ...Option) (*Player, error) {
	if !ready(s) {
		return nil, amsdk.ErrStaleAccount
	}
	p := &Player{session: s, changes: make(chan struct{}, 1), queue: songQueue{pos: -1}}
	for _, opt := range opts {
		if opt != nil {
			opt(&p.opts)
		}
	}
	if p.opts.overlap < 0 {
		return nil, errors.New("player: negative crossfade")
	}
	p.life, p.cancel = context.WithCancel(context.Background())
	p.engine = NewEngine(Events{Ended: p.ended, Transitioned: p.transitioned, Error: p.failed}, p.opts.engine...)
	if l := p.engine.spatialLayout; l != "" && l.Channels() == 0 {
		p.cancel()
		p.engine.Close()
		return nil, spatial.ErrUnsupported
	}
	p.engine.SetHTTPClient(s.HTTPClient())
	if p.opts.lyrics != nil {
		p.lyrics = lyrics.NewQueue(p.life, p.opts.lyrics, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if !p.closed {
				p.signalLocked()
			}
		})
	}
	go func() {
		select {
		case <-s.Done():
			p.mu.Lock()
			p.closeLocked(amsdk.ErrStaleAccount)
			p.mu.Unlock()
		case <-p.life.Done():
		}
	}()
	return p, nil
}

// Engine exposes output, DSP, Sound Check, volume, spectrum and diagnostics.
// Leave transport, the ahead slot and Close to Player. For an entirely
// host-managed queue use NewEngine and Engine.PrepareSong instead.
func (p *Player) Engine() *Engine { return p.engine }

// Changes wakes one observer to read State. Notifications coalesce, carry
// no stale data, and stop on Close or session revocation. Poll State for
// buffering and playback position.
func (p *Player) Changes() <-chan struct{} { return p.changes }

func (p *Player) notifyLocked() {
	if p.lyrics != nil {
		var state lyrics.Playback
		if p.queue.pos >= 0 && p.err == nil {
			state = lyrics.Playback{SongID: p.queue.song(p.queue.pos).CatalogID, Language: p.opts.language,
				Loading: p.loading != nil, AheadID: p.prefetchIDLocked()}
		}
		p.lyrics.Update(state)
	}
	p.signalLocked()
}

func (p *Player) signalLocked() {
	select {
	case p.changes <- struct{}{}:
	default:
	}
}

func (p *Player) prefetchIDLocked() string {
	if p.next == nil || !p.next.admitted {
		return ""
	}
	return p.queue.song(p.next.pos).CatalogID
}

// Lyrics returns the selected catalog ID, read-only lines and lookup error.
// Nil lines mean pending or disabled. Lookup failures never stop playback.
func (p *Player) Lyrics() (string, []lyrics.ResolvedLine, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lyrics == nil || p.checkLocked() != nil {
		return "", nil, nil
	}
	p.syncLocked()
	return p.lyrics.Current()
}

func (p *Player) checkLocked() error {
	if !p.closed && !p.session.Ready() {
		p.closeLocked(amsdk.ErrStaleAccount)
	}
	if p.closed {
		if p.err != nil {
			return p.err
		}
		return amsdk.ErrClosed
	}
	return nil
}

// State returns a consistent view of the queue and engine.
func (p *Player) State() PlayerState {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkLocked()
	s := p.engine.State()
	q := &p.queue
	pos := q.pos
	// Engine adoption precedes delivery of Transitioned.
	promoted := p.promoted(s)
	if promoted {
		pos = p.next.pos
	}
	st := PlayerState{Snapshot: s, Index: pos, Length: len(q.order), Shuffle: q.shuffle, Repeat: q.repeat,
		Loading: p.loading != nil, Closed: p.closed, Err: p.err, AheadErr: p.aheadErr}
	if pos >= 0 {
		st.Song = q.song(pos)
	}
	if !promoted {
		st.PrefetchID = p.prefetchIDLocked()
	}
	if p.token == 0 {
		st.Token = 0 // Engine.Stop retires an activation by incrementing its token
	}
	if p.loading != nil && st.Position == 0 && p.startPos > 0 {
		st.Position = p.startPos
	}
	// Only report an end when the queue, not just one decoder, finished.
	st.Ended = p.finished
	st.Failed = s.Failed || p.err != nil
	return st
}

// Queue returns a copy of the songs in playback order.
func (p *Player) Queue() []amsdk.Song {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkLocked()
	return p.queueLocked()
}

func (p *Player) queueLocked() []amsdk.Song {
	songs := make([]amsdk.Song, len(p.queue.order))
	for i := range songs {
		songs[i] = p.queue.song(i)
	}
	return songs
}

// SyncAnchor anchors a live playback position to a monotonic wall-clock moment.
// At any later time now, the live target position is Offset + now.Sub(At).
// A zero At represents a static position equal to Offset.
type SyncAnchor struct {
	Offset time.Duration
	At     time.Time
}

// IsLive reports whether the anchor advances with wall-clock time.
func (a SyncAnchor) IsLive() bool { return !a.At.IsZero() }

// PositionAt returns the anchored playback position at now, clamped >= 0.
func (a SyncAnchor) PositionAt(now time.Time) time.Duration {
	pos := a.Offset
	if !a.At.IsZero() {
		pos += now.Sub(a.At)
	}
	if pos < 0 {
		return 0
	}
	return pos
}

// Play replaces the queue and starts its first song. The context bounds
// startup only. A newer play, skip, Stop or Close cancels a pending start.
func (p *Player) Play(ctx context.Context, songs ...amsdk.Song) error {
	return p.PlayAt(ctx, 0, songs...)
}

// PlayAt replaces the queue and starts its first song at position.
// A non-positive position behaves like Play; a position at or beyond the
// opened track's duration starts from the beginning.
func (p *Player) PlayAt(ctx context.Context, position time.Duration, songs ...amsdk.Song) error {
	return p.PlaySynced(ctx, SyncAnchor{Offset: position}, songs...)
}

// PlaySynced replaces the queue and starts its first song synchronized to
// anchor, compensating for stream resolution, range/segment fetch, and initial
// decode latency right up to the moment audio output begins. When anchor.At is
// zero it behaves like PlayAt(ctx, anchor.Offset, songs...).
func (p *Player) PlaySynced(ctx context.Context, anchor SyncAnchor, songs ...amsdk.Song) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkLocked(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(songs) == 0 {
		return ErrQueueBoundary
	}
	if anchor.Offset < 0 && !anchor.IsLive() {
		anchor.Offset = 0
	}
	p.freezeLocked()
	p.queue.reset(songs)
	return p.startSyncedLocked(ctx, 0, anchor, activity.EndChangedItem)
}

// Next starts the following song. At a boundary playback is unchanged.
func (p *Player) Next(ctx context.Context) error { return p.skip(ctx, 1) }

// Previous starts the preceding song.
func (p *Player) Previous(ctx context.Context) error { return p.skip(ctx, -1) }

func (p *Player) skip(ctx context.Context, delta int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkLocked(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.syncLocked()
	pos := p.queue.step(delta, false)
	if pos < 0 {
		return ErrQueueBoundary
	}
	reason := activity.EndSkippedForward
	if delta < 0 {
		reason = activity.EndSkippedBackward
	}
	return p.startLocked(ctx, pos, reason)
}

func (p *Player) prepare(ctx context.Context, key string, song amsdk.Song, ahead bool) (*TrackHandle, error) {
	quality, policy := p.opts.quality, p.opts.policy
	if p.opts.qualityFor != nil {
		quality, policy = p.opts.qualityFor(song)
	}
	req, err := song.Request(quality, policy)
	if err != nil {
		return nil, err
	}
	req.Ahead = ahead
	return p.engine.prepareSong(ctx, p.life, p.session, key, req, p.opts.recovery, nil)
}

// startLocked temporarily releases mu while opening the selected occurrence.
func (p *Player) startLocked(parent context.Context, pos, reason int) error {
	return p.startSyncedLocked(parent, pos, SyncAnchor{}, reason)
}

func (p *Player) startSyncedLocked(parent context.Context, pos int, anchor SyncAnchor, reason int) error {
	p.cancelSwitchLocked()
	if p.loading != nil {
		p.loading()
	}
	stopped := p.engine.Stop() // unschedule the transition but keep a claimable decoder
	p.endActivityLocked(stopped.Position, reason)
	plan := p.next
	// A plan still waiting for the download watermark has no work to
	// reuse. Start foreground resolution instead of waking a background job.
	if plan == nil || plan.pos != pos || !plan.admitted {
		p.engine.ClearAhead()
		plan = nil
	}
	p.serial++
	serial := p.serial
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Pause may have reached the output after EOF but before our callback.
	p.paused = p.paused && reason == activity.EndNaturalEnd
	initialPos := anchor.PositionAt(time.Now())
	p.loading, p.startPos, p.token, p.next = cancel, initialPos, 0, nil
	p.finished = false
	p.err, p.aheadErr, p.queue.pos = nil, nil, pos
	song := p.queue.song(pos)
	p.notifyLocked()
	p.mu.Unlock()

	var h *TrackHandle
	var err error
	if plan != nil {
		h = p.engine.ClaimAhead(ctx, plan.key)
	}
	if h == nil && ctx.Err() == nil {
		h, err = p.prepare(ctx, strconv.FormatUint(serial, 10), song, false)
	}

	var (
		startPos  time.Duration
		preseeked bool
	)
	if err == nil && ctx.Err() == nil {
		startPos, preseeked, err = primeSyncedPosition(ctx, h, anchor)
	}

	p.mu.Lock()
	if p.closed || p.serial != serial {
		h.Close()
		return context.Canceled
	}
	if stale := p.checkLocked(); stale != nil {
		h.Close()
		return stale
	}
	p.loading = nil
	p.startPos = 0
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		if !preseeked {
			startPos = max(0, anchor.Offset)
			if dur := durationOf(h); startPos > 0 && dur > 0 && startPos >= dur {
				startPos = 0
			}
		}
		var act Activation
		act, err = p.engine.Activate(h, ActivationRequest{Position: startPos, Paused: p.paused, Preseeked: preseeked, SyncAnchor: anchor})
		if err == nil {
			p.token = act.Token
			if !p.paused {
				p.startActivityLocked(act.Position, act.Duration, startPos > 0)
			}
			p.prefetchLocked()
		} else {
			p.engine.Stop()
		}
	} else {
		h.Close()
		p.engine.ClearAhead()
	}
	p.err = err
	p.notifyLocked()
	return err
}

func (p *Player) nextLocked() int {
	if p.next != nil {
		return p.next.pos
	}
	if p.opts.next == nil {
		return p.queue.step(1, true)
	}
	pos := p.opts.next(p.queue.pos, p.queueLocked())
	if pos < 0 || pos >= len(p.queue.order) {
		return -1
	}
	return pos
}

func (p *Player) prefetchLocked() {
	if p.opts.noAhead || p.token == 0 || p.err != nil {
		return
	}
	pos := p.nextLocked()
	if pos < 0 {
		if p.opts.next != nil {
			p.next = &successor{pos: -1}
		}
		return
	}
	p.serial++
	plan := &successor{pos: pos, key: strconv.FormatUint(p.serial, 10)}
	p.next = plan
	song := p.queue.song(pos)
	done := p.engine.Prefetch(p.life, plan.key, func(ctx context.Context) (*TrackHandle, error) {
		// This callback runs only after the audio watermark opens. An early
		// manual claim may already have made this plan the current song.
		p.mu.Lock()
		if p.next != plan || p.closed {
			p.mu.Unlock()
			return nil, context.Canceled
		}
		plan.admitted = true
		p.notifyLocked()
		p.mu.Unlock()
		return p.prepare(ctx, plan.key, song, true)
	})
	go func() {
		err := <-done
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.next != plan || p.checkLocked() != nil {
			return
		}
		if err == nil {
			err = p.engine.QueueAhead(p.token, plan.key, p.opts.overlap)
		}
		if err != nil && !p.engine.State().Ended {
			p.aheadErr = err
			p.notifyLocked()
		}
	}()
}

func (p *Player) promoted(s Snapshot) bool {
	return p.next != nil && p.next.pos >= 0 && s.Token == p.token+1
}

// A command can win the race with Transitioned after the mixer has
// committed. Only the owned ahead slot can change the token under our lock.
func (p *Player) syncLocked() {
	if p.adoptLocked() {
		p.prefetchLocked()
		p.notifyLocked()
	}
}

func (p *Player) adoptLocked() bool {
	s := p.engine.State()
	if !p.promoted(s) {
		return false
	}
	p.queue.pos, p.token, p.next, p.aheadErr = p.next.pos, s.Token, nil, nil
	p.cancelSwitchLocked()
	p.endActivityLocked(p.reporting.Duration, activity.EndNaturalEnd)
	p.startActivityLocked(s.Position, s.Duration, false)
	return true
}

func (p *Player) transitioned(ev TransitionEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checkLocked() == nil && ev.Previous.Token == p.token && p.next != nil && p.next.key == ev.Key {
		p.syncLocked()
	}
}

func (p *Player) ended(ev EndedEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checkLocked() != nil || p.token != ev.Token || !p.engine.State().Ended {
		return
	}
	p.endActivityLocked(ev.Position, activity.EndNaturalEnd)
	p.cancelSwitchLocked()
	if pos := p.nextLocked(); pos >= 0 {
		p.startLocked(p.life, pos, activity.EndNaturalEnd) // asynchronous errors surface in State
	} else {
		p.next = nil
		p.finished = true
		p.notifyLocked()
	}
}

func (p *Player) failed(ev ErrorEvent) {
	if ev.Token == 0 {
		return // ordered by the per-prefetch result channel instead
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checkLocked() == nil && p.token == ev.Token {
		p.cancelSwitchLocked()
		p.endActivityLocked(ev.Position, activity.EndOther)
		p.engine.ClearAhead()
		p.err, p.next, p.aheadErr = ev.Err, nil, nil
		p.notifyLocked()
	}
}

// SetUpcoming replaces everything after the selected occurrence, preserving
// the current decoder and history. With no songs it clears the upcoming list.
func (p *Player) SetUpcoming(songs ...amsdk.Song) error {
	return p.edit(func(q *songQueue) error {
		if q.pos < 0 {
			return ErrQueueBoundary
		}
		q.upcoming(songs)
		return nil
	})
}

// SetShuffle starts a shuffled cycle at the current occurrence. Turning it
// off restores the original order without restarting the current song.
func (p *Player) SetShuffle(on bool) error {
	return p.edit(func(q *songQueue) error {
		if on != q.shuffle {
			q.shuffle = on
			q.reorder()
		}
		return nil
	})
}

// SetRepeat changes the handoff policy without interrupting playback.
func (p *Player) SetRepeat(mode RepeatMode) error {
	if mode > RepeatAll {
		return errors.New("player: invalid repeat mode")
	}
	return p.edit(func(q *songQueue) error {
		q.repeat = mode
		return nil
	})
}

// RefreshPrefetch freezes and drops any stale speculative ahead slot and
// re-evaluates prefetch for the current track without mutating the queue or
// repeat mode.
func (p *Player) RefreshPrefetch() error {
	return p.edit(func(*songQueue) error { return nil })
}

func (p *Player) edit(change func(*songQueue) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkLocked(); err != nil {
		return err
	}
	p.freezeLocked()
	if err := change(&p.queue); err != nil {
		return err
	}
	if !p.engine.State().Ended {
		p.prefetchLocked()
	}
	p.notifyLocked()
	return nil
}

// Freeze the ahead slot before changing the queue. A committed handoff may
// still be waiting for its callback: account for it before losing its index.
func (p *Player) freezeLocked() {
	if p.next != nil {
		p.engine.ClearAhead()
		p.adoptLocked()
		p.next, p.aheadErr = nil, nil
	}
}

// Pause also applies to a song still loading.
func (p *Player) Pause() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkLocked(); err != nil {
		return err
	}
	p.paused = true
	st := p.engine.Pause()
	p.syncLocked()
	p.endActivityLocked(st.Position, activity.EndPaused)
	p.notifyLocked()
	return nil
}

// Resume starts a paused song, or replays a finished song.
func (p *Player) Resume() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkLocked(); err != nil {
		return err
	}
	if p.loading == nil {
		st, err := p.engine.Resume()
		if err != nil {
			return err
		}
		p.syncLocked()
		p.startActivityLocked(st.Position, st.Duration, !p.finished)
		if p.next == nil {
			p.prefetchLocked()
		}
	}
	p.paused, p.finished = false, false
	p.notifyLocked()
	return nil
}

// Seek moves within the current song.
func (p *Player) Seek(position time.Duration) error {
	return p.SeekFor(0, position)
}

// SeekFor guards a gesture with its activation token, as in Engine.SeekFor.
func (p *Player) SeekFor(token uint64, position time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkLocked(); err != nil {
		return err
	}
	st, err := p.engine.SeekFor(token, position)
	if err != nil {
		return err
	}
	p.syncLocked()
	if id := p.reporting.ID; id != "" {
		p.reportLocked(func(a Activity) { a.Seek(id, st.From, st.Position, st.Duration) })
	}
	p.finished = false
	p.notifyLocked()
	return nil
}

func (p *Player) resetLocked() {
	p.cancelSwitchLocked()
	if p.loading != nil {
		p.loading()
	}
	p.serial++
	p.loading, p.startPos, p.next, p.token = nil, 0, nil, 0
	p.finished = false
	p.err, p.aheadErr = nil, nil
	p.queue.reset(nil)
}

// Stop cancels startup, playback and prefetch, and clears the queue.
func (p *Player) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.freezeLocked()
	p.resetLocked()
	st := p.engine.Stop()
	p.endActivityLocked(st.Position, activity.EndExited)
	p.engine.ClearAhead()
	p.notifyLocked()
}

func primeSyncedPosition(ctx context.Context, h *TrackHandle, anchor SyncAnchor) (time.Duration, bool, error) {
	if !anchor.IsLive() || h == nil || h.Player == nil || h.liveStream() {
		return max(0, anchor.Offset), false, nil
	}
	dur := durationOf(h)
	clamp := func(d time.Duration) time.Duration {
		if d < 0 || (dur > 0 && d >= dur) {
			return 0
		}
		return d
	}
	const (
		maxPasses       = 5
		refineThreshold = 15 * time.Millisecond
		maxLead         = 8 * time.Second
		endMargin       = 250 * time.Millisecond
	)
	lead := 250 * time.Millisecond
	if h.cached {
		lead = 30 * time.Millisecond
	}
	var lastPos time.Duration
	for pass := range maxPasses {
		passStart := time.Now()
		baseNow := anchor.PositionAt(passStart)
		if dur > 0 && baseNow >= dur {
			if pass > 0 && lastPos == 0 {
				return 0, true, nil
			}
			h.Player.Seek(0)
			if err := h.Player.WaitReady(ctx); err != nil {
				return 0, false, err
			}
			return 0, true, nil
		}
		useLead := lead
		if dur > 0 && baseNow+useLead >= dur-endMargin {
			useLead = max(0, dur-endMargin-baseNow)
		}
		target := clamp(baseNow + useLead)
		if pass > 0 && target == 0 && lastPos == 0 {
			return 0, true, nil
		}
		h.Player.Seek(target)
		if err := h.Player.WaitReady(ctx); err != nil {
			return 0, false, err
		}
		readyAt := time.Now()
		passDur := readyAt.Sub(passStart)
		lastPos = target
		nowPos := clamp(anchor.PositionAt(readyAt))
		if nowPos == 0 {
			return target, true, nil
		}
		if target >= nowPos {
			wait := target - nowPos
			if wait <= refineThreshold {
				return target, true, nil
			}
			if wait <= maxLead+time.Second {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
					return target, true, nil
				case <-ctx.Done():
					timer.Stop()
					return 0, false, ctx.Err()
				}
			}
		}
		behind := nowPos - target
		if behind <= refineThreshold {
			return target, true, nil
		}
		// Lead ahead of the observed seek + decode latency so the next pass
		// lands ahead of live and waits cleanly to the exact millisecond.
		if pass == 0 && passDur > 600*time.Millisecond {
			// On pass 1, prefer a moderate lead in case the refinement hits
			// the already-open seek window (same HLS segment).
			lead = min(max(passDur/2, 400*time.Millisecond), 1500*time.Millisecond)
		} else {
			lead = min(max(passDur*13/10+300*time.Millisecond, 300*time.Millisecond), maxLead)
		}
	}
	return lastPos, true, nil
}

// Close releases the engine and closes Changes. The caller owns the session.
func (p *Player) Close() {
	p.mu.Lock()
	p.closeLocked(nil)
	done := p.draining
	p.mu.Unlock()
	if p.lyrics != nil {
		p.lyrics.Wait()
	}
	if done != nil {
		<-done
	}
}

func (p *Player) closeLocked(err error) {
	if p.closed {
		return
	}
	if err == nil {
		p.freezeLocked()
		p.endActivityLocked(p.engine.State().Position, activity.EndExited)
	}
	p.resetLocked()
	p.closed, p.err = true, err
	p.cancel()
	p.engine.Close()
	select {
	case <-p.changes:
	default:
	}
	close(p.changes)
}
