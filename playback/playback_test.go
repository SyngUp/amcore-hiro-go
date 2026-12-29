package playback

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

type captured struct {
	mu     sync.Mutex
	bodies []map[string]any
	paths  []string
}

func (c *captured) note(r *http.Request) {
	body := map[string]any{}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	c.mu.Lock()
	c.paths = append(c.paths, r.URL.String())
	c.bodies = append(c.bodies, body)
	c.mu.Unlock()
}

func (c *captured) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.paths...)
}

func testResolver(t *testing.T, handler http.HandlerFunc, configure func(*Config)) (*Resolver, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(handler)
	hc := ts.Client()
	cfg := Config{
		HTTPClient: hc,
		API: ampapi.NewClient(ampapi.Config{
			HTTPClient:        hc,
			APIBase:           ts.URL,
			WebPlaybackURL:    ts.URL + "/webPlayback",
			WebPlayerBase:     ts.URL,
			AllowInsecureHTTP: true,
			DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
				return "dev", time.Now().Add(time.Hour), nil
			},
		}),
		MediaUserToken: func(context.Context, bool) (string, error) { return "user", nil },
		Storefront:     func(context.Context) (string, error) { return "us", nil },
		HelperBase:     func(context.Context) (string, error) { return ts.URL + "/s", nil },
	}
	if configure != nil {
		configure(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r, ts
}

func catalogAnswer(id string, traits []string) map[string]any {
	return map[string]any{"data": []any{map[string]any{
		"id":         id,
		"type":       "songs",
		"attributes": map[string]any{"name": id, "audioTraits": traits},
	}}}
}

func TestResolveHighUsesNativeFairPlayAAC(t *testing.T) {
	rec := &captured{}
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/s/prepare/100" {
			_ = json.NewEncoder(w).Encode(map[string]any{"codec": "aac", "bitRate": 256000, "seconds": 200.5, "loudness": map[string]any{"lkfs": -10, "peak": 0.8}})
			return
		}
		http.NotFound(w, req)
	}, nil)
	defer ts.Close()

	stream, err := r.Resolve(context.Background(), Request{ID: "100", Kind: KindCatalog, Quality: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.URL != ts.URL+"/s/song/100.m4a?kind=aac" || stream.Codec != "aac" || stream.Quality != "high" || stream.Duration != 200500*time.Millisecond {
		t.Fatalf("stream %+v", stream)
	}
	if len(rec.all()) != 1 || rec.all()[0] != "/s/prepare/100?kind=aac" {
		t.Fatalf("helper calls %v", rec.all())
	}
}

func TestResolveFairPlayLosslessCachesPositivePrepareAndFallsBackToNativeAAC(t *testing.T) {
	rec := &captured{}
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/v1/catalog/us/songs/100":
			_ = json.NewEncoder(w).Encode(catalogAnswer("100", []string{"lossless"}))
		case req.URL.Path == "/s/prepare/100":
			_ = json.NewEncoder(w).Encode(map[string]any{"sampleRate": 48000, "bitDepth": 24, "bandwidth": 1200000, "seconds": 201.25, "loudness": map[string]any{"lkfs": -11, "peak": .9}})
		case req.URL.Path == "/v1/catalog/us/songs/200":
			_ = json.NewEncoder(w).Encode(catalogAnswer("200", []string{"lossless"}))
		case req.URL.Path == "/s/prepare/200":
			if req.URL.Query().Get("kind") == "" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "noAudio", "message": "missing alac"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"codec": "aac", "bitRate": 256000, "seconds": 180})
		default:
			http.NotFound(w, req)
		}
	}, nil)
	defer ts.Close()

	req := Request{ID: "100", Kind: KindCatalog, Quality: "lossless", Ahead: true}
	stream, err := r.Resolve(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if stream.Quality != "lossless" || stream.Codec != "alac" || stream.SampleRate != 48000 || stream.Duration != 201250*time.Millisecond {
		t.Fatalf("stream %+v", stream)
	}
	var prepare *url.URL
	for _, raw := range rec.all() {
		if u, _ := url.Parse(raw); u.Path == "/s/prepare/100" {
			prepare = u
		}
	}
	if prepare == nil {
		t.Fatalf("no prepare in %v", rec.all())
	}
	q := prepare.Query()
	if q.Get("master") != "" || q.Get("device") != "" || q.Get("maxRate") != "48000" || q.Get("maxBits") != "24" || q.Get("ahead") != "1" {
		t.Fatalf("prepare query %s", q)
	}
	before := len(rec.all())
	if _, err := r.Resolve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(rec.all()) != before {
		t.Fatalf("positive prepare was not cached: %v", rec.all())
	}

	// Track 200 lacks ALAC -> degrades natively to kind=aac.
	fallbackStream, err := r.Resolve(context.Background(), Request{ID: "200", Kind: KindCatalog, Quality: "lossless"})
	if err != nil {
		t.Fatal(err)
	}
	if fallbackStream.Quality != "high" || fallbackStream.Codec != "aac" || !strings.Contains(fallbackStream.URL, "kind=aac") {
		t.Fatalf("fallback stream %+v", fallbackStream)
	}
}

func TestResolveRadioReturnsLiveStreamURL(t *testing.T) {
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		http.NotFound(w, req)
	}, nil)
	defer ts.Close()

	stream, err := r.Resolve(context.Background(), Request{ID: "ra.978194965"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.URL != ts.URL+"/s/radio/ra.978194965.m4a?storefront=us" || stream.Quality != "live" || stream.Type != "m4a" {
		t.Fatalf("radio stream %+v", stream)
	}
}

func TestUploadResolveRegistersBlobstoreURL(t *testing.T) {
	rec := &captured{}
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/webPlayback":
			_ = json.NewEncoder(w).Encode(map[string]any{"songList": []any{map[string]any{"assets": []any{map[string]any{
				"URL": "https://us-sd-blobstore.apple.com/upload.m4a", "metadata": map[string]any{"fileExtension": "m4a"},
			}}}}})
		case "/s/upload/i.up":
			_ = json.NewEncoder(w).Encode(map[string]any{"size": 1234})
		default:
			http.NotFound(w, req)
		}
	}, nil)
	defer ts.Close()
	stream, err := r.Resolve(context.Background(), Request{ID: "i.up", Kind: KindUpload, Quality: "hires"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.URL != ts.URL+"/s/upload/i.up.m4a" || stream.Size != 1234 {
		t.Fatalf("stream %+v", stream)
	}
	if rec.bodies[1]["url"] != "https://us-sd-blobstore.apple.com/upload.m4a" {
		t.Fatalf("upload registration %+v", rec.bodies)
	}
}

func TestUploadFailureType3076IsRegionalUnavailability(t *testing.T) {
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"failureType": "3076"})
	}, nil)
	defer ts.Close()
	_, err := r.Resolve(context.Background(), Request{ID: "i.up", Kind: KindUpload, Quality: "high"})
	if err == nil || CodeOf(err) != "unavailable" || !InRegionError(err) {
		t.Fatalf("error %v code %q region %v", err, CodeOf(err), InRegionError(err))
	}
}

func TestQualityCandidates(t *testing.T) {
	ask := splitQuality("hires+headphones")
	if ask.level != "hires" || ask.atmos != "headphones" {
		t.Fatalf("ask %+v", ask)
	}
	cs := candidatesFor(ask, audioInfo{lossless: true, hiRes: true, atmos: true}, true)
	if len(cs) != 4 || cs[0].hlsKind != "binaural" || cs[1].codec != "alac" || cs[2].hlsKind != "aac" || cs[3].hlsKind != "he" {
		t.Fatalf("candidates %+v", cs)
	}
	cs = candidatesFor(splitQuality("atmos-speakers"), audioInfo{}, false)
	if len(cs) != 3 || cs[0].quality != "atmos-downmix" || cs[1].hlsKind != "aac" || cs[2].hlsKind != "he" {
		t.Fatalf("atmos candidates %+v", cs)
	}
}

func TestResolverCloseCancelsInFlightPrepare(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	reqCanceled := make(chan struct{})
	var startOnce sync.Once
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/s/prepare/100" {
			startOnce.Do(func() { close(started) })
			<-req.Context().Done()
			close(reqCanceled)
			return
		}
		http.NotFound(w, req)
	}, nil)
	defer ts.Close()

	req := Request{ID: "100", Kind: KindCatalog, Quality: "high"}
	errCh := make(chan error, 2)
	go func() {
		_, err := r.Resolve(context.Background(), req)
		errCh <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight prepare did not start")
	}

	// Second waiter joins the same in-flight prepare call.
	go func() {
		_, err := r.Resolve(context.Background(), req)
		errCh <- err
	}()

	r.Close()

	select {
	case <-reqCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Resolver.Close() did not cancel in-flight prepare request context")
	}
	for range 2 {
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Resolve after Close err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Resolve did not unwind after Resolver.Close()")
		}
	}
}
