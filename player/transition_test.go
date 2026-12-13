package player

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

func silentHandle(id string, n int) *TrackHandle {
	return &TrackHandle{TrackID: id, Key: id, Player: audio.NewSound(48000, 2, make([]float32, n*2)).NewPlayer(), Info: &StreamInfo{URL: "temporary"}, done: make(chan struct{})}
}

// The mixer can finish both songs in a single write, including a repeat of
// the same ID. Only the final activation gets a natural end.
func TestEngineTransitionOrdersEventsForShortRepeat(t *testing.T) {
	type event struct {
		switched *TransitionEvent
		ended    *EndedEvent
	}
	events := make(chan event, 4)
	e := NewEngine(Events{Transitioned: func(ev TransitionEvent) { events <- event{switched: &ev} }, Ended: func(ev EndedEvent) { events <- event{ended: &ev} }})
	defer e.Close()
	h := silentHandle("repeat", 96)
	a, err := e.Activate(h, ActivationRequest{Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	next := silentHandle("repeat", 72)
	if err := <-e.Prefetch(t.Context(), "repeat-2", func(context.Context) (*TrackHandle, error) { return next, nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.QueueAhead(a.Token-1, "repeat-2", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale token: %v", err)
	}
	if err := e.QueueAhead(a.Token, "repeat-2", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Resume(); err != nil {
		t.Fatal(err)
	}
	take := func() event {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("no playback event")
		}
		return event{}
	}
	ev := take().switched
	if ev == nil || ev.Player != next.Player || ev.Previous.Token != a.Token || ev.Token != a.Token+1 || ev.Key != "repeat-2" || ev.Overlap != time.Millisecond || ev.Info.URL != "" {
		t.Fatalf("switch: %+v", ev)
	}
	end := take().ended
	if end == nil || end.Token != ev.Token || !e.State().Ended || e.AheadKey() != "" {
		t.Fatalf("end %+v, state %+v", end, e.State())
	}
	select {
	case <-h.done:
	default:
		t.Fatal("outgoing track not released")
	}
}

// A manual skip can still claim the same prepared handle. Stop, replacement
// and Close each own the cancellation of any remaining scheduled handle.
func TestEngineQueuedOwnership(t *testing.T) {
	for _, op := range []string{"claim", "clear", "stop", "replace", "close"} {
		t.Run(op, func(t *testing.T) {
			e := NewEngine(Events{})
			defer e.Close()
			act, err := e.Activate(silentHandle("a", 48000), ActivationRequest{Paused: true})
			if err != nil {
				t.Fatal(err)
			}
			h := silentHandle("b", 48000)
			if err := e.QueueNext(act.Token, h, time.Second); err != nil {
				t.Fatal(err)
			}
			e.SetVolume(.5)
			if h.Player.Volume() != .25 {
				t.Fatal("queued gain is stale")
			}
			switch op {
			case "claim":
				if got := e.ClaimAhead(t.Context(), "b"); got != h {
					t.Fatalf("claim returned %p", got)
				}
				select {
				case <-h.done:
					t.Fatal("claimed track was closed")
				default:
				}
				h.Close()
			case "clear":
				e.ClearAhead()
			case "stop":
				e.Stop()
			case "replace":
				if _, err := e.Activate(silentHandle("c", 48000), ActivationRequest{Paused: true}); err != nil {
					t.Fatal(err)
				}
			case "close":
				e.Close()
			}
			select {
			case <-h.done:
			default:
				t.Fatal("scheduled track leaked")
			}
			if e.AheadKey() != "" {
				t.Fatal("stale ahead key")
			}
		})
	}
}

// A paused seek in the final second is still a resumable position.
func TestResumeNearEndKeepsPosition(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()
	if _, err := e.Activate(silentHandle("tail", 96000), ActivationRequest{Position: 1500 * time.Millisecond, Paused: true}); err != nil {
		t.Fatal(err)
	}
	if st, err := e.Resume(); err != nil || st.Position < 1500*time.Millisecond {
		t.Fatalf("resume %+v %v", st, err)
	}
}

// A host that stops before opening the selected song can still reuse the
// prepared decoder when the listener presses Next during a scheduled join.
func TestEngineScheduledPrefetchClaimAfterStop(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()
	act, err := e.Activate(silentHandle("one", 48000), ActivationRequest{Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	h := silentHandle("two", 48000)
	if err := <-e.Prefetch(t.Context(), "two", func(context.Context) (*TrackHandle, error) { return h, nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.QueueAhead(act.Token, "two", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.Stop()
	got := e.ClaimAhead(t.Context(), "two")
	if got != h {
		t.Fatalf("got %p, want %p", got, h)
	}
	defer h.Close()
	select {
	case <-h.done:
		t.Fatal("prefetch closed before claim")
	default:
	}
}
