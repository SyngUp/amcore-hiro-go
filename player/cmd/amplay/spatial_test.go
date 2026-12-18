package main

import (
	"bytes"
	"encoding/json"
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
		"render in --out out --head H99", "render in --out out --room huge",
		"render in --out out --layout 7.1.4 --head D1",
		"render in --out out --layout 5.1 --room mid",
		"render in --out out --layout 5.1 --dynamics",
		"render in second --out out", "inspect", "inspect in --account hidden", "inspect in extra",
		"heads extra",
	} {
		if err := run(t.Context(), strings.Fields(args), io.Discard); !errors.Is(err, errUsage) {
			t.Fatalf("usage for %q: %v", args, err)
		}
	}
	for _, cmd := range []string{"heads", "inspect", "render"} {
		if err := run(t.Context(), []string{cmd, "--help"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
			t.Fatal(err)
		}
	}
	var headJSON bytes.Buffer
	if err := run(t.Context(), []string{"heads"}, &headJSON); err != nil {
		t.Fatalf("heads: %v", err)
	}
	var models []spatial.HeadModelInfo
	if err := json.Unmarshal(headJSON.Bytes(), &models); err != nil || len(models) != 20 || models[0].ID != "D2" || models[1].ID != "D1" {
		t.Fatalf("unexpected heads output: %v (len=%d)", err, len(models))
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

func TestSpatialPlayFlags(t *testing.T) {
	for _, l := range []string{"binaural", "5.1", "7.1", "5.1.2", "7.1.4"} {
		o, err := parsePlay([]string{"42", "--spatial", l})
		if err != nil || o.quality != "ec3" || o.layout != l {
			t.Fatal(l, err)
		}
	}
	o, err := parsePlay([]string{"--spatial", "5.1.2", "42", "--quality", "hires+ec3"})
	if err != nil || o.quality != "hires+ec3" {
		t.Fatal(err)
	}
	bo, err := parsePlay([]string{"42", "--spatial", "binaural", "--head", "ku100", "--room", "mid", "--dynamics"})
	if err != nil || bo.binaural.Head != "D1" || bo.binaural.Room != spatial.RoomMid || !bo.binaural.Dynamics {
		t.Fatalf("binaural play flags: %+v, err=%v", bo.binaural, err)
	}
	for _, args := range []string{
		"42 --spatial 8",
		"42 --spatial binaural --quality atmos-binaural",
		"--spatial 7.1.4 --quality lossless 42",
		"42 --head D1",
		"42 --spatial 5.1 --head D1",
		"42 --spatial binaural --head H99",
		"42 --spatial binaural --room hall",
	} {
		if _, err := parsePlay(strings.Fields(args)); !errors.Is(err, errUsage) {
			t.Fatalf("%s: %v", args, err)
		}
	}
}

func TestFilePlaybackOptions(t *testing.T) {
	o, err := parsePlay([]string{"--spatial", "7.1.4", "--file", "a b.m4a", "--duration", "2s", "--device", "monitor"})
	if err != nil || o.file != "a b.m4a" || o.device != "monitor" || o.layout != "7.1.4" || o.quality != "" {
		t.Fatal(o, err)
	}
	for _, args := range []string{"--file=", "42 --file a", "--file a --playlist p.x", "--file a --state private", "--account jp --file a", "--file a --quality ec3", "--file a --spatial 8"} {
		if _, err := parsePlay(strings.Fields(args)); !errors.Is(err, errUsage) {
			t.Fatal(args, err)
		}
	}
	if err := run(t.Context(), []string{"play", "--file", filepath.Join(t.TempDir(), "private.m4a")}, io.Discard); !errors.Is(err, os.ErrNotExist) || strings.Contains(diagnostic(err), "private") {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"play", "--file", "../../../eac3/testdata/tones_48k_5p1_384k.eac3.mp4", "--spatial", "binaural"}, io.Discard); !errors.Is(err, spatial.ErrNoJOC) {
		t.Fatal(err)
	}
}
