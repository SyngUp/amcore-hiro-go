package activity

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestHistoryOrigins(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		origin      Origin
		wantType    int
		wantIDs     map[string]any
		wantFeature string
	}{
		{"catalog album", Origin{Kind: "album", ID: "1538265733"}, ContainerAlbum, map[string]any{"album-adam-id": "1538265733"}, AlbumFeature},
		{"library album", Origin{Kind: "album", ID: "l.AbCd"}, ContainerAlbum, map[string]any{"cloud-album-id": "l.AbCd"}, DefaultFeature},
		{"catalog playlist", Origin{Kind: "playlist", ID: "pl.1", Version: "v"}, ContainerPlaylist, map[string]any{"global-playlist-id": "pl.1", "playlist-version-hash": "v"}, PlaylistFeature},
		{"library playlist paired", Origin{Kind: "playlist", ID: "p.2", CatalogID: "pl.3", Version: "v2"}, ContainerPlaylist, map[string]any{"global-playlist-id": "pl.3", "universal-library-id": "p.2", "playlist-version-hash": "v2"}, DefaultFeature},
		{"library playlist own", Origin{Kind: "playlist", ID: "p.2"}, ContainerPlaylist, map[string]any{"universal-library-id": "p.2"}, DefaultFeature},
		{"station", Origin{Kind: "station", ID: "ra.1234"}, ContainerRadio, map[string]any{"station-id": "ra.1234"}, DefaultFeature},
		{"personal station", Origin{Kind: "station", ID: "st.99"}, ContainerRadio, map[string]any{"station-id": "st.99", "station-personalized-id": 99}, DefaultFeature},
		{"artist", Origin{Kind: "artist", ID: "12"}, ContainerArtist, nil, ""},
		{"empty album id", Origin{Kind: "album"}, ContainerNone, nil, ""},
		{"none", Origin{}, ContainerNone, nil, ""},
	}
	for _, tc := range cases {
		c := tc.origin.Container()
		if c.Type != tc.wantType || !reflect.DeepEqual(c.IDs, tc.wantIDs) || c.Feature != tc.wantFeature {
			t.Errorf("%s: got %+v, want type=%d ids=%v feature=%q", tc.name, c, tc.wantType, tc.wantIDs, tc.wantFeature)
		}
	}
}

type heldPost struct{ started chan struct{} }

func (h heldPost) RoundTrip(req *http.Request) (*http.Response, error) {
	h.started <- struct{}{}
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestRevokeStopsCurrentAndQueuedPosts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := heldPost{make(chan struct{}, 2)}
	provider := func(context.Context) (string, error) { return "test", nil }
	r := NewWithContext(ctx, Config{HTTPClient: &http.Client{Transport: h}, MediaUserToken: provider, DeveloperToken: provider})
	r.Start(Song{ID: "123"}, 0, false)
	r.Pause("123", time.Second, time.Minute)
	select {
	case <-h.started:
	case <-time.After(3 * time.Second):
		t.Fatal("post never started")
	}
	cancel()
	r.Flush(3 * time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sending || len(r.outbox) != 0 || len(h.started) != 0 {
		t.Fatal("revoke did not stop the reporter")
	}
}
