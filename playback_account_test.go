package amcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cache"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestManagerCloseRetiresBindingsAndPreventsFirstBind(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "a@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "b@example.com", "143462-1,31", "20002")
	m, err := Open(dir, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := m.BindPlayback("a@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if bound.Ready() || !errors.Is(bound.Lifetime().Err(), context.Canceled) {
		t.Fatal("active binding survived manager close")
	}
	for _, id := range []string{"b@example.com", "a@example.com"} {
		if _, err := m.BindPlayback(id); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("binding %s after closing manager: %v", id, err)
		}
	}
}

func TestBoundManifestInvalidationIncludesFallbackAndFlights(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "a@example.com", "143462-1,31", "20001")
	m, err := Open(dir, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a, err := m.BindPlayback("a@example.com")
	if err != nil {
		t.Fatal(err)
	}
	scope := a.account.playbackScope()
	key := m3u8CacheKey(scope, "42")
	m.m3u8.PutNoHLS(scope, "42")
	asset := []classic.ClassicAsset{{Flavor: "HQ", URL: "https://cdn.example/42.m4p"}}
	m.classicCache.Put(scope, "42", &ClassicDispatch{AccountID: a.account.id, Assets: asset})
	m.classicCache.Put("other", "42", &ClassicDispatch{AccountID: "other", Assets: asset})
	m.classicFlights[key] = &classicFlight{}
	m.m3u8Flights[key] = &m3u8Flight{}
	if _, err := a.M3U8(t.Context(), "42"); !errors.Is(err, ErrNoHLSPlaylist) {
		t.Fatalf("negative manifest: %v", err)
	}
	a.InvalidateM3U8(t.Context(), "42")
	stats, err := a.CacheStats(t.Context())
	if err != nil || stats[cache.Manifests].Entries != 0 || m.classicFlights[key] != nil || m.m3u8Flights[key] != nil {
		t.Fatalf("stale bound state: %v %v", stats, err)
	}
	if _, ok := m.classicCache.Get("other", "42"); !ok {
		t.Fatal("unrelated fallback was evicted")
	}
}

func TestPlaybackAccountKeepsIdentityAcrossDefaultChangesAndRemoval(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "a@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "b@example.com", "143462-1,31", "20002")
	m, err := Open(dir, ManagerOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return plistMasterResponse("https://cdn.example/" + req.Header.Get("X-Dsid") + "/master.m3u8"), nil
	})}, DisableStoreGate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a, err := m.BindPlayback("a@example.com")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.BindPlayback("b@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDefault("b@example.com"); err != nil {
		t.Fatal(err)
	}
	ctx := WithAccount(t.Context(), "b@example.com")
	got, err := a.M3U8(ctx, "42")
	if err != nil || got != "https://cdn.example/20001/master.m3u8" {
		t.Fatalf("wrong account %q %v", got, err)
	}
	key, err := fairplay.NewKey(bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16))
	if err != nil {
		t.Fatal(err)
	}
	a.keys.Put("uri", key)
	for _, foreign := range []*KeyStore{m.keys, b.keys} {
		if _, ok := foreign.Get("uri"); ok {
			t.Fatal("key visible to another identity")
		}
	}
	if _, err := a.Key(ctx, "42", "uri"); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveAccount("a@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Key(ctx, "42", "uri"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("removed account still has key: %v", err)
	}
}

// A replacement login must not reuse an old manifest, attach to a pending
// dispatch, or let a late result replace the URL from the new account.
func TestPlaybackAccountReplacementIsolatesManifest(t *testing.T) {
	for _, sf := range []string{"143441-1,29", "143462-1,31"} {
		t.Run(sf, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			const user = "a@example.com"
			seedTestAccount(t, dir, user, "143462-1,31", "20001")
			var calls atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			m, err := Open(dir, ManagerOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				if n == 3 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return plistMasterResponse(fmt.Sprintf("https://cdn.example/%d/master.m3u8", n)), nil
			})}, DisableStoreGate: true})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			defer unblock()
			bind := func() *PlaybackAccount {
				a, err := m.BindPlayback(user)
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			old := bind()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			aURL, err := old.M3U8(ctx, "42")
			if err != nil {
				t.Fatal(err)
			}
			regionURL, err := m.M3U8(ctx, "42")
			if err != nil {
				t.Fatal(err)
			}
			late := make(chan struct{})
			go func() { defer close(late); _, _ = old.M3U8(ctx, "43") }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			a := old.account
			prof := *a.client.Profile()
			sess := *a.client.Session()
			prof.Storefront, sess.Storefront = sf, sf
			if _, err := m.finalizeAccount(ctx, a.id, user, a.dir, &prof, &sess); err != nil {
				t.Fatal(err)
			}
			if old.Ready() {
				t.Fatal("replaced binding still ready")
			}
			fresh := bind()
			if u, err := fresh.M3U8(ctx, "42"); err != nil || u == aURL {
				t.Fatalf("cached account URL survived login: %q %v", u, err)
			}
			if u, err := m.M3U8(ctx, "42"); err != nil || u == regionURL {
				t.Fatalf("cached region URL survived login: %q %v", u, err)
			}
			newURL, err := fresh.M3U8(ctx, "43")
			if err != nil || newURL == "" {
				t.Fatalf("joined old dispatch: %q %v", newURL, err)
			}
			unblock()
			<-late
			if u, err := fresh.M3U8(ctx, "43"); err != nil || u != newURL || calls.Load() != 6 {
				t.Fatalf("late result replaced %q with %q: %v, %d calls", newURL, u, err, calls.Load())
			}
			fresh.InvalidateM3U8(ctx, "43")
			if u, err := fresh.M3U8(ctx, "43"); err != nil || u == newURL {
				t.Fatalf("invalidation retained %q: %v", u, err)
			}
		})
	}
}
