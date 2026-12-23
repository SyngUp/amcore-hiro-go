package wrapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestExtendedStatusCapabilitiesNegotiationAndLegacyReset(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		var data map[string]any
		switch mode.Load() {
		case 0: // Full Hiro Manager with native account
			data = map[string]any{
				"ready":       true,
				"regions":     []string{"jp", "us"},
				"clientCount": 2,
				"capabilities": map[string]any{
					"key":             true,
					"keyFormats":      []string{"aes128cbc", "x86"},
					"webPlayback":     true,
					"license":         true,
					"licenseDrmTypes": []string{"wv", "pr"},
					"mvFairPlayKey":   true,
					"classic":         true,
				},
			}
		case 1: // Relay-only Hiro Manager (wv-only license, no native MV FairPlay / Classic)
			data = map[string]any{
				"ready":   true,
				"regions": []string{"us"},
				"capabilities": map[string]any{
					"key":             true,
					"keyFormats":      []string{"aes128cbc"},
					"webPlayback":     true,
					"license":         true,
					"licenseDrmTypes": []string{"wv"},
					"mvFairPlayKey":   false,
					"classic":         false,
				},
			}
		case 2: // Legacy wrapper-lite (no capabilities object at all)
			data = map[string]any{
				"ready":   true,
				"regions": []string{"jp"},
			}
		case 3: // Unready Hiro Manager (ready:false must fail closed on Client capability helpers)
			data = map[string]any{
				"ready":   false,
				"regions": []string{"jp"},
				"capabilities": map[string]any{
					"key":             true,
					"keyFormats":      []string{"aes128cbc"},
					"webPlayback":     true,
					"license":         true,
					"licenseDrmTypes": []string{"wv", "pr"},
					"mvFairPlayKey":   true,
					"classic":         true,
				},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "SUCCESS", "data": data})
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Mode 0: full capabilities
	st, err := c.Status(context.Background())
	if err != nil {
		t.Fatalf("Status(full): %v", err)
	}
	if st.Capabilities == nil || !st.Capabilities.WebPlayback || !st.Capabilities.License ||
		!st.Capabilities.MVFairPlayKey || !st.Capabilities.Classic ||
		!slices.Equal(st.Capabilities.LicenseDRMTypes, []string{"wv", "pr"}) {
		t.Fatalf("Status.Capabilities = %+v, want full extended caps", st.Capabilities)
	}
	if !c.SupportsCompactKey() || !c.SupportsWebPlayback() ||
		!c.SupportsLicense("") || !c.SupportsLicense("wv") || !c.SupportsLicense("pr") ||
		!c.SupportsLicense(ampapi.KeySystemWidevine) || !c.SupportsLicense(ampapi.KeySystemPlayReady) ||
		!c.SupportsMVFairPlayKey() || !c.SupportsClassic() {
		t.Fatalf("Client capability helpers did not report full caps: %+v", c.Capabilities())
	}

	// Mode 1: relay-only wv-only
	mode.Store(1)
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatalf("Status(wv-only): %v", err)
	}
	if !c.SupportsWebPlayback() || !c.SupportsLicense("wv") || !c.SupportsLicense(ampapi.KeySystemWidevine) {
		t.Fatalf("expected webPlayback + wv license: %+v", c.Capabilities())
	}
	if c.SupportsLicense("pr") || c.SupportsLicense(ampapi.KeySystemPlayReady) || c.SupportsMVFairPlayKey() || c.SupportsClassic() {
		t.Fatalf("unexpected pr/mvFairPlayKey/classic on wv-only relay: %+v", c.Capabilities())
	}

	// Mode 2: legacy wrapper-lite resets Hiro-only extended caps (compactKey,
	// mvFairPlayKey, classic) while retaining baseline webPlayback + wv/pr license.
	mode.Store(2)
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatalf("Status(legacy): %v", err)
	}
	if c.SupportsCompactKey() || c.SupportsMVFairPlayKey() || c.SupportsClassic() {
		t.Fatalf("legacy wrapper-lite must reset Hiro-only extended caps, got %+v", c.Capabilities())
	}
	if !c.SupportsWebPlayback() || !c.SupportsLicense("wv") || !c.SupportsLicense("pr") {
		t.Fatalf("legacy wrapper-lite must retain baseline webPlayback + wv/pr license, got %+v", c.Capabilities())
	}

	// Mode 3: ready:false fails closed on Client.Capabilities / Supports*
	mode.Store(3)
	st, err = c.Status(context.Background())
	if err != nil {
		t.Fatalf("Status(unready): %v", err)
	}
	if st.Ready {
		t.Fatal("st.Ready = true, want false")
	}
	if c.SupportsWebPlayback() || c.SupportsLicense("") || c.SupportsMVFairPlayKey() || c.SupportsClassic() {
		t.Fatalf("ready:false must fail closed on Client capability helpers, got %+v", c.Capabilities())
	}
}

func TestExtendedWebPlaybackLicenseMVKeyAndClassic(t *testing.T) {
	t.Parallel()

	var (
		wpCalls    atomic.Int32
		licCalls   atomic.Int32
		mvKeyCalls atomic.Int32
		clsCalls   atomic.Int32
		epoch      atomic.Uint64
	)
	epoch.Store(1)

	mvKeyBytes := bytes.Repeat([]byte{0x21}, 16)
	mvIVBytes := bytes.Repeat([]byte{0x43}, 16)
	mvKey2Bytes := bytes.Repeat([]byte{0x65}, 16)
	mvIV2Bytes := bytes.Repeat([]byte{0x87}, 16)

	vidHexKey := hex.EncodeToString(bytes.Repeat([]byte{0xa1}, 16))
	vidHexIV := hex.EncodeToString(bytes.Repeat([]byte{0xb2}, 16))
	audHexKey := hex.EncodeToString(bytes.Repeat([]byte{0xc3}, 16))
	audHexIV := hex.EncodeToString(bytes.Repeat([]byte{0xd4}, 16))
	subHexKey := hex.EncodeToString(bytes.Repeat([]byte{0xe5}, 16))
	subHexIV := hex.EncodeToString(bytes.Repeat([]byte{0xf6}, 16))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready":    true,
					"regions":  []string{"jp", "us"},
					"keyEpoch": epoch.Load(),
					"capabilities": map[string]any{
						"key":             true,
						"keyFormats":      []string{"aes128cbc"},
						"webPlayback":     true,
						"license":         true,
						"licenseDrmTypes": []string{"wv", "pr"},
						"mvFairPlayKey":   true,
						"classic":         true,
					},
				},
			})
		case "/webplayback":
			n := wpCalls.Add(1)
			adamID := r.URL.Query().Get("adamId")
			if adamID == "3076" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 404,
					"msg":  "Apple Music webPlayback track unavailable in region (failureType 3076)",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId":       adamID,
					"m3u8":         "https://mvod.itunes.apple.com/" + adamID + "/" + r.URL.Query().Get("region") + "/v" + string(rune('0'+n)) + ".m3u8",
					"keyServerUrl": "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
					"keyCertUrl":   "https://s.mzstatic.com/cert.der",
				},
			})
		case "/license":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			n := licCalls.Add(1)
			var req struct {
				AdamID    string `json:"adamId"`
				Challenge string `json:"challenge"`
				URI       string `json:"uri"`
				DRMType   string `json:"drm-type"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.AdamID == "9999" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 404,
					"msg":  "Apple Music acquireWebPlaybackLicense rejected com.microsoft.playready (status=-1001 errorCode=-1001: device revoked)",
				})
				return
			}
			rawLic := []byte("LIC-" + req.DRMType + "-" + r.URL.Query().Get("region") + "-" + string(rune('0'+n)))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId":  req.AdamID,
					"license": base64.StdEncoding.EncodeToString(rawLic),
					"renew":   1800,
				},
			})
		case "/key":
			if r.URL.Query().Get("kind") != "mv" {
				http.Error(w, "expected kind=mv", http.StatusBadRequest)
				return
			}
			if r.URL.Query().Get("format") != "aes128cbc" {
				http.Error(w, "expected format=aes128cbc", http.StatusBadRequest)
				return
			}
			n := mvKeyCalls.Add(1)
			if r.URL.Query().Get("uri") == "skd://itunes.apple.com/mv/bad" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 400, "msg": "Unsupported keyServer URL"})
				return
			}
			if n == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 502, "msg": "transient upstream error"})
				return
			}
			kb, ivb := mvKeyBytes, mvIVBytes
			if epoch.Load() > 1 {
				kb, ivb = mvKey2Bytes, mvIV2Bytes
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"arch": "aes128cbc",
					"key":  base64.RawStdEncoding.EncodeToString(kb),
					"iv":   base64.RawStdEncoding.EncodeToString(ivb),
				},
			})
		case "/classic":
			n := clsCalls.Add(1)
			adamID := r.URL.Query().Get("adamId")
			if adamID == "4040" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "msg": "No Classic assets"})
				return
			}
			keys := map[string]any{
				"video": map[string]any{"trackId": 1, "key": vidHexKey, "iv": vidHexIV},
				"audio": map[string]any{"trackId": 2, "key": audHexKey, "iv": audHexIV},
			}
			if r.URL.Query().Get("includeSubtitles") != "0" {
				keys["subtitle"] = map[string]any{"trackId": 3, "key": subHexKey, "iv": subHexIV}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId":     adamID,
					"title":      "Remote Track",
					"cdnHeaders": map[string]string{"User-Agent": "Music/5.0.2"},
					"assets": []map[string]any{
						{
							"flavor":        "1080p",
							"kind":          "music-video",
							"isVideo":       true,
							"fileExtension": "m4v",
							"url":           "https://mvod.itunes.apple.com/" + adamID + "/v" + string(rune('0'+n)) + ".m4v",
							"fileSize":      182451200,
							"md5":           "0123456789abcdef0123456789abcdef",
							"chunks": map[string]any{
								"chunkSize": 10485760,
								"hashes":    []string{"aaaa", "bbbb"},
							},
							"artworkUrl": "https://is1-ssl.mzstatic.com/art.jpg",
							"metadata":   map[string]any{"bitRate": 256, "sampleRate": 44100},
							"keys":       keys,
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL}, WithRetryDelays([]time.Duration{time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	jpCtx := WithRegion(context.Background(), "JP")
	if got := RegionFromContext(jpCtx); got != "jp" {
		t.Fatalf("RegionFromContext = %q, want jp", got)
	}

	// 1. WebPlayback caches & invalidates cleanly, forwarding region and metadata.
	wp1, err := c.WebPlayback(jpCtx, "1440857781")
	if err != nil {
		t.Fatalf("WebPlayback: %v", err)
	}
	if wp1.HLSPlaylistURL != "https://mvod.itunes.apple.com/1440857781/jp/v1.m3u8" ||
		wp1.KeyServerURL == "" || wp1.KeyCertURL != "https://s.mzstatic.com/cert.der" {
		t.Fatalf("WebPlayback = %+v", wp1)
	}
	wpCached, err := c.WebPlayback(jpCtx, "1440857781")
	if err != nil || wpCached.HLSPlaylistURL != wp1.HLSPlaylistURL || wpCalls.Load() != 1 {
		t.Fatalf("WebPlayback cache miss: got=%+v calls=%d err=%v", wpCached, wpCalls.Load(), err)
	}
	c.InvalidateWebPlayback("1440857781")
	wp2, err := c.WebPlayback(jpCtx, "1440857781")
	if err != nil || wp2.HLSPlaylistURL == wp1.HLSPlaylistURL || wpCalls.Load() != 2 {
		t.Fatalf("WebPlayback after invalidate: got=%+v calls=%d err=%v", wp2, wpCalls.Load(), err)
	}
	// Regional 3076 maps to ampapi.PlaybackError (ampapi.IsRegionUnavailable).
	if _, err := c.WebPlayback(jpCtx, "3076"); !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("WebPlayback(3076) err = %v, want ampapi.IsRegionUnavailable", err)
	}

	// 2. AcquireLicense is uncached, maps PlayReady/Widevine, and classifies LicenseError.
	lic1, err := c.AcquireLicense(jpCtx, "1440857781", ampapi.KeySystemPlayReady, "data:text/plain;base64,AAAA", []byte("chal-1"))
	if err != nil || string(lic1) != "LIC-pr-jp-1" {
		t.Fatalf("AcquireLicense(PR) = (%q, %v)", lic1, err)
	}
	lic2, err := c.AcquireLicense(jpCtx, "1440857781", ampapi.KeySystemWidevine, "data:text/plain;base64,AAAA", []byte("chal-2"))
	if err != nil || string(lic2) != "LIC-wv-jp-2" || licCalls.Load() != 2 {
		t.Fatalf("AcquireLicense(WV) = (%q, %v) calls=%d", lic2, err, licCalls.Load())
	}
	_, err = c.AcquireLicense(jpCtx, "9999", ampapi.KeySystemPlayReady, "data:text/plain;base64,AAAA", []byte("chal-3"))
	var licErr ampapi.LicenseError
	if !errors.As(err, &licErr) || licErr.KeySystem != ampapi.KeySystemPlayReady || licErr.Status != -1001 || licErr.ErrorCode != "-1001" {
		t.Fatalf("AcquireLicense(rejected) err = %v (%T), want ampapi.LicenseError(PR,-1001)", err, err)
	}

	// 3. MVFairPlayKey retries transient 502, caches, clears on keyEpoch bump, never retries 400.
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	mvK1, err := c.MVFairPlayKey(jpCtx, "1440857781", "skd://itunes.apple.com/mv/1", MVKeyOptions{
		KeyServerURL: "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
		KeyCertURL:   "https://s.mzstatic.com/cert.der",
	})
	if err != nil {
		t.Fatalf("MVFairPlayKey: %v", err)
	}
	if !bytes.Equal(mvK1.KeyBytes(), mvKeyBytes) || !bytes.Equal(mvK1.IVBytes(), mvIVBytes) {
		t.Fatal("MVFairPlayKey key/iv mismatch")
	}
	if mvKeyCalls.Load() != 2 {
		t.Fatalf("mvKeyCalls = %d, want 2 (1 retry after 502)", mvKeyCalls.Load())
	}
	// Cached hit
	if _, err := c.MVFairPlayKey(jpCtx, "1440857781", "skd://itunes.apple.com/mv/1", MVKeyOptions{
		KeyServerURL: "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
		KeyCertURL:   "https://s.mzstatic.com/cert.der",
	}); err != nil || mvKeyCalls.Load() != 2 {
		t.Fatalf("MVFairPlayKey cache miss: calls=%d err=%v", mvKeyCalls.Load(), err)
	}
	// 400 is non-retryable
	beforeBad := mvKeyCalls.Load()
	if _, err := c.MVFairPlayKey(jpCtx, "1440857781", "skd://itunes.apple.com/mv/bad", MVKeyOptions{}); err == nil {
		t.Fatal("expected error for 400 MV key")
	}
	if mvKeyCalls.Load() != beforeBad+1 {
		t.Fatalf("400 MV key retried: calls delta = %d, want 1", mvKeyCalls.Load()-beforeBad)
	}
	// keyEpoch bump clears MV key cache
	epoch.Store(2)
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	mvK2, err := c.MVFairPlayKey(jpCtx, "1440857781", "skd://itunes.apple.com/mv/1", MVKeyOptions{
		KeyServerURL: "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
		KeyCertURL:   "https://s.mzstatic.com/cert.der",
	})
	if err != nil || !bytes.Equal(mvK2.KeyBytes(), mvKey2Bytes) {
		t.Fatalf("MVFairPlayKey after epoch bump mismatch: err=%v", err)
	}

	// 4. Classic decodes assets, hex TrackKeys, chunks, metadata, includeSubtitles=0, cache & 404.
	rep, err := c.Classic(jpCtx, "1440857781", ClassicOptions{Media: "video"})
	if err != nil {
		t.Fatalf("Classic: %v", err)
	}
	if rep.Title != "Remote Track" || rep.CDNHeaders["User-Agent"] != "Music/5.0.2" || len(rep.Assets) != 1 {
		t.Fatalf("unexpected ClassicReply: %+v", rep)
	}
	a := rep.Assets[0]
	if !a.IsVideo() || !a.HasKeyMaterial() || a.Chunks == nil || a.Chunks.ChunkSize != 10485760 || len(a.Chunks.Hashes) != 2 {
		t.Fatalf("unexpected ClassicAsset: %+v", a)
	}
	if !bytes.Equal(a.TrackKeys["video"].Key, bytes.Repeat([]byte{0xa1}, 16)) ||
		!bytes.Equal(a.TrackKeys["audio"].IV, bytes.Repeat([]byte{0xd4}, 16)) ||
		!bytes.Equal(a.TrackKeys["subtitle"].Key, bytes.Repeat([]byte{0xe5}, 16)) {
		t.Fatalf("Classic TrackKeys mismatch: %+v", a.TrackKeys)
	}
	// Cached hit
	if _, err := c.Classic(jpCtx, "1440857781", ClassicOptions{Media: "video"}); err != nil || clsCalls.Load() != 1 {
		t.Fatalf("Classic cache miss: calls=%d err=%v", clsCalls.Load(), err)
	}
	// includeSubtitles=false omits subtitle key and uses distinct cache slot
	noSubs := false
	repNoSub, err := c.Classic(jpCtx, "1440857781", ClassicOptions{Media: "video", IncludeSubtitles: &noSubs})
	if err != nil {
		t.Fatalf("Classic(noSubs): %v", err)
	}
	if _, hasSub := repNoSub.Assets[0].TrackKeys["subtitle"]; hasSub {
		t.Fatal("Classic(includeSubtitles=false) unexpectedly returned subtitle key")
	}
	// InvalidateClassic evicts cached entries for adamID
	c.InvalidateClassic("1440857781")
	repFresh, err := c.Classic(jpCtx, "1440857781", ClassicOptions{Media: "video"})
	if err != nil || repFresh.Assets[0].URL == rep.Assets[0].URL {
		t.Fatalf("Classic after InvalidateClassic returned stale URL: %+v", repFresh)
	}
	// 404 returns ErrNoClassicAssets and ampapi.IsNotFound
	if _, err := c.Classic(jpCtx, "4040", ClassicOptions{}); !errors.Is(err, ErrNoClassicAssets) || !ampapi.IsNotFound(err) {
		t.Fatalf("Classic(404) err = %v, want ErrNoClassicAssets + ampapi.IsNotFound", err)
	}
}
