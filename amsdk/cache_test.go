package amsdk

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/cache"
)

func TestSelectiveCachePurgePreservesOtherAccountsAndUnrelatedFiles(t *testing.T) {
	c := testClient(t)
	a, b := amcore.WithAccount(t.Context(), "one"), amcore.WithAccount(t.Context(), "two")
	s, err := c.Session(a)
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.Session(b)
	if err != nil {
		t.Fatal(err)
	}
	s.NoteAudio("1", []string{"lossless"})
	other.NoteAudio("1", []string{"atmos"})
	dir := s.files[cache.Playback].Dir
	otherFile := filepath.Join(dir, "session.json")
	if err := os.WriteFile(otherFile, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	g := cache.Group{c}
	r, err := g.CacheStats(a)
	if err != nil || r[cache.Playback].Entries != 1 || r.Total().Files != 1 || r.Total().Bytes == 0 {
		t.Fatalf("report %+v %v", r, err)
	}
	if err := g.ClearCache(a, cache.Playback, "unknown"); err == nil {
		t.Fatal("invalid filter ignored")
	}
	if err := g.ClearCache(a, cache.Playback); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.check(), ErrClosed) || other.check() != nil {
		t.Fatal("wrong session closed")
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatal(err)
	}
	if r, err := g.CacheStats(a); err != nil || r.Total().Files != 0 || r[cache.Playback].Entries != 0 {
		t.Fatalf("after purge %+v %v", r, err)
	}
	if r, err := g.CacheStats(b); err != nil || r[cache.Playback].Files != 1 {
		t.Fatalf("cleared other account %+v %v", r, err)
	}
}

func TestClearCacheRemovesClosedSessionAndRoutesStaleURLToErrStaleAccount(t *testing.T) {
	c := testClient(t)
	ctx := amcore.WithAccount(t.Context(), "one")
	s, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldURL := s.BaseURL() + "/health"

	// cache.Audio alone must be a no-op that preserves the active session and its URL.
	if err := c.ClearCache(ctx, cache.Audio); err != nil {
		t.Fatalf("ClearCache(Audio): %v", err)
	}
	if !s.Ready() {
		t.Fatal("ClearCache(Audio) closed active session")
	}
	resp, err := c.HTTPClient().Get(oldURL)
	if err != nil {
		t.Fatalf("HTTPClient.Get after ClearCache(Audio): %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Clearing playback cache closes and evicts the session from c.sessions.
	if err := c.ClearCache(ctx, cache.Playback); err != nil {
		t.Fatalf("ClearCache(Playback): %v", err)
	}
	c.mu.Lock()
	_, stillPresent := c.sessions[s.Scope().Key()]
	c.mu.Unlock()
	if stillPresent {
		t.Fatal("closed session remained in c.sessions after ClearCache")
	}
	// Direct call on the closed *Session still reports ErrClosed.
	if !errors.Is(s.check(), ErrClosed) {
		t.Fatalf("s.check() = %v, want ErrClosed", s.check())
	}
	// Routing the stale URL through Client.HTTPClient deterministically reports ErrStaleAccount.
	if _, err := c.HTTPClient().Get(oldURL); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("stale URL after ClearCache err = %v, want ErrStaleAccount", err)
	}

	// A directly closed session not yet evicted must also route as ErrStaleAccount.
	s2, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HTTPClient().Get(s2.BaseURL() + "/health"); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("stale URL after direct Session.Close err = %v, want ErrStaleAccount", err)
	}
}
