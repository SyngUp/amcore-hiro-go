package cdnhttp

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
)

// HTTPError represents a redacted non-success HTTP response from a media CDN
// or HLS origin. It records only the canonical hostname (never the full signed
// URL, path, or query string) together with status, Retry-After, and optional
// byte-range metadata.
//
// HTTPError intentionally does not implement UserTokenRejected() or
// NonRetryable() so a stale signed CDN 403 never trips AMP user-token
// rejection.
type HTTPError struct {
	Op         string
	Host       string // canonical host only — NEVER full signed URL or query string!
	StatusCode int
	Status     string
	RetryAfter time.Duration
	RangeStart int64 // -1 when not a byte-range request
	RangeEnd   int64
}

// NewHTTPError constructs a redacted [*HTTPError] from resp. Pass rangeStart < 0
// when the failed request was not a byte-range transfer.
func NewHTTPError(op, rawURL string, resp *http.Response, rangeStart, rangeEnd int64) *HTTPError {
	host := RedactURLHost(rawURL)
	if host == "" && resp != nil && resp.Request != nil && resp.Request.URL != nil {
		host = RedactURLHost(resp.Request.URL.String())
	}
	if rangeStart < 0 {
		rangeStart = -1
		rangeEnd = -1
	}
	he := &HTTPError{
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
		he.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return he
}

// Error formats the HTTP failure using only the canonical host and HTTP status
// (never full URLs or signed query strings).
func (e *HTTPError) Error() string {
	if e == nil {
		return "<nil>"
	}
	op := strings.TrimSpace(e.Op)
	if op == "" {
		op = "cdnhttp: request"
	}
	var b strings.Builder
	b.WriteString(op)
	if host := RedactURLHost(e.Host); host != "" {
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
func (e *HTTPError) HTTPStatus() int {
	if e == nil {
		return 0
	}
	return e.StatusCode
}

// RetryDelay returns the parsed Retry-After delay when present.
func (e *HTTPError) RetryDelay() time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfter
}

// Retryable reports whether the HTTP status is transient (408, 429, or 5xx).
func (e *HTTPError) Retryable() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= 500 && e.StatusCode < 600)
}

// Cooldown reports whether the origin requested backpressure (HTTP 429 or a
// positive Retry-After header).
func (e *HTTPError) Cooldown() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests || e.RetryAfter > 0
}

func (e *HTTPError) statusText() string {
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

// RedactURLHost returns the canonical lowercase hostname extracted from rawURL
// without scheme, userinfo, port, path, query string, or fragment.
// It returns "" when no valid hostname can be extracted, never echoing rawURL.
func RedactURLHost(rawURL string) string {
	return errtext.RedactURLHost(rawURL)
}

func errorHostLabel(rawURL string) string {
	if h := RedactURLHost(rawURL); h != "" {
		return h
	}
	return "<unknown>"
}

func parseRetryAfter(value string) time.Duration {
	return errtext.ParseRetryAfter(value)
}
