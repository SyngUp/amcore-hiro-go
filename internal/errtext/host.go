package errtext

import (
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// RedactURLHost returns the canonical lowercase hostname extracted from rawURL
// without scheme, userinfo, port, path, query string, or fragment.
// It returns "" when no valid hostname can be extracted, never echoing rawURL.
func RedactURLHost(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return ""
	}

	var (
		hasSchemeOrNetPath bool
		candidate          string
	)
	switch {
	case strings.Contains(s, "://"):
		idx := strings.Index(s, "://")
		rest := s[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			s = s[:idx+3+slash]
		}
		hasSchemeOrNetPath = true
		candidate = s
	case strings.HasPrefix(s, "//"):
		rest := s[2:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			s = s[:2+slash]
		}
		hasSchemeOrNetPath = true
		candidate = s
	case strings.HasPrefix(s, "/"):
		return ""
	default:
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			s = s[:slash]
		}
		candidate = "http://" + s
	}

	u, err := url.Parse(candidate)
	if err != nil || u == nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if !isSafeHost(host) {
		return ""
	}
	if !hasSchemeOrNetPath && host != "localhost" && !strings.ContainsAny(host, ".:") {
		return ""
	}
	return host
}

func isSafeHost(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == ':') {
			return false
		}
	}
	return true
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date).
func ParseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		const maxSecs = math.MaxInt64 / int64(time.Second)
		if secs > maxSecs {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}
