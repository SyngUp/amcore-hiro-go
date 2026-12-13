package amsdk

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestLibraryPairingPrecedesUpload(t *testing.T) {
	for _, pairing := range []string{`"globalId":"42"`, `"reportingId":"42"`, `"catalogId":"42"`} {
		var r ampapi.Resource
		if err := json.Unmarshal([]byte(`{"id":"i.x","type":"library-songs","attributes":{"playParams":{"id":"i.x","kind":"song",`+pairing+`}}}`), &r); err != nil {
			t.Fatal(err)
		}
		if ampapi.ResolveSongID(&r) != "42" || ampapi.IsUploadedLibrarySong(&r) {
			t.Fatalf("incorrect upload routing for %s", pairing)
		}
	}
}

func TestSongIdentityAcrossSources(t *testing.T) {
	paired, ok := SongFromItem(library.Item{ID: "i.x", Type: "library-songs", CatalogID: "42"})
	if !ok || paired.LibraryID != "i.x" {
		t.Fatal("lost the original playlist entry")
	}
	if _, ok := SongFromItem(library.Item{Type: "music-videos", ID: "42"}); ok {
		t.Fatal("treated a video as audio")
	}
	hit, ok := BrowseSong(browse.Item{ID: "42", Kind: browse.ItemSong})
	if !ok {
		t.Fatal("dropped search hit")
	}
	policy := playback.QualityPolicy{Mode: playback.Strict}
	for _, tc := range []struct {
		s    Song
		id   string
		kind playback.Kind
	}{
		{hit, "42", playback.KindCatalog},
		{paired, "42", playback.KindCatalog},
		{CatalogSong(ampapi.Song{ID: "i.y"}), "i.y", playback.KindLibrary},
		{LibrarySong(library.Song{ID: "i.z", Uploaded: true}), "i.z", playback.KindUpload},
	} {
		req, err := tc.s.Request("high", policy)
		if err != nil || req.ID != tc.id || req.Kind != tc.kind || req.Policy.Mode != playback.Strict || req.Quality != "high" {
			t.Fatalf("%+v: %+v %v", tc.s, req, err)
		}
	}
	for _, bad := range []Song{{}, {CatalogID: "i.x"}, {LibraryID: "42"}, {CatalogID: "1", Uploaded: true}} {
		if _, err := bad.Request("", policy); !errors.Is(err, ErrSongID) {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
