// Package mediahttp preserves status and cooldowns across media transports
// without exposing signed URLs, response bodies or untrusted reason phrases.
package mediahttp

import (
	"errors"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

type statusCooldownError interface {
	HTTPStatus() int
	RetryDelay() time.Duration
	Cooldown() bool
}

// Failure extracts only the information needed to decide whether to retry.
func Failure(res *http.Response) ampapi.RequestError {
	e := ampapi.RequestError{StatusCode: res.StatusCode}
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
