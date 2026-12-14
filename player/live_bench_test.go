package player_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player"
)

// Opt-in live pre-release playback startup smoke/benchmark (mirrors AMDL's
// pre-release live smoke). Runs read-only against an isolated copy of a test
// account without logging tokens or account identifiers.
//
// Run with:
//
//	LIVE_BENCH=1 AMSDK_TEST_ACCOUNT_DIR=/path/to/test-account \
//	  go -C player test -v -run TestLivePlaybackStartBench .
func TestLivePlaybackStartBench(t *testing.T) {
	if os.Getenv("LIVE_BENCH") != "1" {
		t.Skip("set LIVE_BENCH=1 and AMSDK_TEST_ACCOUNT_DIR to run the live playback startup benchmark")
	}
	src := os.Getenv("AMSDK_TEST_ACCOUNT_DIR")
	if src == "" {
		t.Skip("set AMSDK_TEST_ACCOUNT_DIR to a dedicated test account directory")
	}

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"device.json", "session.json", "identity.json", "fps_cert.der"} {
		b, err := os.ReadFile(filepath.Join(src, name))
		if errors.Is(err, os.ErrNotExist) && (name == "identity.json" || name == "fps_cert.der") {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %T", name, err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	edge := cdnhttp.NewEdgeTransport(cdnhttp.EdgeTransportOptions{
		DialTimeout:           10 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	})
	mgr, err := amcore.Open(stateDir, amcore.ManagerOptions{
		KeyCacheDir:     filepath.Join(root, "keys"),
		CrossRegionMode: amcore.CrossRegionOff,
	})
	if err != nil {
		t.Fatalf("amcore.Open: %T", err)
	}
	defer mgr.Close()

	tWarm := time.Now()
	if _, err := mgr.Key(ctx, amcore.PrefetchAdamID, hls.PrefetchKey); err != nil {
		t.Fatalf("warm PrefetchKey: %T", err)
	}
	t.Logf("startup PrefetchKey warm: %dms", time.Since(tWarm).Milliseconds())

	tok, err := mgr.MediaUserToken(ctx, "", false)
	if err != nil {
		t.Fatalf("MediaUserToken: %T", err)
	}
	sf := tok.Region
	if sf == "" {
		sf = "us"
	}

	api := ampapi.NewClient(ampapi.Config{HTTPClient: edge.Client()})
	sess, err := amsdk.NewSession(amsdk.SessionConfig{
		Playback: playback.Config{
			Scope:      playback.Scope{AccountID: tok.AccountID, Storefront: sf},
			CacheDir:   filepath.Join(root, "playback"),
			HTTPClient: edge.Client(),
			API:        api,
		},
		Helper: amhelper.Config{
			Engine:       mgr,
			Cache:        filepath.Join(root, "tracks"),
			CDNTransport: edge,
		},
	})
	if err != nil {
		t.Fatalf("amsdk.NewSession: %T", err)
	}
	defer sess.Close()

	bc := browse.New(api)
	alb, err := bc.RichAlbum(ctx, sf, "1440857781", browse.DetailOptions{})
	if err != nil || len(alb.Tracks) < 3 {
		alb, err = bc.RichAlbum(ctx, sf, "1783644603", browse.DetailOptions{})
		if err != nil || len(alb.Tracks) < 3 {
			t.Fatalf("browse album: %T", err)
		}
	}

	var picks []browse.Item
	for _, tr := range alb.Tracks {
		if tr.EnhancedHLS != "" {
			picks = append(picks, tr)
			if len(picks) == 3 {
				break
			}
		}
	}
	if len(picks) < 3 {
		t.Fatalf("album lacked 3 tracks with enhancedHls (got %d)", len(picks))
	}

	songCache := player.NewCache(filepath.Join(root, "songs"), 512<<20)
	eng := player.NewEngine(player.Events{}, player.WithCache(songCache))
	defer eng.Close()
	eng.SetHTTPClient(sess.HTTPClient())

	var gen int64
	runTrack := func(label string, tr browse.Item, noteMaster, waitFull bool) (firstReady, firstPlay time.Duration, quality string) {
		t.Helper()
		if noteMaster {
			sess.NoteAudioMaster(tr.ID, tr.AudioTraits, tr.EnhancedHLS)
		}
		gen++
		t0 := time.Now()
		h, err := eng.PrepareSong(ctx, ctx, sess, label, playback.Request{ID: tr.ID, Kind: playback.KindCatalog, Quality: "hires"})
		if err != nil {
			t.Fatalf("%s PrepareSong: %T", label, err)
		}
		firstReady = time.Since(t0)
		dl := h.Download
		quality = h.Info.Quality
		rate, bits := h.Format.SampleRate, h.Format.BitDepth
		assertStartsPlaying(t, eng, h, gen, true)
		firstPlay = time.Since(t0)
		t.Logf("[%s] id=%s quality=%s rate=%d/%d firstReady=%dms firstPlay=%dms",
			label, tr.ID, quality, rate, bits,
			firstReady.Milliseconds(), firstPlay.Milliseconds())
		if waitFull {
			deadline := time.Now().Add(20 * time.Second)
			for !dl.Done() && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if !dl.Done() {
				eng.Stop()
				t.Fatalf("%s full download timed out", label)
			}
			t.Logf("[%s] full download done in %dms", label, time.Since(t0).Milliseconds())
		}
		eng.Stop()
		return firstReady, firstPlay, quality
	}

	runTrack("cold-track1-enhancedHls", picks[0], true, true)
	scope := sess.Scope().AudioKey(playback.QualityPolicy{}, "hires")
	if !songCache.Has(playback.ScopedID(scope, picks[0].ID), "hires") {
		t.Fatal("track 1 did not register as Hi-Res cache hit after full download")
	}
	runTrack("replay-track1-hires-cache", picks[0], true, false)
	runTrack("cold-track2-enhancedHls", picks[1], true, false)
	runTrack("cold-track3-no-master", picks[2], false, false)
}
