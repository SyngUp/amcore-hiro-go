package player

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/lyrics"
)

func TestLyricsUseEngineSuccessor(t *testing.T) {
	t.Parallel()
	var reads atomic.Int32
	p := newTestPlayer(t, newSongSession(t), WithNext(func(i int, _ []amsdk.Song) int {
		if i == 0 {
			return 2
		}
		return -1
	}), WithLyrics("ja", func(_ context.Context, id, lang string) ([]lyrics.ResolvedLine, error) {
		reads.Add(1)
		return []lyrics.ResolvedLine{{Text: id + lang}}, nil
	}))
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}, amsdk.Song{CatalogID: "3"}); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	p.lyrics.Wait()
	if st := p.State(); st.PrefetchID != "3" {
		t.Fatalf("wrong predicted ID %q", st.PrefetchID)
	}
	if id, lines, err := p.Lyrics(); err != nil || id != "1" || len(lines) != 1 || lines[0].Text != "1ja" {
		t.Fatalf("selection %s %v %v", id, lines, err)
	}
	if err := p.Seek(p.State().Duration - 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "lyrics follow automatic handoff", 3*time.Second, func() bool {
		id, lines, _ := p.Lyrics()
		return id == "3" && len(lines) == 1 && lines[0].Text == "3ja"
	})
	if reads.Load() != 2 {
		t.Fatalf("unexpected reads: %d", reads.Load())
	}
	p.Stop()
	if id, lines, _ := p.Lyrics(); id != "" || lines != nil {
		t.Fatal("stop retained lyrics")
	}
}

func TestLyricsWithoutPrefetchCancelOnClose(t *testing.T) {
	t.Parallel()
	entered := make(chan string, 2)
	var active atomic.Int32
	p := newTestPlayer(t, newSongSession(t), WithoutPrefetch(), WithLyrics("", func(ctx context.Context, id, _ string) ([]lyrics.ResolvedLine, error) {
		active.Add(1)
		defer active.Add(-1)
		entered <- id
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	if err := p.Play(t.Context(), amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-entered:
		if id != "1" {
			t.Fatalf("loaded %s", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("current lyrics never started")
	}
	p.Close()
	if len(entered) != 0 || active.Load() != 0 {
		t.Fatal("extra lookup or worker outlived Close")
	}
}
