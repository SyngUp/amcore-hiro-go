package schedule

import "context"

// PrefetchReady admits speculation after half of a known-length track has
// arrived. Use the same units (bytes, frames or seconds) for both arguments.
func PrefetchReady(buffered, total float64) bool {
	return total > 0 && buffered >= total*0.5
}

// WithPrefetch marks speculative work, including on the receiving side of
// a remote player request. A miss gets a normal attempt on selection.
func WithPrefetch(ctx context.Context) context.Context {
	return WithMaxRetries(WithPriority(ctx, BackgroundPriority), 0)
}
