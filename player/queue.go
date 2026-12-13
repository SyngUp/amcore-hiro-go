package player

import (
	"errors"
	"math/rand/v2"
	"slices"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
)

// RepeatMode controls automatic advancement. Manual skips ignore RepeatOne.
type RepeatMode uint8

const (
	RepeatOff RepeatMode = iota
	RepeatOne
	RepeatAll
)

// ErrQueueBoundary means there is no song in the requested direction.
var ErrQueueBoundary = errors.New("player: no song at queue position")

// pos indexes order, which holds occurrence indices, never song IDs.
// Planning an automatic handoff doesn't move the cursor.
type songQueue struct {
	songs   []amsdk.Song
	order   []int
	pos     int
	shuffle bool
	repeat  RepeatMode
}

func (q *songQueue) reset(songs []amsdk.Song) {
	q.songs = slices.Clone(songs)
	q.order = make([]int, len(songs))
	q.pos = -1
	if len(songs) > 0 {
		q.pos = 0
		q.reorder()
	}
}

func (q *songQueue) song(pos int) amsdk.Song {
	return q.songs[q.order[pos]]
}

func (q *songQueue) reorder() {
	if q.pos < 0 {
		return
	}
	current := q.order[q.pos]
	for i := range q.order {
		q.order[i] = i
	}
	q.pos = current
	if q.shuffle {
		q.order[0], q.order[current] = current, 0
		q.pos = 0
		shuffleTail(q.order[1:])
	}
}

func shuffleTail(order []int) {
	rand.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
}

func (q *songQueue) upcoming(songs []amsdk.Song) {
	// Preserve history in playback order, even when leaving shuffle later.
	n := q.pos + 1
	list := make([]amsdk.Song, n+len(songs))
	for i := range n {
		list[i] = q.song(i)
	}
	copy(list[n:], songs)
	q.songs, q.order = list, make([]int, len(list))
	for i := range q.order {
		q.order[i] = i
	}
	if q.shuffle {
		shuffleTail(q.order[n:])
	}
}

func (q *songQueue) step(delta int, automatic bool) int {
	if q.pos < 0 || automatic && q.repeat == RepeatOne {
		return q.pos
	}
	pos := q.pos + delta
	if q.repeat == RepeatAll {
		return (pos + len(q.order)) % len(q.order)
	}
	if pos < 0 || pos >= len(q.order) {
		return -1
	}
	return pos
}
