package ampapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/requesttrace"
	"github.com/SyngUp/amcore-hiro-go/internal/tokenctx"
)

const (
	minMediaUserTokenLen = 16
	maxMediaUserTokenLen = 4096
)

// ErrInvalidMediaUserToken indicates a value is not a syntactically valid
// Apple Music media-user-token. Returned errors never include the raw token.
var ErrInvalidMediaUserToken = errors.New("ampapi: invalid media-user-token")

// ValidateMediaUserToken verifies that token (after trimming surrounding
// whitespace) is 16..4096 bytes of base64/base64url characters. Returned errors
// never include the token value.
func ValidateMediaUserToken(token string) error {
	v := strings.TrimSpace(token)
	if len(v) < minMediaUserTokenLen || len(v) > maxMediaUserTokenLen {
		return fmt.Errorf("%w: length %d, want %d to %d", ErrInvalidMediaUserToken, len(v), minMediaUserTokenLen, maxMediaUserTokenLen)
	}
	for i := 0; i < len(v); i++ {
		if !isMediaUserTokenByte(v[i]) {
			return fmt.Errorf("%w: invalid character at byte %d", ErrInvalidMediaUserToken, i)
		}
	}
	return nil
}

func isMediaUserTokenByte(c byte) bool {
	return ('A' <= c && c <= 'Z') ||
		('a' <= c && c <= 'z') ||
		('0' <= c && c <= '9') ||
		c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
}

// ParseMediaUserToken extracts a media-user-token from a bare value, a quoted
// string, or a Cookie header / semicolon-separated cookie string containing
// "media-user-token=...". Percent-encoded characters (e.g. %2B, %2F, %3D) are
// decoded without turning literal '+' into space.
func ParseMediaUserToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	cookie := s
	if len(cookie) >= len("cookie:") && strings.EqualFold(cookie[:len("cookie:")], "cookie:") {
		cookie = strings.TrimSpace(cookie[len("cookie:"):])
	}
	if extracted, ok := extractCookieParam(cookie, "media-user-token"); ok {
		s = extracted
	}
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			s = strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}

func extractCookieParam(cookie, name string) (string, bool) {
	for _, part := range strings.Split(cookie, ";") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), name) {
			val := strings.TrimSpace(v)
			if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
				val = val[1 : len(val)-1]
			}
			if decoded, err := url.PathUnescape(val); err == nil {
				return strings.TrimSpace(decoded), true
			}
			return strings.TrimSpace(val), true
		}
	}
	return "", false
}

// RequestOptions configures an authenticated request executed by Client.DoRaw
// or Client.DoJSON.
type RequestOptions struct {
	// Method is the HTTP verb (GET, POST, PUT, PATCH, DELETE). Defaults to GET.
	Method string
	// PathOrURL is either a path relative to Client.APIBase (e.g. "/v1/me/library/songs")
	// or a full URL on an allowed Apple API host.
	PathOrURL string
	// Query appends/overrides query parameters on the resolved URL.
	Query url.Values
	// Body is an optional request body. []byte and json.RawMessage are sent as-is;
	// any other non-nil value is JSON-marshaled.
	Body any
	// MediaUserToken is the optional user token sent in UserTokenHeader
	// (defaulting to "Media-User-Token").
	MediaUserToken string
	// UserTokenHeader overrides the header carrying MediaUserToken (for example
	// "X-Apple-Music-User-Token" for webPlayback). Defaults to "Media-User-Token".
	UserTokenHeader string
	// OnUserTokenRejected is invoked at most once when Apple rejects
	// MediaUserToken with HTTP 401 or 403 (after developer token refresh).
	// Returning a non-empty replacement token retries the request once.
	OnUserTokenRejected func(ctx context.Context, rejected string) (string, error)
	// Headers specifies additional HTTP headers to include on the request.
	Headers http.Header
	// AllowAnonymousFallback retries the request once without MediaUserToken
	// when an authenticated call fails with HTTP 401 or 403 (after any
	// OnUserTokenRejected attempt).
	AllowAnonymousFallback bool
	// ReadOnlyPost permits a single 429 retry for a lookup implemented as
	// POST. Never enable it on a mutation. GET and HEAD retry by default.
	ReadOnlyPost bool
}

func (c *Client) resolveRequestURL(pathOrURL string, query url.Values) (string, error) {
	raw := strings.TrimSpace(pathOrURL)
	if raw == "" {
		return "", fmt.Errorf("%w: empty request URL", ErrDisallowedURL)
	}
	var full string
	switch {
	case strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://"):
		full = raw
	case strings.HasPrefix(raw, "//"):
		return "", fmt.Errorf("%w: scheme-relative URL %q", ErrDisallowedURL, raw)
	case strings.HasPrefix(raw, "/"):
		full = c.apiBase + raw
	default:
		full = c.apiBase + "/" + raw
	}
	u, err := url.Parse(full)
	if err != nil {
		return "", err
	}
	if err := validateAuthURL(u, c.allowedHosts, c.allowInsecureHTTP); err != nil {
		return "", err
	}
	if len(query) > 0 {
		q := u.Query()
		for k, vals := range query {
			if len(vals) == 0 {
				continue
			}
			q.Del(k)
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func marshalRequestBody(body any) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	switch v := body.(type) {
	case []byte:
		return v, nil
	case json.RawMessage:
		return []byte(v), nil
	default:
		return json.Marshal(body)
	}
}

type userRefreshKey struct{}
type refreshFunc = func(context.Context, string) (string, error)
type userRefresh func(string) (string, refreshFunc)

// WithUserTokenRefresh scopes renewal to requests already carrying this
// identity. It never authenticates anonymous requests. Paged operations can
// resume at the rejected page instead of repeating earlier requests or writes.
func WithUserTokenRefresh(ctx context.Context, token string, refresh func(context.Context) (string, error)) context.Context {
	var renewed atomic.Pointer[string]
	once := sync.OnceValues(func() (string, error) {
		next, err := refresh(tokenctx.WithRejection(ctx, token))
		next = strings.TrimSpace(next)
		if err == nil && next != "" {
			renewed.Store(&next)
		}
		return next, err
	})
	return context.WithValue(ctx, userRefreshKey{}, userRefresh(func(present string) (string, refreshFunc) {
		if present == "" || present != token {
			return present, nil
		}
		if next := renewed.Load(); next != nil {
			return *next, nil
		}
		return present, func(context.Context, string) (string, error) { return once() }
	}))
}

// DoRaw executes an authenticated Apple Music API request with host allowlist
// enforcement, redirect protection, rate limiting + 429 retry, automatic 401
// developer token refresh, optional 401/403 user token refresh callback, and
// optional anonymous fallback. Non-2xx responses return a structured *RequestError.
func (c *Client) DoRaw(ctx context.Context, opts RequestOptions) ([]byte, http.Header, error) {
	method := strings.ToUpper(strings.TrimSpace(opts.Method))
	if method == "" {
		method = http.MethodGet
	}
	targetURL, err := c.resolveRequestURL(opts.PathOrURL, opts.Query)
	if err != nil {
		return nil, nil, err
	}
	payload, err := marshalRequestBody(opts.Body)
	if err != nil {
		return nil, nil, err
	}
	userHdr := strings.TrimSpace(opts.UserTokenHeader)
	if userHdr == "" {
		userHdr = "Media-User-Token"
	}

	trace := requesttrace.From(ctx)
	var readyStart time.Time
	if trace != nil {
		readyStart = time.Now()
	}
	devToken, err := c.webToken.get(ctx)
	if trace != nil {
		trace.AddReady(time.Since(readyStart))
	}
	if err != nil {
		return nil, nil, err
	}
	userToken := opts.MediaUserToken
	if f, ok := ctx.Value(userRefreshKey{}).(userRefresh); ok && opts.OnUserTokenRejected == nil {
		userToken, opts.OnUserTokenRejected = f(userToken)
	}
	refreshedDev := false
	refreshedUser := false
	fellBackAnon := false
	activeURL := targetURL
	fallbackURL := ""
	onEdge := false
	if edgeURL, ok := c.edgeURLFor(method, targetURL, userToken); ok {
		activeURL = edgeURL
		fallbackURL = targetURL
		onEdge = true
	}

	send := func(reqURL, devTok, uTok string, allowRetry bool) (*http.Response, error) {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, reqURL, body)
		if err != nil {
			return nil, err
		}
		if payload != nil {
			buf := payload
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(buf)), nil
			}
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+devTok)
		if uTok != "" {
			req.Header.Set(userHdr, uTok)
		}
		req.Header.Set("Origin", c.webPlayerBase)
		req.Header.Set("Referer", c.webPlayerBase+"/")
		req.Header.Set("User-Agent", defaultUserAgent)
		req.Header.Set("Accept", "application/json")
		for k, vals := range opts.Headers {
			if len(vals) == 0 {
				continue
			}
			req.Header.Del(k)
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		retry := allowRetry && (method == http.MethodGet || method == http.MethodHead || method == http.MethodPost && opts.ReadOnlyPost)
		return c.gate.DoWithCooldown(ctx, c.http, req, true, c.retryDelay, retry)
	}

	switchToPrimary := func(reason string, status int) {
		c.logger.Debug("ampapi: edge request failed; falling back to primary",
			"reason", reason, "status", status)
		activeURL = fallbackURL
		fallbackURL = ""
		onEdge = false
	}

	for {
		resp, err := send(activeURL, devToken, userToken, !onEdge)
		if err != nil {
			if onEdge && ctx.Err() == nil {
				switchToPrimary("transport", 0)
				continue
			}
			return nil, nil, err
		}
		if onEdge && resp.StatusCode >= 300 {
			excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyExcerptBytes))
			_ = resp.Body.Close()
			if shouldFallbackFromEdge(resp.StatusCode, excerpt) {
				if resp.StatusCode == http.StatusTooManyRequests {
					delay := min(max(c.retryDelay(resp.Header), time.Second), MaxCooldown)
					c.edgeCooldownUntil.Store(time.Now().Add(delay).UnixNano())
				}
				switchToPrimary("status", resp.StatusCode)
				continue
			}
			resp.Body = io.NopCloser(bytes.NewReader(excerpt))
		}
		if resp.StatusCode == http.StatusUnauthorized && !refreshedDev {
			excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyExcerptBytes))
			_ = resp.Body.Close()
			refreshedDev = true
			mode := replaceRejected
			if userToken != "" {
				mode = recheckPair
			}
			freshDev, ferr := c.webToken.load(ctx, mode, devToken, 0)
			if ferr != nil {
				return nil, nil, ferr
			}
			if freshDev != devToken {
				devToken = freshDev
				continue
			}
			// The developer JWT was independently confirmed. Do not replay
			// the identical pair before trying the user-token recovery below.
			resp.Body = io.NopCloser(bytes.NewReader(excerpt))
		}
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && userToken != "" {
			if opts.OnUserTokenRejected != nil && !refreshedUser {
				excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyExcerptBytes))
				_ = resp.Body.Close()
				refreshedUser = true
				freshUser, uerr := opts.OnUserTokenRejected(ctx, userToken)
				if uerr != nil {
					return nil, nil, uerr
				}
				if strings.TrimSpace(freshUser) != "" && freshUser != userToken {
					userToken = freshUser
					continue
				}
				if opts.AllowAnonymousFallback && !fellBackAnon {
					fellBackAnon = true
					userToken = ""
					continue
				}
				return nil, resp.Header, newRequestError(resp, excerpt)
			}
			if opts.AllowAnonymousFallback && !fellBackAnon {
				_, _ = io.CopyN(io.Discard, resp.Body, maxErrorBodyExcerptBytes)
				_ = resp.Body.Close()
				fellBackAnon = true
				userToken = ""
				continue
			}
		}
		if resp.StatusCode >= 300 {
			excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyExcerptBytes))
			_ = resp.Body.Close()
			return nil, resp.Header, newRequestError(resp, excerpt)
		}
		if resp.StatusCode == http.StatusNoContent {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxCatalogResponseBytes))
			_ = resp.Body.Close()
			return nil, resp.Header, nil
		}
		raw, rerr := ReadLimited(resp.Body, maxCatalogResponseBytes)
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, resp.Header, rerr
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, resp.Header, nil
		}
		return raw, resp.Header, nil
	}
}

func (c *Client) edgeURLFor(method, targetURL, userToken string) (string, bool) {
	if c.edgeBase == "" || c.edgeBase == c.apiBase || userToken != "" {
		return "", false
	}
	if method != http.MethodGet && method != http.MethodHead {
		return "", false
	}
	if until := c.edgeCooldownUntil.Load(); until > 0 && time.Now().UnixNano() < until {
		return "", false
	}
	prefix := c.apiBase + "/"
	if !strings.HasPrefix(targetURL, prefix) {
		return "", false
	}
	rest := targetURL[len(c.apiBase):]
	path, _, _ := strings.Cut(rest, "?")
	if !isEdgeEligiblePath(path) {
		return "", false
	}
	return c.edgeBase + rest, true
}

func isEdgeEligiblePath(path string) bool {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 2 || segs[0] != "v1" {
		return false
	}
	switch segs[1] {
	case "editorial", "recommendations", "storefronts":
		return true
	case "catalog":
		if len(segs) < 4 {
			return false
		}
		// Keep lyrics on the primary host (user-scoped and faster on core origin).
		last := segs[len(segs)-1]
		if last == "lyrics" || last == "syllable-lyrics" {
			return false
		}
		// Keep exact /v1/catalog/{sf}/search on the primary host because
		// amp-api-edge omits results.*.next pagination links. Autocomplete
		// routes (/search/hints, /search/suggestions) remain edge-eligible.
		if len(segs) == 4 && segs[3] == "search" {
			return false
		}
		return true
	default:
		return false
	}
}

func shouldFallbackFromEdge(status int, body []byte) bool {
	switch {
	case status >= http.StatusInternalServerError:
		return true
	case status == http.StatusTooManyRequests,
		status == http.StatusRequestTimeout,
		status == http.StatusBadRequest,
		status == http.StatusUnauthorized,
		status == http.StatusForbidden:
		return true
	case status == http.StatusNotFound:
		return bytes.Contains(bytes.ToLower(body), []byte("no route matched"))
	default:
		return false
	}
}

// DoJSON executes DoRaw and unmarshals non-empty JSON responses into out.
// When out is nil or the server returns 204/202/empty body, out is untouched.
func (c *Client) DoJSON(ctx context.Context, opts RequestOptions, out any) error {
	raw, _, err := c.DoRaw(ctx, opts)
	if err != nil || out == nil || len(raw) == 0 {
		return err
	}
	return json.Unmarshal(raw, out)
}

// RequestTimings sums initial client readiness, admission waits (including
// cooldown) and HTTP time through response headers for paced requests.
// Concurrent work can overlap. Cache hits and other callers' shared work
// contribute no attempts.
type RequestTimings = requesttrace.Timings

// WithRequestTimings returns a context and a concurrency-safe snapshot
// function for a catalog operation. No URLs or headers are collected.
func WithRequestTimings(ctx context.Context) (context.Context, func() RequestTimings) {
	ctx, trace := requesttrace.Start(ctx)
	return ctx, trace.Snapshot
}
