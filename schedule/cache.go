package schedule

import (
	"container/list"
	"context"
	"slices"
	"time"
)

const defaultCacheMaxBytes int64 = 16 << 20

type cacheEntry[K comparable, V any] struct {
	key       K
	value     V
	costBytes int64
	expiresAt time.Time
	element   *list.Element
}

// A successful batch may omit a key even when the zero value is valid.
type cacheResult[V any] struct {
	value   V
	present bool
}

type cacheCall[V any] = flightCall[cacheResult[V]]

// Cache is a concurrent-safe, byte-bounded LRU + TTL cache with
// waiter-isolated singleflight coalescing. Errors are never cached.
type Cache[K comparable, V any] struct {
	flights    FlightGroup[K, cacheResult[V]] // its mutex protects the completed entries too
	entries    map[K]*cacheEntry[K, V]
	lru        list.List
	totalBytes int64
	maxBytes   int64
}

// NewCache creates a byte-bounded LRU+TTL cache. Non-positive maxBytes defaults
// to 16 MiB.
func NewCache[K comparable, V any](maxBytes int64) *Cache[K, V] {
	if maxBytes <= 0 {
		maxBytes = defaultCacheMaxBytes
	}
	return &Cache[K, V]{
		entries:  make(map[K]*cacheEntry[K, V]),
		maxBytes: maxBytes,
	}
}

// Get returns the cached value for key if present and unexpired.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	return c.getLocked(key)
}

func (c *Cache[K, V]) getLocked(key K) (V, bool) {
	if entry := c.entries[key]; entry != nil {
		if time.Now().Before(entry.expiresAt) {
			c.lru.MoveToBack(entry.element)
			return entry.value, true
		}
		c.removeLocked(entry)
	}
	var zero V
	return zero, false
}

// Put inserts or replaces a completed value. An ongoing fetch owns its key.
func (c *Cache[K, V]) Put(key K, value V, costBytes int64, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	if c.flights.entries[key] == nil {
		c.putLocked(key, value, costBytes, ttl)
	}
}

func (c *Cache[K, V]) putLocked(key K, value V, costBytes int64, ttl time.Duration) {
	if costBytes <= 0 {
		costBytes = 256
	}
	if costBytes > c.maxBytes {
		return
	}
	if existing := c.entries[key]; existing != nil {
		c.removeLocked(existing)
	}
	now := time.Now()
	entry := &cacheEntry[K, V]{
		key:       key,
		value:     value,
		costBytes: costBytes,
		expiresAt: now.Add(ttl),
	}
	entry.element = c.lru.PushBack(entry)
	c.entries[key] = entry
	c.totalBytes += costBytes
	c.evictLocked(now)
}

// Do returns a cached value for key or coalesces concurrent misses into a single
// waiter-isolated fetch. Successful results with ttl > 0 are stored if their
// cost fits within maxBytes; errors are never cached.
func (c *Cache[K, V]) Do(
	ctx context.Context,
	key K,
	ttl time.Duration,
	costFn func(V) int64,
	fetch func(context.Context) (V, error),
) (V, error) {
	if c == nil {
		return fetch(ctx)
	}
	for {
		if err := ctx.Err(); err != nil {
			var zero V
			return zero, err
		}
		c.flights.mu.Lock()
		if value, ok := c.getLocked(key); ok {
			c.flights.mu.Unlock()
			return value, nil
		}
		// Run user code (including costFn) outside the cache lock.
		var cost int64
		result, err := c.flights.doLocked(ctx, key, func(ctx context.Context) (cacheResult[V], error) {
			value, err := fetch(ctx)
			if err == nil && ttl > 0 && costFn != nil {
				cost = costFn(value)
			}
			return cacheResult[V]{value: value, present: err == nil}, err
		}, func(result cacheResult[V]) {
			if ttl > 0 {
				c.putLocked(key, result.value, cost, ttl)
			}
		})
		if err != nil || result.present {
			return result.value, err
		}
		// A joined batch omitted the key. Coalesce a single-key lookup
		// to get the precise value or error instead of returning a false hit.
	}
}

// DoBatch shares cached values and in-flight lookups with Do and other batches.
// fetch receives only new misses, once, in first-seen order. Omitted keys are
// neither returned nor cached. On a partial failure, returned values still
// succeed and the error applies to unresolved keys. The caller that ran fetch
// also receives its error even if all requested values were returned.
func (c *Cache[K, V]) DoBatch(
	ctx context.Context,
	keys []K,
	ttl time.Duration,
	costFn func(V) int64,
	fetch func(context.Context, []K) (map[K]V, error),
) (map[K]V, error) {
	return c.DoBatchChunks(ctx, keys, ttl, costFn, 0, fetch, nil)
}

// DoBatchChunks registers the same flights as DoBatch, then fetches new
// misses serially in groups of at most size (all at once for size <= 0).
// Later groups skip keys that lost all waiters while earlier requests ran.
// A fetch error stops subsequent groups. Successful groups become visible to
// other callers immediately. The optional ready callback runs on the caller,
// outside cache locks, for cache hits first and then flights in input order.
// Treat values as read-only. Cancellation does not retract earlier callbacks.
func (c *Cache[K, V]) DoBatchChunks(
	ctx context.Context,
	keys []K,
	ttl time.Duration,
	costFn func(V) int64,
	size int,
	fetch func(context.Context, []K) (map[K]V, error),
	ready func(K, V),
) (map[K]V, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return map[K]V{}, nil
	}
	unique := make([]K, 0, len(keys))
	// Reuse the deduplication map to track the calls this caller joins.
	waiting := make(map[K]*cacheCall[V], len(keys))
	for _, key := range keys {
		if _, ok := waiting[key]; !ok {
			waiting[key] = nil
			unique = append(unique, key)
		}
	}
	if size <= 0 {
		size = len(unique)
	}
	if c == nil {
		if size >= len(unique) && ready == nil {
			return fetch(ctx, unique)
		}
		// Retain the same chunk and callback semantics without storing values.
		c, ttl = NewCache[K, V](0), 0
	}

	values := make(map[K]V, len(unique))
	var missing []K
	g := &c.flights
	g.mu.Lock()
	for _, key := range unique {
		if value, ok := c.getLocked(key); ok {
			values[key] = value
			delete(waiting, key)
		} else if call := g.entries[key]; call != nil {
			call.waiters++
			waiting[key] = call
		} else {
			missing = append(missing, key)
		}
	}

	var fetchErr error
	var promoter *PriorityPromoter
	if len(missing) > 0 {
		batchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		promoter, batchCtx = NewPriorityPromoter(batchCtx)
		c.registerBatchLocked(missing, waiting, promoter, cancel)
		g.mu.Unlock()

		go func() {
			defer cancel()
			for rest := missing; len(rest) != 0; {
				n := min(size, len(rest))
				group := rest[:n]
				request := slices.Clone(group)
				if len(rest) < len(missing) {
					// Another caller may still need a later key even after
					// the original batch owner has detached. An abandoned
					// group must not fail that caller's request.
					g.mu.Lock()
					request = slices.DeleteFunc(request, func(k K) bool {
						return waiting[k].waiters == 0
					})
					g.mu.Unlock()
				}
				rest = rest[n:]
				var fetched map[K]V
				var err error
				if len(request) > 0 {
					fetched, err = fetch(batchCtx, request)
				}
				if err != nil {
					fetchErr = err
				}
				c.publishBatch(group, waiting, fetched, err, ttl, costFn, len(rest) > 0)
				if len(rest) > 0 && (err != nil || batchCtx.Err() != nil) {
					// Fail unattempted keys without accepting out-of-group values.
					if err == nil {
						err = batchCtx.Err()
					}
					c.publishBatch(rest, waiting, nil, err, 0, nil, false)
					return
				}
			}
		}()
	} else {
		g.mu.Unlock()
		if len(waiting) == 0 && ready == nil {
			return values, nil
		}
	}
	for _, call := range waiting {
		if call.promoter != promoter {
			call.promoter.PromoteFromContext(ctx)
		}
	}

	next := 0
	if ready != nil {
		// Release unfinished flights if a callback panics.
		defer func() {
			if p := recover(); p != nil {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				for _, key := range unique[next:] {
					if call := waiting[key]; call != nil {
						g.wait(canceled, key, call)
					}
				}
				panic(p)
			}
		}()
		for _, key := range unique {
			if value, ok := values[key]; ok && ctx.Err() == nil {
				ready(key, value)
			}
		}
	}

	// Even after cancellation, visit every call to detach this waiter.
	// Waiting in input order makes error selection deterministic.
	var firstErr error
	for i, key := range unique {
		if call := waiting[key]; call != nil {
			result, err := g.wait(ctx, key, call)
			next = i + 1
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if result.present {
				values[key] = result.value
				if ready != nil && ctx.Err() == nil {
					ready(key, result.value)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// All owned calls have closed done, publishing fetchErr as well.
	if firstErr == nil {
		firstErr = fetchErr
	}
	return values, firstErr
}

func (c *Cache[K, V]) registerBatchLocked(keys []K, calls map[K]*cacheCall[V], promoter *PriorityPromoter, cancel context.CancelFunc) {
	// FlightGroup.wait calls cancelKey under flights.mu when a key loses
	// its last waiter. The other keys still own the shared request.
	active := len(keys)
	cancelKey := func() {
		active--
		if active == 0 {
			cancel()
		}
	}
	if c.flights.entries == nil {
		c.flights.entries = make(map[K]*cacheCall[V], len(keys))
	}
	for _, key := range keys {
		call := &cacheCall[V]{done: make(chan struct{}), cancel: cancelKey, waiters: 1, promoter: promoter}
		c.flights.entries[key] = call
		calls[key] = call
	}
}

func (c *Cache[K, V]) publishBatch(keys []K, calls map[K]*cacheCall[V], fetched map[K]V, err error, ttl time.Duration, costFn func(V) int64, more bool) {
	var costs []int64
	if ttl > 0 && costFn != nil {
		costs = make([]int64, len(keys))
		for i, key := range keys {
			if value, ok := fetched[key]; ok {
				costs[i] = costFn(value)
			}
		}
	}

	g := &c.flights
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, key := range keys {
		call := calls[key]
		call.val.value, call.val.present = fetched[key]
		if !call.val.present {
			call.err = err
		}
		// A canceled key may already have been claimed by a newer flight.
		if g.entries[key] == call {
			delete(g.entries, key)
			if call.val.present && ttl > 0 {
				var cost int64
				if costs != nil {
					cost = costs[i]
				}
				c.putLocked(key, call.val.value, cost, ttl)
			}
		}
		// A published key no longer owns the rest of the fetch. Last-waiter
		// cancellation may still race with done, so retire its vote only once.
		if more && call.waiters > 0 {
			call.cancel()
			call.cancel = func() {}
		}
		close(call.done)
	}
}

// Delete removes key from the cache if it is a completed entry.
func (c *Cache[K, V]) Delete(key K) {
	if c == nil {
		return
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	if entry, ok := c.entries[key]; ok {
		c.removeLocked(entry)
	}
}

// DeleteFunc removes every completed entry matching pred and detaches any
// matching in-flight fetches so they cannot publish stale values after eviction.
func (c *Cache[K, V]) DeleteFunc(pred func(K) bool) {
	if c == nil || pred == nil {
		return
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	for k, entry := range c.entries {
		if pred(k) {
			c.removeLocked(entry)
		}
	}
	for k := range c.flights.entries {
		if pred(k) {
			delete(c.flights.entries, k)
		}
	}
}

// CountFunc reports the number of unexpired completed entries matching pred.
func (c *Cache[K, V]) CountFunc(pred func(K) bool) int {
	if c == nil || pred == nil {
		return 0
	}
	now := time.Now()
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	count := 0
	for k, entry := range c.entries {
		if now.Before(entry.expiresAt) && pred(k) {
			count++
		}
	}
	return count
}

// Clear evicts all completed entries from the cache and detaches any in-flight
// fetches so they cannot publish stale values after clearing.
func (c *Cache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	clear(c.entries)
	clear(c.flights.entries)
	c.lru.Init()
	c.totalBytes = 0
}

// TotalBytes reports the current estimated byte usage of completed entries.
func (c *Cache[K, V]) TotalBytes() int64 {
	if c == nil {
		return 0
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	return c.totalBytes
}

// Len reports the number of completed entries currently stored in the cache.
func (c *Cache[K, V]) Len() int {
	if c == nil {
		return 0
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	return c.lru.Len()
}

func (c *Cache[K, V]) removeLocked(entry *cacheEntry[K, V]) {
	delete(c.entries, entry.key)
	c.lru.Remove(entry.element)
	c.totalBytes -= entry.costBytes
}

func (c *Cache[K, V]) evictLocked(now time.Time) {
	for el := c.lru.Front(); el != nil; el = c.lru.Front() {
		entry := el.Value.(*cacheEntry[K, V])
		if now.Before(entry.expiresAt) && c.totalBytes <= c.maxBytes {
			break
		}
		c.removeLocked(entry)
	}
}
