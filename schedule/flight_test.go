package schedule

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestCacheJoinsAndPromotesQueuedFetch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		cache := NewCache[string, string](1024)
		gate := NewRequestGate(1, 1, 1)
		hold, err := gate.Acquire(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		hold() // Deplete the bucket; the head will own the pacer.

		order := make(chan string, 4)
		start := func(ctx context.Context, key string) {
			go func() {
				got, err := cache.Do(ctx, key, time.Minute, nil, func(ctx context.Context) (string, error) {
					release, err := gate.Acquire(ctx, true)
					if err != nil {
						return "", err
					}
					defer release()
					order <- key
					return key, nil
				})
				if err != nil || got != key {
					t.Errorf("%s returned %q, %v", key, got, err)
				}
			}()
			synctest.Wait()
		}
		start(ctx, "head")
		start(WithPriority(ctx, 10), "other")
		start(WithPriority(ctx, BackgroundPriority), "shared")
		start(ctx, "shared")
		if first, second, third := <-order, <-order, <-order; first != "head" || second != "shared" || third != "other" {
			t.Fatalf("fetch order = %q, %q, %q", first, second, third)
		}
		synctest.Wait()
		if len(order) != 0 || gate.InFlight() != 0 || cache.Len() != 3 {
			t.Fatalf("duplicate or stuck fetch: queued=%d active=%d entries=%d", len(order), gate.InFlight(), cache.Len())
		}
	})
}

func TestCacheLastCancelReleasesKeyAndFencesStaleResult(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache[string, string](1024)
		ctx, cancel := context.WithCancel(context.Background())
		canceled := make(chan struct{})
		finish := make(chan struct{})
		go func() {
			_, err := cache.Do(ctx, "key", time.Minute, nil, func(ctx context.Context) (string, error) {
				<-ctx.Done()
				close(canceled)
				<-finish
				return "stale", nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("first fetch returned %v", err)
			}
		}()
		synctest.Wait()
		cache.Put("key", "ignored", 10, time.Minute)
		cancel()
		<-canceled
		got, err := cache.Do(context.Background(), "key", time.Minute, nil, func(context.Context) (string, error) {
			return "fresh", nil
		})
		close(finish)
		synctest.Wait()
		cached, ok := cache.Get("key")
		if err != nil || got != "fresh" || !ok || cached != got {
			t.Fatalf("new fetch = %q, %v; cached = %q, %t", got, err, cached, ok)
		}
	})
}
