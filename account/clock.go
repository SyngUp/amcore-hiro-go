package account

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	clockAuthoritativeHosts = map[string]struct{}{
		"play.itunes.apple.com": {},
		"buy.itunes.apple.com":  {},
		"init.itunes.apple.com": {},
		"auth.itunes.apple.com": {},
		"gsa.apple.com":         {},
		"gsas.apple.com":        {},
		"gsd.apple.com":         {},
		"idmsa.apple.com":       {},
		"setup.icloud.com":      {},
	}
	clockAuthoritativeHostRe = regexp.MustCompile(`(?i)^p\d+-(?:buy|play|auth)\.itunes\.apple\.com$`)
)

// IsClockAuthoritativeResponse reports whether rawURL and its HTTP response
// headers represent a non-cached Apple store/auth endpoint safe for OTP clock
// synchronization. Stale CDN/cached responses (Age > 0 or X-Cache* containing
// "hit") and non-store/auth hosts are rejected so cached Date headers never
// poison the OTP clock offset.
func IsClockAuthoritativeResponse(rawURL string, hdr http.Header) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	if _, ok := clockAuthoritativeHosts[host]; !ok && !clockAuthoritativeHostRe.MatchString(host) {
		return false
	}
	if hdr == nil {
		return true
	}
	for _, rawVal := range hdr.Values("Age") {
		if f, err := strconv.ParseFloat(strings.TrimSpace(rawVal), 64); err == nil && f > 0 {
			return false
		}
	}
	for _, key := range []string{"X-Cache", "X-Cache-Lookup"} {
		for _, rawVal := range hdr.Values(key) {
			if strings.Contains(strings.ToLower(rawVal), "hit") {
				return false
			}
		}
	}
	return true
}
