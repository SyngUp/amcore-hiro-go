package cloudlibrary

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

// Client operates Apple Music's iCloud Music Library upload and MZDaap protocols.
//
// Concurrency & session isolation contract:
//   - Client captures a snapshot of the provided *account.StoreSession and never
//     mutates the caller's session or CookieJar (re-login requires creating a new Client).
//   - Each Upload runs with an isolated cloned CookieJar so DC-stickiness cookies
//     (Set-Cookie: dcloc) never pollute the caller's shared StoreSession or concurrent uploads.
//   - MZDaap write operations (EditTracks, DeleteTracks, and Upload's metadata commit)
//     serialize internally so server revision (musr) advances monotonically.
//   - All exported methods are safe for concurrent use across goroutines.
type Client struct {
	store StoreRequester
	cfg   clientConfig

	mu       sync.Mutex
	session  *account.StoreSession
	identity CloudIdentity

	daapGate chan struct{}
	daap     DAAPSessionInfo
}

// NewClient constructs a Cloud Library client backed by store and session.
func NewClient(store StoreRequester, session *account.StoreSession, opts ...Option) (*Client, error) {
	if store == nil || session == nil {
		return nil, ErrInvalidRequest
	}
	cfg := clientConfig{
		clock: store.ServerNow, sleepFunc: sleep, httpClient: http.DefaultClient,
		libraryName: DefaultLibraryName, machineName: DefaultMachineName,
		maxPollAttempts: 20, maxCourierRounds: 30,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.clock == nil || cfg.sleepFunc == nil || cfg.httpClient == nil || cfg.maxPollAttempts <= 0 || cfg.maxCourierRounds <= 0 {
		return nil, ErrInvalidRequest
	}
	if cfg.persistentLibraryID == "" {
		cfg.persistentLibraryID = persistentID()
	}
	cfg.endpoints.DAAPBase = cmp.Or(cfg.endpoints.DAAPBase, DefaultDAAPBase)
	// A presigned PUT must not acquire cookies or follow a redirect with its body.
	hc := *cfg.httpClient
	hc.Jar = nil
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.httpClient = &hc
	return &Client{store: store, session: cloneSession(session), cfg: cfg, daapGate: make(chan struct{}, 1)}, nil
}

func persistentID() string {
	var b [8]byte
	rand.Read(b[:])
	return fmt.Sprintf("%X", b)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type dict = map[string]any

func str(d dict, k string) string  { v, _ := d[k].(string); return v }
func object(d dict, k string) dict { v, _ := d[k].(dict); return v }
func array(d dict, k string) []any { v, _ := d[k].([]any); return v }

func cloneSession(src *account.StoreSession) *account.StoreSession {
	s := *src
	s.Account = maps.Clone(src.Account)
	s.Cookies = &account.CookieJar{}
	for _, c := range src.Cookies.All() {
		entry := dict{"value": c.Value, "domain": c.Domain, "path": c.Path}
		if c.Expires != nil {
			entry["expires"] = *c.Expires
		}
		s.Cookies.MergeBodyCookies("", dict{c.Name: entry})
	}
	return &s
}

// A scope is owned by one operation. Desktop and native requests use different
// Storefront values but share this scope's jar for the duration of the operation.
type scope struct {
	*Client
	session *account.StoreSession
	id      CloudIdentity
}

func (c *Client) scope() *scope {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &scope{c, cloneSession(c.session), c.identity}
}

func (c *Client) bagURL(ctx context.Context, key, fallback string) (string, error) {
	bag, err := c.store.LoadBag(ctx)
	if err != nil {
		return "", err
	}
	return cmp.Or(str(bag, key), fallback), nil
}

const plistType = "application/x-apple-plist"

func protocolError(op, msg string) error {
	return &ProtocolError{Op: op, Message: msg, Err: ErrProtocolError}
}

// Explicit Accept-Encoding disables net/http's automatic decompression.
// Some Apple endpoints also send compressed bytes without Content-Encoding.
func maybeGunzip(hdr http.Header, raw []byte) ([]byte, error) {
	if !strings.EqualFold(strings.TrimSpace(hdr.Get("Content-Encoding")), "gzip") && !bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		return raw, nil
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer z.Close()
	return io.ReadAll(z)
}

func decodePlist(op string, status int, hdr http.Header, raw []byte, requireStatus bool) (dict, error) {
	if status < 200 || status >= 300 {
		return nil, &ProtocolError{Op: op, HTTPStatus: status, Err: ErrProtocolError}
	}
	body, err := maybeGunzip(hdr, raw)
	if err != nil {
		return nil, protocolError(op, err.Error())
	}
	doc, err := plist.UnmarshalXMLDict(body)
	if err != nil {
		return nil, protocolError(op, err.Error())
	}
	// Preserve a decoded completion flag for SGCourier even on status errors.
	if raw, exists := doc["status"]; exists || requireStatus {
		code, ok := raw.(int64)
		if !ok {
			return doc, protocolError(op, "missing or invalid status")
		}
		if code != 0 {
			return doc, &ProtocolError{Op: op, HTTPStatus: status, Code: code, Message: str(doc, "message"), Err: ErrUploadRejected}
		}
	}
	return doc, nil
}

// Bootstrap calls cloudLibrary/enable to obtain and cache the account's CUID and TroveID.
func (c *Client) Bootstrap(ctx context.Context) (CloudIdentity, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return CloudIdentity{}, err
	}
	if c.identity.CUID != "" {
		return c.identity, nil
	}
	target := c.cfg.endpoints.EnableURL
	if target == "" {
		var err error
		target, err = c.bagURL(ctx, "cloud-add-computer", DefaultEnableURL)
		if err != nil {
			return CloudIdentity{}, err
		}
	}
	profile := c.store.Profile()
	if profile == nil {
		return CloudIdentity{}, ErrInvalidRequest
	}
	body, err := plist.MarshalXML(dict{"guid": cmp.Or(profile.StoreGUID, profile.GUID)})
	if err != nil {
		return CloudIdentity{}, err
	}
	session := cloneSession(c.session)
	status, hdr, raw, err := c.store.RequestWithOptions(ctx, session, http.MethodPost, target,
		map[string]string{"Content-Type": plistType, "Accept-Encoding": "gzip"}, body, account.RequestOptions{NoSign: true})
	if err != nil {
		return CloudIdentity{}, err
	}
	doc, err := decodePlist("enable", status, hdr, raw, false)
	if err != nil {
		return CloudIdentity{}, err
	}
	info := object(doc, "cloud-info")
	id := CloudIdentity{CUID: str(info, "cuid"), TroveID: str(info, "troveid")}
	if id.CUID == "" || id.TroveID == "" {
		return CloudIdentity{}, protocolError("enable", "missing cloud identity")
	}
	session.Cookies.MergeBodyCookies(target, doc["cookies"])
	c.session, c.identity = session, id
	return id, nil
}
