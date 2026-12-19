package activity

import (
	"time"

	"github.com/SyngUp/amcore-hiro-go/queue"
)

// QueueMode translates the queue's repeat modes to activity wire values.
func QueueMode(shuffle bool, repeat int) Mode {
	mode := Mode{Shuffle: shuffle}
	switch repeat {
	case queue.RepeatOne:
		mode.Repeat = 2
	case queue.RepeatAll:
		mode.Repeat = 1
	}
	return mode
}

// Origin identifies the page or queue that started playback.
type Origin struct {
	Kind, ID, CatalogID, Version string
}

// Container converts a catalog or library origin without inventing IDs.
func (o Origin) Container() Container {
	switch o.Kind {
	case "album":
		if o.ID != "" {
			return AlbumContainer(o.ID)
		}
	case "playlist":
		if o.ID != "" || o.CatalogID != "" {
			return PlaylistContainer(o.ID, o.CatalogID, o.Version)
		}
	case "station":
		if o.ID != "" {
			return StationContainer(o.ID)
		}
	case "artist":
		return Container{Type: ContainerArtist}
	}
	return Container{}
}

// Event is a discrete playback notification from an out-of-process player.
type Event struct {
	Kind           string // start, end, seek
	Song           Song
	Position, From time.Duration
	Resumed        bool
	Reason         int
}

// Forward serializes notifications from a host's event channel. Closing
// the channel drains accepted events; canceling the reporter discards them.
func Forward[T any](r *Reporter, events <-chan T, decode func(T) Event) {
	for {
		select {
		case <-r.ctx.Done():
			return
		case raw, ok := <-events:
			if r.ctx.Err() != nil {
				return
			}
			if !ok {
				r.Flush(time.Second)
				return
			}
			e := decode(raw)
			switch e.Kind {
			case "start":
				r.Start(e.Song, e.Position, e.Resumed)
			case "end":
				r.End(e.Song.ID, e.Position, e.Reason, e.Song.Duration)
			case "seek":
				r.Seek(e.Song.ID, e.From, e.Position, e.Song.Duration)
			}
		}
	}
}
