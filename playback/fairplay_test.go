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
