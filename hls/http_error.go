package hls

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
)

// HTTPStatusError represents a redacted non-success HTTP response from an HLS
// media origin. It records only the canonical hostname (never the full signed
// URL, path, or query string) together with status, Retry-After, and optional
// byte-range metadata.
//
// HTTPStatusError intentionally does not implement UserTokenRejected() or
// NonRetryable() so a stale signed CDN 403 never trips AMP user-token
// rejection.
type HTTPStatusError struct {
	Op         string
	Host       string
	StatusCode int
	Status     string
	RetryAfter time.Duration
	RangeStart int64 // -1 when not a byte-range request
	RangeEnd   int64
}

func newHTTPStatusError(op, rawURL string, resp *http.Response, rangeStart, rangeEnd int64) *HTTPStatusError {
	host := errtext.RedactURLHost(rawURL)
	if host == "" && resp != nil && resp.Request != nil && resp.Request.URL != nil {
		host = errtext.RedactURLHost(resp.Request.URL.String())
	}
	if rangeStart < 0 {
		rangeStart = -1
		rangeEnd = -1
	}
	he := &HTTPStatusError{
		Op:         strings.TrimSpace(op),
		Host:       host,
		RangeStart: rangeStart,
		RangeEnd:   rangeEnd,
	}
	if resp != nil {
		he.StatusCode = resp.StatusCode
		he.Status = strings.TrimSpace(resp.Status)
		if he.Status == "" && resp.StatusCode > 0 {
			if txt := http.StatusText(resp.StatusCode); txt != "" {
				he.Status = strconv.Itoa(resp.StatusCode) + " " + txt
			} else {
				he.Status = strconv.Itoa(resp.StatusCode)
			}
		}
		he.RetryAfter = errtext.ParseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return he
}

// Error formats the HTTP failure using only the canonical host and HTTP status.
func (e *HTTPStatusError) Error() string {
	if e == nil {
		return "<nil>"
	}
	op := strings.TrimSpace(e.Op)
	if op == "" {
		op = "hls: fetch"
	}
	var b strings.Builder
	b.WriteString(op)
	if host := errtext.RedactURLHost(e.Host); host != "" {
		b.WriteByte(' ')
		b.WriteString(host)
	}
	if e.RangeStart >= 0 {
		b.WriteString(" bytes=")
		b.WriteString(strconv.FormatInt(e.RangeStart, 10))
		b.WriteByte('-')
		if e.RangeEnd >= e.RangeStart {
			b.WriteString(strconv.FormatInt(e.RangeEnd, 10))
		}
	}
	b.WriteString(" failed: HTTP ")
	b.WriteString(e.statusText())
	return b.String()
}

// HTTPStatus returns the HTTP status code.
func (e *HTTPStatusError) HTTPStatus() int {
	if e == nil {
		return 0
	}
	return e.StatusCode
}

// RetryDelay returns the parsed Retry-After delay when present.
func (e *HTTPStatusError) RetryDelay() time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfter
}

// Retryable reports whether the HTTP status is transient (408, 429, or 5xx).
func (e *HTTPStatusError) Retryable() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= 500 && e.StatusCode < 600)
}

// Cooldown reports whether the origin requested backpressure (HTTP 429 or a
// positive Retry-After header).
func (e *HTTPStatusError) Cooldown() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests || e.RetryAfter > 0
}

func (e *HTTPStatusError) statusText() string {
	status := strings.TrimSpace(e.Status)
	if e.StatusCode > 0 {
		code := strconv.Itoa(e.StatusCode)
		if status == "" {
			if txt := http.StatusText(e.StatusCode); txt != "" {
				return code + " " + txt
			}
			return code
		}
		if strings.HasPrefix(status, code) {
			return status
		}
		return code + " " + status
	}
	if status != "" {
		return status
	}
	return "unknown status"
}
