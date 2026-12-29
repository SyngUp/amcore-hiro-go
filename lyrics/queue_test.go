package lyrics

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func TestQueueFollowsAdmittedSong(t *testing.T) {
	t.Parallel()
	var notifications, calls atomic.Int32
	q := NewQueue(t.Context(), func(ctx context.Context, id, language string) ([]ResolvedLine, error) {
		calls.Add(1)
		p, background := schedule.PriorityFromContext(ctx)
		if id == "2" {
			if !background || p != schedule.BackgroundPriority || schedule.EffectiveMaxRetries(ctx, 3) != 0 {
				t.Error("speculation got an interactive budget")
			}
		} else if background {
			t.Error("selection lost interactive priority")
		}
		return []ResolvedLine{{Text: id + language}}, nil
	}, func() { notifications.Add(1) })
	st := Playback{SongID: "1", Language: "ja"}
	q.Update(st)
	q.Wait()
	st.AheadID = "2"
	q.Update(st)
	q.Update(st)
	q.Wait()
	if id, lines, _ := q.Current(); id != "1" || lines[0].Text != "1ja" || notifications.Load() != 1 {
		t.Fatal("speculation replaced the current song")
	}
	hit := q.Update(Playback{SongID: "2", Language: "ja", Loading: true})
	q.Update(Playback{SongID: "2", Language: "ja", AheadID: "2"})
	q.Wait()
	if len(hit) != 1 || hit[0].Text != "2ja" || calls.Load() != 2 || notifications.Load() != 1 {
		t.Fatalf("expected synchronous handoff without reloading: %v, calls=%d", hit, calls.Load())
	}
}

func TestQueuePromotesReordersAndDrains(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls, active, updates atomic.Int32
		release := make(chan struct{})
		q := NewQueue(ctx, func(ctx context.Context, id, _ string) ([]ResolvedLine, error) {
			calls.Add(1)
			active.Add(1)
			defer active.Add(-1)
			if id == "2" {
				select {
				case <-release:
					return []ResolvedLine{{Text: id}}, nil
				case <-ctx.Done():
				}
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}, func() { updates.Add(1) })
		q.Update(Playback{SongID: "1", AheadID: "3"})
		synctest.Wait()
		q.Update(Playback{SongID: "1", AheadID: "2"})
		synctest.Wait()
		q.Update(Playback{SongID: "2", AheadID: "4"})
		synctest.Wait()
		if calls.Load() != 4 || active.Load() != 2 {
			t.Fatalf("expected promoted read and one prediction, calls=%d active=%d", calls.Load(), active.Load())
		}
		close(release)
		synctest.Wait()
		if id, lines, _ := q.Current(); id != "2" || len(lines) != 1 || lines[0].Text != "2" {
			t.Fatal("lost promoted answer")
		}
		q.Update(Playback{SongID: "4", AheadID: "5"})
		synctest.Wait()
		cancel()
		q.Wait()
		if updates.Load() != 1 || active.Load() != 0 {
			t.Fatalf("stale publication or worker leak: updates=%d active=%d", updates.Load(), active.Load())
		}
	})
}

func TestQueueForegroundFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, language string
		err            error
	}{
		{"language changed", "ja", nil},
		{"empty prediction", "en", nil},
		{"failed prediction", "en", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var reads atomic.Int32
			q := NewQueue(t.Context(), func(ctx context.Context, id, lang string) ([]ResolvedLine, error) {
				if id == "2" {
					reads.Add(1)
					if _, ahead := schedule.PriorityFromContext(ctx); ahead && lang == "en" {
						return []ResolvedLine{}, tc.err
					}
				}
				return []ResolvedLine{{Text: lang}}, nil
			}, nil)
			q.Update(Playback{SongID: "1", AheadID: "2", Language: tc.language})
			q.Wait()
			hit := q.Update(Playback{SongID: "2", Language: "en"})
			q.Wait()
			_, lines, err := q.Current()
			if hit != nil || err != nil || reads.Load() != 2 || len(lines) != 1 || lines[0].Text != "en" {
				t.Fatalf("wrong fallback: hit=%v reads=%d lines=%v err=%v", hit, reads.Load(), lines, err)
			}
		})
	}
}

func TestQueueClaimRestartsUnpromotableRemoteRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stopped atomic.Bool
		q := NewRemoteQueue(ctx, func(ctx context.Context, id, _ string) ([]ResolvedLine, error) {
			if _, ahead := schedule.PriorityFromContext(ctx); ahead {
				<-ctx.Done()
				stopped.Store(true)
				return nil, ctx.Err()
			}
			return []ResolvedLine{{Text: id}}, nil
		}, nil)
		q.Update(Playback{SongID: "1", AheadID: "2"})
		synctest.Wait()
		q.Update(Playback{SongID: "2", Loading: true})
		synctest.Wait()
		if _, lines, _ := q.Current(); !stopped.Load() || len(lines) != 1 || lines[0].Text != "2" {
			t.Fatalf("foreground is still waiting on the remote prefetch: %v", lines)
		}
	})
}

func TestQueueRetryAfterInFlightFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var reads atomic.Int32
		failure := errors.New("unavailable")
		q := NewQueue(t.Context(), func(ctx context.Context, id, _ string) ([]ResolvedLine, error) {
			if id == "2" {
				reads.Add(1)
				if _, ahead := schedule.PriorityFromContext(ctx); ahead {
					<-release
					return nil, context.DeadlineExceeded
				}
			}
			return nil, failure
		}, nil)
		q.Update(Playback{SongID: "1", AheadID: "2"})
		synctest.Wait()
		q.Update(Playback{SongID: "2"})
		close(release)
		q.Wait()
		_, lines, err := q.Current()
		if !errors.Is(err, failure) || lines == nil || reads.Load() != 2 {
			t.Fatalf("result %v, %v, calls %d", lines, err, reads.Load())
		}
	})
}

func TestQueueNilContextAndNilLookupGuards(t *testing.T) {
	t.Parallel()

	// nil ctx + nil lookup must not panic on Update/Current/Wait (both Queue and RemoteQueue).
	for _, q := range []*Queue{NewQueue(nil, nil, nil), NewRemoteQueue(nil, nil, nil)} {
		if hit := q.Update(Playback{SongID: "1", AheadID: "2", Language: "en"}); hit != nil {
			t.Fatalf("nil-lookup Update returned hit = %v, want nil", hit)
		}
		if id, lines, err := q.Current(); id != "" || lines != nil || err != nil {
			t.Fatalf("nil-lookup Current = (%q, %v, %v), want empty", id, lines, err)
		}
		q.Wait()
	}

	// nil ctx with valid lookup falls back to context.Background().
	var called atomic.Int32
	q := NewQueue(nil, func(ctx context.Context, id, lang string) ([]ResolvedLine, error) {
		called.Add(1)
		return []ResolvedLine{{Text: id + ":" + lang}}, nil
	}, nil)
	q.Update(Playback{SongID: "42", Language: "zh-Hans"})
	q.Wait()
	id, lines, err := q.Current()
	if called.Load() != 1 || err != nil || id != "42" || len(lines) != 1 || lines[0].Text != "42:zh-Hans" {
		t.Fatalf("nil-ctx Queue = (calls=%d id=%q lines=%v err=%v)", called.Load(), id, lines, err)
	}
}
