package wrapper

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ConnectRedeemResult holds the credentials and metadata returned by
// POST <server>/connect/redeem for an amdl://wrapper/connect one-time ticket.
type ConnectRedeemResult struct {
	Address string  `json:"address"`
	Token   string  `json:"token"`
	Name    string  `json:"name,omitempty"`
	Tier    string  `json:"tier,omitempty"`
	Limits  *Limits `json:"limits,omitempty"`
}

// ValidateConnectServer validates a remote wrapper base URL received via an
// external connect link (e.g. amdl://wrapper/connect?server=...).
//
// Security contract:
//   - Only https:// URLs are permitted (plus explicit http://127.0.0.1,
//     http://localhost, and http://[::1] for local development).
//   - Embedded URL userinfo (user:pass@), query parameters, and fragments are
//     rejected.
//   - Trailing slashes are stripped to produce a canonical base URL.
func ValidateConnectServer(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("connect server URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid connect server URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("connect server URL must use https:// (got %q)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("connect server URL must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("connect server URL must not contain query parameters or fragments")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		return nil, errors.New("connect server URL has an invalid host")
	}
	if scheme == "http" && !isLoopbackConnectHost(host) {
		return nil, fmt.Errorf("connect server URL must use https:// (plain http:// is only allowed for localhost/127.0.0.1)")
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

func isLoopbackConnectHost(host string) bool {
	lower := strings.ToLower(strings.TrimSpace(host))
	return lower == "localhost" || lower == "127.0.0.1" || lower == "::1"
}

// ConnectRedeemOptions configures [RedeemConnectTicketWithOptions].
type ConnectRedeemOptions struct {
	// HTTPClient optionally overrides the underlying transport and timeout.
	HTTPClient *http.Client
	// UserAgent sets the outgoing HTTP User-Agent header. When empty,
	// [DefaultUserAgent] is sent.
	UserAgent string
}

// RedeemConnectTicket exchanges a single-use connect ticket at
// POST <serverURL>/connect/redeem without cookies, Authorization headers, or
// HTTP redirects, and enforces strict same-origin pinning against serverURL.
//
// Callers must only invoke RedeemConnectTicket after explicit user confirmation.
func RedeemConnectTicket(ctx context.Context, serverURL, ticket string, customHTTP *http.Client) (ConnectRedeemResult, error) {
	return RedeemConnectTicketWithOptions(ctx, serverURL, ticket, ConnectRedeemOptions{
		HTTPClient: customHTTP,
	})
}

// RedeemConnectTicketWithOptions is like [RedeemConnectTicket] with explicit
// transport and User-Agent configuration.
func RedeemConnectTicketWithOptions(ctx context.Context, serverURL, ticket string, opts ConnectRedeemOptions) (ConnectRedeemResult, error) {
	customHTTP := opts.HTTPClient
	base, err := ValidateConnectServer(serverURL)
	if err != nil {
		return ConnectRedeemResult{}, err
	}
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return ConnectRedeemResult{}, errors.New("connect ticket is required")
	}

	var baseTransport http.RoundTripper
	if customHTTP != nil && customHTTP.Transport != nil {
		baseTransport = customHTTP.Transport
	} else if def, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := def.Clone()
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		baseTransport = tr
	} else {
		baseTransport = http.DefaultTransport
	}
	hc := &http.Client{
		Transport: baseTransport,
		// Never follow redirects on /connect/redeem (prevents leaking the
		// one-time ticket or cross-origin hijacking).
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("%w: refusing redirect on /connect/redeem to %s", ErrWrapperResponse, RedactAddress(req.URL.String()))
		},
	}

	timeout := DefaultTimeout
	if customHTTP != nil && customHTTP.Timeout > 0 {
		timeout = customHTTP.Timeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	target := base.JoinPath("/connect/redeem")
	rawBody, err := json.Marshal(struct {
		Ticket string `json:"ticket"`
	}{Ticket: ticket})
	if err != nil {
		return ConnectRedeemResult{}, fmt.Errorf("encode /connect/redeem body: %w", err)
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target.String(), bytes.NewReader(rawBody))
	if err != nil {
		return ConnectRedeemResult{}, fmt.Errorf("build /connect/redeem request: %w", err)
	}
	ua := sanitizeUserAgent(opts.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent()
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return ConnectRedeemResult{}, formatRequestError(ctx, "/connect/redeem", timeout, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return ConnectRedeemResult{}, fmt.Errorf("read /connect/redeem reply: %w", err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ConnectRedeemResult{}, &ReplyError{
			Endpoint:   "/connect/redeem",
			HTTPStatus: resp.StatusCode,
			Msg:        snippet(raw),
		}
	}
	if env.Code != 0 || resp.StatusCode != http.StatusOK {
		return ConnectRedeemResult{}, &ReplyError{
			Endpoint:   "/connect/redeem",
			HTTPStatus: resp.StatusCode,
			Code:       env.Code,
			Msg:        env.Msg,
		}
	}

	var res ConnectRedeemResult
	if err := json.Unmarshal(env.Data, &res); err != nil {
		return ConnectRedeemResult{}, fmt.Errorf("%w: /connect/redeem data: %v", ErrWrapperResponse, err)
	}
	res.Token = strings.TrimSpace(res.Token)
	if res.Token == "" {
		return ConnectRedeemResult{}, fmt.Errorf("%w: /connect/redeem returned empty token", ErrWrapperResponse)
	}

	// Same-origin pinning: reject cross-origin data.address hijacks and always
	// persist the user-confirmed server base URL.
	if respAddr := strings.TrimSpace(res.Address); respAddr != "" {
		parsedResp, parseErr := ValidateConnectServer(respAddr)
		if parseErr != nil || !sameOrigin(base, parsedResp) {
			return ConnectRedeemResult{}, fmt.Errorf("%w: /connect/redeem returned address with mismatched origin", ErrWrapperResponse)
		}
	}
	res.Address = base.String()
	res.Name = strings.TrimSpace(res.Name)
	res.Tier = strings.TrimSpace(res.Tier)
	res.Limits = normalizeLimits(res.Limits)
	return res, nil
}
