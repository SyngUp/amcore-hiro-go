package ampapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCatalogAndLyricsPathEscaping(t *testing.T) {
	t.Parallel()

	const (
		trickyID = "../123?evil=1#frag"
		trickySF = "us/evil?x=1#y"
	)
	escapedID := url.PathEscape(trickyID)
	escapedSF := url.PathEscape(trickySF)

	var (
		mu   sync.Mutex
		uris []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.RequestURI)
		mu.Unlock()
		if r.URL.Query().Get("evil") != "" || r.URL.Query().Get("x") != "" {
			t.Errorf("query injection leaked into query params: %s", r.RequestURI)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	ctx := context.Background()

	cases := []struct {
		name     string
		call     func() error
		wantPath string
		wantErr  string
	}{
		{
			name:     "SongMetadata",
			call:     func() error { _, err := c.SongMetadata(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/songs/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/songs/%s", trickySF, trickyID),
		},
		{
			name:     "SongsBatch",
			call:     func() error { _, err := c.SongsBatch(ctx, trickySF, []string{"1"}); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/songs", escapedSF),
		},
		{
			name:     "Album",
			call:     func() error { _, err := c.Album(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/albums/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/albums/%s", trickySF, trickyID),
		},
		{
			name:     "AlbumsBatch",
			call:     func() error { _, err := c.AlbumsBatch(ctx, trickySF, []string{"1"}); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/albums", escapedSF),
		},
		{
			name:     "Playlist",
			call:     func() error { _, err := c.Playlist(ctx, trickySF, trickyID, ""); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/playlists/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/playlists/%s", trickySF, trickyID),
		},
		{
			name:     "PlaylistSummary",
			call:     func() error { _, err := c.PlaylistSummary(ctx, trickySF, trickyID, ""); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/playlists/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/playlists/%s", trickySF, trickyID),
		},
		{
			name:     "Artist",
			call:     func() error { _, err := c.Artist(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/artists/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/artists/%s", trickySF, trickyID),
		},
		{
			name:     "ArtistAlbums",
			call:     func() error { _, err := c.ArtistAlbums(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/artists/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/artists/%s", trickySF, trickyID),
		},
		{
			name:     "ArtistAlbumsPage",
			call:     func() error { _, err := c.ArtistAlbumsPage(ctx, trickySF, trickyID, 0, 10); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/artists/%s/albums", escapedSF, escapedID),
		},
		{
			name:     "ArtistDiscography",
			call:     func() error { _, err := c.ArtistDiscography(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/artists/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/artists/%s", trickySF, trickyID),
		},
		{
			name:     "Station",
			call:     func() error { _, err := c.Station(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/stations/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/stations/%s", trickySF, trickyID),
		},
		{
			name:     "MotionArtwork",
			call:     func() error { _, err := c.MotionArtwork(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/albums/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/albums/%s", trickySF, trickyID),
		},
		{
			name:     "PlaylistMotionArtwork",
			call:     func() error { _, err := c.PlaylistMotionArtwork(ctx, trickySF, trickyID); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/playlists/%s", escapedSF, escapedID),
			wantErr:  fmt.Sprintf("/v1/catalog/%s/playlists/%s", trickySF, trickyID),
		},
		{
			name:     "MotionArtworkBatch",
			call:     func() error { _, err := c.MotionArtworkBatch(ctx, trickySF, "albums", []string{"123"}); return err },
			wantPath: fmt.Sprintf("/v1/catalog/%s/albums", escapedSF),
		},
		{
			name: "SongLyrics",
			call: func() error {
				_, err := c.SongLyrics(ctx, "mut-token", trickySF, trickyID, LyricsOptions{PlainOnly: true})
				return err
			},
			wantPath: fmt.Sprintf("/v1/catalog/%s/songs/%s/lyrics", escapedSF, escapedID),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			uris = nil
			mu.Unlock()

			err := tc.call()
			mu.Lock()
			gotURIs := append([]string(nil), uris...)
			mu.Unlock()

			if len(gotURIs) == 0 {
				t.Fatalf("no HTTP request recorded")
			}
			gotPath, _, _ := strings.Cut(gotURIs[0], "?")
			if gotPath != tc.wantPath {
				t.Fatalf("wire path = %q, want %q (full URI=%q)", gotPath, tc.wantPath, gotURIs[0])
			}
			if tc.wantErr != "" {
				var re RequestError
				if !errors.As(err, &re) {
					t.Fatalf("err = %v, want RequestError", err)
				}
				if re.Path != tc.wantErr {
					t.Fatalf("RequestError.Path = %q, want %q", re.Path, tc.wantErr)
				}
			}
		})
	}

	// Verify normal RequestError.Error() formatting remains unchanged.
	_, err := c.SongMetadata(ctx, "us", "987654")
	wantText := "Apple Music has no song 987654 in storefront us (404)"
	if err == nil || err.Error() != wantText {
		t.Fatalf("normal 404 err = %v, want %q", err, wantText)
	}
}

func TestRequestErrorRateLimitedAndIsRateLimited(t *testing.T) {
	t.Parallel()

	val429 := RequestError{StatusCode: http.StatusTooManyRequests, RetryAfter: 12 * time.Second}
	if !val429.RateLimited() {
		t.Fatal("RequestError{429}.RateLimited() = false")
	}
	if (RequestError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 5 * time.Second}).RateLimited() {
		t.Fatal("RequestError{503}.RateLimited() = true")
	}

	var ptr429 error = &RequestError{StatusCode: http.StatusTooManyRequests, RetryAfter: 3 * time.Second}
	cases := []struct {
		name      string
		err       error
		wantDelay time.Duration
		wantOK    bool
	}{
		{"nil", nil, 0, false},
		{"plain", errors.New("boom"), 0, false},
		{"404", &RequestError{StatusCode: http.StatusNotFound}, 0, false},
		{"503_with_retry_after", &RequestError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 9 * time.Second}, 0, false},
		{"429_value", val429, 12 * time.Second, true},
		{"429_ptr", &RequestError{StatusCode: http.StatusTooManyRequests, RetryAfter: 7 * time.Second}, 7 * time.Second, true},
		{"429_zero_delay", &RequestError{StatusCode: http.StatusTooManyRequests}, 0, true},
		{"429_wrapped_ptr", fmt.Errorf("fetch: %w", ptr429), 3 * time.Second, true},
		{"429_wrapped_val", fmt.Errorf("fetch: %w", val429), 12 * time.Second, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			delay, ok := IsRateLimited(tc.err)
			if ok != tc.wantOK || delay != tc.wantDelay {
				t.Fatalf("IsRateLimited(%v) = (%v, %v), want (%v, %v)", tc.err, delay, ok, tc.wantDelay, tc.wantOK)
			}
		})
	}
}
