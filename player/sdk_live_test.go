package player_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/player"
)

// Exercise the public surface, without provisioning, editing the library or
// submitting listening history. Use an isolated copy even on developer machines.
func TestLiveSDK(t *testing.T) {
	src := os.Getenv("AMSDK_TEST_ACCOUNT_DIR")
	if src == "" {
		t.Skip("set AMSDK_TEST_ACCOUNT_DIR to a dedicated test account")
	}
	dir := t.TempDir()
	for _, name := range []string{"device.json", "session.json", "identity.json"} {
		b, err := os.ReadFile(filepath.Join(src, name))
		if name == "identity.json" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %T", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	client, err := amsdk.Open(amsdk.Config{StateDir: dir})
	if err != nil {
		t.Fatalf("open: %T", err)
	}
	defer client.Close()
	s, err := client.Session(ctx)
	if err != nil {
		t.Fatalf("session: %T", err)
	}
	check := func(op string, err error) {
		t.Helper()
		if err == nil {
			return
		}
		var re *ampapi.RequestError
		if errors.As(err, &re) {
			t.Fatalf("%s: HTTP %d", op, re.StatusCode)
		}
		t.Fatalf("%s: %T", op, err)
	}
	songs, err := s.SearchSongs(ctx, "MyGO!!!!!")
	check("catalog", err)
	if len(songs) == 0 {
		t.Fatal("no songs")
	}
	t.Run("library", func(t *testing.T) {
		if _, err := s.Library().Search(ctx, "music", library.KindSongs, 0, 5); err != nil {
			t.Errorf("search: %T", err)
		}
		if _, err := s.Library().Songs(ctx, library.ItemsOptions{Limit: 5}); err != nil {
			t.Errorf("list: %T", err)
		}
	})
	t.Run("replay", func(t *testing.T) {
		_, err := s.Replay(ctx)
		var re *ampapi.RequestError
		if errors.Is(err, library.ErrReplayUnavailable) {
			t.Skip("no eligible annual summary in response")
		}
		if errors.As(err, &re) && (re.StatusCode == http.StatusForbidden || re.StatusCode == http.StatusNotFound) {
			t.Skipf("annual summary unavailable: HTTP %d", re.StatusCode)
		}
		if err != nil {
			t.Errorf("Replay: %T", err)
		}
	})
	p, err := player.New(s)
	check("player", err)
	defer p.Close()
	p.Engine().SetVolume(0)
	check("play", p.Play(ctx, songs[0]))
	for p.State().Position < 250*time.Millisecond {
		check("playback", p.State().Err)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	check("pause", p.Pause())
	check("resume", p.Resume())
	check("close session", s.Close())
	if st := p.State(); !st.Closed || !errors.Is(st.Err, amsdk.ErrStaleAccount) {
		t.Fatal("playback survived session close")
	}
}
