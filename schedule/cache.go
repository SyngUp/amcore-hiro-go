package schedule

import (
	"container/list"
	"context"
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

// Cache is a concurrent-safe, byte-bounded LRU + TTL cache with
// waiter-isolated singleflight coalescing. Errors are never cached.
type Cache[K comparable, V any] struct {
	flights    FlightGroup[K, V] // its mutex protects the completed entries too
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
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}
	c.flights.mu.Lock()
	if value, ok := c.getLocked(key); ok {
		c.flights.mu.Unlock()
		return value, nil
	}
	if ttl <= 0 {
		return c.flights.doLocked(ctx, key, fetch, nil)
	}
	// Run user code (including costFn) outside the cache lock.
	var cost int64
	return c.flights.doLocked(ctx, key, func(ctx context.Context) (V, error) {
		value, err := fetch(ctx)
		if err == nil && costFn != nil {
			cost = costFn(value)
		}
		return value, err
	}, func(value V) {
		c.putLocked(key, value, cost, ttl)
	})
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

// Clear evicts all completed entries from the cache.
func (c *Cache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.flights.mu.Lock()
	defer c.flights.mu.Unlock()
	clear(c.entries)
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
