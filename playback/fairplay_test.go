package playback

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestKnownAudioTraitsSkipTokenAndMetadata(t *testing.T) {
	t.Parallel()
	var token, meta, prepare atomic.Int32
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/s/prepare/100" {
			prepare.Add(1)
			io.WriteString(w, `{"codec":"alac","sampleRate":48000,"bitDepth":24,"seconds":120}`)
			return
		}
		meta.Add(1)
		http.NotFound(w, req)
	}, func(cfg *Config) {
		cfg.MediaUserToken = func(context.Context, bool) (string, error) { token.Add(1); return "offline", nil }
	})
	defer srv.Close()
	defer r.Close()
	r.NoteAudio("100", []string{"lossless"})
	_, err := r.Resolve(t.Context(), Request{ID: "100", Kind: KindCatalog, Quality: "lossless"})
	if err != nil {
		t.Fatal(err)
	}
	if token.Load() != 0 || meta.Load() != 0 || prepare.Load() != 1 {
		t.Fatalf("token %d, metadata %d, prepare %d", token.Load(), meta.Load(), prepare.Load())
	}
}

func TestColdTrackSkipsCatalogLookupAndPreservesAtmosContract(t *testing.T) {
	t.Parallel()
	var token, meta, prepare atomic.Int32
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/s/prepare/200":
			prepare.Add(1)
			io.WriteString(w, `{"codec":"alac","sampleRate":96000,"bitDepth":24,"seconds":180}`)
		case "/s/prepare/201":
			prepare.Add(1)
			if req.URL.Query().Get("kind") == "binaural" {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"code":"noAudio","message":"no binaural"}`)
				return
			}
			if req.URL.Query().Get("kind") == "downmix" {
				io.WriteString(w, `{"codec":"aac-downmix","bitRate":768000,"seconds":180}`)
				return
			}
			io.WriteString(w, `{"codec":"alac","sampleRate":48000,"bitDepth":24,"seconds":180}`)
		default:
			meta.Add(1)
			http.NotFound(w, req)
		}
	}, func(cfg *Config) {
		cfg.MediaUserToken = func(context.Context, bool) (string, error) { token.Add(1); return "offline", nil }
	})
	defer srv.Close()
	defer r.Close()

	st, err := r.Resolve(t.Context(), Request{ID: "200", Kind: KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("cold hires resolve: %v", err)
	}
	if st.Quality != "hires" || st.SampleRate != 96000 {
		t.Fatalf("cold hires stream = %+v", st)
	}

	// Missing binaural must not mark the whole song NoAtmos=true because
	// downmix may still exist.
	stFallback, err := r.Resolve(t.Context(), Request{ID: "201", Kind: KindCatalog, Quality: "hires+headphones"})
	if err != nil {
		t.Fatalf("cold atmos fallback resolve: %v", err)
	}
	if stFallback.Quality != "lossless" || stFallback.NoAtmos {
		t.Fatalf("expected lossless fallback with NoAtmos=false, got %+v", stFallback)
	}
	stSpeakers, err := r.Resolve(t.Context(), Request{ID: "201", Kind: KindCatalog, Quality: "hires+speakers"})
	if err != nil {
		t.Fatalf("speakers atmos resolve: %v", err)
	}
	if stSpeakers.Quality != "atmos-downmix" || !stSpeakers.Atmos {
		t.Fatalf("expected atmos-downmix, got %+v", stSpeakers)
	}
	if token.Load() != 0 || meta.Load() != 0 || prepare.Load() != 4 {
		t.Fatalf("token %d, metadata %d, prepare %d", token.Load(), meta.Load(), prepare.Load())
	}
}

func TestNoteAudioMasterPassesMasterAndStripsAheadFromSongURL(t *testing.T) {
	t.Parallel()
	const (
		losslessMaster = "https://aod-ssl.itunes.apple.com/lossless/master.m3u8"
		hiResMaster    = "https://aod-ssl.itunes.apple.com/hires/master.m3u8"
	)
	gotQuery := make(map[string]url.Values)
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		gotQuery[req.URL.Path+"|"+req.URL.Query().Get("ahead")] = req.URL.Query()
		switch req.URL.Path {
		case "/s/prepare/301":
			io.WriteString(w, `{"codec":"alac","sampleRate":48000,"bitDepth":24,"seconds":180}`)
		case "/s/prepare/302":
			io.WriteString(w, `{"codec":"alac","sampleRate":96000,"bitDepth":24,"seconds":180}`)
		case "/s/prepare/303":
			io.WriteString(w, `{"codec":"alac","sampleRate":48000,"bitDepth":24,"seconds":180}`)
		default:
			http.NotFound(w, req)
		}
	}, nil)
	defer srv.Close()
	defer r.Close()

	// Non-Hi-Res track: passes master, omits device=1, preserves master across NoteAudio.
	r.NoteAudioMaster("301", []string{"lossless"}, losslessMaster)
	r.NoteAudio("301", []string{"lossless"})
	if err := r.Warm(t.Context(), Request{ID: "301", Kind: KindCatalog, Quality: "hires", Ahead: true}); err != nil {
		t.Fatalf("warm 301: %v", err)
	}
	st, err := r.Resolve(t.Context(), Request{ID: "301", Kind: KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("resolve 301: %v", err)
	}
	if q := gotQuery["/s/prepare/301|1"]; q.Get("master") != losslessMaster || q.Get("device") != "" || q.Get("ahead") != "1" {
		t.Fatalf("301 prepare query = %v", q)
	}
	if strings.Contains(st.URL, "ahead=1") || !strings.Contains(st.URL, "master=") {
		t.Fatalf("301 songURL should keep master and strip ahead=1, got %q", st.URL)
	}

	// Hi-Res track: passes both master and device=1; Strict mode omits master.
	r.NoteAudioMaster("302", []string{"lossless", "hi-res-lossless"}, hiResMaster)
	if _, err := r.Resolve(t.Context(), Request{ID: "302", Kind: KindCatalog, Quality: "hires"}); err != nil {
		t.Fatalf("resolve 302: %v", err)
	}
	if q := gotQuery["/s/prepare/302|"]; q.Get("master") != hiResMaster || q.Get("device") != "1" {
		t.Fatalf("302 hires query = %v", q)
	}
	if _, err := r.Resolve(t.Context(), Request{ID: "302", Kind: KindCatalog, Quality: "hires", Policy: QualityPolicy{Mode: Strict}}); err != nil {
		t.Fatalf("resolve 302 strict: %v", err)
	}
	if q := gotQuery["/s/prepare/302|"]; q.Get("master") != "" || q.Get("device") != "" {
		t.Fatalf("302 strict query leaked master/device: %v", q)
	}

	// Non-Apple or legacy .m4p master URLs must be discarded.
	r.NoteAudioMaster("303", []string{"lossless"}, "https://evil.example/master.m3u8")
	if _, err := r.Resolve(t.Context(), Request{ID: "303", Kind: KindCatalog, Quality: "lossless"}); err != nil {
		t.Fatalf("resolve 303: %v", err)
	}
	if q := gotQuery["/s/prepare/303|"]; q.Get("master") != "" {
		t.Fatalf("303 non-apple master should be ignored, got %v", q)
	}
}

func TestForegroundResolveSupersedesBlockedAheadWarm(t *testing.T) {
	t.Parallel()
	aheadStarted := make(chan struct{})
	aheadCanceled := make(chan struct{})
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("ahead") == "1" {
			close(aheadStarted)
			<-req.Context().Done()
			close(aheadCanceled)
			return
		}
		io.WriteString(w, `{"codec":"alac","sampleRate":48000,"bitDepth":24,"seconds":180}`)
	}, nil)
	defer srv.Close()
	defer r.Close()

	warmDone := make(chan error, 1)
	go func() {
		warmDone <- r.Warm(t.Context(), Request{ID: "400", Kind: KindCatalog, Quality: "lossless", Ahead: true})
	}()
	<-aheadStarted

	start := time.Now()
	st, err := r.Resolve(t.Context(), Request{ID: "400", Kind: KindCatalog, Quality: "lossless"})
	if err != nil {
		t.Fatalf("foreground resolve failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("foreground resolve waited %v behind blocked ahead warm", elapsed)
	}
	if st.Quality != "lossless" || strings.Contains(st.URL, "ahead=1") {
		t.Fatalf("unexpected foreground stream: %+v", st)
	}
	select {
	case <-aheadCanceled:
	case <-time.After(time.Second):
		t.Fatal("blocked ahead warm was not canceled when foreground superseded it")
	}
	if werr := <-warmDone; werr == nil {
		t.Fatal("expected superseded warm to return cancellation error")
	}
}
