package player

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/activity"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

type songSession struct {
	url     string
	done    chan struct{}
	resolve func(context.Context, playback.Request) error
}

func newSongSession(t *testing.T) *songSession {
	t.Helper()
	srv, _, _ := m4aServer(t)
	return &songSession{url: srv.URL, done: make(chan struct{})}
}

func (s *songSession) Ready() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}
func (s *songSession) Done() <-chan struct{}     { return s.done }
func (*songSession) HTTPClient() *http.Client    { return http.DefaultClient }
func (*songSession) Scope() playback.Scope       { return playback.Scope{AccountID: "test"} }
func (*songSession) Invalidate(playback.Request) {}
func (s *songSession) Resolve(ctx context.Context, r playback.Request) (*playback.Stream, error) {
	if s.resolve != nil {
		if err := s.resolve(ctx, r); err != nil {
			return nil, err
		}
	}
	return &playback.Stream{URL: s.url, CacheScope: s.Scope().AudioKey(r.Policy, r.Quality), Type: "m4a", Quality: r.Quality, Codec: "aac"}, nil
}

func newTestPlayer(t *testing.T, s Session, opts ...Option) *Player {
	t.Helper()
	p, err := New(s, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	p.Engine().SetVolume(0)
	return p
}

func waitScheduled(t *testing.T, p *Player) {
	t.Helper()
	e := p.Engine()
	waitFor(t, "scheduled decoder", 3*time.Second, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.ahead != nil && e.ahead.next != nil
	})
}

func TestPlayerTransitionCommitsOccurrenceOnce(t *testing.T) {
	p := newTestPlayer(t, newSongSession(t), WithCrossfade(40*time.Millisecond))
	songs := []amsdk.Song{{CatalogID: "1", Title: "first"}, {CatalogID: "1", Title: "second"}, {CatalogID: "3"}}
	ctx, cancel := context.WithCancel(t.Context())
	if err := p.Play(ctx, songs...); err != nil {
		t.Fatal(err)
	}
	cancel() // startup deadline must not tear down playback or prefetch
	songs[1].Title = "mutated"
	first := p.State()
	waitScheduled(t, p)
	key := p.Engine().AheadKey()
	if err := p.Seek(first.Duration - 120*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "real mixer handoff", 4*time.Second, func() bool { return p.State().Index == 1 })
	waitScheduled(t, p)
	second := p.State()
	if second.Token != first.Token+1 || second.Song.Title != "second" || key == p.Engine().AheadKey() {
		t.Fatalf("wrong occurrence: %+v", second)
	}
	// Late delivery cannot commit either a second transition or a natural end.
	old := EndedEvent{Token: first.Token, TrackID: "1"}
	p.transitioned(TransitionEvent{Previous: old, Key: key, Token: second.Token})
	p.ended(old)
	p.failed(ErrorEvent{Token: first.Token, Err: errors.New("old")})
	if st := p.State(); st.Index != 1 || st.Err != nil || st.Token != second.Token {
		t.Fatal(st)
	}
}

type activityLog []string

func (l *activityLog) Start(s activity.Song, _ time.Duration, resumed bool) {
	if resumed {
		*l = append(*l, "resume "+s.ID)
	} else {
		*l = append(*l, "start "+s.ID)
	}
}

func (l *activityLog) End(id string, _ time.Duration, _ int, _ time.Duration) {
	*l = append(*l, "end "+id)
}

func (l *activityLog) Seek(id string, _, _, _ time.Duration) {
	*l = append(*l, "seek "+id)
}

func TestActivityFollowsPlayedOccurrencesNotPrefetch(t *testing.T) {
	var log activityLog
	p := newTestPlayer(t, newSongSession(t), WithActivity(&log))
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "42"}, amsdk.Song{CatalogID: "42"}, amsdk.Song{CatalogID: "99"}); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(p.State().Duration - 150*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "duplicate handoff", 4*time.Second, func() bool { return p.State().Index == 1 })
	waitScheduled(t, p)
	p.Close()
	if !slices.Equal(log, []string{"start 42", "end 42", "resume 42", "seek 42", "end 42", "start 42", "end 42"}) {
		t.Fatalf("activity events: %v", log)
	}
}

func TestPlayerReportsStartupCooldown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	p := newTestPlayer(t, &songSession{url: srv.URL, done: make(chan struct{})})
	err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"})
	if d := playback.Diagnose(err); d.Status != 429 || d.RetryAfter != time.Minute {
		t.Fatalf("startup lost cooldown: %v (%+v)", err, d)
	}
}

func TestPlayerPauseBeforeEndDelivery(t *testing.T) {
	p := newTestPlayer(t, newSongSession(t), WithoutPrefetch())
	ended := make(chan EndedEvent, 1)
	p.engine.events.Ended = func(ev EndedEvent) { ended <- ev }
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(p.State().Duration - 120*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-ended:
		if err := p.Pause(); err != nil {
			t.Fatal(err)
		}
		p.ended(ev)
	case <-time.After(4 * time.Second):
		t.Fatal("no end")
	}
	if st := p.State(); st.Index != 1 || st.Playing || st.Err != nil {
		t.Fatalf("lost pause during automatic advance: %+v", st)
	}
}

func TestPlayerCloseBeforeTransitionDelivery(t *testing.T) {
	var log activityLog
	p := newTestPlayer(t, newSongSession(t), WithActivity(&log))
	transition := make(chan TransitionEvent, 1)
	p.engine.events.Transitioned = func(ev TransitionEvent) { transition <- ev }
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	if err := p.Seek(p.State().Duration - 120*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-transition:
		p.Close()
		p.transitioned(ev)
	case <-time.After(4 * time.Second):
		t.Fatal("no transition")
	}
	if !slices.Equal(log, []string{"start 1", "seek 1", "end 1", "start 2", "end 2"}) {
		t.Fatalf("committed history: %v", log)
	}
}

type observingStore struct {
	*Cache
	downloads atomic.Int32
}

func (s *observingStore) Download(ctx context.Context, id, ask string, st *StreamInfo, opts DownloadOptions) *Download {
	if id != "" && ask == "high" && opts.Recovery.Retries == -1 && opts.Recovery.Refresh != nil {
		s.downloads.Add(1)
	}
	return StartDownload(ctx, st.URL, st.Size, nil, nil, opts)
}

func TestPlayerReplaceIndividualPolicies(t *testing.T) {
	session := newSongSession(t)
	store := &observingStore{Cache: NewCache(t.TempDir(), 1<<20)}
	p := newTestPlayer(t, session, WithoutPrefetch(), WithEngineOptions(WithAudioStore(store)),
		WithQualityFor(func(song amsdk.Song) (string, playback.QualityPolicy) {
			return "high", playback.QualityPolicy{Mode: playback.Strict}
		}), WithRetry(-1, nil), WithNext(func(pos int, songs []amsdk.Song) int {
			songs[0].Title = "outside"
			if pos == 0 {
				return 2
			}
			return -1
		}))
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}, amsdk.Song{CatalogID: "3"}); err != nil {
		t.Fatal(err)
	}
	if p.Engine().AheadKey() != "" || store.downloads.Load() != 1 {
		t.Fatal("prepared an unrequested track or lost the transfer policy")
	}
	if err := p.Seek(p.State().Duration - 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "custom advance", 4*time.Second, func() bool {
		st := p.State()
		return st.Index == 2 && st.Playing
	})
	if p.Queue()[0].Title != "" || store.downloads.Load() != 2 {
		t.Fatal("callback mutated the queue or unexpected transfer count")
	}
}

func TestPlayerCustomStopDecisionSurvivesResumeAndEOF(t *testing.T) {
	var calls atomic.Int32
	p := newTestPlayer(t, newSongSession(t), WithNext(func(_ int, _ []amsdk.Song) int {
		calls.Add(1)
		return -1
	}))
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(p.State().Duration - 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "custom stop", 4*time.Second, func() bool { return p.State().Ended })
	if n := calls.Load(); n != 1 {
		t.Fatalf("selected a successor %d times for the same occurrence", n)
	}
}

func TestClaimBeforeAdmissionResolvesInForeground(t *testing.T) {
	t.Parallel()
	s := newSongSession(t)
	var background atomic.Int32
	s.resolve = func(_ context.Context, req playback.Request) error {
		if req.Ahead {
			background.Add(1)
			return errors.New("not admitted")
		}
		return nil
	}
	p := newTestPlayer(t, s)
	// Hold the player lock through selection so that the prefetch worker
	// cannot pass admission before the manual skip.
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queue.reset([]amsdk.Song{{CatalogID: "1"}, {CatalogID: "2"}})
	p.token = 1
	p.prefetchLocked()
	if err := p.startLocked(t.Context(), 1, activity.EndSkippedForward); err != nil {
		t.Fatal(err)
	}
	if background.Load() != 0 || p.queue.pos != 1 {
		t.Fatalf("foreground skip made %d speculative requests, position=%d", background.Load(), p.queue.pos)
	}
}

func TestPlayerQueueTakeoverAndClaim(t *testing.T) {
	s := newSongSession(t)
	var calls atomic.Int32
	s.resolve = func(_ context.Context, r playback.Request) error {
		if r.ID == "3" {
			calls.Add(1)
			if !r.Ahead {
				return errors.New("expected prefetch")
			}
		}
		return nil
	}
	p := newTestPlayer(t, s)
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	token := p.State().Token
	if err := p.SetUpcoming(amsdk.Song{CatalogID: "3"}); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	if st := p.State(); st.Playing || st.Token != token || p.Queue()[1].CatalogID != "3" {
		t.Fatal(st)
	}
	if err := p.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := p.State(); st.TrackID != "3" || calls.Load() != 1 || st.Index != 1 {
		t.Fatal(st, calls.Load())
	}
	if err := p.Next(t.Context()); !errors.Is(err, ErrQueueBoundary) {
		t.Fatal(err)
	}
	if err := p.Previous(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.SetRepeat(RepeatOne); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	if st := p.State(); st.TrackID != "1" || !st.Playing || st.Repeat != RepeatOne {
		t.Fatal(st)
	}
}

func TestPlayerSkipSupersedesBlockedClaim(t *testing.T) {
	s := newSongSession(t)
	blocked, canceled := make(chan struct{}), make(chan struct{})
	s.resolve = func(ctx context.Context, r playback.Request) error {
		if r.ID == "2" {
			close(blocked)
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		}
		return nil
	}
	p := newTestPlayer(t, s)
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}, amsdk.Song{CatalogID: "3"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("no prefetch")
	}
	done := make(chan error, 1)
	go func() { done <- p.Next(t.Context()) }()
	waitFor(t, "claim", time.Second, func() bool { st := p.State(); return st.Loading && st.Index == 1 })
	if err := p.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("superseded prefetch not canceled")
	}
	if st := p.State(); st.Index != 2 || st.TrackID != "3" || st.Err != nil || st.AheadErr != nil {
		t.Fatal(st)
	}
}

func TestPlayerLateResolveCannotReplaceNewPlay(t *testing.T) {
	s := newSongSession(t)
	started, release := make(chan struct{}), make(chan struct{})
	s.resolve = func(ctx context.Context, r playback.Request) error {
		if r.ID == "1" {
			close(started)
			<-release // an upstream call that returns after cancellation
			return errors.New("late failure")
		}
		if r.Quality != "lossless" || r.Policy.Mode != playback.Strict {
			return errors.New("lost quality selection")
		}
		return nil
	}
	p := newTestPlayer(t, s, WithQuality("lossless", playback.QualityPolicy{Mode: playback.Strict}))
	result := make(chan error, 1)
	go func() { result <- p.Play(t.Context(), amsdk.Song{CatalogID: "1"}) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("no resolution")
	}
	err := p.Play(t.Context(), amsdk.Song{CatalogID: "2"})
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.Play(ctx, amsdk.Song{CatalogID: "3"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if st := p.State(); st.TrackID != "2" || st.Err != nil || !st.Playing {
		t.Fatal(st)
	}
	p.Stop()
	if st := p.State(); st.Playing || st.Index != -1 || st.Length != 0 || st.Closed {
		t.Fatal(st)
	}
}

func TestPlayerPrefetchFailureRetriesOnlyAtEnd(t *testing.T) {
	s := newSongSession(t)
	fail := errors.New("unavailable")
	var attempts atomic.Int32
	s.resolve = func(_ context.Context, r playback.Request) error {
		if r.ID == "2" {
			attempts.Add(1)
			return fail
		}
		return nil
	}
	p := newTestPlayer(t, s)
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}, amsdk.Song{CatalogID: "3"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "prefetch failure", 2*time.Second, func() bool { return errors.Is(p.State().AheadErr, fail) })
	first := p.State()
	if first.Err != nil || !first.Playing || attempts.Load() != 1 {
		t.Fatal(first)
	}
	if err := p.Seek(first.Duration - 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "foreground failure", 4*time.Second, func() bool { return errors.Is(p.State().Err, fail) })
	if st := p.State(); st.Index != 1 || st.Playing || st.Loading || attempts.Load() != 2 {
		t.Fatal(st)
	}
	if err := p.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(p.State().Duration - 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "queue finished", 4*time.Second, func() bool { return p.State().Ended })
}

func TestPlayerSessionRevocation(t *testing.T) {
	s := newSongSession(t)
	p := newTestPlayer(t, s)
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	close(s.done)
	timer := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-p.Changes():
			if !ok {
				if st := p.State(); !st.Closed || st.Playing || st.Index != -1 || !errors.Is(st.Err, amsdk.ErrStaleAccount) || p.Engine().AheadKey() != "" {
					t.Fatal(st)
				}
				return
			}
		case <-timer:
			t.Fatal("session closed with buffered audio still active")
		}
	}
}

func TestPlayerConcurrentClose(t *testing.T) {
	s := newSongSession(t)
	entered := make(chan struct{})
	s.resolve = func(ctx context.Context, _ playback.Request) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	p := newTestPlayer(t, s)
	result := make(chan error, 1)
	go func() { result <- p.Play(t.Context(), amsdk.Song{CatalogID: "1"}) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no startup")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			p.State()
			p.SetShuffle(true)
			p.Pause()
			p.Close()
			p.Stop()
		})
	}
	wg.Wait()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "2"}); !errors.Is(err, amsdk.ErrClosed) {
		t.Fatal(err)
	}
	if _, ok := <-p.Changes(); ok {
		t.Fatal("stale event after Close")
	}
}

func TestPrepareSongScopedOffline(t *testing.T) {
	s := newSongSession(t)
	policy := playback.QualityPolicy{Mode: playback.Strict}
	var calls atomic.Int32
	offline := errors.New("offline")
	s.resolve = func(_ context.Context, r playback.Request) error {
		if calls.Add(1) > 1 {
			return offline
		}
		if r.Policy != policy || r.Quality != "high" {
			return errors.New("wrong request")
		}
		return nil
	}
	cache := NewCache(t.TempDir(), 4<<20)
	e := NewEngine(Events{}, WithCache(cache))
	defer e.Close()
	e.SetHTTPClient(s.HTTPClient())
	req := playback.Request{ID: "1", Quality: "high", Policy: policy}
	h, err := e.PrepareSong(t.Context(), t.Context(), s, "a", req)
	if err != nil {
		t.Fatal(err)
	}
	key := playback.ScopedID(s.Scope().AudioKey(policy, "high"), "1")
	waitFor(t, "scoped cache", 2*time.Second, func() bool { return cache.Has(key, "high") })
	h.Close()
	h, err = e.PrepareSong(t.Context(), t.Context(), s, "b", req)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if !h.cached || h.Key != "b" || calls.Load() != 1 {
		t.Fatal("missed offline cache")
	}
	station := req
	station.Kind = playback.KindRadio
	if _, err = e.PrepareSong(t.Context(), t.Context(), s, "live", station); !errors.Is(err, offline) {
		t.Fatalf("numeric station used song cache: %v", err)
	}
	req.Policy = playback.QualityPolicy{}
	if _, err = e.PrepareSong(t.Context(), t.Context(), s, "c", req); !errors.Is(err, offline) {
		t.Fatal(err)
	}
}

func newALACSongSession(t *testing.T) *songSession {
	t.Helper()
	b, err := os.ReadFile("testdata/seek.m4a")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return &songSession{url: srv.URL, done: make(chan struct{})}
}

func TestPlayerPlayAt(t *testing.T) {
	s := newALACSongSession(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var gate atomic.Bool
	gate.Store(true)
	s.resolve = func(ctx context.Context, r playback.Request) error {
		if r.Ahead || !gate.Load() {
			return nil
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var log activityLog
	p := newTestPlayer(t, s, WithActivity(&log), WithoutPrefetch())
	wantPos := 800 * time.Millisecond
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.PlayAt(t.Context(), wantPos, amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("PlayAt did not start resolving")
	}
	if st := p.State(); !st.Loading || st.Position != wantPos {
		t.Fatalf("loading state = %+v, want Loading with Position %v", st, wantPos)
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	st := p.State()
	if !st.Playing || st.Position < wantPos-50*time.Millisecond {
		t.Fatalf("PlayAt activated at %v (playing=%v), want >= %v", st.Position, st.Playing, wantPos)
	}
	gate.Store(false)
	// Next must start from the beginning, without inheriting startPos.
	if err := p.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	if next := p.State(); next.Index != 1 || next.Position >= wantPos/2 {
		t.Fatalf("Next inherited startPos: %+v", next)
	}
	// A position at or beyond duration resets to the start instead of instant EOF.
	if err := p.PlayAt(t.Context(), st.Duration+time.Second, amsdk.Song{CatalogID: "3"}); err != nil {
		t.Fatal(err)
	}
	if clamped := p.State(); !clamped.Playing || clamped.Ended || clamped.Position >= wantPos/2 {
		t.Fatalf("PlayAt past duration = %+v, want start from 0", clamped)
	}
	p.Close()
	if !slices.Equal(log, []string{"resume 1", "end 1", "start 2", "end 2", "start 3", "end 3"}) {
		t.Fatalf("activity events: %v", log)
	}
}

func TestPlayerPlayAtPausedDuringLoad(t *testing.T) {
	s := newALACSongSession(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	s.resolve = func(ctx context.Context, r playback.Request) error {
		if r.Ahead {
			return nil
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var log activityLog
	p := newTestPlayer(t, s, WithActivity(&log), WithoutPrefetch())
	wantPos := 600 * time.Millisecond
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.PlayAt(t.Context(), wantPos, amsdk.Song{CatalogID: "1"})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("PlayAt did not enter resolve")
	}
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	st := p.State()
	if st.Playing || st.Position < wantPos-50*time.Millisecond {
		t.Fatalf("paused PlayAt = %+v, want paused at ~%v", st, wantPos)
	}
	if len(log) != 0 {
		t.Fatalf("paused PlayAt emitted activity before Resume: %v", log)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if !slices.Equal(log, []string{"resume 1", "end 1"}) {
		t.Fatalf("activity after Resume: %v", log)
	}
}

func TestPlayerResolveRetriesTransientForegroundAndAutoNext(t *testing.T) {
	origDelay := resolveRetryBaseDelay
	resolveRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { resolveRetryBaseDelay = origDelay })

	var (
		mu            sync.Mutex
		callsBySong   = map[string]int{}
		prefetchCalls int
		observedRetry atomic.Int32
		nonRetryCalls atomic.Int32
	)
	s := newSongSession(t)
	s.resolve = func(_ context.Context, r playback.Request) error {
		mu.Lock()
		callsBySong[r.ID]++
		n := callsBySong[r.ID]
		if r.Ahead {
			prefetchCalls++
		}
		mu.Unlock()

		switch r.ID {
		case "1":
			// First foreground attempt hits a transient half-open EOF; retry succeeds.
			if n == 1 {
				return io.ErrUnexpectedEOF
			}
		case "2":
			// Speculative prefetch fails once and must NOT retry; natural auto-next
			// hits a transient timeout on its first attempt and succeeds on retry.
			if r.Ahead {
				return playback.HTTPFailure(&http.Response{StatusCode: http.StatusServiceUnavailable})
			}
			if n == 2 {
				return context.DeadlineExceeded
			}
		case "3":
			nonRetryCalls.Add(1)
			return playback.ErrQualityUnavailable
		}
		return nil
	}

	p := newTestPlayer(t, s, WithRetry(2, func(ev RetryEvent) {
		observedRetry.Add(1)
	}))
	songs := []amsdk.Song{{CatalogID: "1"}, {CatalogID: "2"}}
	if err := p.Play(t.Context(), songs...); err != nil {
		t.Fatalf("foreground Play after transient resolve EOF: %v", err)
	}
	// Wait for speculative prefetch of track 2 to fail once without retrying.
	waitFor(t, "prefetch failure", 3*time.Second, func() bool {
		return p.State().AheadErr != nil
	})
	mu.Lock()
	gotPrefetch := prefetchCalls
	mu.Unlock()
	if gotPrefetch != 1 {
		t.Fatalf("speculative prefetch resolve calls = %d, want 1 (zero extra retries)", gotPrefetch)
	}

	// Seek near the end of track 1 so natural auto-next resolves track 2 and retries past timeout.
	first := p.State()
	if err := p.Seek(first.Duration - 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "auto-next track 2 playing", 5*time.Second, func() bool {
		st := p.State()
		return st.Index == 1 && st.Playing && !st.Failed
	})
	if observedRetry.Load() < 2 {
		t.Fatalf("observed resolve retries = %d, want >= 2", observedRetry.Load())
	}

	// Non-retryable errors must fail immediately on the first attempt.
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "3"}); !errors.Is(err, playback.ErrQualityUnavailable) {
		t.Fatalf("Play(non-retryable) err = %v, want ErrQualityUnavailable", err)
	}
	if got := nonRetryCalls.Load(); got != 1 {
		t.Fatalf("non-retryable resolve calls = %d, want 1", got)
	}
}

func TestPlayerPlaySyncedCompensatesStartupLatency(t *testing.T) {
	sess := newSongSession(t)
	sess.resolve = func(ctx context.Context, _ playback.Request) error {
		select {
		case <-time.After(220 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p := newTestPlayer(t, sess)

	anchor := SyncAnchor{Offset: 100 * time.Millisecond, At: time.Now()}
	if err := p.PlaySynced(t.Context(), anchor, amsdk.Song{CatalogID: "1"}); err != nil {
		t.Fatalf("PlaySynced: %v", err)
	}
	st := p.State()
	want := anchor.PositionAt(time.Now())
	if !st.Playing || st.Failed {
		t.Fatalf("expected active playback, got %+v", st)
	}
	diff := st.Position - want
	if diff < 0 {
		diff = -diff
	}
	if st.Position < 280*time.Millisecond || diff > 100*time.Millisecond {
		t.Fatalf("PlaySynced position = %v, want within 100ms of %v (diff=%v)", st.Position, want, diff)
	}

	// Overshooting the track duration cleanly falls back to 0.
	overshoot := SyncAnchor{Offset: st.Duration + time.Second, At: time.Now()}
	if err := p.PlaySynced(t.Context(), overshoot, amsdk.Song{CatalogID: "1"}); err != nil {
		t.Fatalf("PlaySynced overshoot: %v", err)
	}
	if got := p.State().Position; got > 150*time.Millisecond {
		t.Fatalf("overshoot position = %v, want fallback near 0", got)
	}

	// Zero At behaves like static PlayAt.
	if err := p.PlaySynced(t.Context(), SyncAnchor{Offset: 250 * time.Millisecond}, amsdk.Song{CatalogID: "1"}); err != nil {
		t.Fatalf("PlaySynced static: %v", err)
	}
	if got := p.State().Position; got < 200*time.Millisecond || got > 400*time.Millisecond {
		t.Fatalf("static PlaySynced position = %v, want ~250ms", got)
	}
}

type slowSeekSyncDecoder struct {
	rate      int
	ch        int
	length    int64
	pos       int64
	seekDelay time.Duration
}

func (d *slowSeekSyncDecoder) SampleRate() int { return d.rate }
func (d *slowSeekSyncDecoder) Channels() int   { return d.ch }
func (d *slowSeekSyncDecoder) Len() int64      { return d.length }
func (d *slowSeekSyncDecoder) Read(dst []float32) (int, error) {
	if d.pos >= d.length {
		return 0, io.EOF
	}
	frames := min(int64(len(dst)/d.ch), d.length-d.pos)
	n := int(frames) * d.ch
	for i := range n {
		dst[i] = 0.02
	}
	d.pos += frames
	return n, nil
}
func (d *slowSeekSyncDecoder) SetPosition(frame int64) error {
	time.Sleep(d.seekDelay)
	d.pos = frame
	return nil
}

func TestPrimeSyncedPositionLeadsSlowSeek(t *testing.T) {
	t.Parallel()
	// Simulate a slow Hi-Res segment seek (450ms per seek). Lead-and-wait
	// must land ahead of live and sleep to the exact millisecond instead of
	// running out of passes with 450ms of stale lag.
	dec := &slowSeekSyncDecoder{
		rate:      96000,
		ch:        2,
		length:    96000 * 60,
		seekDelay: 450 * time.Millisecond,
	}
	ap := audio.NewPlayerWithBuffer(dec, 0, 0)
	t.Cleanup(ap.Close)
	h := &TrackHandle{Player: ap, Duration: 60 * time.Second}

	anchor := SyncAnchor{Offset: 10 * time.Second, At: time.Now()}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pos, preseeked, err := primeSyncedPosition(ctx, h, anchor)
	if err != nil {
		t.Fatalf("primeSyncedPosition: %v", err)
	}
	if !preseeked {
		t.Fatal("expected preseeked=true")
	}
	want := anchor.PositionAt(time.Now())
	diff := pos - want
	if diff < 0 {
		diff = -diff
	}
	if diff > 40*time.Millisecond {
		t.Fatalf("primeSyncedPosition landed at %v, want within 40ms of %v (diff=%v)", pos, want, diff)
	}
}

func TestPlayerNilOptionsAndRefreshPrefetch(t *testing.T) {
	var (
		mu      sync.Mutex
		quality = "high"
		aheadQ  []string
	)
	session := newSongSession(t)
	session.resolve = func(_ context.Context, r playback.Request) error {
		if r.ID == "2" {
			if !r.Ahead {
				t.Errorf("expected track 2 resolve to stay speculative (Ahead=true)")
			}
			mu.Lock()
			aheadQ = append(aheadQ, r.Quality)
			mu.Unlock()
		}
		return nil
	}

	p, err := New(session, nil, WithEngineOptions(nil), WithQualityFor(func(amsdk.Song) (string, playback.QualityPolicy) {
		mu.Lock()
		defer mu.Unlock()
		return quality, playback.QualityPolicy{}
	}), nil)
	if err != nil {
		t.Fatalf("New with nil options: %v", err)
	}
	p.Engine().SetVolume(0)

	if err := p.SetRepeat(RepeatAll); err != nil {
		t.Fatalf("SetRepeat: %v", err)
	}
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitScheduled(t, p)
	oldKey := p.Engine().AheadKey()

	mu.Lock()
	quality = "lossless"
	mu.Unlock()

	if err := p.RefreshPrefetch(); err != nil {
		t.Fatalf("RefreshPrefetch: %v", err)
	}
	if got := p.State().Repeat; got != RepeatAll {
		t.Fatalf("Repeat changed to %v, want RepeatAll", got)
	}
	waitFor(t, "refreshed prefetch", 4*time.Second, func() bool {
		e := p.Engine()
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.ahead != nil && e.ahead.next != nil && e.ahead.key != oldKey
	})

	mu.Lock()
	gotQualities := slices.Clone(aheadQ)
	mu.Unlock()
	if !slices.Equal(gotQualities, []string{"high", "lossless"}) {
		t.Fatalf("ahead prefetch qualities = %v, want [high lossless]", gotQualities)
	}

	p.Close()
	if err := p.RefreshPrefetch(); !errors.Is(err, amsdk.ErrClosed) {
		t.Fatalf("RefreshPrefetch on closed player = %v, want amsdk.ErrClosed", err)
	}
}

type failingAheadSession struct {
	*songSession
	failURL      string
	mu           sync.Mutex
	resolveAhead []bool
}

func (s *failingAheadSession) Resolve(ctx context.Context, r playback.Request) (*playback.Stream, error) {
	if r.ID == "2" {
		s.mu.Lock()
		s.resolveAhead = append(s.resolveAhead, r.Ahead)
		s.mu.Unlock()
		return &playback.Stream{
			URL:        s.failURL,
			CacheScope: s.Scope().AudioKey(r.Policy, r.Quality),
			Type:       "m4a",
			Quality:    r.Quality,
			Codec:      "aac",
		}, nil
	}
	return s.songSession.Resolve(ctx, r)
}

func TestPrefetchDisablesMediaRecoveryRetriesAndForegroundRefresh(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"http_403", http.StatusForbidden},
		{"http_503", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mediaHits atomic.Int32
			failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				mediaHits.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer failSrv.Close()

			base := newSongSession(t)
			sess := &failingAheadSession{songSession: base, failURL: failSrv.URL}
			p := newTestPlayer(t, sess, WithRetry(2, nil))
			if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			waitFor(t, "ahead failure recorded", 4*time.Second, func() bool {
				return p.State().AheadErr != nil
			})
			if got := mediaHits.Load(); got != 1 {
				t.Fatalf("prefetch media requests = %d, want 1 (zero media recovery retries)", got)
			}
			sess.mu.Lock()
			gotAhead := slices.Clone(sess.resolveAhead)
			sess.mu.Unlock()
			if !slices.Equal(gotAhead, []bool{true}) {
				t.Fatalf("prefetch resolve Ahead flags = %v, want [true] (must not escalate to foreground refresh)", gotAhead)
			}
		})
	}
}
