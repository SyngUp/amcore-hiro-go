//go:build js

package videoloop

import (
	"context"
	"errors"

	"github.com/SyngUp/amcore-hiro-go/hls/fmp4"
)

// ServeHLS is unsupported on js targets because browsers cannot connect to
// Go's simulated loopback network.
func ServeHLS(ctx context.Context, plan *fmp4.Plan, opts HLSOptions) (string, func(), error) {
	return "", nil, errors.ErrUnsupported
}

// ServeClassic is unsupported on js targets because browsers cannot connect to
// Go's simulated loopback network.
func ServeClassic(ctx context.Context, opts ClassicOptions) (string, func(), error) {
	return "", nil, errors.ErrUnsupported
}
