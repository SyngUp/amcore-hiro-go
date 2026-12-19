package player

import (
	"slices"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
)

func TestQueueShuffleRetainsOccurrenceAndHistory(t *testing.T) {
	t.Parallel()
	q := songQueue{}
	q.reset([]amsdk.Song{{CatalogID: "1"}, {CatalogID: "2"}, {CatalogID: "1", Title: "encore"}, {CatalogID: "3"}})
	q.pos, q.shuffle = 2, true
	q.reorder()
	if q.pos != 0 || q.song(q.pos).Title != "encore" {
		t.Fatal(q)
	}
	q.shuffle = false
	q.reorder()
	if q.pos != 2 || q.song(q.pos).Title != "encore" {
		t.Fatal(q)
	}
	q.upcoming([]amsdk.Song{{CatalogID: "4"}})
	if q.song(q.step(-1, false)).CatalogID != "2" || q.song(q.step(1, true)).CatalogID != "4" {
		t.Fatal(q)
	}
}

func TestQueueUpcomingRebasesShuffledHistory(t *testing.T) {
	t.Parallel()
	q := songQueue{
		songs: []amsdk.Song{{CatalogID: "1"}, {CatalogID: "2"}, {CatalogID: "1", Title: "encore"}},
		order: []int{1, 2, 0}, pos: 1, shuffle: true,
	}
	q.upcoming([]amsdk.Song{{CatalogID: "3"}, {CatalogID: "4"}})
	if q.song(0).CatalogID != "2" || q.song(q.pos).Title != "encore" || !slices.Equal(q.order[:2], []int{0, 1}) {
		t.Fatalf("shuffled history or selection changed: %+v", q)
	}
	q.shuffle = false
	q.reorder()
	if q.pos != 1 || q.song(0).CatalogID != "2" || q.song(1).Title != "encore" ||
		q.song(2).CatalogID != "3" || q.song(3).CatalogID != "4" {
		t.Fatalf("unshuffle restored stale history or upcoming tracks: %+v", q)
	}
}

func TestQueueRepeat(t *testing.T) {
	t.Parallel()
	q := songQueue{repeat: RepeatOne}
	q.reset([]amsdk.Song{{CatalogID: "1"}, {CatalogID: "2"}})
	if q.step(1, true) != 0 || q.step(1, false) != 1 || q.step(-1, false) != -1 {
		t.Fatal(q)
	}
	q.repeat = RepeatAll
	q.pos = q.step(-1, false)
	if q.pos != 1 || q.step(1, true) != 0 || q.step(1, false) != 0 {
		t.Fatal(q)
	}
	q.reset(nil)
	if q.step(1, true) != -1 {
		t.Fatal(q)
	}
}
