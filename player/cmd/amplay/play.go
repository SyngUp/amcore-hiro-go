package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

type playlists interface {
	Playlists() amsdk.Playlists
}

func (o options) songs(ctx context.Context, s playlists) ([]amsdk.Song, error) {
	if o.playlist == "" {
		return []amsdk.Song{amsdk.SongFromID(o.song)}, nil
	}
	songs, err := s.Playlists().Songs(ctx, o.playlist)
	if err != nil {
		return nil, err
	}
	if len(songs) == 0 {
		return nil, errNoSongs
	}
	return songs, nil
}

type observer interface {
	State() player.PlayerState
	Changes() <-chan struct{}
}

// Play's context only covers startup. Changes can coalesce; poll for
// progress and errors from the audio backend's silent fallback as well.
func wait(ctx context.Context, p observer, outputErr func() error, limit time.Duration, out io.Writer, path func() player.SignalPath) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	changes, open := p.Changes(), true
	lastProgress := time.Now()
	index := -1
	var last, elapsed time.Duration
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		st := p.State()
		switch {
		case st.Err != nil:
			return st.Err
		case st.Closed || !open:
			return amsdk.ErrClosed
		case outputErr() != nil:
			return audio.ErrDevice
		case st.Ended:
			return nil
		}
		if !st.Loading && st.Index != index {
			index, last = st.Index, 0
		}
		if !st.Loading && st.Position > last {
			if last == 0 {
				title := st.Song.Title
				if title == "" {
					title = st.TrackID
				}
				if _, err := fmt.Fprintf(out, "Playing %d/%d: %q\n", index+1, st.Length, title); err != nil {
					return err
				}
				if path != nil {
					if err := writeSpatialPath(out, path()); err != nil {
						return err
					}
				}
			}
			elapsed += st.Position - last
			last, lastProgress = st.Position, time.Now()
			if limit > 0 && elapsed >= limit {
				return nil
			}
		}
		if time.Since(lastProgress) >= 30*time.Second {
			return errStalled
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case _, open = <-changes: // read the final State on revocation
		}
	}
}
