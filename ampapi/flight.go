package ampapi

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// FlightGroup coalesces concurrent calls for the same key while isolating
// upstream cancellation until every active waiter has canceled its context.
// The zero value is ready to use.
type FlightGroup[K comparable, V any] struct {
	mu      sync.Mutex
	entries map[K]*flightCall[V]
}

type flightCall[V any] struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	val     V
	err     error
}

// NewFlightGroup constructs a new waiter-isolated singleflight group.
func NewFlightGroup[K comparable, V any]() *FlightGroup[K, V] {
	return &FlightGroup[K, V]{
		entries: make(map[K]*flightCall[V]),
	}
}

// Do executes fn once for concurrent callers sharing key. A single waiter
// canceling ctx returns ctx.Err() without canceling the shared upstream call;
// the shared call is canceled only when the last waiter exits.
func (g *FlightGroup[K, V]) Do(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	g.mu.Lock()
	if g.entries == nil {
		g.entries = make(map[K]*flightCall[V])
	}
	if call, ok := g.entries[key]; ok {
		call.waiters++
		g.mu.Unlock()
		return g.wait(ctx, key, call)
	}
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &flightCall[V]{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	g.entries[key] = call
	g.mu.Unlock()

	go func() {
		defer cancel()
		val, err := fn(callCtx)
		g.mu.Lock()
		call.val = val
		call.err = err
		if g.entries[key] == call {
			delete(g.entries, key)
		}
		close(call.done)
		g.mu.Unlock()
	}()

	return g.wait(ctx, key, call)
}

func (g *FlightGroup[K, V]) wait(ctx context.Context, key K, call *flightCall[V]) (V, error) {
	var zero V
	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if g.entries[key] == call {
				delete(g.entries, key)
			}
			call.cancel()
		}
		g.mu.Unlock()
		return zero, ctx.Err()
	}
}

const defaultCacheMaxBytes int64 = 16 << 20

type cacheEntry[K comparable, V any] struct {
	key       K
	done      chan struct{}
	cancel    context.CancelFunc
	waiters   int
	complete  bool
	value     V
	err       error
	costBytes int64
	expiresAt time.Time
	element   *list.Element
}

// Cache is a concurrent-safe, byte-bounded LRU + TTL cache with
// waiter-isolated singleflight coalescing. Errors are never cached.
type Cache[K comparable, V any] struct {
	mu         sync.Mutex
	entries    map[K]*cacheEntry[K, V]
	lru        list.List
	totalBytes int64
	maxBytes   int64
	now        func() time.Time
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
		now:      time.Now,
	}
}

// Get returns the cached value for key if present and unexpired.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !entry.complete {
		return zero, false
	}
	if !now.Before(entry.expiresAt) {
		c.removeLocked(entry)
		return zero, false
	}
	if entry.element != nil {
		c.lru.MoveToBack(entry.element)
	}
	return entry.value, true
}

// Put inserts or replaces key with costBytes and ttl, evicting expired or least
// recently used entries to stay within the configured byte budget.
func (c *Cache[K, V]) Put(key K, value V, costBytes int64, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	if costBytes <= 0 {
		costBytes = 256
	}
	if costBytes > c.maxBytes {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		if !existing.complete {
			return
		}
		c.removeLocked(existing)
	}
	entry := &cacheEntry[K, V]{
		key:       key,
		complete:  true,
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
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	now := c.now()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		if entry.complete {
			if now.Before(entry.expiresAt) {
				if entry.element != nil {
					c.lru.MoveToBack(entry.element)
				}
				val := entry.value
				c.mu.Unlock()
				return val, nil
			}
			c.removeLocked(entry)
		} else {
			entry.waiters++
			c.mu.Unlock()
			return c.wait(ctx, entry)
		}
	}

	fetchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	entry := &cacheEntry[K, V]{
		key:     key,
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	c.entries[key] = entry
	c.mu.Unlock()

	go func() {
		defer cancel()
		val, err := fetch(fetchCtx)
		doneNow := c.now()

		c.mu.Lock()
		entry.value = val
		entry.err = err
		if err == nil && ttl > 0 {
			cost := int64(256)
			if costFn != nil {
				if n := costFn(val); n > 0 {
					cost = n
				}
			}
			if cost <= c.maxBytes && c.entries[key] == entry {
				entry.complete = true
				entry.costBytes = cost
				entry.expiresAt = doneNow.Add(ttl)
				entry.element = c.lru.PushBack(entry)
				c.totalBytes += cost
				c.evictLocked(doneNow)
			} else if c.entries[key] == entry {
				delete(c.entries, key)
			}
		} else if c.entries[key] == entry {
			delete(c.entries, key)
		}
		close(entry.done)
		c.mu.Unlock()
	}()

	return c.wait(ctx, entry)
}

func (c *Cache[K, V]) wait(ctx context.Context, entry *cacheEntry[K, V]) (V, error) {
	var zero V
	select {
	case <-entry.done:
		return entry.value, entry.err
	case <-ctx.Done():
		c.mu.Lock()
		entry.waiters--
		if entry.waiters == 0 && !entry.complete {
			if c.entries[entry.key] == entry {
				delete(c.entries, entry.key)
			}
			if entry.cancel != nil {
				entry.cancel()
			}
		}
		c.mu.Unlock()
		return zero, ctx.Err()
	}
}

// Delete removes key from the cache if it is a completed entry.
func (c *Cache[K, V]) Delete(key K) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok && entry.complete {
		c.removeLocked(entry)
	}
}

// Clear evicts all completed entries from the cache.
func (c *Cache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		c.removeLocked(el.Value.(*cacheEntry[K, V]))
		el = next
	}
}

// TotalBytes reports the current estimated byte usage of completed entries.
func (c *Cache[K, V]) TotalBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes
}

// Len reports the number of completed entries currently stored in the cache.
func (c *Cache[K, V]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

func (c *Cache[K, V]) removeLocked(entry *cacheEntry[K, V]) {
	if c.entries[entry.key] == entry {
		delete(c.entries, entry.key)
	}
	if entry.element != nil {
		c.lru.Remove(entry.element)
		entry.element = nil
		c.totalBytes -= entry.costBytes
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}
}

func (c *Cache[K, V]) evictLocked(now time.Time) {
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		entry := el.Value.(*cacheEntry[K, V])
		if !now.Before(entry.expiresAt) || c.totalBytes > c.maxBytes {
			c.removeLocked(entry)
			el = next
			continue
		}
		break
	}
	for c.totalBytes > c.maxBytes {
		front := c.lru.Front()
		if front == nil {
			c.totalBytes = 0
			return
		}
		c.removeLocked(front.Value.(*cacheEntry[K, V]))
	}
}
