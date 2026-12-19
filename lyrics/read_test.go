package lyrics

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestLocalSidecarBeforeCatalog(t *testing.T) {
	t.Parallel()
	name := filepath.Join(t.TempDir(), "album.01")
	paths := []string{name + ".m4a"}
	catalog := func(context.Context, string) (string, error) { return "[00:00.50]online", nil }
	if err := os.WriteFile(name+".lrc", []byte("[ar:artist]\n[00:02.00][00:01.25]<00:01.25>local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPlayback(t.Context(), "123", paths, "", catalog); err != nil || !reflect.DeepEqual(got, []ResolvedLine{{At: 1250 * time.Millisecond, Text: "local"}, {At: 2 * time.Second, Text: "local"}}) {
		t.Fatalf("local sidecar: %v", got)
	}
	if err := os.Remove(name + ".lrc"); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPlayback(t.Context(), "123", paths, "", catalog); err != nil || !reflect.DeepEqual(got, []ResolvedLine{{At: 500 * time.Millisecond, Text: "online"}}) {
		t.Fatalf("catalog fallback: %v", got)
	}
}

func TestEnhancedSidecarKeepsOnlyRealWordTimes(t *testing.T) {
	t.Parallel()
	lines := parseLRC("[00:01.00]<00:01.00>星<00:01.27>空<00:02.10>\n[00:03.00]夜\n[00:04.00]<00:04.00>空<00:04.25>港")
	if len(lines) != 3 || !lines[0].Sung || len(lines[0].Words) != 2 || lines[0].Words[1].Start != 1270*time.Millisecond || lines[0].End != 2100*time.Millisecond || lines[1].Sung || lines[2].Sung {
		t.Fatalf("sidecar timing: %+v", lines)
	}
}

func TestEnhancedSidecarPreservesWordSpaces(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "01. Song")
	if err := os.WriteFile(base+".lrc", []byte("[00:01.00]<00:01.00>Hello <00:01.50>world<00:02.00>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := ReadPlayback(t.Context(), "123", []string{base + ".m4a"}, "en", nil)
	if err != nil || len(lines) != 1 || lines[0].Text != "Hello world" || !lines[0].Sung || len(lines[0].Words) != 2 || lines[0].Words[0].Text != "Hello " {
		t.Fatalf("unexpected sidecar lyrics: %+v, %v", lines, err)
	}
}

func TestPlainCatalogLyricsRemainReadableWithoutTiming(t *testing.T) {
	t.Parallel()
	catalog := func(context.Context, string) (string, error) {
		return "\ufeff First line \r\n\r\n  Second line\n", nil
	}
	got, err := ReadPlayback(t.Context(), "123", nil, "", catalog)
	if err != nil || !reflect.DeepEqual(got, []ResolvedLine{{Text: "First line"}, {Text: "Second line"}}) {
		t.Fatalf("plain catalog lyrics: %+v", got)
	}
}
