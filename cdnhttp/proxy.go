package cdnhttp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
)

const (
	defaultProxyTimeout               = 30 * time.Second
	defaultProxyDialTimeout           = 30 * time.Second
	defaultProxyTLSHandshakeTimeout   = 15 * time.Second
	defaultProxyResponseHeaderTimeout = 30 * time.Second
)

const proxyURLHint = "proxy must be an http://, https://, socks5://, or socks5h:// URL with a host, for example socks5://127.0.0.1:40000"

type proxyContextKey struct{}

// ProxyOptions configures [NewProxyTransport] and [NewProxyHTTPClient].
type ProxyOptions struct {
	// MaxParallel sizes the idle connection pools (<= 0 defaults to 1).
	MaxParallel int
	// Timeout sets http.Client.Timeout for [NewProxyHTTPClient] (<= 0 defaults
	// to 30s; negative disables Client.Timeout).
	Timeout time.Duration
	// DialTimeout bounds TCP dials (<= 0 defaults to 30s).
	DialTimeout time.Duration
	// TLSHandshakeTimeout bounds TLS handshakes (<= 0 defaults to 15s).
	TLSHandshakeTimeout time.Duration
	// ResponseHeaderTimeout bounds waiting for response headers (<= 0 defaults to 30s).
	ResponseHeaderTimeout time.Duration
	// DisableAppleGSARoots disables scoping embedded Apple Root CAs to
	// [account.IsAppleGSAHost] hosts. When false (default), Apple's private
	// Root CAs are trusted strictly on GSA/GSD provisioning hosts.
	DisableAppleGSARoots bool
	// BaseTransport optionally provides a base *http.Transport to clone instead
	// of http.DefaultTransport.
	BaseTransport *http.Transport
}

// ParseProxyURL validates and parses a proxy URL string. Empty input returns
// (nil, nil), which leaves transports on http.ProxyFromEnvironment. Validation
// errors never echo the input so embedded proxy credentials cannot leak.
func ParseProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, errors.New(proxyURLHint)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New(proxyURLHint)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New(proxyURLHint)
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New(proxyURLHint)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New(proxyURLHint)
		}
	}
	u.Scheme = scheme
	u.Path = ""
	return u, nil
}

// RedactProxyURL hides any password embedded in raw with "..." while leaving
// unauthenticated proxy URLs intact.
func RedactProxyURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(raw, "@") {
			return "..."
		}
		return raw
	}
	if u.User == nil {
		return raw
	}
	if _, hasPass := u.User.Password(); !hasPass {
		return raw
	}
	cp := *u
	user := u.User.Username()
	cp.User = nil
	rest := strings.TrimPrefix(cp.String(), cp.Scheme+"://")
	return fmt.Sprintf("%s://%s:...@%s", cp.Scheme, url.User(user).String(), rest)
}

// ProxyTransport wraps an *http.Transport so proxy configuration can change at
// runtime without rebuilding clients. When the proxy URL changes, idle
// connections are automatically evicted. Embedded Apple Root CAs are scoped
// strictly to Apple GSA hosts ([account.IsAppleGSAHost]) via a dedicated
// gsaTransport rather than broadening root trust globally.
type ProxyTransport struct {
	transport    *http.Transport
	gsaTransport *http.Transport
	borrowed     http.RoundTripper
	proxyURL     func() string

	mu       sync.Mutex
	inited   bool
	lastRaw  string
	parsed   *url.URL
	parseErr error
}

// NewProxyTransport creates a hot-swappable [ProxyTransport]. If the default
// transport is wrapped, provide BaseTransport to configure proxies or TLS.
func NewProxyTransport(proxyURL func() string, opts ProxyOptions) *ProxyTransport {
	maxPar := opts.MaxParallel
	if maxPar <= 0 {
		maxPar = 1
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultProxyDialTimeout
	}
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = defaultProxyTLSHandshakeTimeout
	}
	headerTimeout := opts.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = defaultProxyResponseHeaderTimeout
	}

	var transport *http.Transport
	if opts.BaseTransport != nil {
		transport = opts.BaseTransport.Clone()
	} else {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return &ProxyTransport{borrowed: http.DefaultTransport, proxyURL: proxyURL}
		}
		dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
		transport = base.Clone()
		transport.DialContext = dialer.DialContext
		transport.TLSHandshakeTimeout = tlsTimeout
		transport.ResponseHeaderTimeout = headerTimeout
		transport.MaxIdleConns = max(64, maxPar*4)
		transport.MaxIdleConnsPerHost = max(16, maxPar*2)
		transport.IdleConnTimeout = 90 * time.Second
		transport.ForceAttemptHTTP2 = true
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	var gsaTransport *http.Transport
	if !opts.DisableAppleGSARoots {
		gsaTransport = transport.Clone()
		baseTLS := gsaTransport.TLSClientConfig
		if baseTLS == nil {
			baseTLS = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		gsaTransport.TLSClientConfig = account.WithAppleRootCAs(baseTLS)
	}

	return newProxyTransportWith(transport, gsaTransport, proxyURL)
}

func newProxyTransportWith(base, gsa *http.Transport, proxyURL func() string) *ProxyTransport {
	pt := &ProxyTransport{
		transport:    base,
		gsaTransport: gsa,
		proxyURL:     proxyURL,
	}
	if base != nil {
		base.Proxy = pt.proxyForRequest
	}
	if gsa != nil {
		gsa.Proxy = pt.proxyForRequest
	}
	return pt
}

// NewProxyHTTPClient builds an *http.Client backed by [ProxyTransport].
func NewProxyHTTPClient(proxyURL func() string, opts ProxyOptions) *http.Client {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultProxyTimeout
	} else if timeout < 0 {
		timeout = 0
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: NewProxyTransport(proxyURL, opts),
	}
}

func (pt *ProxyTransport) transportForRequest(req *http.Request) *http.Transport {
	if pt.gsaTransport != nil && req != nil && req.URL != nil && account.IsAppleGSAHost(req.URL.Hostname()) {
		return pt.gsaTransport
	}
	return pt.transport
}

// CloseIdleConnections closes idle connections on both the standard and GSA
// transports.
func (pt *ProxyTransport) CloseIdleConnections() {
	if pt.transport != nil {
		pt.transport.CloseIdleConnections()
	}
	if pt.gsaTransport != nil {
		pt.gsaTransport.CloseIdleConnections()
	}
}

// RoundTrip executes req through the active proxy configuration, routing
// [account.IsAppleGSAHost] requests through the GSA-scoped transport and
// redacting any proxy credentials from transport errors.
func (pt *ProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxy, err := pt.syncProxy()
	if err != nil {
		return nil, err
	}
	if pt.transport == nil {
		return roundTripBorrowed(pt.borrowed, req, proxy)
	}
	if proxy != nil {
		req = req.WithContext(context.WithValue(req.Context(), proxyContextKey{}, proxy))
	}
	resp, err := pt.transportForRequest(req).RoundTrip(req)
	if err != nil {
		return nil, sanitizeProxyErrorWithURL(err, proxy)
	}
	return resp, nil
}

// An opaque transport may enforce the host's network policy. Never bypass it
// with a fresh dialer or silently ignore explicit routing requirements.
func roundTripBorrowed(rt http.RoundTripper, req *http.Request, proxy *url.URL) (*http.Response, error) {
	if rt == nil || proxy != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("cdnhttp: custom routing requires BaseTransport when http.DefaultTransport is wrapped")
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, SanitizeProxyError(err)
	}
	return resp, nil
}

func (pt *ProxyTransport) syncProxy() (*url.URL, error) {
	var raw string
	if pt.proxyURL != nil {
		raw = pt.proxyURL()
	}
	pt.mu.Lock()
	changed := pt.inited && raw != pt.lastRaw
	if !pt.inited || raw != pt.lastRaw {
		pt.parsed, pt.parseErr = ParseProxyURL(raw)
		pt.lastRaw = raw
		pt.inited = true
	}
	parsed, parseErr := pt.parsed, pt.parseErr
	pt.mu.Unlock()
	if changed {
		pt.CloseIdleConnections()
	}
	return parsed, parseErr
}

func (pt *ProxyTransport) proxyForRequest(req *http.Request) (*url.URL, error) {
	if req != nil {
		if proxy, ok := req.Context().Value(proxyContextKey{}).(*url.URL); ok && proxy != nil {
			return proxy, nil
		}
	}
	return http.ProxyFromEnvironment(req)
}

type redactedProxyError struct {
	msg   string
	cause error
}

func (e redactedProxyError) Error() string { return e.msg }
func (e redactedProxyError) Unwrap() error { return e.cause }

// SanitizeProxyError strips embedded proxy passwords (plaintext, QueryEscape,
// and PathEscape forms) from err's error message while preserving the full
// underlying Unwrap() error chain for errors.Is and errors.As.
func SanitizeProxyError(err error) error {
	return sanitizeProxyErrorWithURL(err, nil)
}

// sanitizeProxyErrorWithURL strips passwords from proxy (if non-nil) as well as
// any credentials embedded inside scheme://user:pass@ URLs in err.Error(),
// preserving the Unwrap() chain.
func sanitizeProxyErrorWithURL(err error, proxy *url.URL) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	var secrets []string
	addSecretVariants := func(pass string) {
		if pass == "" {
			return
		}
		for _, s := range []string{pass, url.QueryEscape(pass), url.PathEscape(pass)} {
			if s != "" && !slices.Contains(secrets, s) {
				secrets = append(secrets, s)
			}
		}
	}

	if proxy != nil && proxy.User != nil {
		if pass, ok := proxy.User.Password(); ok && pass != "" {
			addSecretVariants(pass)
		}
	}

	// Also inspect any *url.Error in the error chain.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil && urlErr.URL != "" {
		if u, perr := url.Parse(urlErr.URL); perr == nil && u.User != nil {
			if pass, ok := u.User.Password(); ok && pass != "" {
				addSecretVariants(pass)
			}
		}
	}

	// Scan msg for any embedded "://user:pass@" credential substrings.
	for _, rawPass := range extractEmbeddedURLPasswords(msg) {
		addSecretVariants(rawPass)
		if dec, decErr := url.PathUnescape(rawPass); decErr == nil && dec != "" {
			addSecretVariants(dec)
		}
		if dec, decErr := url.QueryUnescape(rawPass); decErr == nil && dec != "" {
			addSecretVariants(dec)
		}
	}

	if len(secrets) == 0 {
		return err
	}
	// Replace longer encoded variants before shorter substrings so an escaped
	// secret is replaced cleanly in full.
	slices.SortFunc(secrets, func(a, b string) int {
		return len(b) - len(a)
	})

	redacted := msg
	for _, secret := range secrets {
		if strings.Contains(redacted, secret) {
			redacted = strings.ReplaceAll(redacted, secret, "...")
		}
	}
	if redacted == msg {
		return err
	}
	return redactedProxyError{msg: redacted, cause: err}
}

func extractEmbeddedURLPasswords(s string) []string {
	var out []string
	idx := 0
	for idx < len(s) {
		sep := strings.Index(s[idx:], "://")
		if sep < 0 {
			break
		}
		authorityStart := idx + sep + 3
		// Authority runs until whitespace, quote, slash, or closing delimiter.
		authorityEnd := authorityStart
		for authorityEnd < len(s) {
			c := s[authorityEnd]
			if c <= ' ' || c == '"' || c == '\'' || c == '/' || c == '?' || c == '#' || c == ')' || c == ']' || c == '>' {
				break
			}
			authorityEnd++
		}
		authority := s[authorityStart:authorityEnd]
		if at := strings.LastIndexByte(authority, '@'); at > 0 {
			userinfo := authority[:at]
			if colon := strings.IndexByte(userinfo, ':'); colon >= 0 && colon+1 < len(userinfo) {
				pass := userinfo[colon+1:]
				if pass != "" && pass != "..." {
					out = append(out, pass)
				}
			}
		}
		idx = authorityEnd
	}
	return out
}
