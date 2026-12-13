// Package tokenctx identifies a refused credential through SDK callbacks
// whose refresh parameter is only a boolean.
package tokenctx

import (
	"context"
	"crypto/sha256"
)

type key struct{}

// WithRejection scopes a credential fingerprint to one renewal.
func WithRejection(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, key{}, sha256.Sum256([]byte(token)))
}

// Rejection distinguishes a manual refresh from rejection of the current
// credential or a late response to a request using a previous version.
func Rejection(ctx context.Context, current string) (explicit, match bool) {
	hash, ok := ctx.Value(key{}).([sha256.Size]byte)
	return ok, ok && hash == sha256.Sum256([]byte(current))
}
