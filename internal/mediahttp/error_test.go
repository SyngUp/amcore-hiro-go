package mediahttp

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
)

func TestCooldownRecognizesCDNHTTPError(t *testing.T) {
	t.Parallel()

	t.Run("429 with Retry-After", func(t *testing.T) {
		t.Parallel()
		he := &cdnhttp.HTTPError{
			Op:         "cdnhttp: segment",
			Host:       "aod.itunes.apple.com",
			StatusCode: http.StatusTooManyRequests,
			RetryAfter: 11 * time.Second,
			RangeStart: 0,
			RangeEnd:   1023,
		}
		got, ok := Cooldown(fmt.Errorf("wrapped: %w", he))
		if !ok || got.StatusCode != http.StatusTooManyRequests || got.RetryAfter != 11*time.Second {
			t.Fatalf("Cooldown = (%+v, %v), want 429 RetryAfter=11s true", got, ok)
		}
	})

	t.Run("429 without Retry-After", func(t *testing.T) {
		t.Parallel()
		he := &cdnhttp.HTTPError{StatusCode: http.StatusTooManyRequests}
		got, ok := Cooldown(he)
		if !ok || got.StatusCode != http.StatusTooManyRequests || got.RetryAfter != 0 {
			t.Fatalf("Cooldown = (%+v, %v), want 429 RetryAfter=0 true", got, ok)
		}
	})

	t.Run("403 with Retry-After triggers cooldown without user token rejection", func(t *testing.T) {
		t.Parallel()
		he := &cdnhttp.HTTPError{
			Op:         "hls: fetch",
			Host:       "mvod.itunes.apple.com",
			StatusCode: http.StatusForbidden,
			RetryAfter: 6 * time.Second,
			RangeStart: -1,
			RangeEnd:   -1,
		}
		if ampapi.IsUserTokenRejected(he) {
			t.Fatal("CDN 403 must not trigger ampapi.IsUserTokenRejected")
		}
		got, ok := Cooldown(he)
		if !ok || got.StatusCode != http.StatusForbidden || got.RetryAfter != 6*time.Second {
			t.Fatalf("Cooldown = (%+v, %v), want 403 RetryAfter=6s true", got, ok)
		}
	})

	t.Run("503 without Retry-After preserves status with cooldown false", func(t *testing.T) {
		t.Parallel()
		he := &cdnhttp.HTTPError{StatusCode: http.StatusServiceUnavailable}
		got, ok := Cooldown(he)
		if ok || got.StatusCode != http.StatusServiceUnavailable || got.RetryAfter != 0 {
			t.Fatalf("Cooldown = (%+v, %v), want 503 false", got, ok)
		}
	})

	t.Run("nil HTTPError pointer", func(t *testing.T) {
		t.Parallel()
		var he *cdnhttp.HTTPError
		if got, ok := Cooldown(he); ok || got.StatusCode != 0 {
			t.Fatalf("Cooldown(nil) = (%+v, %v), want zero false", got, ok)
		}
	})
}
