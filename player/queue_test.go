package player

import (
	"slices"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
)

func TestQueueShuffleRetainsOccurrenceAndHistory(t *testing.T) {
	q := songQueue{}
	q.reset([]amsdk.Song{{CatalogID: "1"}, {CatalogID: "2"}, {CatalogID: "1", Title: "encore"}, {CatalogID: "3"}})
	q.pos, q.shuffle = 2, true
	q.reorder()
	if q.pos != 0 || q.song(q.pos).Title != "encore" {
		t.Fatal(q)
	}
	order := slices.Clone(q.order)
	slices.Sort(order)
	if !slices.Equal(order, []int{0, 1, 2, 3}) {
		t.Fatal(q.order)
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

func TestQueueRepeat(t *testing.T) {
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
