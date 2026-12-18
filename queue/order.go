// Package queue plans playback order independently of song metadata and audio.
package queue

import (
	"math/rand/v2"
	"slices"
)

// Repeat modes shared by native and browser players.
const (
	RepeatOff = iota
	RepeatOne
	RepeatAll
)

// Order maps display positions to occurrences (indices in the original track
// slice, not song IDs). Navigation never moves a cursor. Reordering replaces
// the slice, so a copy of Order can serve as a read-only handoff plan.
type Order struct {
	Order   []int
	Shuffle bool
	Repeat  int
}

// Reorder builds a fresh order for n tracks. Shuffle pins the current
// occurrence at position zero, falling back to the first track if invalid.
func (q *Order) Reorder(n, current int, shuffle bool) {
	q.reset(n, shuffle)
	if !shuffle || n <= 0 {
		return
	}
	if current < 0 || current >= n {
		current = 0
	}
	q.Order[0], q.Order[current] = current, 0
	shuffleTail(q.Order[1:])
}

// ReorderUpcoming builds an order for a replacement list of n tracks.
// The prefix length includes playback history and the current track, already
// in playback order. Only the remaining tracks participate in shuffle.
func (q *Order) ReorderUpcoming(n, prefix int, shuffle bool) {
	q.reset(n, shuffle)
	if shuffle && prefix < n {
		shuffleTail(q.Order[max(0, prefix):])
	}
}

func (q *Order) reset(n int, shuffle bool) {
	q.Shuffle = shuffle
	if n <= 0 {
		q.Order = nil
		return
	}
	q.Order = make([]int, n)
	for i := range q.Order {
		q.Order[i] = i
	}
}

func shuffleTail(tail []int) {
	rand.Shuffle(len(tail), func(i, j int) { tail[i], tail[j] = tail[j], tail[i] })
}

// IndexOf returns the display position of an occurrence, or -1.
func (q Order) IndexOf(occurrence int) int {
	return slices.Index(q.Order, occurrence)
}

// Occurrence returns the original track index at a display position, or -1.
func (q Order) Occurrence(index int) int {
	if index < 0 || index >= len(q.Order) {
		return -1
	}
	return q.Order[index]
}

// Step plans a manual next (+1) or previous (-1), returning -1 at a boundary.
// RepeatOne never traps a manual skip.
func (q Order) Step(index, delta int) int {
	n := len(q.Order)
	if n == 0 {
		return -1
	}
	i := index + delta
	if q.Repeat == RepeatAll {
		return ((i % n) + n) % n
	}
	if i < 0 || i >= n {
		return -1
	}
	return i
}

// AutoNext returns the next display position after a natural finish, or -1
// when playback should stop.
func (q Order) AutoNext(index int) int {
	if index < 0 || index >= len(q.Order) {
		return -1
	}
	if q.Repeat == RepeatOne {
		return index
	}
	return q.Step(index, 1)
}
