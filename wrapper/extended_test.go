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

	// Verify Instances fallback retains CompactKey and baseline webPlayback+license
	// while resetting Hiro-only extended caps (mvFairPlayKey, classic).
	mode.Store(1)
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatalf("instances fallback Status: %v", err)
	}
	if !c.SupportsCompactKey() || !c.SupportsWebPlayback() || !c.SupportsLicense("wv") || !c.SupportsLicense("pr") ||
		c.SupportsMVFairPlayKey() || c.SupportsClassic() {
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
	if !errors.As(err, &pe82) || pe82.FailureType != "3082" || pe82.CustomerMessage != "unavailable" || ampapi.IsRegionUnavailable(err) {
		t.Fatalf("3082 err = %v (%+v) regionUnavailable=%v", err, pe82, ampapi.IsRegionUnavailable(err))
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

func TestCrossOriginRedirectAndHTTPSDowngradeNeverLeakBearerToken(t *testing.T) {
	t.Parallel()

	const secretToken = "super-secret-wrapper-token"
	var leakedAuth atomic.Value
	var targetHits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if auth := r.Header.Get("Authorization"); auth != "" {
			leakedAuth.Store(auth)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"license":"QUFB"}}`))
	}))
	defer evil.Close()

	var redirectStatus atomic.Int32
	redirectStatus.Store(http.StatusFound)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+r.URL.Path, int(redirectStatus.Load()))
	}))
	defer origin.Close()

	c, err := NewClient(Config{Address: origin.URL, Token: secretToken})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. GET cross-origin redirect must be rejected before reaching evil origin.
	if _, err := c.Status(context.Background()); err == nil {
		t.Fatal("GET cross-origin redirect succeeded, want error")
	}

	// 2. POST /license 307 & 308 cross-origin redirects must be rejected without leaking token or body.
	for _, code := range []int32{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redirectStatus.Store(code)
		if _, err := c.AcquireLicense(context.Background(), "123", "wv", "uri", []byte("challenge")); err == nil {
			t.Fatalf("POST /license %d cross-origin redirect succeeded, want error", code)
		}
	}
	if targetHits.Load() != 0 || leakedAuth.Load() != nil {
		t.Fatalf("cross-origin redirect reached evil server: hits=%d auth=%v", targetHits.Load(), leakedAuth.Load())
	}

	// 3. HTTPS -> HTTP downgrade on same host must be rejected.
	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downgraded := "http://" + r.Host + r.URL.Path
		http.Redirect(w, r, downgraded, http.StatusTemporaryRedirect)
	}))
	defer tlsOrigin.Close()

	tlsClient, err := NewClient(
		Config{Address: tlsOrigin.URL, Token: secretToken},
		WithHTTPClient(tlsOrigin.Client()),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer tlsClient.Close()
	if _, err := tlsClient.Status(context.Background()); err == nil {
		t.Fatal("HTTPS->HTTP downgrade redirect succeeded, want error")
	}

	// 4. tokenTransport itself refuses to attach Authorization for non-origin URLs and strips pre-existing auth.
	tt := tlsClient.http.Transport.(tokenTransport)
	var seenAuth string
	tt.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenAuth = req.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
	})
	req, _ := http.NewRequest(http.MethodGet, evil.URL+"/leak", nil)
	req.Header.Set("Authorization", "Bearer pre-existing")
	resp, err := tt.RoundTrip(req)
	if err != nil {
		t.Fatalf("direct RoundTrip: %v", err)
	}
	resp.Body.Close()
	if seenAuth != "" {
		t.Fatalf("tokenTransport leaked Authorization %q to non-origin URL", seenAuth)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestFailureType2002UnknownFailureTypeAndParenthesizedMessages(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/webplayback":
			switch r.URL.Query().Get("adamId") {
			case "2002":
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 401,
					"msg":  "Apple Music webPlayback refused the media-user-token (failureType 2002: token (expired))",
				})
			case "9999":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 400,
					"msg":  "Apple Music webPlayback rejected request (failureType 9999: unknown (code))",
				})
			}
		case "/license":
			var req struct {
				AdamID string `json:"adamId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.WriteHeader(http.StatusBadRequest)
			switch req.AdamID {
			case "2002":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 401,
					"msg":  "Apple Music acquireWebPlaybackLicense rejected request (failureType 2002: rejected)",
				})
			case "9999":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 400,
					"msg":  "Apple Music acquireWebPlaybackLicense rejected request (failureType 9999: weird failure)",
				})
			case "paren-lic":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 403,
					"msg":  "Apple Music acquireWebPlaybackLicense rejected com.microsoft.playready (status=-1001 errorCode=-1001: device (revoked))",
				})
			case "bare-rejected":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 400,
					"msg":  "Apple Music acquireWebPlaybackLicense rejected without details",
				})
			}
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// WebPlayback failureType 2002 with nested parens.
	_, err = c.WebPlayback(context.Background(), "2002")
	var pe ampapi.PlaybackError
	if !errors.As(err, &pe) || pe.FailureType != "2002" || pe.CustomerMessage != "token (expired)" || !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("WebPlayback(2002) err = %v (%+v)", err, pe)
	}

	// WebPlayback unknown numeric failureType 9999 with nested parens.
	_, err = c.WebPlayback(context.Background(), "9999")
	pe = ampapi.PlaybackError{}
	if !errors.As(err, &pe) || pe.FailureType != "9999" || pe.CustomerMessage != "unknown (code)" {
		t.Fatalf("WebPlayback(9999) err = %v (%+v)", err, pe)
	}

	// AcquireLicense failureType 2002 -> PlaybackError (IsUserTokenRejected), NOT LicenseError.
	_, err = c.AcquireLicense(context.Background(), "2002", "wv", "uri", []byte("c"))
	var licErr ampapi.LicenseError
	pe = ampapi.PlaybackError{}
	if errors.As(err, &licErr) {
		t.Fatalf("AcquireLicense(2002) misclassified as LicenseError: %+v", licErr)
	}
	if !errors.As(err, &pe) || pe.FailureType != "2002" || pe.CustomerMessage != "rejected" || !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("AcquireLicense(2002) err = %v (%+v)", err, pe)
	}

	// AcquireLicense unknown numeric failureType 9999 -> PlaybackError, NOT LicenseError.
	_, err = c.AcquireLicense(context.Background(), "9999", "wv", "uri", []byte("c"))
	licErr = ampapi.LicenseError{}
	pe = ampapi.PlaybackError{}
	if errors.As(err, &licErr) {
		t.Fatalf("AcquireLicense(9999) misclassified as LicenseError: %+v", licErr)
	}
	if !errors.As(err, &pe) || pe.FailureType != "9999" || pe.CustomerMessage != "weird failure" {
		t.Fatalf("AcquireLicense(9999) err = %v (%+v)", err, pe)
	}

	// LicenseError preserves parenthesized customer messages.
	_, err = c.AcquireLicense(context.Background(), "paren-lic", "pr", "uri", []byte("c"))
	licErr = ampapi.LicenseError{}
	if !errors.As(err, &licErr) || licErr.Status != -1001 || licErr.ErrorCode != "-1001" || licErr.CustomerMessage != "device (revoked)" {
		t.Fatalf("AcquireLicense(paren-lic) err = %v (%+v)", err, licErr)
	}

	// Bare "acquireWebPlaybackLicense rejected" without status= or errorCode= must NOT become LicenseError.
	_, err = c.AcquireLicense(context.Background(), "bare-rejected", "pr", "uri", []byte("c"))
	licErr = ampapi.LicenseError{}
	if errors.As(err, &licErr) {
		t.Fatalf("bare rejected misclassified as LicenseError: %+v", licErr)
	}
	var repErr *ReplyError
	if !errors.As(err, &repErr) {
		t.Fatalf("bare rejected err = %v, want *ReplyError", err)
	}
}

func TestConcurrentStatusEpochBumpWaitsForClearKeys(t *testing.T) {
	t.Parallel()

	var epoch atomic.Uint64
	epoch.Store(1)
	kBytes := bytes.Repeat([]byte{0x77}, 16)
	ivBytes := bytes.Repeat([]byte{0x88}, 16)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready":    true,
					"regions":  []string{"jp"},
					"keyEpoch": epoch.Load(),
					"capabilities": map[string]any{
						"key":           true,
						"keyFormats":    []string{"aes128cbc"},
						"mvFairPlayKey": true,
					},
				},
			})
		case "/key":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"arch": "aes128cbc",
					"key":  base64.StdEncoding.EncodeToString(kBytes),
					"iv":   base64.StdEncoding.EncodeToString(ivBytes),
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

	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Key(context.Background(), "1", "skd://itunes.apple.com/a/1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MVFairPlayKey(context.Background(), "1", "skd://itunes.apple.com/mv/1", MVKeyOptions{}); err != nil {
		t.Fatal(err)
	}

	// Bump epoch and hold c.keys.mu so Status #1 blocks inside ClearKeys().
	// Status #2 observing the same epoch MUST NOT return until ClearKeys() finishes.
	epoch.Store(2)
	c.keys.mu.Lock()

	status1Done := make(chan error, 1)
	go func() {
		_, err := c.Status(context.Background())
		status1Done <- err
	}()

	// Wait until Status #1 has acquired epochMu (and is blocked on c.keys.mu inside ClearKeys).
	deadline := time.Now().Add(2 * time.Second)
	for {
		if c.epochMu.TryLock() {
			c.epochMu.Unlock()
			if time.Now().After(deadline) {
				c.keys.mu.Unlock()
				t.Fatal("timed out waiting for Status #1 to enter observeKeyEpochs")
			}
			time.Sleep(time.Millisecond)
			continue
		}
		break
	}

	status2Done := make(chan error, 1)
	go func() {
		_, err := c.Status(context.Background())
		status2Done <- err
	}()

	select {
	case err := <-status2Done:
		c.keys.mu.Unlock()
		t.Fatalf("Status #2 returned before ClearKeys finished (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}

	c.keys.mu.Unlock()
	if err := <-status1Done; err != nil {
		t.Fatalf("Status #1: %v", err)
	}
	if err := <-status2Done; err != nil {
		t.Fatalf("Status #2: %v", err)
	}

	c.keys.mu.Lock()
	audioRemaining := len(c.keys.entries)
	c.keys.mu.Unlock()
	c.mvKeys.mu.Lock()
	mvRemaining := len(c.mvKeys.entries)
	c.mvKeys.mu.Unlock()
	if audioRemaining != 0 || mvRemaining != 0 {
		t.Fatalf("caches not cleared after concurrent Status: audio=%d mv=%d", audioRemaining, mvRemaining)
	}
}

func TestMVKeyCacheLastWaiterCancelInvalidatesOrphanedFlight(t *testing.T) {
	t.Parallel()

	cache := newMVKeyCache(16)
	key1, err := fairplay.ParseTemplate([]byte(`{"arch":"aes128cbc","key":"` +
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 16)) + `","iv":"` +
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, 16)) + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	key2, err := fairplay.ParseTemplate([]byte(`{"arch":"aes128cbc","key":"` +
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x33}, 16)) + `","iv":"` +
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x44}, 16)) + `"}`))
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	k := mvKeyCacheKey{adamID: "123", uri: "skd://itunes.apple.com/mv/orphan"}

	errCh := make(chan error, 1)
	go func() {
		_, err := cache.get(ctx, context.Background(), k, func(context.Context) (*fairplay.Key, error) {
			close(started)
			<-release
			defer close(finished)
			return key1, nil
		})
		errCh <- err
	}()

	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled get err = %v, want context.Canceled", err)
	}
	// Now let the orphaned flight complete returning (key1, nil).
	close(release)
	<-finished
	// Give the goroutine a moment to finish its post-fetch lock section.
	deadline := time.Now().Add(time.Second)
	for {
		cache.mu.Lock()
		n := len(cache.inflight)
		entries := len(cache.entries)
		cache.mu.Unlock()
		if n == 0 {
			if entries != 0 {
				t.Fatalf("orphaned canceled flight repopulated cache: entries=%d", entries)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for orphaned flight cleanup")
		}
		time.Sleep(time.Millisecond)
	}

	got, err := cache.get(context.Background(), context.Background(), k, func(context.Context) (*fairplay.Key, error) {
		return key2, nil
	})
	if err != nil || !bytes.Equal(got.KeyBytes(), key2.KeyBytes()) {
		t.Fatalf("subsequent get returned stale orphaned key: err=%v", err)
	}
}

func TestMVFairPlayKeyScopedByAdamID(t *testing.T) {
	t.Parallel()

	keyB := bytes.Repeat([]byte{0x5a}, 16)
	ivB := bytes.Repeat([]byte{0xa5}, 16)
	badStarted := make(chan struct{})
	releaseBad := make(chan struct{})
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Query().Get("adamId") {
		case "111":
			close(badStarted)
			<-releaseBad
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 400, "msg": "bad adamId 111"})
		case "222":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"arch": "aes128cbc",
					"key":  base64.StdEncoding.EncodeToString(keyB),
					"iv":   base64.StdEncoding.EncodeToString(ivB),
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

	const sharedURI = "skd://itunes.apple.com/mv/shared-uri"
	err111 := make(chan error, 1)
	go func() {
		_, err := c.MVFairPlayKey(context.Background(), "111", sharedURI, MVKeyOptions{})
		err111 <- err
	}()
	<-badStarted

	// Concurrent request for adamID 222 with identical URI & options must NOT coalesce onto 111's failing flight.
	got222, err := c.MVFairPlayKey(context.Background(), "222", sharedURI, MVKeyOptions{})
	if err != nil || !bytes.Equal(got222.KeyBytes(), keyB) {
		t.Fatalf("MVFairPlayKey(222) = %v, want keyB", err)
	}
	close(releaseBad)
	if err := <-err111; err == nil {
		t.Fatal("MVFairPlayKey(111) succeeded, want 400 error")
	}

	// InvalidateMVKey evicts all adamIDs sharing that URI.
	c.InvalidateMVKey(sharedURI)
	before := calls.Load()
	if _, err := c.MVFairPlayKey(context.Background(), "222", sharedURI, MVKeyOptions{}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before+1 {
		t.Fatalf("InvalidateMVKey did not evict adamID-scoped entry: calls %d -> %d", before, calls.Load())
	}
}

func TestTTLCacheOutOfOrderConcurrentMissDoesNotOverwriteNewer(t *testing.T) {
	t.Parallel()

	cache := newTTLCache[webPlaybackCacheKey, string](16, time.Minute)
	key := webPlaybackCacheKey{region: "jp", adamID: "123"}

	tok1 := cache.beginFetch("123")
	defer cache.endFetch(tok1)
	tok2 := cache.beginFetch("123")
	defer cache.endFetch(tok2)

	// Newer fetch #2 finishes first and caches v2.
	cache.putIfValid(tok2, key, "123", "v2")
	// Older slower fetch #1 finishes later and must NOT overwrite v2 with v1.
	cache.putIfValid(tok1, key, "123", "v1")

	got, ok := cache.get(key)
	if !ok || got != "v2" {
		t.Fatalf("ttlCache.get = (%q, %v), want (v2, true)", got, ok)
	}
}

func TestClassicMultiRegionCacheIsolation(t *testing.T) {
	t.Parallel()

	goodKeyHex := hex.EncodeToString(bytes.Repeat([]byte{0x77}, 16))
	goodIVHex := hex.EncodeToString(bytes.Repeat([]byte{0x88}, 16))
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		reg := r.URL.Query().Get("region")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "SUCCESS",
			"data": map[string]any{
				"adamId": r.URL.Query().Get("adamId"),
				"assets": []map[string]any{
					{
						"flavor": "hq", "fileExtension": "m4p", "kind": "song",
						"url": "https://cdn.example/" + reg + "/song.m4p",
						"keys": map[string]any{
							"audio": map[string]any{"trackId": 1, "key": goodKeyHex, "iv": goodIVHex},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	clsJP, err := c.Classic(WithRegion(context.Background(), "jp"), "600", ClassicOptions{Media: "audio"})
	if err != nil || len(clsJP.Assets) != 1 || clsJP.Assets[0].URL != "https://cdn.example/jp/song.m4p" {
		t.Fatalf("clsJP = %+v, %v", clsJP, err)
	}
	clsUS, err := c.Classic(WithRegion(context.Background(), "us"), "600", ClassicOptions{Media: "audio"})
	if err != nil || len(clsUS.Assets) != 1 || clsUS.Assets[0].URL != "https://cdn.example/us/song.m4p" {
		t.Fatalf("clsUS collided with clsJP: %+v, %v", clsUS, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestLegacyBackendsBaselineCapabilitiesAndLazyDemotion(t *testing.T) {
	t.Parallel()

	t.Run("SyngUp wrapper-lite without capabilities unlocks webPlayback and wv/pr license in one /status call", func(t *testing.T) {
		t.Parallel()
		var statusCalls, wpCalls, licCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/status":
				statusCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "SUCCESS",
					"data": map[string]any{"regions": []string{"jp"}},
				})
			case "/webplayback":
				wpCalls.Add(1)
				id := r.URL.Query().Get("adamId")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "SUCCESS",
					"data": map[string]any{"adamId": id, "m3u8": "https://cdn.example/mv/" + id + ".m3u8"},
				})
			case "/license":
				licCalls.Add(1)
				var req struct {
					AdamID  string `json:"adamId"`
					DRMType string `json:"drm-type"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "SUCCESS",
					"data": map[string]any{
						"adamId":  req.AdamID,
						"license": base64.StdEncoding.EncodeToString([]byte("legacy-lic-" + req.DRMType)),
						"renew":   0,
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if statusCalls.Load() != 1 || wpCalls.Load() != 0 || licCalls.Load() != 0 {
			t.Fatalf("Status must send exactly 1 /status request with 0 probes; got status=%d wp=%d lic=%d",
				statusCalls.Load(), wpCalls.Load(), licCalls.Load())
		}
		if st.Capabilities == nil || !st.Capabilities.Key || !st.Capabilities.WebPlayback || !st.Capabilities.License ||
			!slices.Equal(st.Capabilities.LicenseDRMTypes, []string{"wv", "pr"}) ||
			st.Capabilities.MVFairPlayKey || st.Capabilities.Classic {
			t.Fatalf("unexpected legacy wrapper-lite Status.Capabilities: %+v", st.Capabilities)
		}
		if c.SupportsCompactKey() || c.SupportsMVFairPlayKey() || c.SupportsClassic() {
			t.Fatalf("legacy wrapper-lite unexpectedly enabled Hiro-only caps: %+v", c.Capabilities())
		}
		if !c.SupportsWebPlayback() || !c.SupportsLicense("") || !c.SupportsLicense("wv") || !c.SupportsLicense("pr") {
			t.Fatalf("legacy wrapper-lite did not unlock baseline webPlayback+license: %+v", c.Capabilities())
		}

		// Real PR/WV MV calls work against legacy wire format (omitting keyServerUrl/keyCertUrl).
		vid, err := c.WebPlayback(WithRegion(context.Background(), "jp"), "1800123456")
		if err != nil || vid.HLSPlaylistURL != "https://cdn.example/mv/1800123456.m3u8" || vid.KeyServerURL != "" {
			t.Fatalf("WebPlayback = (%+v, %v)", vid, err)
		}
		licPR, err := c.AcquireLicense(WithRegion(context.Background(), "jp"), "1800123456", ampapi.KeySystemPlayReady, "data:pr", []byte("ch"))
		if err != nil || string(licPR) != "legacy-lic-pr" {
			t.Fatalf("AcquireLicense(PR) = (%q, %v)", licPR, err)
		}
		licWV, err := c.AcquireLicense(WithRegion(context.Background(), "jp"), "1800123456", ampapi.KeySystemWidevine, "data:wv", []byte("ch"))
		if err != nil || string(licWV) != "legacy-lic-wv" {
			t.Fatalf("AcquireLicense(WV) = (%q, %v)", licWV, err)
		}
	})

	t.Run("AMDL-Web wrapper manager without capabilities unlocks baseline and keeps LoginSupported", func(t *testing.T) {
		t.Parallel()
		var totalReqs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalReqs.Add(1)
			if r.URL.Path != "/status" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"regions":     []string{"jp"},
					"clientCount": 1,
					"ready":       true,
					"instances": []map[string]any{
						{"id": "acc-1", "region": "jp", "name": "test@example.com", "ready": true},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if totalReqs.Load() != 1 {
			t.Fatalf("totalReqs = %d, want 1", totalReqs.Load())
		}
		if !st.LoginSupported || st.Capabilities == nil || !st.Capabilities.WebPlayback || !st.Capabilities.License ||
			!slices.Equal(st.Capabilities.LicenseDRMTypes, []string{"wv", "pr"}) {
			t.Fatalf("wrapper-manager status mismatch: %+v", st)
		}
		if !c.SupportsWebPlayback() || !c.SupportsLicense("wv") || !c.SupportsLicense("pr") || c.SupportsCompactKey() {
			t.Fatalf("wrapper-manager caps mismatch: %+v", c.Capabilities())
		}
	})

	t.Run("AMDL-Web native-lite partial capabilities preserves compactKey and unlocks baseline webPlayback+license", func(t *testing.T) {
		t.Parallel()
		var totalReqs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalReqs.Add(1)
			if r.URL.Path != "/status" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"regions":  []string{"jp"},
					"keyEpoch": 3,
					"capabilities": map[string]any{
						"key":        true,
						"keyFormats": []string{"aes128cbc", "x86"},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if totalReqs.Load() != 1 {
			t.Fatalf("totalReqs = %d, want 1", totalReqs.Load())
		}
		if st.Capabilities == nil || !st.Capabilities.SupportsCompactKey() ||
			!st.Capabilities.WebPlayback || !st.Capabilities.License ||
			!slices.Equal(st.Capabilities.LicenseDRMTypes, []string{"wv", "pr"}) ||
			st.Capabilities.MVFairPlayKey || st.Capabilities.Classic {
			t.Fatalf("native-lite Status.Capabilities mismatch: %+v", st.Capabilities)
		}
		if !c.SupportsCompactKey() || !c.SupportsWebPlayback() || !c.SupportsLicense("pr") || !c.SupportsLicense("wv") ||
			c.SupportsMVFairPlayKey() || c.SupportsClassic() {
			t.Fatalf("native-lite client caps mismatch: %+v", c.Capabilities())
		}
	})

	t.Run("explicit hiro-manager license=false and webPlayback=false stay strictly locked", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready":   true,
					"regions": []string{"jp"},
					"capabilities": map[string]any{
						"key":             true,
						"keyFormats":      []string{"aes128cbc"},
						"webPlayback":     true,
						"license":         false,
						"licenseDrmTypes": []string{},
						"mvFairPlayKey":   true,
						"classic":         true,
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st.Capabilities == nil || st.Capabilities.License || len(st.Capabilities.LicenseDRMTypes) != 0 {
			t.Fatalf("explicit license=false was overridden: %+v", st.Capabilities)
		}
		if !c.SupportsWebPlayback() || c.SupportsLicense("") || !c.SupportsMVFairPlayKey() || !c.SupportsClassic() {
			t.Fatalf("explicit license=false caps mismatch: %+v", c.Capabilities())
		}
	})

	t.Run("lazy route-404/405 demotes missing endpoints on deprecated relays without false-demoting per-track 404s", func(t *testing.T) {
		t.Parallel()
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/status":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "SUCCESS",
					"data": map[string]any{
						"ready":   mode.Load() != 2,
						"regions": []string{"jp"},
						"capabilities": map[string]any{
							"key":        true,
							"keyFormats": []string{"aes128cbc"},
						},
					},
				})
			case "/webplayback":
				if mode.Load() == 0 {
					// Per-track Apple miss (like wrapper-lite): must NOT demote webPlayback.
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "msg": "webplayback not available"})
					return
				}
				// Deprecated relay route-missing 404: MUST demote inferred webPlayback.
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "msg": "Endpoint not found"})
			case "/license":
				// Deprecated relay 405 Method Not Allowed: MUST demote inferred license.
				w.WriteHeader(http.StatusMethodNotAllowed)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 405, "msg": "Method not allowed"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		if _, err := c.Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !c.SupportsWebPlayback() || !c.SupportsLicense("wv") {
			t.Fatalf("expected inferred baseline webPlayback+license: %+v", c.Capabilities())
		}

		// Per-track miss must NOT demote webPlayback.
		if _, err := c.WebPlayback(context.Background(), "111"); err == nil {
			t.Fatal("expected error for missing track")
		}
		if !c.SupportsWebPlayback() {
			t.Fatal("per-track 404 falsely demoted inferred webPlayback")
		}

		// Route-missing 404 / 405 lazily demotes inferred capabilities and persists across /status.
		mode.Store(1)
		if _, err := c.WebPlayback(context.Background(), "222"); err == nil {
			t.Fatal("expected 404 from deprecated relay /webplayback")
		}
		if _, err := c.AcquireLicense(context.Background(), "222", ampapi.KeySystemWidevine, "skd://k", []byte("ch")); err == nil {
			t.Fatal("expected 405 from deprecated relay /license")
		}
		if c.SupportsWebPlayback() || c.SupportsLicense("") {
			t.Fatalf("route-missing 404/405 did not demote inferred capabilities: %+v", c.Capabilities())
		}
		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st.Capabilities == nil || st.Capabilities.WebPlayback || st.Capabilities.License || !c.SupportsCompactKey() {
			t.Fatalf("demoted capabilities resurrected on next /status: %+v", st.Capabilities)
		}

		// ready:false resets demotion latch so an upgraded backend gets a clean slate.
		mode.Store(2)
		if _, err := c.Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		mode.Store(0)
		if _, err := c.Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !c.SupportsWebPlayback() || !c.SupportsLicense("pr") {
			t.Fatalf("ready:false->true did not reset demotion latch: %+v", c.Capabilities())
		}
	})
}
