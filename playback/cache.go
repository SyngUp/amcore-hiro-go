package playback

// CacheEntries counts the resolved plans and positive/negative catalog hints
// currently in memory. It excludes incomplete preparations.
func (r *Resolver) CacheEntries() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.plans) + len(r.state.Audio) + len(r.state.NoAudio)
}

// Close stops the resolver from publishing late disk writes. It is safe to
// close while canceled HTTP requests are unwinding.
func (r *Resolver) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	clear(r.calls)
	clear(r.plans)
	r.planOrder.Init()
}
