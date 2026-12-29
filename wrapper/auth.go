package wrapper

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrUnauthorized indicates that the remote wrapper gateway or reverse proxy
// rejected the API key (HTTP 401 with WWW-Authenticate: Bearer or without a
// wrapper JSON envelope). It is non-retryable.
var ErrUnauthorized error = unauthorizedError{}

type unauthorizedError struct{}

func (unauthorizedError) Error() string {
	return "the remote wrapper refused the API key (HTTP 401); check wrapper token"
}

// NonRetryable reports true so retry loops stop immediately on auth failure.
func (unauthorizedError) NonRetryable() bool { return true }

// NormalizeAddress completes a user-typed wrapper address: adds http:// when
// no scheme is present and strips trailing slashes.
func NormalizeAddress(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if s != "" && !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return s
}

// SplitAddressToken parses raw (after [NormalizeAddress]) and extracts any
// embedded API key from URL userinfo (such as "https://<key>@wrapper.example.com"),
// returning a clean base URL without userinfo and the extracted token.
func SplitAddressToken(raw string) (cleanAddr string, embeddedToken string) {
	norm := NormalizeAddress(raw)
	if norm == "" {
		return "", ""
	}
	u, err := url.Parse(norm)
	if err != nil || u.User == nil {
		return norm, ""
	}
	tok := strings.TrimSpace(u.User.Username())
	if tok == "" {
		if pw, ok := u.User.Password(); ok {
			tok = strings.TrimSpace(pw)
		}
	}
	u.User = nil
	return strings.TrimRight(u.String(), "/"), tok
}

// RedactAddress removes any embedded URL userinfo from raw so API keys never
// appear in logs or config responses.
func RedactAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	hasScheme := strings.Contains(raw, "://")
	hasNetPath := strings.HasPrefix(raw, "//")
	candidate := raw
	if !hasScheme && !hasNetPath {
		candidate = "http://" + raw
	}
	if u, err := url.Parse(candidate); err == nil {
		if u.User != nil {
			u.User = nil
			out := strings.TrimRight(u.String(), "/")
			if !hasScheme && !hasNetPath {
				out = strings.TrimPrefix(out, "http://")
			}
			return out
		}
		if hasScheme || hasNetPath {
			return raw
		}
		// Schemeless input parsed with no userinfo (e.g. "wrapper.lan:12340").
		if !strings.Contains(raw, "@") {
			return raw
		}
	}
	return redactMalformedAddress(raw)
}

func redactMalformedAddress(raw string) string {
	if !strings.Contains(raw, "@") {
		return raw
	}
	prefix := ""
	rest := raw
	if idx := strings.Index(raw, "://"); idx >= 0 && isValidSchemePrefix(raw[:idx]) {
		prefix = raw[:idx+3]
		rest = raw[idx+3:]
	} else if strings.HasPrefix(raw, "//") {
		prefix = "//"
		rest = raw[2:]
	}
	authEnd := strings.IndexAny(rest, "/?#")
	auth := rest
	tail := ""
	if authEnd >= 0 {
		auth = rest[:authEnd]
		tail = rest[authEnd:]
	}
	if at := strings.LastIndex(auth, "@"); at >= 0 {
		return strings.TrimRight(prefix+auth[at+1:]+tail, "/")
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		return strings.TrimRight(prefix+rest[at+1:], "/")
	}
	return "<redacted>"
}

func isValidSchemePrefix(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(a.Scheme)
	schemeB := strings.ToLower(b.Scheme)
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(a.Hostname())
	hostB := strings.ToLower(b.Hostname())
	if hostA == "" || hostA != hostB {
		return false
	}
	return effectivePort(schemeA, a.Port()) == effectivePort(schemeB, b.Port())
}

type tokenTransport struct {
	origin *url.URL
	token  func() string
	next   http.RoundTripper
}

func (t tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.origin != nil && !sameOrigin(t.origin, req.URL) {
		if req.Header.Get("Authorization") != "" {
			req = req.Clone(req.Context())
			req.Header.Del("Authorization")
		}
	} else if t.token != nil {
		if token := strings.TrimSpace(t.token()); token != "" {
			req = req.Clone(req.Context())
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	bearer := strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("WWW-Authenticate"))), "bearer")
	var env envelope
	if !bearer && json.Unmarshal(raw, &env) == nil && env.Msg != "" {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return resp, nil
	}
	return nil, ErrUnauthorized
}
