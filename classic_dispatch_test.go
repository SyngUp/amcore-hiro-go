package amcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/cache"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func TestDispatchTrackClassicExplicitRefusalClassification(t *testing.T) {
	for _, tc := range []struct {
		code string
		is   error
	}{
		{"2042", ErrSessionExpired},
		{"3076", ErrRegionalUnavailable},
		{"3058", ErrDeviceLimitReached},
	} {
		asset := map[string]any{"URL": "https://example.invalid/x.m4v", "sinfs": []any{map[string]any{"id": 1, "sinf2": []byte{1}}}}
		doc := map[string]any{"songList": []any{map[string]any{"assets": []any{asset}}}, "failureType": tc.code, "m-allowed": false}
		body, err := plist.MarshalXML(doc)
		if err != nil {
			t.Fatal(err)
		}
		for _, boot := range []bool{false, true} {
			cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				reqBody, _ := io.ReadAll(r.Body)
				reqDoc, _ := plist.UnmarshalXMLDict(reqBody)
				pkt, _ := base64.StdEncoding.DecodeString(reqDoc["sbsync"].(string))
				wantLen := 708
				if boot {
					wantLen = 628
				}
				if len(pkt) != wantLen {
					t.Fatalf("unexpected sbsync packet length %d, want %d", len(pkt), wantLen)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			}))
			res, err := cl.DispatchTrack(t.Context(), "123", DispatchOptions{Bootstrap: boot})
			if err == nil || !errors.Is(err, tc.is) {
				t.Fatalf("code %s bootstrap=%v: res=%+v err=%v, want errors.Is(%v)", tc.code, boot, res, err, tc.is)
			}
		}
	}
}

func TestDispatchTrackAcceptsValidHLSURLWithDiagnosticFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{"customerMessage", map[string]any{"customerMessage": "notice"}},
		{"status-nonzero", map[string]any{"status": 1}},
		{"m-allowed-false", map[string]any{"m-allowed": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := map[string]any{
				"songList": []any{map[string]any{
					"hls-playlist-url": "https://cdn.example/master.m3u8",
				}},
			}
			for k, v := range tc.extra {
				doc[k] = v
			}
			body, err := plist.MarshalXML(doc)
			if err != nil {
				t.Fatal(err)
			}
			cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			}))
			res, err := cl.DispatchTrack(t.Context(), "123", DispatchOptions{})
			if err != nil {
				t.Fatalf("DispatchTrack rejected valid HLS URL (%s): %v", tc.name, err)
			}
			if res.MasterURL != "https://cdn.example/master.m3u8" {
				t.Fatalf("MasterURL = %q, want https://cdn.example/master.m3u8", res.MasterURL)
			}
		})
	}
}

func classicAudioPlist(t *testing.T, url, title, masterURL string) []byte {
	t.Helper()
	song := map[string]any{
		"assets": []any{
			map[string]any{
				"URL":           url,
				"flavor":        "HQ",
				"fileExtension": "m4p",
				"metadata": map[string]any{
					"itemName":   title,
					"bitRate":    256,
					"sampleRate": 44100,
					"duration":   180000,
				},
				"sinfs": []any{
					map[string]any{"id": 1, "sinf2": []byte{1, 2, 3, 4}},
				},
			},
		},
	}
	if masterURL != "" {
		song["hls-playlist-url"] = masterURL
	}
	body, err := plist.MarshalXML(map[string]any{"songList": []any{song}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestClientClassicDispatchBootstrapWarmAndMetadataTitle(t *testing.T) {
	t.Parallel()
	body := classicAudioPlist(t, "https://cdn.example/hq.m4p", "Asset Metadata Title", "")
	var pktLens []int
	cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reqBody, _ := io.ReadAll(r.Body)
		reqDoc, _ := plist.UnmarshalXMLDict(reqBody)
		pkt, _ := base64.StdEncoding.DecodeString(reqDoc["sbsync"].(string))
		pktLens = append(pktLens, len(pkt))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}))

	// Cold client without seed material starts with a 628-byte bootstrap sbsync.
	disp, err := cl.ClassicDispatch(t.Context(), "1436643507")
	if err != nil {
		t.Fatalf("cold ClassicDispatch: %v", err)
	}
	if len(pktLens) != 1 || pktLens[0] != 628 {
		t.Fatalf("cold sbsync lengths = %v, want [628]", pktLens)
	}
	if disp.Title != "Asset Metadata Title" {
		t.Fatalf("Title = %q, want Asset Metadata Title", disp.Title)
	}
	if len(disp.Assets) != 1 || disp.Assets[0].BitRate() != 256000 || disp.Assets[0].SampleRate() != 44100 {
		t.Fatalf("unexpected Assets: %+v", disp.Assets)
	}

	// Warm client with bound seed context uses normal 708-byte sbsync.
	seed, err := classic.NewClassicSeedContext(classic.SeedContextOptions{FallbackSeed: bytes.Repeat([]byte{0x42}, 384)})
	if err != nil {
		t.Fatal(err)
	}
	cl.classicSeed = seed
	pktLens = nil
	if _, err := cl.ClassicDispatch(t.Context(), "1436643507"); err != nil {
		t.Fatalf("warm ClassicDispatch: %v", err)
	}
	if len(pktLens) != 1 || pktLens[0] != 708 {
		t.Fatalf("warm sbsync lengths = %v, want [708]", pktLens)
	}

	// Empty classic assets return ErrNoClassicAssets.
	emptyBody, err := plist.MarshalXML(map[string]any{
		"songList": []any{map[string]any{"hls-playlist-url": "https://cdn.example/master.m3u8"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	clEmpty := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(emptyBody))}, nil
	}))
	if _, err := clEmpty.ClassicDispatch(t.Context(), "123"); !errors.Is(err, ErrNoClassicAssets) {
		t.Fatalf("empty ClassicDispatch err = %v, want ErrNoClassicAssets", err)
	}
}

func TestManagerAndPlaybackAccountClassicDispatchCachingAndEviction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")

	var hits atomic.Int32
	classicOnly := classicAudioPlist(t, "https://cdn.example/classic.m4p", "Classic Song", "")
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-apple-plist"}},
			Body:       io.NopCloser(bytes.NewReader(classicOnly)),
		}, nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:       &http.Client{Transport: rt},
		DisableStoreGate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Pre-populate each account's seed context with distinct material so warm
	// opportunistic caching from M3U8 is directly consumable by ClassicDispatch.
	mgr.mu.Lock()
	for i, a := range mgr.accounts {
		seed, serr := classic.NewClassicSeedContext(classic.SeedContextOptions{
			FallbackSeed: bytes.Repeat([]byte{byte(0x10 + i)}, 384),
		})
		if serr != nil {
			mgr.mu.Unlock()
			t.Fatal(serr)
		}
		a.client.classicSeed = seed
	}
	mgr.mu.Unlock()

	// 1. M3U8 on a Classic-only track returns ErrNoHLSPlaylist while populating classicCache.
	ctx := context.Background()
	if _, err := mgr.M3U8(ctx, "1436643507"); !errors.Is(err, ErrNoHLSPlaylist) {
		t.Fatalf("M3U8 err = %v, want ErrNoHLSPlaylist", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after M3U8 = %d, want 1", hits.Load())
	}

	// 2. Subsequent ClassicDispatch hits classicCache in 0 HTTP round-trips.
	disp, err := mgr.ClassicDispatch(ctx, "1436643507")
	if err != nil {
		t.Fatalf("cached ClassicDispatch: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after cached ClassicDispatch = %d, want 1", hits.Load())
	}
	if disp.AccountID == "" || !disp.HasSeedMaterial() || len(disp.Assets) != 1 {
		t.Fatalf("unexpected cached ClassicDispatch: %+v", disp)
	}
	firstAcctID := disp.AccountID

	// 3. Removing the dispatching account evicts region-scoped classicCache entries bound to it.
	if err := mgr.RemoveAccount(firstAcctID); err != nil {
		t.Fatalf("RemoveAccount(%s): %v", firstAcctID, err)
	}
	disp2, err := mgr.ClassicDispatch(ctx, "1436643507")
	if err != nil {
		t.Fatalf("ClassicDispatch after RemoveAccount: %v", err)
	}
	if hits.Load() != 2 || disp2.AccountID == firstAcctID {
		t.Fatalf("after RemoveAccount: hits=%d acct=%q (prev %q)", hits.Load(), disp2.AccountID, firstAcctID)
	}

	// 4. PlaybackAccount.ClassicDispatch stays scoped and respects ClearCache(Manifests).
	acct, err := mgr.BindPlayback(disp2.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acct.ClassicDispatch(ctx, "999"); err != nil {
		t.Fatalf("PlaybackAccount.ClassicDispatch: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("hits = %d, want 3", hits.Load())
	}
	if _, err := acct.ClassicDispatch(ctx, "999"); err != nil {
		t.Fatalf("PlaybackAccount.ClassicDispatch cached: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("hits after cached PlaybackAccount.ClassicDispatch = %d, want 3", hits.Load())
	}
	if err := acct.ClearCache(ctx, cache.Manifests); err != nil {
		t.Fatal(err)
	}
	if _, err := acct.ClassicDispatch(ctx, "999"); err != nil {
		t.Fatalf("PlaybackAccount.ClassicDispatch after ClearCache: %v", err)
	}
	if hits.Load() != 4 {
		t.Fatalf("hits after ClearCache = %d, want 4", hits.Load())
	}
}

func TestClassicDispatchPreDerivedValidationAndNilSafety(t *testing.T) {
	t.Parallel()

	var nilDisp *ClassicDispatch
	if nilDisp.HasSeedMaterial() {
		t.Fatal("nil ClassicDispatch.HasSeedMaterial() = true")
	}

	emptyDisp := NewClassicDispatch(ClassicDispatchConfig{
		Assets: []classic.ClassicAsset{{Flavor: "hq", URL: "https://cdn.example/a.m4p"}},
	})
	if emptyDisp.HasSeedMaterial() {
		t.Fatal("ClassicDispatch without seed/hook/TrackKeys reported HasSeedMaterial() = true")
	}

	// Malformed lengths are filtered out; valid sibling track remains.
	goodKey := bytes.Repeat([]byte{0x11}, 16)
	goodIV := bytes.Repeat([]byte{0x22}, 16)
	mixedAsset := classic.ClassicAsset{
		Flavor:        "1080p",
		URL:           "https://cdn.example/mv.m4v",
		FileExtension: "m4v",
		TrackKeys: map[string]classic.TrackKey{
			"video":    {Key: []byte{1, 2, 3}, IV: goodIV},
			"audio":    {Key: goodKey, IV: goodIV},
			"subtitle": {Key: goodKey, IV: []byte{9}},
		},
	}
	disp := NewClassicDispatch(ClassicDispatchConfig{Assets: []classic.ClassicAsset{mixedAsset}})
	// Mutating caller's original slice after NewClassicDispatch must not affect disp.
	goodKey[0] ^= 0xff
	keys, err := disp.DeriveKeys(disp.Assets[0], true)
	if err != nil {
		t.Fatalf("DeriveKeys(mixed): %v", err)
	}
	if len(keys) != 1 || !bytes.Equal(keys["audio"].Key, bytes.Repeat([]byte{0x11}, 16)) {
		t.Fatalf("DeriveKeys(mixed) = %+v, want only valid audio key", keys)
	}

	// Only invalid keys -> error.
	badOnly := classic.ClassicAsset{
		Flavor:        "hq",
		URL:           "https://cdn.example/bad.m4p",
		FileExtension: "m4p",
		TrackKeys: map[string]classic.TrackKey{
			"audio": {Key: []byte{1, 2}, IV: goodIV},
		},
	}
	if _, err := disp.DeriveKeys(badOnly, true); err == nil {
		t.Fatal("DeriveKeys with only malformed keys succeeded, want error")
	}

	// Subtitle-only with includeSubtitles=false -> error.
	subOnly := classic.ClassicAsset{
		Flavor:        "1080p",
		URL:           "https://cdn.example/sub.m4v",
		FileExtension: "m4v",
		TrackKeys: map[string]classic.TrackKey{
			"subtitle": {Key: bytes.Repeat([]byte{0x33}, 16), IV: goodIV},
		},
	}
	if _, err := disp.DeriveKeys(subOnly, false); err == nil {
		t.Fatal("DeriveKeys(subOnly, false) succeeded, want error")
	}

	// Clone must deep-copy Metadata, Chunks (+ Hashes), Sinfs (+ Sinf2), and TrackKeys.
	full := NewClassicDispatch(ClassicDispatchConfig{
		Assets: []classic.ClassicAsset{{
			Flavor:        "1080p",
			URL:           "https://cdn.example/full.m4v",
			FileExtension: "m4v",
			Sinfs:         []classic.SinfEntry{{ID: 1, Sinf2: []byte{0x01, 0x02, 0x03}}},
			TrackKeys:     map[string]classic.TrackKey{"audio": {Key: bytes.Repeat([]byte{0x44}, 16), IV: bytes.Repeat([]byte{0x55}, 16)}},
			Chunks:        &classic.ChunksInfo{ChunkSize: 1024, Hashes: []string{"aaaa", "bbbb"}},
			Metadata:      map[string]any{"bitRate": 256},
		}},
	})
	cloned := full.Clone()
	cloned.Assets[0].Metadata["bitRate"] = 64
	cloned.Assets[0].Chunks.ChunkSize = 999
	cloned.Assets[0].Chunks.Hashes[0] = "mutated"
	cloned.Assets[0].Sinfs[0].Sinf2[0] = 0xff
	cloned.Assets[0].TrackKeys["audio"].Key[0] ^= 0xff

	orig := full.Assets[0]
	if orig.Metadata["bitRate"] != 256 {
		t.Fatalf("Clone mutated Metadata: %v", orig.Metadata)
	}
	if orig.Chunks.ChunkSize != 1024 || orig.Chunks.Hashes[0] != "aaaa" {
		t.Fatalf("Clone mutated Chunks: %+v", orig.Chunks)
	}
	if orig.Sinfs[0].Sinf2[0] != 0x01 {
		t.Fatalf("Clone mutated Sinf2: %x", orig.Sinfs[0].Sinf2)
	}
	if !bytes.Equal(orig.TrackKeys["audio"].Key, bytes.Repeat([]byte{0x44}, 16)) {
		t.Fatalf("Clone mutated TrackKeys: %x", orig.TrackKeys["audio"].Key)
	}
}
