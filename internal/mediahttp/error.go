// Package mediahttp preserves status and cooldowns across media transports
// without exposing signed URLs, response bodies or untrusted reason phrases.
package mediahttp

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// Error represents a redacted non-success HTTP status from a media origin.
// It intentionally does not implement UserTokenRejected() so a stale signed
// CDN 403 never trips AMP user-token invalidation.
type Error struct {
	StatusCode int
	RetryAfter time.Duration
}

// Error formats the HTTP status without exposing URLs or upstream payloads.
func (e Error) Error() string {
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// HTTPStatus returns the HTTP status code.
func (e Error) HTTPStatus() int { return e.StatusCode }

// RetryDelay returns the parsed Retry-After delay when present.
func (e Error) RetryDelay() time.Duration { return e.RetryAfter }

// Cooldown reports whether the origin requested backpressure.
func (e Error) Cooldown() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.RetryAfter > 0
}

// Retryable reports whether the HTTP status is transient (408, 429, or 5xx).
func (e Error) Retryable() bool {
	return e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= 500 && e.StatusCode < 600)
}

type statusCooldownError interface {
	HTTPStatus() int
	RetryDelay() time.Duration
	Cooldown() bool
}

// Failure extracts only the information needed to decide whether to retry.
func Failure(res *http.Response) Error {
	e := Error{StatusCode: res.StatusCode}
	if res.StatusCode == http.StatusTooManyRequests || res.Header.Get("Retry-After") != "" {
		e.RetryAfter = ampapi.DefaultRetryDelay(res.Header)
	}
	return e
}

// Cooldown reports an upstream response that must not be retried immediately.
func Cooldown(err error) (ampapi.RequestError, bool) {
	var e ampapi.RequestError
	if errors.As(err, &e) {
		return e, e.StatusCode == http.StatusTooManyRequests || e.RetryAfter > 0
	}
	var sc statusCooldownError
	if errors.As(err, &sc) && sc != nil {
		return ampapi.RequestError{StatusCode: sc.HTTPStatus(), RetryAfter: sc.RetryDelay()}, sc.Cooldown()
	}
	return e, false
}
