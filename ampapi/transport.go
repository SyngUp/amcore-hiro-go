package ampapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxCatalogResponseBytes  int64 = 64 << 20
	maxArtworkBytes          int64 = 64 << 20
	maxWebPlayerPageBytes    int64 = 16 << 20
	maxWebPlayerJSBytes      int64 = 64 << 20
	maxErrorBodyExcerptBytes int64 = 2048
	maxRedirects                   = 5
)

// DefaultAllowedAPIHosts are the Apple Music API hosts permitted to receive
// Authorization, Media-User-Token, Music-User-Token, and X-Apple-Music-User-Token.
var DefaultAllowedAPIHosts = []string{
	"amp-api.music.apple.com",
	"amp-api-edge.music.apple.com",
	"play.music.apple.com",
	"play.itunes.apple.com",
	"api.music.apple.com",
}

func apiHosts(extra []string) map[string]struct{} {
	hosts := make(map[string]struct{}, len(DefaultAllowedAPIHosts)+len(extra))
	for _, list := range [][]string{DefaultAllowedAPIHosts, extra} {
		for _, h := range list {
			if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
				hosts[h] = struct{}{}
			}
		}
	}
	return hosts
}

var sensitiveAuthHeaders = []string{
	"Authorization",
	"Media-User-Token",
	"Music-User-Token",
	"X-Apple-Music-User-Token",
}

var (
	// ErrRedirectLimit is returned when an HTTP request exceeds 5 redirects.
	ErrRedirectLimit = errors.New("ampapi: redirect limit exceeded")

	// ErrRedirectDisallowed is returned when a redirect violates HTTPS-only or
	// attempts to carry auth credentials off allowed Apple API hosts.
	ErrRedirectDisallowed = errors.New("ampapi: redirect blocked by security policy")

	// ErrDisallowedURL is returned when an authenticated request targets a
	// non-HTTPS scheme (unless AllowInsecureHTTP is enabled) or a host outside
	// the configured AllowedAPIHosts allowlist.
	ErrDisallowedURL = errors.New("ampapi: request URL blocked by security policy")
)

func validateAuthURL(u *url.URL, allowedHosts map[string]struct{}, allowInsecureHTTP bool) error {
	if u == nil {
		return fmt.Errorf("%w: nil URL", ErrDisallowedURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if !allowInsecureHTTP {
		if scheme != "https" {
			return fmt.Errorf("%w: non-HTTPS scheme %q", ErrDisallowedURL, u.Scheme)
		}
	} else if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q", ErrDisallowedURL, u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrDisallowedURL)
	}
	if _, ok := allowedHosts[host]; !ok {
		return fmt.Errorf("%w: refusing to send credentials to host %q", ErrDisallowedURL, host)
	}
	return nil
}

func sensitiveAuthHeader(name string) bool {
	for _, k := range sensitiveAuthHeaders {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func hasSensitiveAuth(h http.Header) bool {
	for name, values := range h {
		if !sensitiveAuthHeader(name) {
			continue
		}
		for _, v := range values {
			if v != "" {
				return true
			}
		}
	}
	return false
}

func stripSensitiveAuth(h http.Header) {
	for name := range h {
		if sensitiveAuthHeader(name) {
			delete(h, name)
		}
	}
}

type redirectPolicy struct {
	allowedHosts       map[string]struct{}
	allowInsecureHTTP  bool
	allowAnonymousHTTP bool
	restoreAuth        bool
}

var appleRedirects = redirectPolicy{allowedHosts: apiHosts(nil), allowAnonymousHTTP: true}

// CheckAppleRedirect is an http.Client.CheckRedirect guard for mixed Apple
// API and public artwork traffic. Anonymous redirects may use HTTP or HTTPS
// on any host. Apple credentials require HTTPS and a default API host; this
// guard never restores headers that net/http removed. NewClient additionally
// restricts anonymous redirects and manages its own trusted API endpoints.
func CheckAppleRedirect(req *http.Request, via []*http.Request) error {
	return appleRedirects.check(req, via)
}

func makeCheckRedirect(allowedHosts map[string]struct{}, allowInsecureHTTP bool) func(req *http.Request, via []*http.Request) error {
	return redirectPolicy{
		allowedHosts:      allowedHosts,
		allowInsecureHTTP: allowInsecureHTTP,
		restoreAuth:       true,
	}.check
}

func (p redirectPolicy) check(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		stripSensitiveAuth(req.Header)
		return ErrRedirectLimit
	}
	if req.URL == nil {
		stripSensitiveAuth(req.Header)
		return ErrRedirectDisallowed
	}
	// net/http may already have removed Authorization from the new request.
	authed := hasSensitiveAuth(req.Header) || len(via) > 0 && hasSensitiveAuth(via[0].Header)
	allowHTTP := p.allowInsecureHTTP || !authed && p.allowAnonymousHTTP
	if !strings.EqualFold(req.URL.Scheme, "https") && !(allowHTTP && strings.EqualFold(req.URL.Scheme, "http")) {
		stripSensitiveAuth(req.Header)
		return fmt.Errorf("%w: unsupported redirect scheme %q", ErrRedirectDisallowed, req.URL.Scheme)
	}
	if !authed {
		stripSensitiveAuth(req.Header)
		return nil
	}
	host := strings.ToLower(req.URL.Hostname())
	if _, ok := p.allowedHosts[host]; !ok {
		stripSensitiveAuth(req.Header)
		return fmt.Errorf("%w: refusing to forward credentials to host %q", ErrRedirectDisallowed, host)
	}
	if p.restoreAuth && len(via) > 0 && validateAuthURL(via[0].URL, p.allowedHosts, p.allowInsecureHTTP) == nil {
		for _, k := range sensitiveAuthHeaders {
			if v := via[0].Header.Get(k); v != "" && req.Header.Get(k) == "" {
				req.Header.Set(k, v)
			}
		}
	}
	return nil
}

// RequestError represents a non-2xx HTTP response from an Apple Music endpoint.
type RequestError struct {
	StatusCode int
	Status     string
	Path       string
	Body       string
	Detail     string
	Title      string
	Code       string
	RetryAfter time.Duration
}

// As allows errors.As to match both RequestError and *RequestError regardless
// of whether a value or pointer was returned.
func (e RequestError) As(target any) bool {
	switch t := target.(type) {
	case *RequestError:
		if t == nil {
			return false
		}
		*t = e
		return true
	case **RequestError:
		if t == nil {
			return false
		}
		cp := e
		*t = &cp
		return true
	default:
		return false
	}
}

func (e RequestError) Error() string {
	resType, id, sf := parseCatalogPath(e.Path)
	st := e.statusText()
	suffix := ""
	if msg := firstNonEmpty(e.Detail, e.Title); msg != "" {
		suffix = ": " + msg
	}
	switch {
	case id != "" && e.StatusCode == http.StatusNotFound:
		return fmt.Sprintf("Apple Music has no %s %s in storefront %s (%d)%s", singularCatalogType(resType), id, sf, e.StatusCode, suffix)
	case id != "":
		return fmt.Sprintf("Apple Music request for %s %s in storefront %s failed: %s%s", singularCatalogType(resType), id, sf, st, suffix)
	case sf != "":
		return fmt.Sprintf("Apple Music catalog %s request in storefront %s failed: %s%s", resType, sf, st, suffix)
	case e.Path != "":
		return fmt.Sprintf("Apple Music request %s failed: %s%s", e.Path, st, suffix)
	default:
		return fmt.Sprintf("Apple Music request failed: %s%s", st, suffix)
	}
}

// NotFound reports whether Apple returned HTTP 404.
func (e RequestError) NotFound() bool { return e.StatusCode == http.StatusNotFound }

// RateLimited reports whether Apple returned HTTP 429 Too Many Requests.
func (e RequestError) RateLimited() bool { return e.StatusCode == http.StatusTooManyRequests }

// UserTokenRejected reports whether Apple rejected credentials with HTTP 401 or 403.
func (e RequestError) UserTokenRejected() bool {
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
}

// NonRetryable reports whether the status code is a deterministic client error
// (4xx other than 408 Request Timeout and 429 Too Many Requests).
func (e RequestError) NonRetryable() bool {
	return e.StatusCode >= 400 && e.StatusCode < 500 &&
		e.StatusCode != http.StatusRequestTimeout &&
		e.StatusCode != http.StatusTooManyRequests
}

// RetryDelay exposes Apple's Retry-After duration when provided.
func (e RequestError) RetryDelay() time.Duration { return e.RetryAfter }

// UpstreamBody returns the bounded raw response body excerpt for diagnostics.
func (e RequestError) UpstreamBody() string { return e.Body }

func (e RequestError) statusText() string {
	code := strconv.Itoa(e.StatusCode)
	if strings.HasPrefix(e.Status, code) {
		return e.Status
	}
	if text := http.StatusText(e.StatusCode); text != "" {
		return code + " " + text
	}
	return code
}

// NonRetryableError is a deterministic sentinel error implementing NonRetryable().
type NonRetryableError string

func (e NonRetryableError) Error() string    { return string(e) }
func (NonRetryableError) NonRetryable() bool { return true }

// IsNotFound reports whether err (or a wrapped error) is an Apple 404 response.
func IsNotFound(err error) bool {
	var marker interface{ NotFound() bool }
	return errors.As(err, &marker) && marker.NotFound()
}

// IsRateLimited reports whether err (or a wrapped error) is an HTTP 429
// Too Many Requests response, returning its Retry-After delay when known.
func IsRateLimited(err error) (time.Duration, bool) {
	var re RequestError
	if errors.As(err, &re) && re.RateLimited() {
		return re.RetryAfter, true
	}
	var marker interface{ RateLimited() bool }
	if errors.As(err, &marker) && marker.RateLimited() {
		var delayed interface{ RetryDelay() time.Duration }
		if errors.As(err, &delayed) {
			return delayed.RetryDelay(), true
		}
		return 0, true
	}
	return 0, false
}

// IsUserTokenRejected reports whether err (or a wrapped error) indicates Apple
// rejected the caller's media-user-token (HTTP 401/403 or webPlayback failureType 2002).
func IsUserTokenRejected(err error) bool {
	var marker interface{ UserTokenRejected() bool }
	return errors.As(err, &marker) && marker.UserTokenRejected()
}

// IsRegionUnavailable reports whether err indicates a track is unavailable or
// withdrawn in the account's region (webPlayback failureType 3076 or 3077).
func IsRegionUnavailable(err error) bool {
	var marker interface{ UnavailableInRegion() bool }
	return errors.As(err, &marker) && marker.UnavailableInRegion()
}

var catalogTypeSingular = map[string]string{
	"albums": "album", "songs": "song", "artists": "artist",
	"playlists": "playlist", "stations": "station", "music-videos": "music video",
	"curators": "curator", "apple-curators": "curator", "genres": "genre",
	"activities": "activity",
}

func singularCatalogType(t string) string {
	if s, ok := catalogTypeSingular[t]; ok {
		return s
	}
	return t
}

func parseCatalogPath(path string) (resType, id, storefront string) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 4 || segs[0] != "v1" || segs[1] != "catalog" {
		return "", "", ""
	}
	resType, storefront = segs[3], segs[2]
	if len(segs) > 4 {
		id = segs[4]
	}
	return resType, id, storefront
}

func parseRetryAfterHeader(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		return 0
	}
	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

// ReadLimited reads up to limit bytes from r, failing if the stream exceeds limit.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("ampapi: upstream response exceeded limit of %d bytes", limit)
	}
	return raw, nil
}

func newRequestError(resp *http.Response, body []byte) *RequestError {
	reqPath := ""
	if resp.Request != nil && resp.Request.URL != nil {
		reqPath = resp.Request.URL.Path
	}
	trimmed := strings.TrimSpace(string(body))
	re := &RequestError{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Path:       reqPath,
		Body:       trimmed,
		RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
	}
	if len(body) > 0 {
		var apiErr struct {
			Errors []struct {
				Detail string          `json:"detail"`
				Title  string          `json:"title"`
				Code   json.RawMessage `json:"code"`
				Status json.RawMessage `json:"status"`
			} `json:"errors"`
		}
		if json.Unmarshal(body, &apiErr) == nil && len(apiErr.Errors) > 0 {
			first := apiErr.Errors[0]
			re.Detail = strings.TrimSpace(first.Detail)
			re.Title = strings.TrimSpace(first.Title)
			re.Code = strings.Trim(strings.TrimSpace(string(first.Code)), `"`)
			if re.Code == "null" {
				re.Code = ""
			}
		}
	}
	return re
}
