package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

type playlists interface {
	Catalog() amsdk.Catalog
	Playlists() amsdk.Playlists
}

func (o options) songs(ctx context.Context, s playlists) ([]amsdk.Song, error) {
	if o.playlist == "" {
		return []amsdk.Song{amsdk.SongFromID(o.song)}, nil
	}
	var songs []amsdk.Song
	if strings.HasPrefix(o.playlist, "pl.") {
		// Catalog.Playlist follows all track pages and excludes videos.
		list, err := s.Catalog().Playlist(ctx, o.playlist)
		if err != nil {
			return nil, err
		}
		for _, track := range list.Tracks {
			songs = append(songs, amsdk.CatalogSong(track))
		}
	} else {
		tracks, err := s.Playlists().AllTracks(ctx, o.playlist)
		if err != nil {
			return nil, err
		}
		for _, track := range tracks {
			if track.Type != "songs" && track.Type != "library-songs" {
				continue
			}
			song := amsdk.SongFromID(track.ID)
			if track.Type == "library-songs" {
				if id := ampapi.ResolveSongID(track); ampapi.IsCatalogID(id) {
					song.CatalogID = id
				}
				song.Uploaded = ampapi.IsUploadedLibrarySong(track)
			}
			song.Title, song.ArtistName = track.Attrs().Name, track.Attrs().ArtistName
			songs = append(songs, song)
		}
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
func wait(ctx context.Context, p observer, outputErr func() error, limit time.Duration, out io.Writer) error {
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
