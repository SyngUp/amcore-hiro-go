package amcore

import (
	"context"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/internal/requesttrace"
)

// A manifest fetch may outlive the last waiter (e.g. speculative playback).
// Unlike a normal FlightGroup it stays warm until its queue deadline, unless
// invalidated. Existing waiters may finish, but an evicted flight cannot publish.
type manifestFlight[T any] struct {
	done     chan struct{}
	promoter *ampapi.PriorityPromoter
	value    T
	err      error
}

func resolveManifest[T any](ctx context.Context, m *Manager, flights map[string]*manifestFlight[T],
	pool playbackPool, id, op string,
	lookup func() (T, error, bool),
	fetch func(context.Context, *managedAccount) (T, error),
	publish func(T, error),
) (T, error) {
	key := m3u8CacheKey(pool.scope, id)
	m.manifestMu.Lock()
	if v, err, hit := lookup(); hit {
		m.manifestMu.Unlock()
		m.notifyPlaybackCacheHit(ctx, op, id, "memory", pool.bound)
		return v, err
	}
	f := flights[key]
	if f != nil {
		m.manifestMu.Unlock()
		f.promoter.PromoteFromContext(ctx)
	} else {
		base, cancel := detachedFlightContext(ctx, detachedFlightTimeout)
		promoter, work := ampapi.NewPriorityPromoter(requesttrace.Inherit(base, ctx))
		f = &manifestFlight[T]{done: make(chan struct{}), promoter: promoter}
		flights[key] = f
		m.manifestMu.Unlock()
		go func() {
			defer cancel()
			f.value, f.err = runWithPlaybackPool(work, ctx, m, op, pool, id, func(attemptCtx context.Context, a *managedAccount) (T, error) {
				return fetch(attemptCtx, a)
			})
			m.manifestMu.Lock()
			if flights[key] == f {
				publish(f.value, f.err)
				delete(flights, key)
			}
			m.manifestMu.Unlock()
			close(f.done)
		}()
	}
	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// The same lock orders cache lookup, registration, publication and eviction
// for both manifest sources. No I/O or host callbacks run under this lock.
func (m *Manager) forgetManifestFlightsLocked(matches func(string) bool) {
	for k := range m.m3u8Flights {
		if matches(k) {
			delete(m.m3u8Flights, k)
		}
	}
	for k := range m.classicFlights {
		if matches(k) {
			delete(m.classicFlights, k)
		}
	}
}

func (m *Manager) clearManifestScope(scope string) {
	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()
	prefix := m3u8CacheKey(scope, "")
	m.forgetManifestFlightsLocked(func(k string) bool { return strings.HasPrefix(k, prefix) })
	m.m3u8.DeleteAccount(scope)
	m.classicCache.DeleteAccount(scope)
	m.mvWebPlayback.DeleteFunc(func(k string) bool { return strings.HasPrefix(k, prefix) })
}
