package schedule

import "context"

type maxRetriesKey struct{}

// WithMaxRetries caps additional attempts per operation. Zero or a negative
// limit disables retries. A child context can only tighten its parent's cap.
func WithMaxRetries(ctx context.Context, maxRetries int) context.Context {
	return context.WithValue(ctx, maxRetriesKey{}, EffectiveMaxRetries(ctx, maxRetries))
}

// MaxRetriesFromContext reports the retry cap, if one was set.
func MaxRetriesFromContext(ctx context.Context) (int, bool) {
	limit, ok := ctx.Value(maxRetriesKey{}).(int)
	return limit, ok
}

// EffectiveMaxRetries applies the context cap to an operation's default number
// of retries, excluding the initial attempt.
func EffectiveMaxRetries(ctx context.Context, defaultMax int) int {
	if limit, ok := MaxRetriesFromContext(ctx); ok {
		defaultMax = min(defaultMax, limit)
	}
	return max(0, defaultMax)
}
