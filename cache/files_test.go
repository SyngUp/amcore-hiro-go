package cache_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/cache"
)

func TestFilesRequireAnExplicitMatch(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"track.done", "track.part", "session.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("ok"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.done"), 0700); err != nil {
		t.Fatal(err)
	}
	s := cache.Files{Dir: dir}
	if _, err := s.Clear(t.Context()); err == nil {
		t.Fatal("missing matcher accepted")
	}
	s.Match = func(name string) bool { return strings.HasSuffix(name, ".done") }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Clear(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	want := cache.Usage{Files: 1, Bytes: 2}
	if got, err := s.Usage(t.Context()); err != nil || got != want {
		t.Fatalf("usage %v: %v", got, err)
	}
	if got, err := s.Clear(t.Context()); err != nil || got != want {
		t.Fatalf("removed %v: %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
		t.Fatalf("remaining: %v: %v", entries, err)
	}
}
