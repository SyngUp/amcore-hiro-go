package player_test

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player"
)

// This two-song example leaves the queue in the application. A handoff
// replaces the first Ended event. The second track has its own token.
func ExampleEngine_QueueNext() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	client, err := amsdk.Open(amsdk.Config{StateDir: "./accounts"})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	defer client.Close()
	session, err := client.Session(ctx)
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	done := make(chan error, 1)
	engine := player.NewEngine(player.Events{
		Transitioned: func(ev player.TransitionEvent) { fmt.Println("Now playing", ev.TrackID) },
		Ended:        func(player.EndedEvent) { done <- nil },
		Error: func(ev player.ErrorEvent) {
			if ev.Token != 0 {
				done <- ev.Err
			}
		},
	})
	defer engine.Close()
	engine.SetHTTPClient(session.HTTPClient())
	prepare := func(id string) (*player.TrackHandle, error) {
		req := playback.Request{ID: id, Quality: "lossless"}
		stream, err := session.Resolve(ctx, req)
		if err != nil {
			return nil, err
		}
		track := player.TrackRequestFromStream(id, id, stream)
		track.Recovery.Refresh = player.RefreshStream(session, req, stream)
		return engine.OpenTrack(ctx, track)
	}

	first, err := prepare("123456789")
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	act, err := engine.Activate(first, player.ActivationRequest{})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	next, err := prepare("123456790")
	if err == nil {
		err = engine.QueueNext(act.Token, next, 0)
		if err != nil {
			next.Close() // QueueNext takes ownership only on success.
		}
	}
	if err != nil {
		log.Print(playback.Diagnose(err)) // the first song can still finish
	}
	select {
	case err := <-done:
		if err != nil {
			log.Print(playback.Diagnose(err))
		}
	case <-ctx.Done():
		log.Print(ctx.Err())
	}
}
