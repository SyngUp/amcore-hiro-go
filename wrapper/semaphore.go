package wrapper

import (
	"context"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// WithPriority tags ctx so contended wrapper permit acquisitions compete at
// the given rank: lower values win first, equal values preserve FIFO arrival
// order. Untagged contexts outrank every tagged context so interactive calls
// never queue behind bulk background work.
func WithPriority(ctx context.Context, priority int64) context.Context {
	return schedule.WithPriority(ctx, priority)
}

// WithSubpriority adds a secondary tie-breaker beneath [WithPriority]. Lower
// values win when primary priorities are equal.
func WithSubpriority(ctx context.Context, subpriority int64) context.Context {
	return schedule.WithSubpriority(ctx, subpriority)
}

// PriorityFromContext returns the rank attached by [WithPriority], if any.
func PriorityFromContext(ctx context.Context) (int64, bool) {
	return schedule.PriorityFromContext(ctx)
}

// SubpriorityFromContext returns the tie-breaker attached by [WithSubpriority], if any.
func SubpriorityFromContext(ctx context.Context) (int64, bool) {
	return schedule.SubpriorityFromContext(ctx)
}
