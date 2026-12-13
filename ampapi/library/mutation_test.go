package library

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMutationsRequireCompleteTrackLists(t *testing.T) {
	const rows = `{"id":"i.a","type":"library-songs"},{"id":"i.b","type":"library-songs"}`
	for _, tc := range []struct {
		name string
		page string
	}{
		{"over cap", `{"data":[` + rows + `],"meta":{"total":5001},"next":"%s?offset=2"}`},
		{"cycle", `{"data":[` + rows + `],"next":"%s"}`},
		{"omitted tail", `{"data":[` + rows + `],"meta":{"total":3}}`},
		{"lost continuation", `{"data":[` + rows + `],"next":"%s?offset=2"}`},
		{"skipped offset", `{"data":[` + rows + `],"next":"%s?offset=3"}`},
		{"null row", `{"data":[` + rows + `,null]}`},
		{"missing data", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("attempted %s with an incomplete list", r.Method)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Query().Has("offset") {
					http.NotFound(w, r)
					return
				}
				io.WriteString(w, strings.ReplaceAll(tc.page, "%s", r.URL.Path))
			}))
			defer srv.Close()
			c := newTestLibraryClient(t, srv.URL)
			for _, err := range []error{
				c.ReorderPlaylistTracks(t.Context(), "mut", "p.x", 0, 1),
				c.RemovePlaylistTracks(t.Context(), "mut", "p.x", []string{"i.a"}),
				c.RemoveLibraryAlbum(t.Context(), "mut", "l.x"),
			} {
				if !errors.Is(err, ErrUnstablePage) {
					t.Fatalf("expected unsafe scan to fail, got %v", err)
				}
			}
		})
	}
}

func TestTrackListCapNeedsAnActualEnd(t *testing.T) {
	const path = "/v1/me/library/playlists/p.x/tracks"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next := ""
		if !r.URL.Query().Has("offset") {
			next = path + "?offset=1"
		}
		// Two occurrences of one song are valid; only the page cursor is unique.
		io.WriteString(w, `{"data":[{"id":"i.a","type":"library-songs"}],"next":"`+next+`"}`)
	}))
	defer srv.Close()
	c := newTestLibraryClient(t, srv.URL)
	if _, err := c.allResourcePages(t.Context(), "mut", path, 1); !errors.Is(err, ErrUnstablePage) {
		t.Fatalf("accepted a partial list: %v", err)
	}
	if rows, err := c.allResourcePages(t.Context(), "mut", path, 2); err != nil || len(rows) != 2 {
		t.Fatalf("rejected complete list: %v", err)
	}
}
