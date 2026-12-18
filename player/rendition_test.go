package player

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestSwitchRenditionSupersedesAndKeepsOccurrence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := newSongSession(t)
	started := make(chan struct{}, 1)
	s.resolve = func(ctx context.Context, req playback.Request) error {
		if req.Quality == "efficient" {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	p := newTestPlayer(t, s)
	if err := p.Play(ctx, amsdk.Song{CatalogID: "1"}, amsdk.Song{CatalogID: "2"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	waitScheduled(t, p)
	token, ahead := p.State().Token, p.Engine().AheadKey()
	done := make(chan error, 1)
	go func() { done <- p.SwitchRendition(ctx, token, Rendition{Quality: "efficient"}) }()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-started:
	}
	pos := p.State().Duration / 2
	if err := p.Seek(pos); err != nil {
		t.Fatal(err)
	}
	if err := p.SwitchRendition(ctx, token, Rendition{Quality: "high"}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("superseded: %v", err)
	}
	if st := p.State(); st.Playing || st.Token != token || st.Position < pos-time.Millisecond ||
		st.Position > pos+time.Millisecond || p.Engine().AheadKey() != ahead {
		t.Fatalf("changed occurrence or lost pending seek: %+v", st)
	}
	if err := p.SwitchRendition(ctx, token+1, Rendition{Quality: "high"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale selection: %v", err)
	}
}
