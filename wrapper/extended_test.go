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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestCapabilitiesCloneAndSupportsLicenseMatrix(t *testing.T) {
	t.Parallel()

	orig := Capabilities{
		Key:             true,
		KeyFormats:      []string{"aes128cbc", "x86"},
		WebPlayback:     true,
		License:         true,
		LicenseDRMTypes: []string{"wv", "PR"},
		MVFairPlayKey:   true,
		Classic:         true,
	}
	cp := orig.Clone()
	cp.KeyFormats[0] = "mutated"
	cp.LicenseDRMTypes[0] = "mutated"
	if !orig.SupportsCompactKey() {
		t.Fatal("mutating cloned KeyFormats affected original")
	}
	if !orig.SupportsLicense("wv") {
		t.Fatal("mutating cloned LicenseDRMTypes affected original")
	}

	// License=false must always return false even with non-empty LicenseDRMTypes.
	disabled := Capabilities{License: false, LicenseDRMTypes: []string{"wv", "pr"}}
	for _, ks := range []string{"", "wv", "pr", ampapi.KeySystemWidevine, ampapi.KeySystemPlayReady} {
		if disabled.SupportsLicense(ks) {
			t.Fatalf("License=false SupportsLicense(%q) = true, want false", ks)
		}
	}

	// Empty keySystem requires at least one of wv or pr.
	unknownOnly := Capabilities{License: true, LicenseDRMTypes: []string{"fps"}}
	if unknownOnly.SupportsLicense("") || unknownOnly.SupportsLicense("fps") {
		t.Fatal("unknown-only LicenseDRMTypes unexpectedly supported")
	}

	// Case-insensitive matching for full and short key system names.
	prOnly := Capabilities{License: true, LicenseDRMTypes: []string{"PR"}}
	if !prOnly.SupportsLicense("") || !prOnly.SupportsLicense("pr") || !prOnly.SupportsLicense("PR") ||
		!prOnly.SupportsLicense("COM.MICROSOFT.PLAYREADY") || prOnly.SupportsLicense("wv") || prOnly.SupportsLicense("unknown") {
		t.Fatalf("prOnly SupportsLicense mismatch: %+v", prOnly)
	}
}

func TestRegionContextNormalizationAndReplyErrorNotFound(t *testing.T) {
	t.Parallel()

	if got := RegionFromContext(context.Background()); got != "" {
		t.Fatalf("empty ctx region = %q", got)
	}
	ctx := WithRegion(context.Background(), "  JP ")
	if got := RegionFromContext(ctx); got != "jp" {
		t.Fatalf("region = %q, want jp", got)
	}
	// ISO-3 accepted; invalid values ignored without clobbering existing valid region.
	for _, bad := range []string{"", " ", "a", "abcd", "j1", "us-ca", "日本"} {
		if got := RegionFromContext(WithRegion(ctx, bad)); got != "jp" {
			t.Fatalf("WithRegion(%q) clobbered valid region to %q", bad, got)
		}
		if got := RegionFromContext(WithRegion(context.Background(), bad)); got != "" {
			t.Fatalf("WithRegion(%q) accepted invalid region %q", bad, got)
		}
	}
	if got := RegionFromContext(WithRegion(context.Background(), "USA")); got != "usa" {
		t.Fatalf("ISO-3 region = %q, want usa", got)
	}

	var nilErr *ReplyError
	if nilErr.NotFound() || ampapi.IsNotFound(nilErr) {
		t.Fatal("nil ReplyError reported NotFound")
	}
	if !(&ReplyError{HTTPStatus: http.StatusNotFound}).NotFound() {
		t.Fatal("HTTP 404 ReplyError.NotFound() = false")
	}
	if !(&ReplyError{HTTPStatus: http.StatusOK, Code: http.StatusNotFound}).NotFound() {
		t.Fatal("Code 404 ReplyError.NotFound() = false")
	}
	if !ampapi.IsNotFound(&ReplyError{Endpoint: "/x", HTTPStatus: http.StatusNotFound}) {
		t.Fatal("ampapi.IsNotFound did not match 404 ReplyError")
	}
	if (&ReplyError{HTTPStatus: http.StatusInternalServerError, Code: 500}).NotFound() {
		t.Fatal("500 ReplyError.NotFound() = true")
	}
}

func TestStatusOutOfOrderRepliesAndInstancesFallback(t *testing.T) {
	t.Parallel()

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var reqCount atomic.Int32
	var mode atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		switch mode.Load() {
		case 0:
			n := reqCount.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
				// Stale reply #1 arrives after reply #2 and tries to claim full capabilities & epoch 1.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "SUCCESS",
					"data": map[string]any{
						"ready":    true,
						"regions":  []string{"jp"},
						"keyEpoch": 1,
						"capabilities": map[string]any{
							"key":         true,
							"keyFormats":  []string{"aes128cbc"},
							"webPlayback": true,
							"classic":     true,
						},
					},
				})
				return
			}
			// Newer reply #2 finishes first: ready=true, webPlayback=false, classic=false, epoch=2.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready":    true,
					"regions":  []string{"jp"},
					"keyEpoch": 2,
					"capabilities": map[string]any{
						"key":         true,
						"keyFormats":  []string{"aes128cbc"},
						"webPlayback": false,
						"classic":     false,
					},
				},
			})
		case 1:
			// Instances fallback with nil top-level capabilities: retains compactKey, resets extended caps.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready":   true,
					"regions": []string{"jp"},
					"instances": []map[string]any{
						{
							"id": "i1", "region": "jp", "ready": true,
							"capabilities": map[string]any{"key": true, "keyFormats": []string{"aes128cbc"}},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = c.Status(context.Background())
	}()

	<-firstStarted
	// Second Status starts after first and completes before first.
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatalf("second Status: %v", err)
	}
	close(releaseFirst)
	wg.Wait()

	if c.SupportsWebPlayback() || c.SupportsClassic() {
		t.Fatalf("stale out-of-order /status overwrote newer capabilities: %+v", c.Capabilities())
	}
	if !c.SupportsCompactKey() {
		t.Fatal("SupportsCompactKey = false, want true from reply #2")
	}

	// Verify Instances fallback retains CompactKey while resetting extended caps.
	mode.Store(1)
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatalf("instances fallback Status: %v", err)
	}
	if !c.SupportsCompactKey() || c.SupportsWebPlayback() || c.SupportsClassic() {
		t.Fatalf("instances fallback unexpected caps: compact=%v caps=%+v", c.SupportsCompactKey(), c.Capabilities())
	}
}

func TestWebPlaybackValidationInflightInvalidationAndFailureTypes(t *testing.T) {
	t.Parallel()

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adamID := r.URL.Query().Get("adamId")
		switch adamID {
		case "empty":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "SUCCESS", "data": map[string]any{"m3u8": ""}})
		case "3077":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "msg": "Apple Music webPlayback track unavailable in region (failureType 3077: withdrawn)"})
		case "3082":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "msg": "Apple Music webPlayback rejected request (failureType 3082: unavailable)"})
		case "race":
			n := calls.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"m3u8": "https://cdn.example/race/" + r.URL.Query().Get("region") + "/" + string(rune('0'+n)) + ".m3u8"},
			})
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	for _, bad := range []string{"", "  ", "0"} {
		if _, err := c.WebPlayback(context.Background(), bad); err == nil {
			t.Fatalf("WebPlayback(%q) succeeded, want error", bad)
		}
	}
	if _, err := c.WebPlayback(context.Background(), "empty"); !errors.Is(err, ErrWrapperResponse) {
		t.Fatalf("empty m3u8 err = %v, want ErrWrapperResponse", err)
	}

	// FailureTypes 3077 and 3082.
	_, err = c.WebPlayback(context.Background(), "3077")
	var pe ampapi.PlaybackError
	if !errors.As(err, &pe) || pe.FailureType != "3077" || pe.CustomerMessage != "withdrawn" || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("3077 err = %v (%+v)", err, pe)
	}
	_, err = c.WebPlayback(context.Background(), "3082")
	var pe82 ampapi.PlaybackError
	if !errors.As(err, &pe82) || pe82.FailureType != "3082" || pe82.CustomerMessage != "unavailable" || !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("3082 err = %v (%+v)", err, pe82)
	}

	// Generation-guarded invalidation: invalidating while fetch 1 is in-flight prevents repopulation.
	done := make(chan ampapi.WebPlaybackVideo, 1)
	go func() {
		v, err := c.WebPlayback(WithRegion(context.Background(), "jp"), "race")
		if err != nil {
			t.Errorf("in-flight WebPlayback: %v", err)
		}
		done <- v
	}()
	<-firstStarted
	c.InvalidateWebPlayback("race")
	close(releaseFirst)
	v1 := <-done
	if v1.HLSPlaylistURL != "https://cdn.example/race/jp/1.m3u8" {
		t.Fatalf("v1 = %+v", v1)
	}
	// Next call MUST miss cache and fetch v2.
	v2, err := c.WebPlayback(WithRegion(context.Background(), "jp"), "race")
	if err != nil || v2.HLSPlaylistURL != "https://cdn.example/race/jp/2.m3u8" {
		t.Fatalf("v2 after in-flight invalidation = (%+v, %v), want v2", v2, err)
	}
	// Different region uses distinct cache slot; InvalidateWebPlayback evicts all regions.
	vUS, err := c.WebPlayback(WithRegion(context.Background(), "us"), "race")
	if err != nil || vUS.HLSPlaylistURL != "https://cdn.example/race/us/3.m3u8" {
		t.Fatalf("vUS = (%+v, %v)", vUS, err)
	}
	c.InvalidateWebPlayback("race")
	vUS2, err := c.WebPlayback(WithRegion(context.Background(), "us"), "race")
	if err != nil || vUS2.HLSPlaylistURL != "https://cdn.example/race/us/4.m3u8" {
		t.Fatalf("vUS2 after invalidate = (%+v, %v)", vUS2, err)
	}
}

func TestAcquireLicenseValidationBase64AndErrors(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			AdamID    string `json:"adamId"`
			Challenge string `json:"challenge"`
			URI       string `json:"uri"`
			DRMType   string `json:"drm-type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.AdamID {
		case "rawb64":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"license": base64.RawStdEncoding.EncodeToString([]byte("raw-lic"))},
			})
		case "badb64":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"license": "not!valid!b64"},
			})
		case "empty":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"license": ""},
			})
		case "3076":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 404, "msg": "Apple Music acquireWebPlaybackLicense track unavailable in region (failureType 3076: region blocked)",
			})
		case "rejected-msg":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 403, "msg": "Apple Music acquireWebPlaybackLicense rejected com.widevine.alpha (status=-2000 errorCode=WV_DENIED: license expired)",
			})
		case "nocache":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"license": base64.StdEncoding.EncodeToString([]byte("call-" + string(rune('0'+calls.Load()))))},
			})
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Validation checks.
	if _, err := c.AcquireLicense(context.Background(), "", "wv", "uri", []byte("c")); err == nil {
		t.Fatal("empty adamID accepted")
	}
	if _, err := c.AcquireLicense(context.Background(), "0", "wv", "uri", []byte("c")); err == nil {
		t.Fatal("adamID=0 accepted")
	}
	if _, err := c.AcquireLicense(context.Background(), "123", "fps", "uri", []byte("c")); err == nil {
		t.Fatal("unsupported keySystem accepted")
	}
	if _, err := c.AcquireLicense(context.Background(), "123", "wv", "", []byte("c")); err == nil {
		t.Fatal("empty keyURI accepted")
	}
	if _, err := c.AcquireLicense(context.Background(), "123", "wv", "uri", nil); err == nil {
		t.Fatal("empty challenge accepted")
	}

	// Raw (unpadded) base64 accepted.
	got, err := c.AcquireLicense(context.Background(), "rawb64", "wv", "uri", []byte("c"))
	if err != nil || string(got) != "raw-lic" {
		t.Fatalf("rawb64 = (%q, %v)", got, err)
	}
	// Bad / empty base64 rejected with ErrWrapperResponse.
	if _, err := c.AcquireLicense(context.Background(), "badb64", "wv", "uri", []byte("c")); !errors.Is(err, ErrWrapperResponse) {
		t.Fatalf("badb64 err = %v, want ErrWrapperResponse", err)
	}
	if _, err := c.AcquireLicense(context.Background(), "empty", "wv", "uri", []byte("c")); !errors.Is(err, ErrWrapperResponse) {
		t.Fatalf("empty err = %v, want ErrWrapperResponse", err)
	}
	// FailureType 3076 -> ampapi.PlaybackError + IsRegionUnavailable.
	if _, err := c.AcquireLicense(context.Background(), "3076", "pr", "uri", []byte("c")); !ampapi.IsRegionUnavailable(err) {
		t.Fatalf("3076 err = %v, want IsRegionUnavailable", err)
	}
	// Rejection parses status, errorCode, and customerMessage with canonical keySystem.
	_, err = c.AcquireLicense(context.Background(), "rejected-msg", "wv", "uri", []byte("c"))
	var licErr ampapi.LicenseError
	if !errors.As(err, &licErr) || licErr.KeySystem != ampapi.KeySystemWidevine ||
		licErr.Status != -2000 || licErr.ErrorCode != "WV_DENIED" || licErr.CustomerMessage != "license expired" {
		t.Fatalf("rejected-msg err = %v (%+v)", err, licErr)
	}
	// Strictly never cached even with identical arguments.
	l1, err := c.AcquireLicense(context.Background(), "nocache", "wv", "uri", []byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	l2, err := c.AcquireLicense(context.Background(), "nocache", "wv", "uri", []byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(l1, l2) {
		t.Fatalf("AcquireLicense returned cached value %q twice", l1)
	}
}

type memKeyStore struct {
	mu   sync.Mutex
	m    map[string]*fairplay.Key
	gets int
	puts int
	dels int
}

func (s *memKeyStore) Get(uri string) (*fairplay.Key, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	k, ok := s.m[uri]
	return k, ok
}
func (s *memKeyStore) Put(uri string, k *fairplay.Key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	if s.m == nil {
		s.m = make(map[string]*fairplay.Key)
	}
	s.m[uri] = k
}
func (s *memKeyStore) Delete(uri string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dels++
	delete(s.m, uri)
}

func TestMVFairPlayKeyIsolationCacheKeyAndInflightInvalidation(t *testing.T) {
	t.Parallel()

	audioKeyBytes := bytes.Repeat([]byte{0xaa}, 16)
	audioIVBytes := bytes.Repeat([]byte{0xbb}, 16)
	mvKey1 := bytes.Repeat([]byte{0x11}, 16)
	mvKey2 := bytes.Repeat([]byte{0x22}, 16)
	mvKey3 := bytes.Repeat([]byte{0x33}, 16)
	mvIV := bytes.Repeat([]byte{0x44}, 16)

	firstRaceStarted := make(chan struct{})
	releaseRace := make(chan struct{})
	var raceCalls atomic.Int32
	var mvCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uri := r.URL.Query().Get("uri")
		if r.URL.Query().Get("kind") != "mv" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"arch": "aes128cbc",
					"key":  base64.StdEncoding.EncodeToString(audioKeyBytes),
					"iv":   base64.StdEncoding.EncodeToString(audioIVBytes),
				},
			})
			return
		}
		if uri == "skd://itunes.apple.com/mv/race" {
			n := raceCalls.Add(1)
			kb := mvKey1
			if n == 1 {
				close(firstRaceStarted)
				<-releaseRace
			} else {
				kb = mvKey2
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"arch": "aes128cbc",
					"key":  base64.StdEncoding.EncodeToString(kb),
					"iv":   base64.StdEncoding.EncodeToString(mvIV),
				},
			})
			return
		}
		mvCalls.Add(1)
		kb := mvKey1
		if r.URL.Query().Get("keyServer") == "https://ks2.example" {
			kb = mvKey3
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "SUCCESS",
			"data": map[string]any{
				"arch": "aes128cbc",
				"key":  base64.StdEncoding.EncodeToString(kb),
				"iv":   base64.StdEncoding.EncodeToString(mvIV),
			},
		})
	}))
	defer srv.Close()

	ks := &memKeyStore{}
	c, err := NewClient(Config{Address: srv.URL, KeyStore: ks}, WithRetryDelays([]time.Duration{time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Validation checks.
	if _, err := c.MVFairPlayKey(context.Background(), "", "skd://x", MVKeyOptions{}); err == nil {
		t.Fatal("empty adamID accepted")
	}
	if _, err := c.MVFairPlayKey(context.Background(), "0", "skd://x", MVKeyOptions{}); err == nil {
		t.Fatal("adamID=0 accepted")
	}
	if _, err := c.MVFairPlayKey(context.Background(), "123", "https://not-skd", MVKeyOptions{}); err == nil {
		t.Fatal("non-skd URI accepted")
	}

	// Seed audio key + KeyStore with the SAME URI as MV.
	const sharedURI = "skd://itunes.apple.com/shared/1"
	ak, err := c.Key(context.Background(), "123", sharedURI)
	if err != nil || !bytes.Equal(ak.KeyBytes(), audioKeyBytes) {
		t.Fatalf("audio Key = %v", err)
	}
	getsBefore, putsBefore, delsBefore := ks.gets, ks.puts, ks.dels

	// MVFairPlayKey must NOT read/write KeyStore or return the audio key.
	mk1, err := c.MVFairPlayKey(context.Background(), "123", sharedURI, MVKeyOptions{KeyServerURL: "https://ks1.example"})
	if err != nil || !bytes.Equal(mk1.KeyBytes(), mvKey1) {
		t.Fatalf("MVFairPlayKey(ks1) err=%v", err)
	}
	// Different keyServer uses a distinct MV cache slot.
	mk2, err := c.MVFairPlayKey(context.Background(), "123", sharedURI, MVKeyOptions{KeyServerURL: "https://ks2.example"})
	if err != nil || !bytes.Equal(mk2.KeyBytes(), mvKey3) {
		t.Fatalf("MVFairPlayKey(ks2) err=%v", err)
	}
	if ks.gets != getsBefore || ks.puts != putsBefore || ks.dels != delsBefore {
		t.Fatalf("MVFairPlayKey touched KeyStore: gets %d->%d puts %d->%d dels %d->%d", getsBefore, ks.gets, putsBefore, ks.puts, delsBefore, ks.dels)
	}

	// InvalidateMVKey evicts all keyServer variants for sharedURI without touching KeyStore or audio cache.
	c.InvalidateMVKey(sharedURI)
	if ks.dels != delsBefore {
		t.Fatal("InvalidateMVKey touched KeyStore")
	}
	if _, err := c.MVFairPlayKey(context.Background(), "123", sharedURI, MVKeyOptions{KeyServerURL: "https://ks1.example"}); err != nil {
		t.Fatal(err)
	}
	if mvCalls.Load() != 3 {
		t.Fatalf("mvCalls after InvalidateMVKey = %d, want 3", mvCalls.Load())
	}

	// In-flight MV key invalidation detaches write-back.
	done := make(chan *fairplay.Key, 1)
	go func() {
		k, err := c.MVFairPlayKey(context.Background(), "123", "skd://itunes.apple.com/mv/race", MVKeyOptions{})
		if err != nil {
			t.Errorf("in-flight MVFairPlayKey: %v", err)
		}
		done <- k
	}()
	<-firstRaceStarted
	c.InvalidateMVKey("skd://itunes.apple.com/mv/race")
	close(releaseRace)
	rk1 := <-done
	if !bytes.Equal(rk1.KeyBytes(), mvKey1) {
		t.Fatal("in-flight MV key mismatch")
	}
	rk2, err := c.MVFairPlayKey(context.Background(), "123", "skd://itunes.apple.com/mv/race", MVKeyOptions{})
	if err != nil || !bytes.Equal(rk2.KeyBytes(), mvKey2) {
		t.Fatalf("post-invalidation MVFairPlayKey did not refetch: err=%v", err)
	}
}

func TestClassicEdgeCasesMalformedKeysNormalizationAndCloneSafety(t *testing.T) {
	t.Parallel()

	goodHexKey := hex.EncodeToString(bytes.Repeat([]byte{0x12}, 16))
	goodHexIV := hex.EncodeToString(bytes.Repeat([]byte{0x34}, 16))

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Query().Get("adamId") {
		case "empty200":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId": "empty200",
					"assets": []map[string]any{
						{
							"url": "https://cdn.example/bad.m4p",
							"keys": map[string]any{
								"audio": map[string]any{"trackId": 1, "key": "not-hex", "iv": goodHexIV},
							},
						},
					},
				},
			})
		case "mixed":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId":     "mixed",
					"title":      "Mixed",
					"cdnHeaders": map[string]string{"X-Test": "1"},
					"assets": []map[string]any{
						{
							"flavor": "bad",
							"url":    "https://cdn.example/bad.m4v",
							"keys": map[string]any{
								"video": map[string]any{"trackId": 1, "key": "aabb", "iv": goodHexIV},
							},
						},
						{
							"flavor":  "custom",
							"isVideo": true,
							"url":     "https://cdn.example/good.bin",
							"chunks":  map[string]any{"chunkSize": 0, "hashes": []string{"aaaa"}},
							"keys": map[string]any{
								"video":    map[string]any{"trackId": 1, "key": goodHexKey, "iv": goodHexIV},
								"subtitle": map[string]any{"trackId": 3, "key": "zzzz", "iv": goodHexIV},
							},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Validation checks.
	if _, err := c.Classic(context.Background(), "", ClassicOptions{}); err == nil {
		t.Fatal("empty adamID accepted")
	}
	if _, err := c.Classic(context.Background(), "0", ClassicOptions{}); err == nil {
		t.Fatal("adamID=0 accepted")
	}
	if _, err := c.Classic(context.Background(), "123", ClassicOptions{Media: "podcast"}); err == nil {
		t.Fatal("invalid media filter accepted")
	}

	// 200 with zero usable assets -> both ErrNoClassicAssets and ampapi.IsNotFound.
	if _, err := c.Classic(context.Background(), "empty200", ClassicOptions{}); !errors.Is(err, ErrNoClassicAssets) || !ampapi.IsNotFound(err) {
		t.Fatalf("empty200 err = %v, want ErrNoClassicAssets + IsNotFound", err)
	}

	// Mixed assets: malformed sibling skipped, malformed track key skipped,
	// isVideo=true with empty ext/kind normalized to m4v, invalid chunks omitted.
	rep1, err := c.Classic(context.Background(), "mixed", ClassicOptions{Media: "ALL"})
	if err != nil {
		t.Fatalf("Classic(mixed): %v", err)
	}
	if len(rep1.Assets) != 1 {
		t.Fatalf("len(Assets) = %d, want 1", len(rep1.Assets))
	}
	a := rep1.Assets[0]
	if a.FileExtension != "m4v" || !a.IsVideo() {
		t.Fatalf("isVideo normalization failed: ext=%q isVideo=%v", a.FileExtension, a.IsVideo())
	}
	if a.Chunks != nil {
		t.Fatalf("expected nil Chunks for chunkSize=0, got %+v", a.Chunks)
	}
	if len(a.TrackKeys) != 1 || !bytes.Equal(a.TrackKeys["video"].Key, bytes.Repeat([]byte{0x12}, 16)) {
		t.Fatalf("unexpected TrackKeys: %+v", a.TrackKeys)
	}

	// Mutating rep1 must NOT corrupt cached copy; "" and "all" share cache slot.
	rep1.CDNHeaders["X-Test"] = "mutated"
	rep1.Assets[0].TrackKeys["video"].Key[0] ^= 0xff
	beforeCalls := calls.Load()
	rep2, err := c.Classic(context.Background(), "mixed", ClassicOptions{})
	if err != nil || calls.Load() != beforeCalls {
		t.Fatalf("expected cache hit for Media='' after Media='ALL': calls %d->%d err=%v", beforeCalls, calls.Load(), err)
	}
	if rep2.CDNHeaders["X-Test"] != "1" || !bytes.Equal(rep2.Assets[0].TrackKeys["video"].Key, bytes.Repeat([]byte{0x12}, 16)) {
		t.Fatalf("caller mutation corrupted Classic cache: headers=%+v key=%x", rep2.CDNHeaders, rep2.Assets[0].TrackKeys["video"].Key)
	}
	if !slices.Equal(rep2.Assets[0].TrackKinds(), []string{"video"}) {
		t.Fatalf("TrackKinds = %v, want [video]", rep2.Assets[0].TrackKinds())
	}
}

func TestClassicInflightInvalidationAndMVUnauthorizedNoRetry(t *testing.T) {
	t.Parallel()

	goodHexKey := hex.EncodeToString(bytes.Repeat([]byte{0x55}, 16))
	goodHexIV := hex.EncodeToString(bytes.Repeat([]byte{0x66}, 16))
	started := make(chan struct{})
	release := make(chan struct{})
	var classicCalls atomic.Int32
	var mvUnauthCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/classic":
			n := classicCalls.Add(1)
			if n == 1 {
				close(started)
				<-release
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId": "race-cls",
					"title":  "v" + string(rune('0'+n)),
					"assets": []map[string]any{
						{
							"flavor":        "hq",
							"fileExtension": "m4p",
							"url":           "https://cdn.example/v" + string(rune('0'+n)) + ".m4p",
							"keys": map[string]any{
								"audio": map[string]any{"trackId": 1, "key": goodHexKey, "iv": goodHexIV},
							},
						},
					},
				},
			})
		case "/key":
			mvUnauthCalls.Add(1)
			w.Header().Set("WWW-Authenticate", `Bearer realm="wrapper"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":-1,"msg":"unauthorized"}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL}, WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	done := make(chan *ClassicReply, 1)
	go func() {
		rep, err := c.Classic(WithRegion(context.Background(), "jp"), "race-cls", ClassicOptions{})
		if err != nil {
			t.Errorf("in-flight Classic: %v", err)
		}
		done <- rep
	}()
	<-started
	c.InvalidateClassic("race-cls")
	close(release)
	r1 := <-done
	if r1 == nil || r1.Title != "v1" {
		t.Fatalf("r1 = %+v, want v1", r1)
	}
	r2, err := c.Classic(WithRegion(context.Background(), "jp"), "race-cls", ClassicOptions{})
	if err != nil || r2.Title != "v2" {
		t.Fatalf("r2 after in-flight invalidation = (%+v, %v), want v2", r2, err)
	}

	// MVFairPlayKey must NOT retry ErrUnauthorized.
	if _, err := c.MVFairPlayKey(context.Background(), "123", "skd://itunes.apple.com/mv/unauth", MVKeyOptions{}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("MVFairPlayKey(401) err = %v, want ErrUnauthorized", err)
	}
	if mvUnauthCalls.Load() != 1 {
		t.Fatalf("MVFairPlayKey(401) retried: calls = %d, want 1", mvUnauthCalls.Load())
	}
}
