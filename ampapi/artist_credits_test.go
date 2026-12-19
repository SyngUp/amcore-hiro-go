package ampapi

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestAlbumAndTrackKeepSeparateArtistCredits(t *testing.T) {
	t.Parallel()
	var raw rawAlbum
	if err := json.Unmarshal([]byte(`{"relationships":{
		"artists":{"data":[{"id":"1","attributes":{"name":"A & B"}},{"id":"2","attributes":{"name":"C"}}]},
		"tracks":{"data":[{"id":"9","type":"songs","relationships":{"artists":{"data":[
			{"id":"2","attributes":{"name":"C"}},{"id":"3","attributes":{"name":"C"}}
		]}}}]}
	}}`), &raw); err != nil {
		t.Fatal(err)
	}
	col, err := new(Client).buildAlbumCollection(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(col.ArtistCredits, []ArtistCredit{{ID: "1", Name: "A & B"}, {ID: "2", Name: "C"}}) ||
		!slices.Equal(col.Tracks[0].ArtistCredits, []ArtistCredit{{ID: "2", Name: "C"}, {ID: "3", Name: "C"}}) {
		t.Fatalf("album credits %v, song credits %v", col.ArtistCredits, col.Tracks[0].ArtistCredits)
	}
}
