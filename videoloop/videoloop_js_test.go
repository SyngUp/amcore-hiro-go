//go:build js

package videoloop

import (
	"context"
	"errors"
	"testing"
)

func TestServeUnsupportedOnJS(t *testing.T) {
	t.Parallel()
	if _, _, err := ServeHLS(context.Background(), nil, HLSOptions{}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("ServeHLS err = %v, want ErrUnsupported", err)
	}
	if _, _, err := ServeClassic(context.Background(), ClassicOptions{}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("ServeClassic err = %v, want ErrUnsupported", err)
	}
}
