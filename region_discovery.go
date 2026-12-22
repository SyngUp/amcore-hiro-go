package amcore

import (
	"context"
	"log/slog"
	"time"
)

// A missing storefront can become known once. Dispatches also read this
// outside Manager.mu. Leave each bound login's original cache scope stable.
func (a *managedAccount) regionCode() string {
	if a.region != "" {
		return a.region
	}
	if p := a.discovered.Load(); p != nil {
		return *p
	}
	return ""
}

// Keep subsequent on-demand lookups connected to the same login even if
// the startup probe failed. Publish once and invalidate the old pool scope.
func (m *Manager) observeStorefront(a *managedAccount) {
	a.lifetime, a.retire = context.WithCancel(context.Background())
	a.client.onRegion = func(region string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if a.lifetime.Err() == nil && a.discovered.CompareAndSwap(nil, &region) {
			m.poolRevision++
		}
	}
}

// Called before Open publishes the manager. Known storefronts need no I/O.
// Do not let one slow account delay opening the rest of the local library.
func (m *Manager) discoverStorefronts() {
	var missing []*managedAccount
	for _, a := range m.accounts {
		if a.locked || a.client == nil || a.region != "" {
			continue
		}
		m.observeStorefront(a)
		missing = append(missing, a)
	}
	if len(missing) == 0 {
		return
	}
	jobs := make(chan *managedAccount, len(missing))
	for _, a := range missing {
		jobs <- a
	}
	close(jobs)
	for range min(2, len(missing)) {
		m.discovery.Go(func() {
			for a := range jobs {
				if a.lifetime.Err() != nil {
					continue
				}
				ctx, cancel := context.WithTimeout(a.lifetime, 15*time.Second)
				region := a.client.lookupRegion(ctx)
				cancel()
				if region == "" && a.lifetime.Err() == nil {
					slog.Warn("amcore: account storefront remains unknown")
				}
				// A media-token exchange may outlive its first waiter. Keep its
				// worker occupied until the bounded exchange actually exits.
				a.client.tokMu.Lock()
				f := a.client.tokFlight
				a.client.tokMu.Unlock()
				if f != nil {
					<-f.done
				}
				if a.client.store != nil {
					a.client.store.WaitSAP()
				}
			}
		})
	}
}
