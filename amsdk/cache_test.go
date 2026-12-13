package amsdk

import (
	"errors"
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
	dir := s.files[cache.Playback].dir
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
