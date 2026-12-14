package amcore

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestPlaybackCacheEventSchemaAndSanitization(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeOf(PlaybackCacheEvent{})
	wantFields := []string{"Op", "AdamID", "Tier", "Bound"}
	if rt.NumField() != len(wantFields) {
		t.Fatalf("PlaybackCacheEvent field count = %d, want %d", rt.NumField(), len(wantFields))
	}
	for i, name := range wantFields {
		if rt.Field(i).Name != name {
			t.Fatalf("PlaybackCacheEvent field[%d] = %q, want %q", i, rt.Field(i).Name, name)
		}
	}
}

func TestKeyStoreGetWithTierAndCompat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ks := NewKeyStore(dir, 4)

	keyBytes := bytes.Repeat([]byte{0x11}, 16)
	ivBytes := bytes.Repeat([]byte{0x22}, 16)
	k, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	const uri = "skd://itunes.apple.com/P000000000/s1/e1"

	if got, tier, ok := ks.getWithTier(uri); ok || got != nil || tier != "" {
		t.Fatalf("cold getWithTier = (%v, %q, %v), want miss", got, tier, ok)
	}

	ks.Put(uri, k)

	got, tier, ok := ks.getWithTier(uri)
	if !ok || tier != "memory" || !bytes.Equal(got.KeyBytes(), keyBytes) {
		t.Fatalf("warm memory getWithTier = (%v, %q, %v), want memory hit", got, tier, ok)
	}
	if compat, ok := ks.Get(uri); !ok || !bytes.Equal(compat.KeyBytes(), keyBytes) {
		t.Fatalf("compat Get failed after Put")
	}

	// Simulate process restart with a fresh KeyStore pointing at the same disk dir.
	ksRestarted := NewKeyStore(dir, 4)
	gotDisk, tierDisk, ok := ksRestarted.getWithTier(uri)
	if !ok || tierDisk != "disk" || !bytes.Equal(gotDisk.KeyBytes(), keyBytes) || !bytes.Equal(gotDisk.IVBytes(), ivBytes) {
		t.Fatalf("first read after restart = (%v, %q, %v), want disk hit", gotDisk, tierDisk, ok)
	}
	gotMem, tierMem, ok := ksRestarted.getWithTier(uri)
	if !ok || tierMem != "memory" || !bytes.Equal(gotMem.KeyBytes(), keyBytes) {
		t.Fatalf("second read after restart = (%v, %q, %v), want memory hit", gotMem, tierMem, ok)
	}
}

func TestManagerPlaybackCacheHitObservability(t *testing.T) {
	t.Parallel()

	const (
		secretSignedM3U8 = "https://cdn.example/secret-token-xyz987/master.m3u8?auth=super-secret-sig"
		secretWebURL     = "https://aod-ssl.itunes.apple.com/secret-wp-sig/track.cphq.aac.wa.m3u8?token=wp-secret"
		secretKeyURI     = "skd://itunes.apple.com/P000000000/s1/secret-key-uri"
		secretMUT        = "secret-media-user-token-9999999999"
	)
	rawKey := bytes.Repeat([]byte{0xab}, 16)
	rawIV := bytes.Repeat([]byte{0xcd}, 16)
	fpKey, err := fairplay.NewKey(rawKey, rawIV)
	if err != nil {
		t.Fatal(err)
	}
	secrets := []string{
		secretSignedM3U8,
		"super-secret-sig",
		secretWebURL,
		"wp-secret",
		secretKeyURI,
		secretMUT,
		hex.EncodeToString(rawKey),
		hex.EncodeToString(rawIV),
		"test-password-token",
	}

	assertNoSecretLeak := func(t *testing.T, events []PlaybackCacheEvent) {
		t.Helper()
		for _, ev := range events {
			serialized := fmt.Sprintf("%+v", ev)
			for _, sec := range secrets {
				if strings.Contains(serialized, sec) {
					t.Fatalf("PlaybackCacheEvent leaked secret %q: %s", sec, serialized)
				}
			}
		}
	}

	tests := []struct {
		name string
		run  func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent)
	}{
		{
			name: "m3u8 pooled memory hit",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				var (
					mu         sync.Mutex
					cacheHits  []PlaybackCacheEvent
					routeHits  int
					httpCalls  atomic.Int32
					ctxMarkerK = struct{}{}
					seenMarker bool
				)
				m, err := Open(dir, ManagerOptions{
					HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						httpCalls.Add(1)
						return plistMasterResponse(secretSignedM3U8), nil
					})},
					DisableStoreGate: true,
					OnPlaybackRoute: func(ctx context.Context, ev PlaybackRouteEvent) {
						mu.Lock()
						routeHits++
						mu.Unlock()
					},
					OnPlaybackCacheHit: func(ctx context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						if ctx.Value(ctxMarkerK) == "req-1" {
							seenMarker = true
						}
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()

				ctx := context.WithValue(WithRegion(t.Context(), "jp"), ctxMarkerK, "req-1")
				u1, err := m.M3U8(ctx, "1001")
				if err != nil || u1 != secretSignedM3U8 {
					t.Fatalf("first M3U8 = (%q, %v)", u1, err)
				}
				u2, err := m.M3U8(ctx, "1001")
				if err != nil || u2 != secretSignedM3U8 {
					t.Fatalf("second M3U8 = (%q, %v)", u2, err)
				}
				if httpCalls.Load() != 1 {
					t.Fatalf("httpCalls = %d, want 1", httpCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				if routeHits != 1 {
					t.Fatalf("routeHits = %d, want 1 (miss only)", routeHits)
				}
				if !seenMarker {
					t.Fatalf("caller ctx was not propagated to OnPlaybackCacheHit")
				}
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "m3u8", AdamID: "1001", Tier: "memory", Bound: false},
				}
			},
		},
		{
			name: "m3u8 explicit WithAccount on Manager stays Bound=false",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				var (
					mu        sync.Mutex
					cacheHits []PlaybackCacheEvent
					httpCalls atomic.Int32
				)
				m, err := Open(dir, ManagerOptions{
					HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						httpCalls.Add(1)
						return plistMasterResponse(secretSignedM3U8), nil
					})},
					DisableStoreGate: true,
					OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()

				ctx := WithAccount(t.Context(), "jp@example.com")
				if _, err := m.M3U8(ctx, "1002"); err != nil {
					t.Fatal(err)
				}
				if _, err := m.M3U8(ctx, "1002"); err != nil {
					t.Fatal(err)
				}
				if httpCalls.Load() != 1 {
					t.Fatalf("httpCalls = %d, want 1", httpCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "m3u8", AdamID: "1002", Tier: "memory", Bound: false},
				}
			},
		},
		{
			name: "m3u8 bound PlaybackAccount memory hit",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				var (
					mu        sync.Mutex
					cacheHits []PlaybackCacheEvent
					httpCalls atomic.Int32
				)
				m, err := Open(dir, ManagerOptions{
					HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						httpCalls.Add(1)
						return plistMasterResponse(secretSignedM3U8), nil
					})},
					DisableStoreGate: true,
					OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()

				bound, err := m.BindPlayback("jp@example.com")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := bound.M3U8(t.Context(), "1003"); err != nil {
					t.Fatal(err)
				}
				if _, err := bound.M3U8(t.Context(), "1003"); err != nil {
					t.Fatal(err)
				}
				if httpCalls.Load() != 1 {
					t.Fatalf("httpCalls = %d, want 1", httpCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "m3u8", AdamID: "1003", Tier: "memory", Bound: true},
				}
			},
		},
		{
			name: "m3u8 negative ErrNoHLSPlaylist memory hit",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				var (
					mu        sync.Mutex
					cacheHits []PlaybackCacheEvent
					httpCalls atomic.Int32
				)
				m, err := Open(dir, ManagerOptions{
					HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						httpCalls.Add(1)
						body := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>songList</key><array><dict>` +
							`<key>songId</key><string>1004</string>` +
							`<key>assets</key><array><dict><key>flavor</key><string>HQ</string><key>URL</key><string>https://streamingaudio.itunes.apple.com/track.m4p</string></dict></array>` +
							`</dict></array></dict></plist>`
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
							Body:       io.NopCloser(strings.NewReader(body)),
						}, nil
					})},
					DisableStoreGate: true,
					OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()

				if _, err := m.M3U8(t.Context(), "1004"); !errors.Is(err, ErrNoHLSPlaylist) {
					t.Fatalf("first M3U8 err = %v, want ErrNoHLSPlaylist", err)
				}
				if _, err := m.M3U8(t.Context(), "1004"); !errors.Is(err, ErrNoHLSPlaylist) {
					t.Fatalf("second M3U8 err = %v, want ErrNoHLSPlaylist", err)
				}
				if httpCalls.Load() != 1 {
					t.Fatalf("httpCalls = %d, want 1", httpCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "m3u8", AdamID: "1004", Tier: "memory", Bound: false},
				}
			},
		},
		{
			name: "webplayback pooled and bound memory hits",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				var wpCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					wpCalls.Add(1)
					_, _ = fmt.Fprintf(w, `{"songList":[{"assets":[{"flavor":"30:cbcp256","URL":%q,"metadata":{"bitRate":256,"sampleRate":44100}}]}]}`, secretWebURL)
				}))
				defer srv.Close()

				amp := ampapi.NewClient(ampapi.Config{
					APIBase:           srv.URL,
					WebPlaybackURL:    srv.URL + "/webPlayback",
					AllowInsecureHTTP: true,
					DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
						return "dev-tok", time.Now().Add(time.Hour), nil
					},
				})

				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				var (
					mu        sync.Mutex
					cacheHits []PlaybackCacheEvent
				)
				m, err := Open(dir, ManagerOptions{
					HTTPClient:       srv.Client(),
					AMPClient:        amp,
					DisableStoreGate: true,
					OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()

				// Seed a fresh cached media-user-token on the account so WebPlaybackVariants hits srv directly.
				cl := m.accounts[0].client
				cl.tokMu.Lock()
				cl.mediaToken = secretMUT
				cl.tokFetched = time.Now()
				cl.tokExpires = time.Now().Add(time.Hour)
				cl.tokMu.Unlock()

				// Pooled Manager: miss then hit.
				if v, err := m.WebPlaybackVariants(WithRegion(t.Context(), "jp"), "2001"); err != nil || len(v) != 1 {
					t.Fatalf("pooled first WebPlaybackVariants = (%v, %v)", v, err)
				}
				if v, err := m.WebPlaybackVariants(WithRegion(t.Context(), "jp"), "2001"); err != nil || len(v) != 1 {
					t.Fatalf("pooled second WebPlaybackVariants = (%v, %v)", v, err)
				}

				// Bound PlaybackAccount: miss then hit.
				bound, err := m.BindPlayback("jp@example.com")
				if err != nil {
					t.Fatal(err)
				}
				if v, err := bound.WebPlaybackVariants(t.Context(), "2002"); err != nil || len(v) != 1 {
					t.Fatalf("bound first WebPlaybackVariants = (%v, %v)", v, err)
				}
				if v, err := bound.WebPlaybackVariants(t.Context(), "2002"); err != nil || len(v) != 1 {
					t.Fatalf("bound second WebPlaybackVariants = (%v, %v)", v, err)
				}

				if wpCalls.Load() != 2 {
					t.Fatalf("wpCalls = %d, want 2 (one pooled miss + one bound miss)", wpCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "webplayback", AdamID: "2001", Tier: "memory", Bound: false},
					{Op: "webplayback", AdamID: "2002", Tier: "memory", Bound: true},
				}
			},
		},
		{
			name: "key pooled disk restart hit then memory hit plus PrepareKeys and PrefetchKeys",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				// First session persists keys to disk.
				m1, err := Open(dir, ManagerOptions{DisableStoreGate: true})
				if err != nil {
					t.Fatal(err)
				}
				m1.KeyStore().Put(secretKeyURI, fpKey)
				m1.KeyStore().Put(PrefetchKeyURI, fpKey)
				if err := m1.Close(); err != nil {
					t.Fatal(err)
				}

				// Second session (simulated restart): memory cache is empty, disk has both keys.
				var (
					mu        sync.Mutex
					cacheHits []PlaybackCacheEvent
				)
				m2, err := Open(dir, ManagerOptions{
					DisableStoreGate: true,
					OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m2.Close()

				// 1. Key hits disk and backfills memory.
				if _, err := m2.Key(t.Context(), " 3001 ", secretKeyURI); err != nil {
					t.Fatalf("Key disk hit: %v", err)
				}
				// 2. Subsequent Key hits memory.
				if _, err := m2.Key(t.Context(), "3001", secretKeyURI); err != nil {
					t.Fatalf("Key memory hit: %v", err)
				}
				// 3. PrepareKeys with duplicated URI hits memory exactly once.
				if keys, err := m2.PrepareKeys(t.Context(), "", "3001", []string{secretKeyURI, secretKeyURI}); err != nil || len(keys) != 1 {
					t.Fatalf("PrepareKeys = (%v, %v)", keys, err)
				}
				// 4. PrefetchKeys on cold memory / warm disk PrefetchKeyURI reports disk hit once
				//    with AdamID normalized to PrefetchAdamID and does not spawn a duplicate Key call.
				m2.PrefetchKeys(t.Context(), "jp@example.com", "3001", []string{PrefetchKeyURI, PrefetchKeyURI})
				// 5. Second PrefetchKeys hits memory once.
				m2.PrefetchKeys(t.Context(), "", "3001", []string{PrefetchKeyURI})

				mu.Lock()
				defer mu.Unlock()
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "key", AdamID: "3001", Tier: "disk", Bound: false},
					{Op: "key", AdamID: "3001", Tier: "memory", Bound: false},
					{Op: "key", AdamID: "3001", Tier: "memory", Bound: false},
					{Op: "key", AdamID: PrefetchAdamID, Tier: "disk", Bound: false},
					{Op: "key", AdamID: PrefetchAdamID, Tier: "memory", Bound: false},
				}
			},
		},
		{
			name: "key bound PlaybackAccount disk restart hit then memory hit",
			run: func(t *testing.T) ([]PlaybackCacheEvent, []PlaybackCacheEvent) {
				dir := t.TempDir()
				seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

				// First session binds account and persists key to its per-account disk dir.
				m1, err := Open(dir, ManagerOptions{DisableStoreGate: true})
				if err != nil {
					t.Fatal(err)
				}
				b1, err := m1.BindPlayback("jp@example.com")
				if err != nil {
					t.Fatal(err)
				}
				b1.keys.Put(secretKeyURI, fpKey)
				if err := m1.Close(); err != nil {
					t.Fatal(err)
				}

				// Second session (simulated restart) re-binds the same account.
				var (
					mu        sync.Mutex
					cacheHits []PlaybackCacheEvent
				)
				m2, err := Open(dir, ManagerOptions{
					DisableStoreGate: true,
					OnPlaybackCacheHit: func(_ context.Context, ev PlaybackCacheEvent) {
						mu.Lock()
						cacheHits = append(cacheHits, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer m2.Close()

				b2, err := m2.BindPlayback("jp@example.com")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := b2.Key(t.Context(), "4001", secretKeyURI); err != nil {
					t.Fatalf("bound Key disk hit: %v", err)
				}
				if _, err := b2.Key(t.Context(), "4001", secretKeyURI); err != nil {
					t.Fatalf("bound Key memory hit: %v", err)
				}

				mu.Lock()
				defer mu.Unlock()
				return append([]PlaybackCacheEvent(nil), cacheHits...), []PlaybackCacheEvent{
					{Op: "key", AdamID: "4001", Tier: "disk", Bound: true},
					{Op: "key", AdamID: "4001", Tier: "memory", Bound: true},
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, want := tc.run(t)
			assertNoSecretLeak(t, got)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("cache hit events mismatch:\n got: %+v\nwant: %+v", got, want)
			}
		})
	}
}

func TestManagerPlaybackCacheHitNilCallbackZeroOverhead(t *testing.T) {
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp@example.com", "143462-1,31", "20001")

	m, err := Open(dir, ManagerOptions{
		DisableDiskKeyCache: true,
		DisableStoreGate:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	fpKey, err := fairplay.NewKey(bytes.Repeat([]byte{0x33}, 16), bytes.Repeat([]byte{0x44}, 16))
	if err != nil {
		t.Fatal(err)
	}
	const uri = "skd://itunes.apple.com/P000000000/s1/zero-alloc"
	m.KeyStore().Put(uri, fpKey)

	ctx := t.Context()
	// Warm once.
	if _, err := m.Key(ctx, "5001", uri); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(50, func() {
		if _, err := m.Key(ctx, "5001", uri); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("Manager.Key memory hit with nil OnPlaybackCacheHit allocated %.1f times, want 0", allocs)
	}
}
