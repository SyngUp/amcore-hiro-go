package ampapi

import (
	"context"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// These aliases keep existing clients and hosts on the same queues as
// wrapper and CDN callers, including priority changes during a wait.
type (
	PriorityPromoter = schedule.PriorityPromoter
	Semaphore        = schedule.Semaphore
	RequestGate      = schedule.RequestGate
)

const (
	MaxCooldown        = schedule.MaxCooldown
	BackgroundPriority = schedule.BackgroundPriority
)

// WithPriority tags ctx with a job rank. Untagged interactive calls go first.
func WithPriority(ctx context.Context, priority int64) context.Context {
	return schedule.WithPriority(ctx, priority)
}

// WithSubpriority breaks ties within a job; lower values win.
func WithSubpriority(ctx context.Context, subpriority int64) context.Context {
	return schedule.WithSubpriority(ctx, subpriority)
}

// PriorityFromContext returns the rank attached via WithPriority, if any.
func PriorityFromContext(ctx context.Context) (int64, bool) {
	return schedule.PriorityFromContext(ctx)
}

// SubpriorityFromContext returns the tie-breaker attached via WithSubpriority, if any.
func SubpriorityFromContext(ctx context.Context) (int64, bool) {
	return schedule.SubpriorityFromContext(ctx)
}

// NewPriorityPromoter allows a later caller to raise the rank of queued work.
func NewPriorityPromoter(parent context.Context) (*PriorityPromoter, context.Context) {
	return schedule.NewPriorityPromoter(parent)
}

// InheritPriority copies priority, subpriority, and any parent PriorityPromoter
// from src onto dst without retaining src's cancellation or unrelated values.
func InheritPriority(dst, src context.Context) context.Context {
	return schedule.InheritPriority(dst, src)
}

// NewSemaphore creates a priority semaphore allowing up to limit holders.
func NewSemaphore(limit int) *Semaphore {
	return schedule.NewSemaphore(limit)
}

// NewRequestGate combines a concurrency limit, token bucket, and 429 cooldowns.
func NewRequestGate(maxParallel, requestsPerSecond, burst int) *RequestGate {
	return schedule.NewRequestGate(maxParallel, requestsPerSecond, burst)
}

// DefaultRetryDelay parses Retry-After or falls back to a jittered delay.
func DefaultRetryDelay(header http.Header) time.Duration {
	return schedule.DefaultRetryDelay(header)
}
