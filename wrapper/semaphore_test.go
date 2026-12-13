package wrapper

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func TestKeyFlightPromotesAcrossManifestAndPlaybackQueues(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &Client{
			timeout:       time.Second,
			manifestLimit: schedule.NewSemaphore(1),
			playbackLimit: schedule.NewSemaphore(1),
			keys:          newKeyCache(2),
		}
		ctx := context.Background()
		manifest, _ := c.manifestLimit.TryAcquire()
		playback, _ := c.playbackLimit.TryAcquire()
		order := make(chan string, 4)
		key := func(ctx context.Context, needed bool) {
			_, err := c.keys.get(ctx, "shared", false, needed, func(ctx context.Context, ready <-chan struct{}) (*fairplay.Key, error) {
				return nil, c.withKeyPermits(ctx, ready, func() error {
					order <- "key"
					return nil
				})
			})
			if err != nil {
				t.Error(err)
			}
		}
		queue := func(ctx context.Context, sem *schedule.Semaphore, name string) {
			if err := c.withPermit(ctx, sem, func() error {
				order <- name
				return nil
			}); err != nil {
				t.Error(err)
			}
		}

		// A speculative key must yield the manifest lane even to a later
		// track in the same job. The lane's subpriority survives promotion setup.
		job := schedule.WithPriority(ctx, 10)
		go key(job, false)
		synctest.Wait()
		go queue(WithSubpriority(job, 2), c.manifestLimit, "manifest")
		synctest.Wait()
		manifest()
		synctest.Wait()
		if len(order) != 1 || <-order != "manifest" {
			playback()
			t.Fatal("prefetch jumped the manifest queue")
		}

		// The prefetch is now queued for playback. A direct interactive hit
		// must promote it ahead of another job without starting another fetch.
		go queue(WithPriority(ctx, 1), c.playbackLimit, "other")
		synctest.Wait()
		go key(ctx, true)
		synctest.Wait()
		playback()
		synctest.Wait()
		if len(order) != 2 || <-order != "key" || <-order != "other" {
			t.Fatal("interactive key did not promote a single pending fetch")
		}
		if c.manifestLimit.Load() != 0 || c.playbackLimit.Load() != 0 {
			t.Fatal("key flight leaked a permit")
		}
	})
}
