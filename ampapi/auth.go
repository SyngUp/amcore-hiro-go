package ampapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultUserAgent       = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
	defaultTokenTTL        = 12 * time.Hour
	defaultTokenLeeway     = time.Hour
	tokenRefreshInterval   = time.Minute
	tokenRefreshLead       = 5 * time.Minute
	webPlayKidHeaderPrefix = "eyJ0eXAiOiJKV1QiLCJhbGciOiJFUzI1NiIsImtpZCI6IldlYlBsYXlLaWQifQ."
)

var (
	// Matches both /assets/index~<hash>.js and /assets/index-<hash>.js bundles.
	indexJSPattern = regexp.MustCompile(`/assets/index[~-][^"'\s]+\.js`)
	jwtPattern     = regexp.MustCompile(`eyJ[A-Za-z0-9_\-=]{10,}\.[A-Za-z0-9_\-=]+\.[A-Za-z0-9_\-=]+`)
	webBuildRe     = regexp.MustCompile(`"(\d+\.\d+\.\d+-external)"`)
)

// DeveloperTokenProvider optionally supplies a developer JWT (e.g. a signed
// MusicKit token or cached KV token) before falling back to scraping music.apple.com.
// Returning an empty token with nil error falls back to scraping.
type DeveloperTokenProvider func(ctx context.Context, forceRefresh bool) (token string, expiresAt time.Time, err error)

// ParseJWTExpiry decodes the numeric "exp" claim from a JWT without verifying
// its signature. Returns (time.Time{}, false) if the token is malformed or has no exp.
func ParseJWTExpiry(jwt string) (time.Time, bool) {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp == nil {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(*claims.Exp * 1000)), true
}

func jwtHasWebPlayKid(jwt string) bool {
	if strings.HasPrefix(jwt, webPlayKidHeaderPrefix) {
		return true
	}
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[0], "="))
	if err != nil {
		return false
	}
	var hdr struct {
		Kid string `json:"kid"`
	}
	return json.Unmarshal(raw, &hdr) == nil && hdr.Kid == "WebPlayKid"
}

// extractWebPlayerJWT prefers a JWT bearing kid="WebPlayKid" (Apple's web player
// token) and falls back to the first well-formed JWT in jsBody.
func extractWebPlayerJWT(jsBody string) string {
	all := jwtPattern.FindAllString(jsBody, -1)
	now := time.Now()
	var fallback string
	for _, candidate := range all {
		if exp, ok := ParseJWTExpiry(candidate); ok && !now.Before(exp) {
			continue
		}
		if jwtHasWebPlayKid(candidate) {
			return candidate
		}
		if fallback == "" {
			fallback = candidate
		}
	}
	return fallback
}

// Keep the refresh hint separate from the earliest expiry we can trust.
type webToken struct {
	value                string
	refreshAt, expiresAt time.Time
}

func newWebToken(now time.Time, value string, providerExp time.Time, ttl time.Duration) (webToken, error) {
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	hard := now.Add(ttl)
	jwt, _ := ParseJWTExpiry(value)
	for _, exp := range []time.Time{providerExp, jwt} {
		if !exp.IsZero() && exp.Before(hard) {
			hard = exp
		}
	}
	if value == "" || !hard.After(now) {
		return webToken{}, fmt.Errorf("ampapi: missing or expired developer token")
	}
	soft := now.Add(hard.Sub(now) / 2)
	if safe := jwt.Add(-defaultTokenLeeway); safe.After(now) && safe.Before(soft) {
		soft = safe
	}
	return webToken{value: value, refreshAt: soft, expiresAt: hard}, nil
}

type webTokenFlight struct {
	done     chan struct{}
	rejected string // set only if a rejection arrived after this fetch started
	err      error
}

// The caller starting a cold or forced lookup supplies its context. Other
// callers can leave the wait without blocking on a mutex held across I/O.
type tokenCache struct {
	fetch    func(context.Context, bool) (webToken, error)
	mu       sync.Mutex
	cached   webToken
	pending  *webTokenFlight
	retryAt  time.Time
	rejected string
}

func (t *tokenCache) current() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if time.Now().Before(t.cached.expiresAt) {
		return t.cached.value, true
	}
	return "", false
}

type tokenLookup uint8

const (
	readToken tokenLookup = iota
	replaceRejected
	recheckPair
	proactiveRefresh
)

func (t *tokenCache) get(ctx context.Context) (string, error) {
	return t.load(ctx, readToken, "", 0)
}

// A host can delegate its provider to another AMP client. The provider's
// boolean requests a fresh lookup for both revalidation and rejection. Keep
// a nested lookup from blacklisting a still-valid, unchanged JWT.
type revalidationKey struct{}

func (t *tokenCache) forceRefresh(ctx context.Context, rejected string) (string, error) {
	if ctx.Value(revalidationKey{}) != nil {
		return t.load(ctx, recheckPair, rejected, 0)
	}
	return t.load(ctx, replaceRejected, rejected, 0)
}

func (t *tokenCache) refreshIfExpiring(ctx context.Context, lead time.Duration) error {
	_, err := t.load(ctx, proactiveRefresh, "", lead)
	return err
}

func (t *tokenCache) load(ctx context.Context, mode tokenLookup, previous string, lead time.Duration) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		t.mu.Lock()
		now := time.Now()
		c := t.cached
		switch {
		case mode == proactiveRefresh:
			if c.value == "" || now.Add(lead).Before(c.refreshAt) || now.Before(t.retryAt) {
				t.mu.Unlock()
				return "", nil
			}
		case mode == replaceRejected && previous != "" && (c.value == previous || c.value == ""):
			// Record a concurrent rejection even if the old token has just
			// expired. A refresh started before the rejection may return it.
			if t.pending != nil && t.rejected != previous {
				t.pending.rejected = previous
			}
			t.rejected = previous
			t.cached = webToken{}
		case mode == recheckPair && previous == c.value:
			// A 401 with two credentials does not identify which failed.
		case now.Before(c.expiresAt):
			if mode == readToken && !now.Before(c.refreshAt) && !now.Before(t.retryAt) && t.pending == nil {
				f := &webTokenFlight{done: make(chan struct{})}
				t.pending = f
				bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				go func() {
					defer cancel()
					t.refresh(context.WithValue(bg, revalidationKey{}, true), f, true)
				}()
			}
			t.mu.Unlock()
			return c.value, nil
		}
		f := t.pending
		owner := f == nil
		if owner {
			f = &webTokenFlight{done: make(chan struct{})}
			t.pending = f
		}
		forceFetch := mode != readToken || t.rejected != ""
		t.mu.Unlock()
		if owner {
			fetchCtx := ctx
			if mode == recheckPair || mode == proactiveRefresh {
				fetchCtx = context.WithValue(ctx, revalidationKey{}, true)
			}
			t.refresh(fetchCtx, f, forceFetch)
		} else {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-f.done:
			}
		}
		if f.err != nil {
			if !owner && ctx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				continue
			}
			return "", f.err
		}
		// Recheck visibility in case this result has already been rejected.
		// Only an overlapping rejection can require another lookup.
		if mode == proactiveRefresh {
			return "", nil
		}
		if value, ok := t.current(); ok {
			return value, nil
		}
		if f.rejected == "" {
			return "", fmt.Errorf("ampapi: developer token no longer valid")
		}
	}
}

func (t *tokenCache) refresh(ctx context.Context, f *webTokenFlight, force bool) {
	c, err := t.fetch(ctx, force)
	if err == nil {
		err = ctx.Err()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = nil
	defer close(f.done)
	if err == nil && c.value == t.rejected && f.rejected == "" {
		err = errors.New("ampapi: developer token provider returned the rejected token")
	}
	if err != nil {
		f.err = err
		t.retryAt = time.Now().Add(10 * time.Second)
		return
	}
	if f.rejected != "" && f.rejected == c.value {
		return
	}
	t.cached = c
	t.retryAt = time.Time{}
	t.rejected = ""
}

func (c *Client) fetchWebToken(ctx context.Context, forceRefresh bool) (webToken, error) {
	if c.devTokenProvider != nil {
		tok, exp, err := c.devTokenProvider(ctx, forceRefresh)
		if err != nil {
			c.logger.Warn("developer token provider failed; falling back to web player scrape", "error", err)
		} else if tok = strings.TrimSpace(tok); tok != "" {
			return newWebToken(time.Now(), tok, exp, c.tokenTTL)
		}
	}
	return c.scrapeWebToken(ctx)
}

// The cached fields outlive the multi-megabyte script they came from.
func webPlayerFields(script string) (token, build string) {
	token = strings.Clone(extractWebPlayerJWT(script))
	if token != "" {
		if m := webBuildRe.FindStringSubmatch(script); len(m) == 2 {
			build = strings.Clone(m[1])
		}
	}
	return token, build
}

func (c *Client) scrapeWebToken(ctx context.Context) (webToken, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.webPlayerBase, nil)
	if err != nil {
		return webToken{}, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.doAppleRequest(ctx, req, false)
	if err != nil {
		return webToken{}, err
	}
	if resp.StatusCode >= 300 {
		resp.Body.Close()
		return webToken{}, fmt.Errorf("ampapi: fetch Apple Music web player failed: %s", resp.Status)
	}
	// With HTTP/2 the first required script can share the connection with
	// the tail of a large page. Only start a fully delimited first match;
	// all other paths and transports keep the sequential fallback.
	var firstPath string
	var firstBody []byte
	var firstErr error
	var page io.Reader = resp.Body
	var wg sync.WaitGroup
	var cancel context.CancelFunc
	if resp.ProtoMajor == 2 && c.gate.InFlight() < c.gate.MaxParallel() {
		const prefixSize = 32 << 10
		prefix, err := io.ReadAll(io.LimitReader(page, prefixSize))
		if err != nil {
			resp.Body.Close()
			return webToken{}, err
		}
		page = io.MultiReader(bytes.NewReader(prefix), page)
		if m := indexJSPattern.FindIndex(prefix); len(prefix) == prefixSize && m != nil &&
			m[1] < len(prefix) && (prefix[m[1]] == '"' || prefix[m[1]] == '\'') {
			firstPath = string(prefix[m[0]:m[1]])
			var child context.Context
			child, cancel = context.WithCancel(ctx)
			wg.Go(func() { firstBody, firstErr = c.webPlayerScript(child, firstPath) })
		}
	}
	body, err := ReadLimited(page, maxWebPlayerPageBytes)
	// Close returns the shared permit before waiting for the script. A
	// single-slot gate would otherwise wait for itself on the next GET.
	resp.Body.Close()
	if cancel != nil {
		if err != nil {
			cancel()
		}
		wg.Wait()
		cancel()
	}
	if err != nil {
		return webToken{}, err
	}

	paths := indexJSPattern.FindAllString(string(body), -1)
	if len(paths) == 0 {
		return webToken{}, fmt.Errorf("ampapi: cannot find Apple Music index js bundle")
	}

	seen := make(map[string]struct{}, len(paths))
	for _, jsPath := range paths {
		if _, dup := seen[jsPath]; dup {
			continue
		}
		seen[jsPath] = struct{}{}

		jsBody, readErr := firstBody, firstErr
		if jsPath != firstPath {
			jsBody, readErr = c.webPlayerScript(ctx, jsPath)
		}
		if readErr != nil {
			return webToken{}, readErr
		}
		if token, build := webPlayerFields(string(jsBody)); token != "" {
			if build != "" {
				c.buildMu.Lock()
				c.webBuild = build
				c.buildMu.Unlock()
			}
			if cached, err := newWebToken(time.Now(), token, time.Time{}, c.tokenTTL); err == nil {
				return cached, nil
			}
		}
	}
	return webToken{}, fmt.Errorf("ampapi: cannot find Apple Music authorization token in %d index bundles", len(seen))
}

func (c *Client) webPlayerScript(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.webPlayerBase, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.doAppleRequest(ctx, req, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ampapi: fetch Apple Music web player script %s failed: %s", path, resp.Status)
	}
	return ReadLimited(resp.Body, maxWebPlayerJSBytes)
}

// RunTokenRefresher checks for an existing web-player token approaching its
// local refresh time. It stops when ctx is cancelled.
func (c *Client) RunTokenRefresher(ctx context.Context) {
	c.runTokenRefresher(ctx, tokenRefreshInterval)
}

func (c *Client) runTokenRefresher(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.webToken.refreshIfExpiring(ctx, tokenRefreshLead); err != nil {
				c.logger.Warn("proactive web token refresh failed; keeping cached token until expiry", "error", err)
			}
		}
	}
}
