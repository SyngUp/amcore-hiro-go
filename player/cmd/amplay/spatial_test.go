package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

func TestLocalSpatialCLI(t *testing.T) {
	for _, args := range []string{
		"render", "render in", "render --out out", "render in --out out --layout invalid",
		"render in second --out out", "inspect", "inspect in --account hidden", "inspect in extra",
	} {
		if err := run(t.Context(), strings.Fields(args), io.Discard); !errors.Is(err, errUsage) {
			t.Fatalf("usage for %q: %v", args, err)
		}
	}
	for _, cmd := range []string{"inspect", "render"} {
		if err := run(t.Context(), []string{cmd, "--help"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
			t.Fatal(err)
		}
	}
	const tones = "../../../eac3/testdata/tones_48k_5p1_384k.eac3.mp4"
	dst := filepath.Join(t.TempDir(), "test.wav")
	for _, args := range [][]string{
		{"inspect", tones}, {"inspect", "--positions", tones},
		{"render", tones, "--out", dst},
		{"render", "--layout", "5.1.2", tones, "--out", dst},
	} {
		if err := run(t.Context(), args, io.Discard); !errors.Is(err, spatial.ErrNoJOC) {
			t.Fatalf("ordinary EC-3 %v: %v", args, err)
		}
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("output left on failure: %v", err)
	}
}
