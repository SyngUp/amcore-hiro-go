package playback

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestScopeIsolatesPersistentTraitsAndMissingVariants(t *testing.T) {
	dir := t.TempDir()
	newResolver := func(account, sf string) *Resolver {
		r, err := New(Config{Scope: Scope{account, sf}, CacheDir: dir,
			MediaUserToken: func(context.Context, bool) (string, error) { return "", nil },
			HelperBase:     func(context.Context) (string, error) { return "", nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := newResolver("../../alice", "JP")
	a.NoteAudio("1", []string{"lossless"})
	a.rememberNoAudio("1", "hires")
	for _, b := range []*Resolver{newResolver("bob", "jp"), newResolver("../../alice", "us"), newResolver("", "")} {
		if _, ok := b.cachedAudio("1"); ok || b.noAudioKnown("1", "hires") {
			t.Fatal("cross-identity cache hit")
		}
	}
	reopened := newResolver("../../alice", "jp")
	if v, ok := reopened.cachedAudio("1"); !ok || !v.lossless || !reopened.noAudioKnown("1", "hires") {
		t.Fatal("lost same-scope cache")
	}
}

func TestInvalidateDuringPrepareCannotRepopulatePlan(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
		}
		fmt.Fprintf(w, `{"seconds":%d}`, n)
	}, func(cfg *Config) { cfg.Scope = Scope{"test", "jp"} })
	defer ts.Close()
	req := Request{ID: "123"}
	first := make(chan error, 1)
	go func() { first <- r.Warm(t.Context(), req) }()
	<-started
	r.Invalidate(req)
	_, err := r.Resolve(t.Context(), req)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	st, err := r.Resolve(t.Context(), req)
	if err != nil || st.Duration != 2*time.Second || st.CacheScope != (Scope{"test", "jp"}).AudioKey(req.Policy, req.Quality) || calls.Load() != 2 {
		t.Fatalf("stale plan %+v, %v", st, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Resolve(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cached resolve ignored cancellation: %v", err)
	}
}

func TestConstrainedOfflineNamespaces(t *testing.T) {
	s := Scope{"test", "jp"}
	for _, policy := range []QualityPolicy{{Mode: Strict}, {Mode: PreferStability}, {MaxBitRate: 256000}} {
		high := s.AudioKey(policy, "high")
		if high != s.AudioKey(policy, "") || high == s.AudioKey(policy, "lossless") || high == s.Key() {
			t.Fatalf("policy permits the wrong cached rendition: %+v", policy)
		}
	}
	if s.AudioKey(QualityPolicy{}, "high") != s.AudioKey(QualityPolicy{}, "hires") {
		t.Fatal("legacy higher quality reuse was lost")
	}
}
