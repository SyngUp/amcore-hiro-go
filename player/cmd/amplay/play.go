package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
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
			// The mix callback can run a full device buffer ahead. Let the
			// output catch up only at natural EOF, never on an explicit stop.
			drain, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return audio.WaitForOutput(drain)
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

// A local file uses the engine directly. Share progress, device error and
// timeout handling with account playback without opening a session.
type fileObserver struct {
	engine  *player.Engine
	failure <-chan error
}

func (o fileObserver) State() player.PlayerState {
	st := player.PlayerState{Snapshot: o.engine.State(), Length: 1}
	select {
	case st.Err = <-o.failure:
	default:
	}
	return st
}

func (o fileObserver) Changes() <-chan struct{} { return nil }

func (o options) playFile(ctx context.Context, out io.Writer) error {
	failure := make(chan error, 1)
	engine := player.NewEngine(player.Events{Error: func(e player.ErrorEvent) {
		if e.Token != 0 {
			failure <- e.Err
		}
	}}, player.WithSpatialOutput(spatial.Layout(o.layout)), player.WithBinauralOptions(o.binaural))
	defer engine.Close()
	h, err := engine.OpenFile(ctx, player.FileRequest{Path: o.file, TrackID: "Local file"})
	if err != nil {
		return err
	}
	if err = o.configureOutput(ctx, engine); err != nil {
		h.Close()
		return err
	}
	if _, err = engine.Activate(h, player.ActivationRequest{}); err != nil {
		return err
	}
	return wait(ctx, fileObserver{engine, failure}, audio.Err, o.duration, out, engine.SignalPath)
}
