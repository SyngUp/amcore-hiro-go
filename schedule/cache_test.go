package schedule

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func batchValues(keys ...int) map[int]int {
	out := make(map[int]int, len(keys))
	for _, k := range keys {
		out[k] = k * 10
	}
	return out
}

func TestCacheDoBatchInputs(t *testing.T) {
	var cache *Cache[int, int]
	ctx := t.Context()
	calls := 0
	fetch := func(gotCtx context.Context, keys []int) (map[int]int, error) {
		calls++
		if gotCtx != ctx || !slices.Equal(keys, []int{3, 2, 1}) {
			t.Errorf("nil cache fetch: ctx=%v keys=%v", gotCtx, keys)
		}
		return batchValues(keys...), nil
	}
	got, err := cache.DoBatch(ctx, []int{3, 2, 3, 1}, 0, nil, fetch)
	if err != nil || !maps.Equal(got, batchValues(1, 2, 3)) {
		t.Fatalf("nil cache = %v, %v", got, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, c := range []*Cache[int, int]{nil, NewCache[int, int](1024)} {
		got, err := c.DoBatch(ctx, nil, 0, nil, fetch)
		if got == nil || len(got) != 0 || err != nil {
			t.Fatalf("empty = %v, %v", got, err)
		}
		got, err = c.DoBatch(canceled, []int{1}, 0, nil, fetch)
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled = %v, %v", got, err)
		}
	}
	if calls != 1 {
		t.Fatalf("fetch calls = %d", calls)
	}
}

func TestCacheDoBatchOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache[int, int](4096)
		release := make(chan struct{})
		start := func(keys, want []int) {
			go func() {
				got, err := cache.DoBatch(t.Context(), keys, time.Minute, nil, func(_ context.Context, missing []int) (map[int]int, error) {
					if !slices.Equal(missing, want) {
						t.Errorf("batch %v fetching %v, want %v", keys, missing, want)
					}
					<-release
					return batchValues(missing...), nil
				})
				if err != nil || !maps.Equal(got, batchValues(keys...)) {
					t.Errorf("batch %v = %v, %v", keys, got, err)
				}
			}()
			synctest.Wait()
		}
		start([]int{1, 2, 3, 4}, []int{1, 2, 3, 4})
		start([]int{3, 4, 5, 6}, []int{5, 6})
		close(release)
		synctest.Wait()
		got, err := cache.DoBatch(t.Context(), []int{3, 1, 3, 5}, 0, nil, nil)
		if err != nil || !maps.Equal(got, batchValues(1, 3, 5)) || cache.Len() != 6 {
			t.Fatalf("cache hits = %v, %v; size=%d", got, err, cache.Len())
		}
	})
}

func TestCacheDoBatchSharesWithDo(t *testing.T) {
	for _, first := range []string{"single", "batch"} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache := NewCache[int, int](1024)
				release := make(chan struct{})
				single := func() {
					got, err := cache.Do(t.Context(), 3, 0, nil, func(context.Context) (int, error) {
						if first != "single" {
							t.Error("single duplicated batch")
						}
						<-release
						return 30, nil
					})
					if err != nil || got != 30 {
						t.Errorf("single = %d, %v", got, err)
					}
				}
				batch := func() {
					got, err := cache.DoBatch(t.Context(), []int{2, 3, 4}, 0, nil, func(_ context.Context, keys []int) (map[int]int, error) {
						want := []int{2, 3, 4}
						if first == "single" {
							want = []int{2, 4}
						}
						if !slices.Equal(keys, want) {
							t.Errorf("fetch keys = %v, want %v", keys, want)
						}
						<-release
						return batchValues(keys...), nil
					})
					if err != nil || !maps.Equal(got, batchValues(2, 3, 4)) {
						t.Errorf("batch = %v, %v", got, err)
					}
				}
				leader, follower := single, batch
				if first == "batch" {
					leader, follower = batch, single
				}
				go leader()
				synctest.Wait()
				go follower()
				synctest.Wait()
				close(release)
				synctest.Wait()
				if cache.Len() != 0 {
					t.Fatal("zero TTL populated cache")
				}
			})
		})
	}
}

func TestCacheDoBatchCancelIsolation(t *testing.T) {
	for _, cancelAll := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			cache := NewCache[int, int](1024)
			first, cancelFirst := context.WithCancel(t.Context())
			second, cancelSecond := context.WithCancel(t.Context())
			defer cancelSecond()
			release := make(chan struct{})
			var upstream context.Context
			firstDone := make(chan struct{})
			go func() {
				defer close(firstDone)
				got, err := cache.DoBatch(first, []int{1, 2, 3, 1}, time.Minute, nil, func(ctx context.Context, keys []int) (map[int]int, error) {
					upstream = ctx
					<-release // Simulate a late response even after upstream cancellation.
					return batchValues(keys...), nil
				})
				if got != nil || !errors.Is(err, context.Canceled) {
					t.Errorf("first = %v, %v", got, err)
				}
			}()
			synctest.Wait()
			go func() {
				got, err := cache.DoBatch(second, []int{2, 2}, time.Minute, nil, nil)
				if cancelAll {
					if got != nil || !errors.Is(err, context.Canceled) {
						t.Errorf("canceled second = %v, %v", got, err)
					}
				} else if err != nil || !maps.Equal(got, batchValues(2)) {
					t.Errorf("second = %v, %v", got, err)
				}
			}()
			synctest.Wait()
			cancelFirst()
			<-firstDone
			if upstream.Err() != nil {
				t.Fatal("owner canceled a still-shared fetch")
			}
			if cancelAll {
				cancelSecond()
				synctest.Wait()
				if !errors.Is(upstream.Err(), context.Canceled) {
					t.Fatal("last waiter did not cancel upstream")
				}
				cache.Put(2, 99, 1, time.Minute)
			}
			close(release)
			synctest.Wait()
			want := 20
			if cancelAll {
				want = 99
			}
			if got, ok := cache.Get(2); !ok || got != want {
				t.Fatalf("cached 2 = %d, %t, want %d", got, ok, want)
			}
		})
	}
}

func TestCacheDoBatchPromotesSharedSemaphoreWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache[int, int](1024)
		sem := NewSemaphore(1)
		hold, _ := sem.TryAcquire()
		order := make(chan int, 2)
		start := func(ctx context.Context, keys ...int) {
			go func() {
				got, err := cache.DoBatch(ctx, keys, 0, nil, func(ctx context.Context, missing []int) (map[int]int, error) {
					release, err := sem.Acquire(ctx)
					if err != nil {
						return nil, err
					}
					defer release()
					order <- missing[0]
					return batchValues(missing...), nil
				})
				if err != nil || !maps.Equal(got, batchValues(keys...)) {
					t.Errorf("batch %v = %v, %v", keys, got, err)
				}
			}()
			synctest.Wait()
		}
		start(WithPriority(t.Context(), BackgroundPriority), 1, 2)
		start(WithPriority(t.Context(), 10), 3)
		start(t.Context(), 2)
		hold()
		if first, second := <-order, <-order; first != 1 || second != 3 {
			t.Fatalf("order = %d, %d", first, second)
		}
		synctest.Wait()
	})
}

func TestCacheDoBatchPartialResults(t *testing.T) {
	pageErr := errors.New("page failed")
	for _, fetchErr := range []error{nil, pageErr} {
		synctest.Test(t, func(t *testing.T) {
			cache := NewCache[int, int](1024)
			cache.Put(1, 10, 1, time.Minute)
			release := make(chan struct{})
			cost := func(value int) int64 {
				if value != 0 || cache.Len() != 1 {
					t.Errorf("unexpected cost calculation for %d", value)
				}
				return 5
			}
			go func() {
				got, err := cache.DoBatch(t.Context(), []int{1, 2, 3, 2}, time.Minute, cost, func(_ context.Context, keys []int) (map[int]int, error) {
					if !slices.Equal(keys, []int{2, 3}) {
						t.Errorf("fetch keys = %v", keys)
					}
					<-release
					return map[int]int{2: 0, 4: 40}, fetchErr
				})
				if !errors.Is(err, fetchErr) || !maps.Equal(got, map[int]int{1: 10, 2: 0}) {
					t.Errorf("partial batch = %v, %v", got, err)
				}
			}()
			synctest.Wait()
			go func() {
				got, err := cache.DoBatch(t.Context(), []int{2}, 0, nil, nil)
				if err != nil || !maps.Equal(got, map[int]int{2: 0}) {
					t.Errorf("present zero = %v, %v", got, err)
				}
			}()
			go func() {
				got, err := cache.DoBatch(t.Context(), []int{3}, 0, nil, nil)
				if !errors.Is(err, fetchErr) || len(got) != 0 {
					t.Errorf("omitted key = %v, %v", got, err)
				}
			}()
			go func() {
				notFound := errors.New("404")
				got, err := cache.Do(t.Context(), 3, time.Minute, nil, func(context.Context) (int, error) {
					return 0, notFound
				})
				wantErr := fetchErr
				if wantErr == nil {
					wantErr = notFound
				}
				if !errors.Is(err, wantErr) {
					t.Errorf("single = %d, %v, want %v", got, err, wantErr)
				}
			}()
			synctest.Wait()
			close(release)
			synctest.Wait()
			if cache.Len() != 2 || cache.TotalBytes() != 6 {
				t.Fatalf("size=%d bytes=%d", cache.Len(), cache.TotalBytes())
			}
			got, err := cache.DoBatch(t.Context(), []int{2, 3}, time.Minute, nil, func(_ context.Context, keys []int) (map[int]int, error) {
				if !slices.Equal(keys, []int{3}) {
					t.Errorf("retry keys = %v, want [3]", keys)
				}
				return batchValues(keys...), nil
			})
			if err != nil || !maps.Equal(got, map[int]int{2: 0, 3: 30}) {
				t.Fatalf("retry = %v, %v", got, err)
			}
		})
	}
}

func TestCacheDoBatchCancelDetachesAcrossFetches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache[int, int](1024)
		release := make(chan struct{})
		sharedErr := errors.New("shared fetch failed")
		go func() {
			_, err := cache.Do(t.Context(), 1, time.Minute, nil, func(ctx context.Context) (int, error) {
				select {
				case <-release:
					return 42, sharedErr
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			})
			if err != sharedErr {
				t.Errorf("single error = %v", err)
			}
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		var upstream context.Context
		go func() {
			_, err := cache.DoBatch(ctx, []int{1, 2, 3}, 0, nil, func(ctx context.Context, keys []int) (map[int]int, error) {
				upstream = ctx
				<-ctx.Done()
				return nil, ctx.Err()
			})
			if err != context.Canceled {
				t.Errorf("batch error = %v", err)
			}
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if upstream.Err() != context.Canceled {
			t.Fatal("batch left its own keys running while detached from a shared key")
		}
		go func() {
			got, err := cache.DoBatch(t.Context(), []int{1}, time.Minute, nil, nil)
			if err != sharedErr || len(got) != 0 {
				t.Errorf("joined single failure = %v, %v", got, err)
			}
		}()
		synctest.Wait()
		close(release)
		synctest.Wait()
	})
}

func TestCacheDoBatchFetchError(t *testing.T) {
	cache := NewCache[int, int](1024)
	failure := errors.New("fetch failed")
	for _, values := range []map[int]int{nil, batchValues(1, 2)} {
		got, err := cache.DoBatch(t.Context(), []int{1, 2}, time.Minute, nil, func(context.Context, []int) (map[int]int, error) {
			return values, failure
		})
		if err != failure || !maps.Equal(got, values) || cache.Len() != len(values) {
			t.Fatalf("fetch returned %v with error: got %v, %v; size=%d", values, got, err, cache.Len())
		}
	}
}

func TestCacheDeleteFuncAndCountFunc(t *testing.T) {
	t.Parallel()
	c := NewCache[string, int](1 << 20)
	c.Put("scopeA:1", 10, 64, time.Minute)
	c.Put("scopeA:2", 20, 64, time.Minute)
	c.Put("scopeB:1", 30, 64, time.Minute)

	if n := c.CountFunc(func(k string) bool { return len(k) >= 6 && k[:6] == "scopeA" }); n != 2 {
		t.Fatalf("CountFunc(scopeA) = %d, want 2", n)
	}

	// Start an in-flight miss for scopeA:3, evict scopeA via DeleteFunc before it completes,
	// and verify the late completion does NOT publish into the cache.
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		v, err := c.Do(t.Context(), "scopeA:3", time.Minute, nil, func(context.Context) (int, error) {
			close(started)
			<-release
			return 30, nil
		})
		if err != nil || v != 30 {
			t.Errorf("in-flight Do = (%d, %v), want (30, nil)", v, err)
		}
	}()
	<-started
	c.DeleteFunc(func(k string) bool { return len(k) >= 6 && k[:6] == "scopeA" })
	close(release)
	<-done

	if _, ok := c.Get("scopeA:1"); ok {
		t.Fatal("scopeA:1 should have been deleted")
	}
	if _, ok := c.Get("scopeA:3"); ok {
		t.Fatal("evicted in-flight scopeA:3 must not publish after DeleteFunc")
	}
	if v, ok := c.Get("scopeB:1"); !ok || v != 30 {
		t.Fatalf("scopeB:1 = (%d, %v), want (30, true)", v, ok)
	}
}

func TestCacheClearDetachesInFlight(t *testing.T) {
	t.Parallel()
	c := NewCache[string, int](1 << 20)
	c.Put("existing", 1, 64, time.Minute)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		v, err := c.Do(t.Context(), "inflight", time.Minute, nil, func(context.Context) (int, error) {
			close(started)
			<-release
			return 99, nil
		})
		if err != nil || v != 99 {
			t.Errorf("in-flight Do = (%d, %v), want (99, nil)", v, err)
		}
	}()
	<-started
	c.Clear()
	close(release)
	<-done

	if _, ok := c.Get("existing"); ok {
		t.Fatal("existing entry survived Clear")
	}
	if _, ok := c.Get("inflight"); ok {
		t.Fatal("in-flight entry published into cache after Clear")
	}
}

func TestCacheDoBatchChunksPublishesBeforeTail(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache[int, int](4096)
		cache.Put(2, 20, 1, time.Minute)
		tail := make(chan struct{})
		var chunks [][]int
		var seen []int
		partial := errors.New("partial")
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, err := cache.DoBatchChunks(t.Context(), []int{1, 2, 3, 1, 4, 5, 6}, time.Minute, nil, 2, func(_ context.Context, keys []int) (map[int]int, error) {
				chunks = append(chunks, keys)
				if keys[0] == 4 {
					<-tail
					return batchValues(4), partial
				}
				return batchValues(keys...), nil
			}, func(k, v int) {
				if cached, ok := cache.Get(k); !ok || cached != v {
					t.Errorf("unpublished callback %d=%d", k, v)
				}
				seen = append(seen, k)
			})
			if !errors.Is(err, partial) || !maps.Equal(got, batchValues(1, 2, 3, 4)) {
				t.Errorf("partial = %v, %v", got, err)
			}
		}()
		synctest.Wait()
		if !slices.Equal(seen, []int{2, 1, 3}) {
			t.Errorf("before release: got %v, want cache hit and first group", seen)
		}
		// Even the not-yet-started third group must already be coalesced.
		go func() {
			_, err := cache.DoBatch(t.Context(), []int{6}, time.Minute, nil, func(context.Context, []int) (map[int]int, error) {
				t.Error("duplicate tail request")
				return nil, nil
			})
			if !errors.Is(err, partial) {
				t.Errorf("joined error = %v", err)
			}
		}()
		synctest.Wait()
		close(tail)
		<-done
		synctest.Wait()
		if !slices.Equal(seen, []int{2, 1, 3, 4}) || len(chunks) != 2 || !slices.Equal(chunks[0], []int{1, 3}) || !slices.Equal(chunks[1], []int{4, 5}) {
			t.Fatalf("callbacks %v, groups %v", seen, chunks)
		}
	})
}

func TestCacheDoBatchChunksReleasesCompletedKeys(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"cancel", "panic"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				cache := NewCache[int, int](4096)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ownerDone := make(chan struct{})
				var upstream context.Context
				firstReady := make(chan struct{})
				release := make(chan struct{})
				go func() {
					defer close(ownerDone)
					defer func() {
						if p := recover(); (mode == "panic" && p != "stop") || (mode == "cancel" && p != nil) {
							t.Errorf("unexpected panic: %v", p)
						}
					}()
					_, err := cache.DoBatchChunks(ctx, []int{1, 2}, time.Minute, nil, 1, func(ctx context.Context, keys []int) (map[int]int, error) {
						if keys[0] == 2 {
							upstream = ctx
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return batchValues(1), nil
					}, func(k, v int) {
						close(firstReady)
						<-release
						if mode == "panic" {
							panic("stop")
						}
					})
					if !errors.Is(err, context.Canceled) {
						t.Errorf("owner: %v", err)
					}
				}()
				<-firstReady
				other, detach := context.WithCancel(t.Context())
				defer detach()
				go func() {
					_, err := cache.DoBatch(other, []int{2}, time.Minute, nil, nil)
					if !errors.Is(err, context.Canceled) {
						t.Errorf("joiner: %v", err)
					}
				}()
				synctest.Wait()
				if mode == "cancel" {
					cancel()
				}
				close(release)
				<-ownerDone
				if upstream.Err() != nil {
					t.Fatal("live waiter lost its shared request")
				}
				detach()
				synctest.Wait()
				if upstream.Err() == nil {
					t.Fatal("completed first key pinned the tail")
				}
			})
		})
	}
}

func TestCacheDoBatchChunksSkipsAbandonedGroups(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache[int, int](4096)
		owner, cancel := context.WithCancel(t.Context())
		defer cancel()
		ownerDone := make(chan struct{})
		release := make(chan struct{})
		var groups [][]int
		go func() {
			defer close(ownerDone)
			_, err := cache.DoBatchChunks(owner, []int{1, 2, 3, 4, 5, 6}, time.Minute, nil, 2, func(ctx context.Context, ids []int) (map[int]int, error) {
				groups = append(groups, ids)
				switch ids[0] {
				case 1:
					<-release
					return batchValues(ids...), nil
				case 5:
					if len(ids) == 1 {
						return batchValues(5), nil
					}
				}
				return nil, errors.New("unexpected group")
			}, nil)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("owner: %v", err)
			}
		}()
		synctest.Wait()
		go func() {
			got, err := cache.Do(t.Context(), 5, time.Minute, nil, nil)
			if err != nil || got != 50 {
				t.Errorf("joined tail = %d, %v", got, err)
			}
		}()
		synctest.Wait()
		cancel()
		<-ownerDone
		cache.Put(3, 333, 1, time.Minute)
		close(release)
		synctest.Wait()
		if len(groups) != 2 || !slices.Equal(groups[1], []int{5}) {
			t.Fatalf("fetched groups %v", groups)
		}
		if got, ok := cache.Get(3); !ok || got != 333 {
			t.Fatalf("overwrote replacement: %v, %v", got, ok)
		}
	})
}
