package schedule

import (
	"context"
	"testing"
)

func TestMaxRetries(t *testing.T) {
	ctx := context.Background()
	if _, ok := MaxRetriesFromContext(ctx); ok || EffectiveMaxRetries(ctx, 3) != 3 || EffectiveMaxRetries(ctx, -1) != 0 {
		t.Fatal("unset cap should preserve nonnegative defaults")
	}
	parent := WithMaxRetries(ctx, 2)
	for _, tc := range []struct{ child, want int }{{-1, 0}, {0, 0}, {1, 1}, {4, 2}} {
		child := WithMaxRetries(parent, tc.child)
		if got, ok := MaxRetriesFromContext(child); !ok || got != tc.want {
			t.Errorf("child limit %d: got (%d, %t), want (%d, true)", tc.child, got, ok, tc.want)
		}
		for _, d := range []int{-1, 0, 1, 3} {
			if got := EffectiveMaxRetries(child, d); got != max(0, min(d, tc.want)) {
				t.Errorf("limit %d, default %d: got %d", tc.child, d, got)
			}
		}
	}
	if got := EffectiveMaxRetries(WithMaxRetries(WithMaxRetries(parent, 0), 3), 3); got != 0 {
		t.Fatalf("re-enabled retries under zero cap: %d", got)
	}
}
