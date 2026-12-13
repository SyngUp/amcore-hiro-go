package ampapi

import "github.com/SyngUp/amcore-hiro-go/schedule"

// FlightGroup coalesces callers while isolating their cancellation.
type FlightGroup[K comparable, V any] = schedule.FlightGroup[K, V]

// NewFlightGroup constructs a waiter-isolated singleflight group.
func NewFlightGroup[K comparable, V any]() *FlightGroup[K, V] {
	return schedule.NewFlightGroup[K, V]()
}

// Cache is a byte-bounded LRU + TTL cache with coalesced misses.
type Cache[K comparable, V any] = schedule.Cache[K, V]

// NewCache creates a cache. Non-positive maxBytes defaults to 16 MiB.
func NewCache[K comparable, V any](maxBytes int64) *Cache[K, V] {
	return schedule.NewCache[K, V](maxBytes)
}
