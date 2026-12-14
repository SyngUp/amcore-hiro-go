package amsdk

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/download"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Song is a reference, not a playback queue entry. LibraryID belongs to
// the originating account. CatalogID may be absent for an iCloud upload.
// Use the underlying API response for full credits, relationships and tags.
type Song struct {
	CatalogID, LibraryID         string
	Title, ArtistName, AlbumName string
	ArtworkURL                   string
	Duration                     time.Duration
	Uploaded                     bool
	Hints                        playback.AudioHints
}

// ErrSongID means the supplied identity cannot be used for this operation.
var ErrSongID = errors.New("amsdk: missing or invalid song identity")

// SongFromID accepts a catalog or library song ID from an application.
// As with a literal Song, operations reject an invalid ID with ErrSongID.
func SongFromID(id string) Song {
	id = strings.TrimSpace(id)
	if ampapi.IsLibrarySongID(id) {
		return Song{LibraryID: id}
	}
	return Song{CatalogID: id}
}

func catalogHints(traits []string, master string, present bool) playback.AudioHints {
	return playback.AudioHints{
		TraitsKnown: traits != nil, Traits: slices.Clone(traits),
		MasterKnown: present || master != "", MasterURL: master,
	}
}

// CatalogSong keeps the catalog identity, even when an album provides the cover.
func CatalogSong(s ampapi.Song) Song {
	art, _ := s.DisplayArtwork()
	song := Song{Hints: catalogHints(s.AudioTraits, s.EnhancedHLS, s.ExtendedAssetURLsKnown),
		CatalogID: s.ID, Title: s.Name, ArtistName: s.ArtistName, AlbumName: s.AlbumName,
		ArtworkURL: art, Duration: time.Duration(s.DurationInMillis) * time.Millisecond}
	if ampapi.IsLibrarySongID(s.ID) {
		song.LibraryID, song.CatalogID = s.ID, ""
	}
	return song
}

// LibrarySong accepts a song from the additions-only library scanner.
func LibrarySong(s library.Song) Song {
	return Song{LibraryID: s.ID, CatalogID: s.CatalogID, Uploaded: s.Uploaded,
		Title: s.Name, ArtistName: s.ArtistName, AlbumName: s.AlbumName,
		ArtworkURL: s.ArtworkURL, Duration: time.Duration(s.DurationMS) * time.Millisecond}
}

// SongFromItem does not treat videos in mixed playlists as audio tracks.
func SongFromItem(it library.Item) (Song, bool) {
	if it.IsVideo || it.Type != "library-songs" && it.Type != "songs" {
		return Song{}, false
	}
	s := Song{Title: it.Name, ArtistName: it.ArtistName, AlbumName: it.AlbumName,
		ArtworkURL: it.ArtworkURL, Duration: time.Duration(it.DurationMS) * time.Millisecond,
		Uploaded: it.Uploaded, CatalogID: it.CatalogID}
	if it.Type == "library-songs" {
		s.LibraryID = it.ID
	} else {
		s.CatalogID = it.ID
	}
	return s, true
}

// BrowseSong accepts a search hit, chart row or recommendation.
func BrowseSong(it browse.Item) (Song, bool) {
	if it.Kind != browse.ItemSong {
		return Song{}, false
	}
	s := Song{Hints: catalogHints(it.AudioTraits, it.EnhancedHLS, it.ExtendedAssetURLsKnown),
		Title: it.Title, ArtistName: it.Subtitle, AlbumName: it.AlbumName,
		ArtworkURL: it.ImageURL, Duration: time.Duration(it.DurationMS) * time.Millisecond,
		CatalogID: it.CatalogID, LibraryID: it.LibraryID, Uploaded: it.Uploaded}
	if ampapi.IsLibrarySongID(it.ID) {
		s.LibraryID = it.ID
	} else if s.CatalogID == "" {
		s.CatalogID = it.ID
	}
	return s, true
}

func (s Song) valid() bool {
	return (s.CatalogID != "" || s.LibraryID != "") &&
		(s.CatalogID == "" || ampapi.IsCatalogID(s.CatalogID)) &&
		(s.LibraryID == "" || ampapi.IsLibrarySongID(s.LibraryID)) &&
		(!s.Uploaded || s.LibraryID != "" && s.CatalogID == "")
}

// Request prefers the catalog pairing for playback. An unpaired library
// reference retains KindLibrary unless the source explicitly marks an upload.
func (s Song) Request(quality string, policy playback.QualityPolicy) (playback.Request, error) {
	if !s.valid() {
		return playback.Request{}, ErrSongID
	}
	r := playback.Request{ID: s.CatalogID, Kind: playback.KindCatalog, Quality: quality, Policy: policy}
	if r.ID != "" {
		r.Hints = s.Hints
		r.Hints.Traits = slices.Clone(s.Hints.Traits)
	} else {
		r.ID, r.Kind = s.LibraryID, playback.KindLibrary
		if s.Uploaded {
			r.Kind = playback.KindUpload
		}
	}
	return r, nil
}

// DownloadSong uses the resolver defaults. For custom policy use Song.Request
// followed by Session.Download.
func (s *Session) DownloadSong(ctx context.Context, song Song, dst download.File) (download.Result, error) {
	req, err := song.Request("", playback.QualityPolicy{})
	if err != nil {
		return download.Result{}, err
	}
	return s.Download(ctx, req, dst)
}
