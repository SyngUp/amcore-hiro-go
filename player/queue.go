package player

import (
	"errors"
	"slices"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/queue"
)

// RepeatMode controls automatic advancement. Manual skips ignore RepeatOne.
type RepeatMode uint8

const (
	RepeatOff RepeatMode = queue.RepeatOff
	RepeatOne RepeatMode = queue.RepeatOne
	RepeatAll RepeatMode = queue.RepeatAll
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
	q.reorderAt(0)
}

func (q *songQueue) plan() queue.Order {
	return queue.Order{Order: q.order, Shuffle: q.shuffle, Repeat: int(q.repeat)}
}

func (q *songQueue) song(pos int) amsdk.Song {
	return q.songs[q.order[pos]]
}

func (q *songQueue) reorder() {
	q.reorderAt(q.plan().Occurrence(q.pos))
}

func (q *songQueue) reorderAt(current int) {
	plan := q.plan()
	plan.Reorder(len(q.songs), current, q.shuffle)
	q.order, q.pos = plan.Order, plan.IndexOf(current)
}

func (q *songQueue) upcoming(songs []amsdk.Song) {
	// Preserve history in playback order, even when leaving shuffle later.
	n := q.pos + 1
	list := make([]amsdk.Song, n+len(songs))
	for i := range n {
		list[i] = q.song(i)
	}
	copy(list[n:], songs)
	plan := q.plan()
	plan.ReorderUpcoming(len(list), n, q.shuffle)
	q.songs, q.order = list, plan.Order
}

func (q *songQueue) step(delta int, automatic bool) int {
	if automatic {
		return q.plan().AutoNext(q.pos)
	}
	return q.plan().Step(q.pos, delta)
}
