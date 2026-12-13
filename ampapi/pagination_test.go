package ampapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRepeatedNextRejectsPartialCatalogQueues(t *testing.T) {
	const next = "/v1/catalog/jp/playlists/pl.test/tracks?offset=1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":"42"}],"next":%q}`, next)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if songs, err := c.allTrackPages(t.Context(), rawSongPage{Next: next}, true); !errors.Is(err, ErrRepeatedPage) || songs != nil {
		t.Errorf("partial songs returned: %d, %v", len(songs), err)
	}
	if albums, err := c.allAlbumPages(t.Context(), rawAlbumPage{Next: next}, nil); !errors.Is(err, ErrRepeatedPage) || albums != nil {
		t.Errorf("partial albums returned: %d, %v", len(albums), err)
	}
}
