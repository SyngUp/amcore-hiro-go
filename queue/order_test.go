package queue

import (
	"slices"
	"testing"
)

func TestNavigation(t *testing.T) {
	t.Parallel()
	var q Order
	q.Reorder(4, 2, false)
	if q.Step(3, 1) != -1 || q.Step(0, -1) != -1 || q.AutoNext(3) != -1 {
		t.Fatal("repeat off should stop at the boundary")
	}
	q.Repeat = RepeatAll
	if q.Step(3, 1) != 0 || q.Step(0, -1) != 3 || q.AutoNext(3) != 0 {
		t.Fatal("repeat all should wrap in either direction")
	}
	q.Repeat = RepeatOne
	if q.AutoNext(2) != 2 || q.Step(2, 1) != 3 || q.Step(2, -1) != 1 || q.Step(3, 1) != -1 {
		t.Fatal("repeat one must not trap manual skips")
	}
	for _, mode := range []int{RepeatOff, RepeatOne, RepeatAll} {
		q.Repeat = mode
		if q.AutoNext(-1) != -1 || q.AutoNext(4) != -1 || q.Occurrence(-1) != -1 || q.Occurrence(4) != -1 {
			t.Fatalf("invalid position produced a successor or occurrence in mode %d", mode)
		}
		empty := q
		empty.Reorder(0, 0, true)
		if empty.Step(0, 1) != -1 || empty.AutoNext(0) != -1 || empty.IndexOf(0) != -1 {
			t.Fatalf("empty queue produced a selection in mode %d", mode)
		}
	}
}

func TestShufflePinsOccurrenceWithoutChangingPublishedOrder(t *testing.T) {
	t.Parallel()
	var q Order
	q.Reorder(4, 2, false)
	published := q
	q.Reorder(4, 2, true)
	if !slices.Equal(published.Order, []int{0, 1, 2, 3}) || q.Occurrence(0) != 2 {
		t.Fatalf("before = %v, after = %v", published.Order, q.Order)
	}
	for occurrence := range 4 {
		if q.Occurrence(q.IndexOf(occurrence)) != occurrence {
			t.Fatalf("shuffle lost occurrence %d: %v", occurrence, q.Order)
		}
	}
	q.Reorder(4, q.Occurrence(0), false)
	if !slices.Equal(q.Order, published.Order) {
		t.Fatalf("unshuffle = %v", q.Order)
	}
}

func TestReplaceUpcomingKeepsHistoryAndRepeat(t *testing.T) {
	t.Parallel()
	q := Order{Repeat: RepeatAll}
	q.Reorder(1, -1, true)
	if q.Occurrence(0) != 0 || q.AutoNext(0) != 0 {
		t.Fatalf("single track = %+v", q)
	}
	q.ReorderUpcoming(5, 2, true)
	if q.Occurrence(0) != 0 || q.Occurrence(1) != 1 || q.AutoNext(4) != 0 {
		t.Fatalf("history or repeat changed: %+v", q)
	}
	tail := slices.Clone(q.Order[2:])
	slices.Sort(tail)
	if !slices.Equal(tail, []int{2, 3, 4}) {
		t.Fatalf("upcoming tracks = %v", q.Order)
	}
	q.ReorderUpcoming(2, 2, true)
	if !slices.Equal(q.Order, []int{0, 1}) || q.AutoNext(1) != 0 {
		t.Fatalf("clear upcoming = %+v", q)
	}
}
