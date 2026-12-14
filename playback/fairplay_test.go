package playback

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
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
