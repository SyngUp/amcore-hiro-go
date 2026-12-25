package wrapper

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

var (
	ipv4Loopback = netip.MustParseAddr("127.0.0.1")
	ipv6Loopback = netip.MustParseAddr("::1")

	blockedIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
		netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 shared address space (CGNAT)
		netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1
		netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2
		netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3
		netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 reserved & limited broadcast
	}

	blockedIPv6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("::/96"),           // Deprecated IPv4-compatible IPv6
		netip.MustParsePrefix("::ffff:0:0:0/96"), // RFC 2765 IPv4-translated (SIIT)
		netip.MustParsePrefix("64:ff9b::/96"),    // RFC 6052 NAT64 well-known prefix
		netip.MustParsePrefix("64:ff9b:1::/48"),  // RFC 8215 NAT64 local-use prefix
		netip.MustParsePrefix("100::/64"),        // RFC 6666 discard-only
		netip.MustParsePrefix("2001::/32"),       // RFC 4380 Teredo
		netip.MustParsePrefix("2001:2::/48"),     // RFC 5180 benchmarking
		netip.MustParsePrefix("2001:10::/28"),    // RFC 4843 ORCHID
		netip.MustParsePrefix("2001:20::/28"),    // RFC 7343 ORCHIDv2
		netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 documentation
		netip.MustParsePrefix("2002::/16"),       // RFC 3056 6to4
		netip.MustParsePrefix("fec0::/10"),       // RFC 3879 deprecated site-local
	}

	blockedInternalHostSuffixes = []string{
		"local",
		"internal",
		"localdomain",
		"home.arpa",
		"metadata.goog",
	}
)

func (c *Client) allowLoopbackReturnedURLs() bool {
	if c == nil || c.base == nil {
		return false
	}
	return isLoopbackConnectHost(c.base.Hostname())
}

// validateReturnedURL validates a media, playlist, artwork, or FairPlay key URL
// returned by (or forwarded for) a remote wrapper server.
//
// Security contract:
//   - Only http:// and https:// URLs with a non-empty host are accepted.
//   - Embedded URL credentials (user:pass@), control characters, whitespace,
//     and authority backslashes are rejected.
//   - Private, link-local, cloud-metadata, CGNAT, unspecified, multicast,
//     IPv4-mapped/transition IPv6, non-canonical numeric IPv4, internal/mDNS,
//     and single-label hosts are always rejected.
//   - Explicit loopback hosts (127.0.0.1, ::1, localhost) are rejected unless
//     allowLoopback is true (when the wrapper Client itself targets a loopback
//     server, such as httptest.Server in tests).
func validateReturnedURL(raw string, allowLoopback bool) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return errors.New("empty URL")
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b == 0x7f {
			return errors.New("control character or whitespace in URL")
		}
	}

	schemeEnd := strings.Index(s, "://")
	if schemeEnd <= 0 {
		return errors.New("missing http:// or https:// scheme")
	}
	rest := s[schemeEnd+3:]
	authority := rest
	if authEnd := strings.IndexAny(rest, "/?#"); authEnd >= 0 {
		authority = rest[:authEnd]
	}
	if strings.ContainsAny(authority, "\\%") {
		return errors.New("backslash or percent-encoding in URL authority is not allowed")
	}

	u, err := url.Parse(s)
	if err != nil {
		return errors.New("malformed URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Opaque != "" {
		return errors.New("opaque URL is not allowed")
	}
	if u.User != nil {
		return errors.New("embedded credentials are not allowed")
	}
	if u.Host == "" {
		return errors.New("missing host")
	}
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("empty port is not allowed")
	}
	if port := u.Port(); port != "" {
		p, perr := strconv.ParseUint(port, 10, 16)
		if perr != nil || p == 0 {
			return errors.New("invalid port")
		}
	}

	host := u.Hostname()
	if host == "" {
		return errors.New("missing host")
	}
	for i := 0; i < len(host); i++ {
		b := host[i]
		if b < 0x21 || b > 0x7e || b == '/' || b == '\\' || b == '@' || b == '%' {
			return errors.New("invalid host characters")
		}
	}

	lowerHost := strings.ToLower(host)
	normHost := strings.TrimRight(lowerHost, ".")
	if normHost == "" || strings.HasPrefix(normHost, ".") || strings.Contains(normHost, "..") {
		return errors.New("malformed host")
	}

	if addr, perr := netip.ParseAddr(normHost); perr == nil {
		if lowerHost != normHost {
			return errors.New("trailing dot on IP literal is not allowed")
		}
		return validateReturnedIP(addr, allowLoopback)
	}
	if strings.Contains(normHost, ":") {
		return errors.New("malformed IPv6 host")
	}
	if isLegacyNumericIPv4Host(normHost) {
		return errors.New("non-canonical numeric IPv4 host is not allowed")
	}
	return validateReturnedHostname(lowerHost, normHost, allowLoopback)
}

func validateReturnedIP(addr netip.Addr, allowLoopback bool) error {
	if !addr.IsValid() || addr.Zone() != "" {
		return errors.New("invalid IP address")
	}
	if addr.Is4In6() {
		return errors.New("IPv4-mapped IPv6 address is not allowed")
	}
	if addr.IsLoopback() {
		if allowLoopback && (addr == ipv4Loopback || addr == ipv6Loopback) {
			return nil
		}
		return errors.New("loopback IP address is not allowed")
	}
	if !addr.IsGlobalUnicast() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return errors.New("non-public IP address is not allowed")
	}
	if addr.Is4() {
		for _, pfx := range blockedIPv4Prefixes {
			if pfx.Contains(addr) {
				return errors.New("reserved or non-public IPv4 address is not allowed")
			}
		}
		return nil
	}
	for _, pfx := range blockedIPv6Prefixes {
		if pfx.Contains(addr) {
			return errors.New("reserved or non-public IPv6 address is not allowed")
		}
	}
	return nil
}

func validateReturnedHostname(lowerHost, normHost string, allowLoopback bool) error {
	if normHost == "localhost" {
		if allowLoopback && lowerHost == "localhost" {
			return nil
		}
		return errors.New("loopback host is not allowed")
	}
	if strings.HasSuffix(normHost, ".localhost") {
		return errors.New("loopback host is not allowed")
	}
	for _, suffix := range blockedInternalHostSuffixes {
		if normHost == suffix || strings.HasSuffix(normHost, "."+suffix) {
			return errors.New("private or internal host is not allowed")
		}
	}
	if !strings.Contains(normHost, ".") {
		return errors.New("single-label host is not allowed")
	}
	if !isValidReturnedDNSName(normHost) {
		return errors.New("invalid DNS hostname")
	}
	return nil
}

func isLegacyNumericIPv4Host(normHost string) bool {
	parts := strings.Split(normHost, ".")
	if len(parts) == 0 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if !isNumericIPv4Part(p) {
			return false
		}
	}
	return true
}

func isNumericIPv4Part(p string) bool {
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "0x") {
		if len(p) == 2 {
			return false
		}
		for i := 2; i < len(p); i++ {
			c := p[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}

func isValidReturnedDNSName(normHost string) bool {
	if len(normHost) == 0 || len(normHost) > 253 {
		return false
	}
	labels := strings.Split(normHost, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		first, last := label[0], label[len(label)-1]
		if !isASCIIAlphaNum(first) || !isASCIIAlphaNum(last) {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !isASCIIAlphaNum(c) && c != '-' && c != '_' {
				return false
			}
		}
	}
	// RFC 3696: the top-level label must not be all-numeric.
	tld := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(tld); i++ {
		if tld[i] < '0' || tld[i] > '9' {
			allDigits = false
			break
		}
	}
	return !allDigits
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}
