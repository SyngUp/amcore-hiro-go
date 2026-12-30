package cdnhttp

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestRedactURLHost(t *testing.T) {
	t.Parallel()

	const secret = "TOP_SECRET_ACCESS_KEY_999"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"signed-https", "https://AOD-SSL.itunes.apple.com./apple-assets/track.m4a?accessKey=" + secret + "&exp=1#frag", "aod-ssl.itunes.apple.com"},
		{"port-and-userinfo", "https://user:" + secret + "@mvod.itunes.apple.com:443/seg0.m4s?k=" + secret, "mvod.itunes.apple.com"},
		{"ipv4-port", "http://127.0.0.1:45678/track.mp4?accessKey=" + secret, "127.0.0.1"},
		{"ipv6-port", "http://[::1]:45678/track.mp4?accessKey=" + secret, "::1"},
		{"bare-ipv6", "::1", "::1"},
		{"netpath", "//cdn.example.com/path/file.m4a?accessKey=" + secret, "cdn.example.com"},
		{"schemeless-host", "aod.itunes.apple.com/path/file.m4a?accessKey=" + secret, "aod.itunes.apple.com"},
		{"localhost", "localhost:8080/path?accessKey=" + secret, "localhost"},
		{"bad-path-escape", "https://aod.itunes.apple.com/bad%ZZ?accessKey=" + secret, "aod.itunes.apple.com"},
		{"relative-path", "/seg0.m4s?accessKey=" + secret, ""},
		{"bare-token-query", secret + "?accessKey=" + secret, ""},
		{"malformed", "://bad host?accessKey=" + secret, ""},
		{"empty", "   ", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RedactURLHost(tc.raw)
			if got != tc.want {
				t.Fatalf("RedactURLHost(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if strings.Contains(got, secret) || strings.Contains(got, "accessKey") {
				t.Fatalf("RedactURLHost leaked secret in %q", got)
			}
		})
	}
}

func TestHTTPErrorSemanticsAndNoUserTokenRejection(t *testing.T) {
	t.Parallel()

	const signedURL = "https://aod-ssl.itunes.apple.com/media/song.m4a?accessKey=SUPER_SECRET_KEY&v=1"

	// Stale CDN 403 with Retry-After must NEVER trip AMP user-token rejection or NonRetryable().
	resp403 := &http.Response{
		StatusCode: http.StatusForbidden,
		Status:     "403 Forbidden",
		Header:     http.Header{"Retry-After": {"9"}},
	}
	he403 := NewHTTPError("cdnhttp: download", signedURL, resp403, -1, -1)
	if he403.Host != "aod-ssl.itunes.apple.com" || he403.StatusCode != 403 || he403.RetryDelay() != 9*time.Second {
		t.Fatalf("unexpected 403 HTTPError: %+v", he403)
	}
	if he403.RangeStart != -1 || he403.RangeEnd != -1 {
		t.Fatalf("non-range HTTPError has range %d..%d", he403.RangeStart, he403.RangeEnd)
	}
	if he403.Retryable() {
		t.Fatal("HTTP 403 should not be Retryable()")
	}
	if !he403.Cooldown() {
		t.Fatal("HTTP 403 with Retry-After > 0 must report Cooldown()")
	}
	if ampapi.IsUserTokenRejected(he403) {
		t.Fatal("CDN HTTPError 403 must NEVER report ampapi.IsUserTokenRejected")
	}
	var nonRetryable interface{ NonRetryable() bool }
	if errors.As(he403, &nonRetryable) {
		t.Fatal("HTTPError must NEVER implement NonRetryable()")
	}
	msg403 := he403.Error()
	if strings.Contains(msg403, "SUPER_SECRET_KEY") || strings.Contains(msg403, "accessKey") || strings.Contains(msg403, "/media/song.m4a") {
		t.Fatalf("HTTPError.Error() leaked URL/query: %q", msg403)
	}
	if !strings.Contains(msg403, "aod-ssl.itunes.apple.com") || !strings.Contains(msg403, "HTTP 403") {
		t.Fatalf("HTTPError.Error() missing host/status: %q", msg403)
	}

	// Range 429 without Retry-After still reports Retryable() and Cooldown() and preserves "429".
	resp429 := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{},
	}
	he429 := NewHTTPError("cdnhttp: segment", signedURL, resp429, 1024, 2047)
	if !he429.Retryable() || !he429.Cooldown() || he429.RetryDelay() != 0 {
		t.Fatalf("429 flags: retryable=%v cooldown=%v delay=%v", he429.Retryable(), he429.Cooldown(), he429.RetryDelay())
	}
	if he429.RangeStart != 1024 || he429.RangeEnd != 2047 {
		t.Fatalf("range = %d..%d, want 1024..2047", he429.RangeStart, he429.RangeEnd)
	}
	if msg := he429.Error(); !strings.Contains(msg, "HTTP 429") || !strings.Contains(msg, "bytes=1024-2047") || strings.Contains(msg, "SUPER_SECRET_KEY") {
		t.Fatalf("unexpected 429 message: %q", msg)
	}

	// Open-ended range 408 / 5xx retryability matrix.
	for _, tc := range []struct {
		code      int
		retryable bool
		cooldown  bool
	}{
		{http.StatusRequestTimeout, true, false},
		{http.StatusTooManyRequests, true, true},
		{http.StatusInternalServerError, true, false},
		{http.StatusBadGateway, true, false},
		{http.StatusServiceUnavailable, true, false},
		{http.StatusGatewayTimeout, true, false},
		{http.StatusBadRequest, false, false},
		{http.StatusUnauthorized, false, false},
		{http.StatusForbidden, false, false},
		{http.StatusNotFound, false, false},
	} {
		he := &HTTPError{Op: "cdnhttp: range", Host: "aod.itunes.apple.com", StatusCode: tc.code, RangeStart: 512, RangeEnd: -1}
		if he.Retryable() != tc.retryable || he.Cooldown() != tc.cooldown {
			t.Errorf("status %d: Retryable=%v (want %v), Cooldown=%v (want %v)", tc.code, he.Retryable(), tc.retryable, he.Cooldown(), tc.cooldown)
		}
		if !strings.Contains(he.Error(), "bytes=512-") {
			t.Errorf("status %d open-ended range missing from %q", tc.code, he.Error())
		}
	}

	// HTTP-date Retry-After is parsed into a positive RetryAfter duration.
	futureDate := time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat)
	respDate := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Retry-After": {futureDate}},
	}
	heDate := NewHTTPError("cdnhttp: download", signedURL, respDate, -1, -1)
	if heDate.RetryDelay() <= 0 || !heDate.Cooldown() {
		t.Fatalf("HTTP-date Retry-After not parsed: delay=%v cooldown=%v", heDate.RetryDelay(), heDate.Cooldown())
	}

	// Nil receiver must not panic.
	var nilErr *HTTPError
	if nilErr.Retryable() || nilErr.Cooldown() || nilErr.RetryDelay() != 0 || nilErr.Error() == "" {
		t.Fatalf("unexpected nil HTTPError behavior")
	}
}
