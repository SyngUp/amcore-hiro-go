package amcore

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

const (
	PlayHost      = "https://play.itunes.apple.com"
	FPSURL        = PlayHost + "/WebObjects/MZPlay.woa/music/fps"
	FPSCertURL    = "https://s.mzstatic.com/skdtool_2021_certbundle.bin"
	DispatchURL   = PlayHost + "/WebObjects/MZPlay.woa/wa/subPlaybackDispatch"
	AMPTokenURL   = account.AMPTokenURL
	SFAPITokenURL = account.SFAPITokenBaseURL + "?clientId=" + account.DefaultClientID + "&version=1"

	mediaTokenTTL = 12 * time.Hour
)

// KeyMaterial is an unwrapped FairPlay AES-128-CBC content key and IV.
type KeyMaterial struct {
	Key    *fairplay.Key
	KeyURI string
	CKC    []byte
}

// DispatchResult holds the parsed subPlaybackDispatch response.
type DispatchResult struct {
	MasterURL string
	InlineCKC []byte
	Title     string
	Raw       map[string]any
}

// ClientOptions configures a single-account [Client].
type ClientOptions struct {
	StateDir   string
	CertPath   string
	HTTPClient *http.Client
	AMPClient  *ampapi.Client
}

// Client is a pure-Go Apple Music protocol client backed by a provisioned
// Store DeviceProfile and authenticated StoreSession. Safe for concurrent use.
type Client struct {
	store       *account.StoreClient
	session     *account.StoreSession
	http        *http.Client
	amp         *ampapi.Client
	stateDir    string
	sessionPath string
	certPath    string

	certMu     sync.Mutex
	certDER    []byte
	radioCerts map[string][]byte

	tokMu       sync.Mutex
	tokFlight   *tokenFlight
	mediaToken  string
	apiToken    string
	apiTokenExp float64
	tokFetched  time.Time
	tokExpires  time.Time
	regionCache string
}

type tokenFlight struct {
	done       chan struct{}
	token      string
	refreshed  time.Time
	nextExpiry time.Time
	err        error
}

// NewClient creates a Client from an in-memory Store DeviceProfile and StoreSession.
func NewClient(profile *account.DeviceProfile, session *account.StoreSession, opts ClientOptions) (*Client, error) {
	if profile == nil || session == nil {
		return nil, errors.New("amcore: profile and session are required")
	}
	hc := opts.HTTPClient
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		hc = &http.Client{Transport: tr, Timeout: 30 * time.Second}
	}
	storeClient, err := account.NewStoreClient(hc, profile)
	if err != nil {
		return nil, err
	}
	amp := opts.AMPClient
	if amp == nil {
		amp = ampapi.NewClient(ampapi.Config{HTTPClient: hc})
	}
	if session.GUID == "" && profile.GUID != "" {
		session.GUID = profile.GUID
	}
	cl := &Client{
		store:    storeClient,
		session:  session,
		http:     hc,
		amp:      amp,
		stateDir: opts.StateDir,
		certPath: opts.CertPath,
	}
	if opts.StateDir != "" {
		cand := filepath.Join(opts.StateDir, "session.json")
		if _, err := os.Stat(cand); err == nil {
			cl.sessionPath = cand
		}
	}
	if mut := strings.TrimSpace(session.MediaUserToken); mut != "" {
		cl.mediaToken = mut
		if session.MediaUserTokenAcquiredAt > 0 {
			cl.tokFetched = time.UnixMilli(int64(session.MediaUserTokenAcquiredAt * 1000))
		}
		if account.IsAPITokenFresh(session.APIToken, session.APITokenExpiresAt, time.Now(), account.DefaultTokenExpirySkew) {
			cl.apiToken = strings.TrimSpace(session.APIToken)
			cl.apiTokenExp = session.APITokenExpiresAt
		}
	}
	return cl, nil
}

// OpenStateDir loads device.json and session.json (falling back to store.json)
// from a state directory.
func OpenStateDir(stateDir string, opts ClientOptions) (*Client, error) {
	profile, err := account.LoadProfile(filepath.Join(stateDir, "device.json"))
	if err != nil {
		return nil, fmt.Errorf("amcore: load device.json: %w", err)
	}
	sessPath := filepath.Join(stateDir, "session.json")
	if _, err := os.Stat(sessPath); err != nil {
		sessPath = filepath.Join(stateDir, "store.json")
	}
	session, err := account.LoadStoreSession(sessPath)
	if err != nil {
		return nil, fmt.Errorf("amcore: load session: %w", err)
	}
	if opts.StateDir == "" {
		opts.StateDir = stateDir
	}
	cl, err := NewClient(profile, session, opts)
	if err != nil {
		return nil, err
	}
	cl.sessionPath = sessPath
	return cl, nil
}

// Profile returns the underlying DeviceProfile.
func (c *Client) Profile() *account.DeviceProfile { return c.store.Profile() }

// Session returns the underlying StoreSession.
func (c *Client) Session() *account.StoreSession { return c.session }

// StoreClient returns the underlying account.StoreClient.
func (c *Client) StoreClient() *account.StoreClient { return c.store }

// AMPClient returns the underlying ampapi.Client.
func (c *Client) AMPClient() *ampapi.Client { return c.amp }

// HTTPClient returns the underlying *http.Client used for Apple Music requests.
func (c *Client) HTTPClient() *http.Client { return c.http }

// Region returns the 2-letter lowercase region code derived from storefront
// (falling back to AMP AccountStorefront when unknown).
func (c *Client) Region(ctx context.Context) string {
	c.tokMu.Lock()
	cached := c.regionCache
	c.tokMu.Unlock()
	if cached != "" {
		return cached
	}
	if reg := account.RegionFromStorefront(c.session.Storefront); reg != "" {
		c.tokMu.Lock()
		c.regionCache = reg
		c.tokMu.Unlock()
		return reg
	}
	if reg := account.RegionFromStorefront(c.store.Profile().Storefront); reg != "" {
		c.tokMu.Lock()
		c.regionCache = reg
		c.tokMu.Unlock()
		return reg
	}
	if ctx != nil {
		if tok, _, _, err := c.MediaUserToken(ctx, false); err == nil {
			if sf, err := c.amp.AccountStorefront(ctx, tok); err == nil && sf != "" {
				c.tokMu.Lock()
				c.regionCache = strings.ToLower(sf)
				c.tokMu.Unlock()
				return strings.ToLower(sf)
			}
		}
	}
	return "us"
}

// FPSCertificate returns the DER-encoded FairPlay Streaming certificate bundle,
// reading from explicit CertPath, stateDir/fps_cert.der cache, or fetching from
// Apple's CDN and caching atomically.
func (c *Client) FPSCertificate(ctx context.Context) ([]byte, error) {
	c.certMu.Lock()
	if len(c.certDER) > 0 {
		out := append([]byte(nil), c.certDER...)
		c.certMu.Unlock()
		return out, nil
	}
	c.certMu.Unlock()

	var loaded []byte
	if c.certPath != "" {
		raw, err := os.ReadFile(c.certPath)
		if err != nil {
			return nil, fmt.Errorf("amcore: read cert %s: %w", c.certPath, err)
		}
		if _, err := fairplay.SelectLeafCert(raw); err != nil {
			return nil, fmt.Errorf("amcore: validate cert %s: %w", c.certPath, err)
		}
		loaded = raw
	} else {
		var cachePath string
		if c.stateDir != "" {
			cachePath = filepath.Join(c.stateDir, "fps_cert.der")
			if raw, err := os.ReadFile(cachePath); err == nil && len(raw) > 0 {
				if _, err := fairplay.SelectLeafCert(raw); err == nil {
					loaded = raw
				}
			}
		}
		if len(loaded) == 0 {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, FPSCertURL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", account.DefaultAgent)
			resp, err := c.http.Do(req)
			if err != nil {
				return nil, fmt.Errorf("amcore: fetch FPS cert: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("amcore: fetch FPS cert HTTP %d", resp.StatusCode)
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if err != nil {
				return nil, err
			}
			if _, err := fairplay.SelectLeafCert(raw); err != nil {
				return nil, fmt.Errorf("amcore: fetched FPS cert invalid: %w", err)
			}
			loaded = raw
			if cachePath != "" {
				_ = writeAtomic(cachePath, loaded, 0o600)
			}
		}
	}

	c.certMu.Lock()
	c.certDER = append([]byte(nil), loaded...)
	c.certMu.Unlock()
	return loaded, nil
}

// EffectiveGUID returns the 111-char device GUID (or fallback store GUID).
func (c *Client) EffectiveGUID() string {
	if g := c.store.Profile().GUID; g != "" {
		return g
	}
	if g := c.session.GUID; g != "" {
		return g
	}
	id, _ := c.store.Profile().StoreID()
	return id
}

// Dispatch posts an XML plist subPlaybackDispatch request with a freshly
// generated 708-byte sbsync packet and returns the master HLS URL and optional
// inline CKC.
func (c *Client) Dispatch(ctx context.Context, adamID string) (*DispatchResult, error) {
	dsid, err := strconv.ParseUint(strings.TrimSpace(c.session.DSID), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("amcore: invalid session dsid %q: %w", c.session.DSID, err)
	}
	guid := c.EffectiveGUID()
	mid18, err := fairplay.MachineID18FromGUID(guid)
	if err != nil {
		return nil, err
	}
	pkt, err := fairplay.GenerateSBSync(dsid, fairplay.SyncTypeTrack, c.store.Profile().State.ProfileData, mid18, nil)
	if err != nil {
		return nil, err
	}
	body, err := fairplay.BuildDispatchBody(guid, adamID, pkt, nil)
	if err != nil {
		return nil, err
	}
	status, _, respBody, err := c.store.Request(ctx, c.session, http.MethodPost, DispatchURL, map[string]string{
		"Content-Type": "application/x-apple-plist",
		"Accept":       "*/*",
	}, body)
	if err != nil {
		return nil, fmt.Errorf("amcore: subPlaybackDispatch request: %w", err)
	}
	if status != http.StatusOK {
		if sf := account.ClassifySessionFailure(status, nil); sf != nil {
			return nil, fmt.Errorf("%w: subPlaybackDispatch %s", ErrSessionExpired, sf.Reason)
		}
		return nil, fmt.Errorf("amcore: subPlaybackDispatch HTTP %d", status)
	}
	doc, err := plist.UnmarshalXMLDict(respBody)
	if err != nil {
		return nil, fmt.Errorf("amcore: decode subPlaybackDispatch plist: %w", err)
	}
	masterURL, err := fairplay.DispatchPlaylistURL(doc)
	if err != nil {
		if account.IsDeviceLimitDoc(doc) {
			return nil, fmt.Errorf("%w: subPlaybackDispatch %v", ErrDeviceLimitReached, err)
		}
		if sf := account.ClassifySessionFailure(status, doc); sf != nil {
			return nil, fmt.Errorf("%w: %s", ErrSessionExpired, sf.Reason)
		}
		return nil, fmt.Errorf("amcore: %w (status=%v failureType=%v errorCode=%v)",
			err, doc["status"], doc["failureType"], doc["errorCode"])
	}
	inlineCKC, _ := fairplay.DispatchCKC(doc)
	return &DispatchResult{
		MasterURL: masterURL,
		InlineCKC: inlineCKC,
		Title:     extractTrackTitle(doc),
		Raw:       doc,
	}, nil
}

// MasterPlaylistURL returns the device master HLS playlist URL for adamID.
func (c *Client) MasterPlaylistURL(ctx context.Context, adamID string) (string, error) {
	res, err := c.Dispatch(ctx, adamID)
	if err != nil {
		return "", err
	}
	return res.MasterURL, nil
}

// FetchKey builds a fresh SPC v2, posts it to Apple's /music/fps endpoint,
// and unwraps the returned CKC directly into a hardware-accelerated *fairplay.Key.
func (c *Client) FetchKey(ctx context.Context, adamID, keyURI string) (*KeyMaterial, error) {
	if keyURI == "" {
		return nil, errors.New("amcore: empty keyURI")
	}
	certDER, err := c.FPSCertificate(ctx)
	if err != nil {
		return nil, err
	}
	var numericAdam uint64
	if adamID != "" {
		numericAdam, _ = strconv.ParseUint(strings.TrimSpace(adamID), 10, 64)
	}
	art, err := fairplay.BuildSPC(fairplay.SPCRequest{
		CertDER: certDER,
		KeyURI:  keyURI,
		AdamID:  numericAdam,
	})
	if err != nil {
		return nil, fmt.Errorf("amcore: build SPC: %w", err)
	}

	reqPayload := map[string]string{
		"guid":    c.EffectiveGUID(),
		"offline": "true",
		"adamId":  strings.TrimSpace(adamID),
		"spc":     base64.StdEncoding.EncodeToString(art.Data),
		"keyUri":  keyURI,
	}
	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}
	status, _, respBody, err := c.store.Request(ctx, c.session, http.MethodPost, FPSURL, map[string]string{
		"Content-Type": "application/json",
	}, body)
	if err != nil {
		return nil, fmt.Errorf("amcore: /music/fps request: %w", err)
	}
	if status != http.StatusOK {
		if sf := account.ClassifySessionFailure(status, nil); sf != nil {
			return nil, fmt.Errorf("%w: /music/fps %s", ErrSessionExpired, sf.Reason)
		}
		return nil, fmt.Errorf("amcore: /music/fps HTTP %d", status)
	}
	var rawDoc map[string]any
	_ = json.Unmarshal(respBody, &rawDoc)
	var reply struct {
		Status    *int   `json:"status"`
		ErrorCode any    `json:"errorCode"`
		CKC       string `json:"ckc"`
	}
	if err := json.Unmarshal(respBody, &reply); err != nil {
		return nil, fmt.Errorf("amcore: decode /music/fps reply: %w", err)
	}
	if reply.Status != nil && *reply.Status != 0 {
		if account.IsDeviceLimitDoc(rawDoc) {
			return nil, fmt.Errorf("%w: /music/fps (status=%d errorCode=%v)", ErrDeviceLimitReached, *reply.Status, reply.ErrorCode)
		}
		if sf := account.ClassifySessionFailure(status, rawDoc); sf != nil {
			return nil, fmt.Errorf("%w: /music/fps %s", ErrSessionExpired, sf.Reason)
		}
		return nil, fmt.Errorf("amcore: /music/fps rejected SPC (status=%d errorCode=%v)", *reply.Status, reply.ErrorCode)
	}
	if reply.CKC == "" {
		return nil, errors.New("amcore: /music/fps reply missing ckc")
	}
	ckcBytes, err := base64.StdEncoding.DecodeString(reply.CKC)
	if err != nil {
		return nil, fmt.Errorf("amcore: decode CKC base64: %w", err)
	}
	msg, err := fairplay.ParseCKC(ckcBytes)
	if err != nil {
		return nil, err
	}
	ck, err := fairplay.UnwrapCKC(msg, art.Materials.R1, art.Materials.AntiReplaySeed, art.Materials.SK)
	if err != nil {
		return nil, err
	}
	fpKey, err := fairplay.NewKey(ck.Key, ck.IV)
	if err != nil {
		return nil, err
	}
	return &KeyMaterial{
		Key:    fpKey,
		KeyURI: keyURI,
		CKC:    ckcBytes,
	}, nil
}

// DeveloperToken fetches a signed Android API developer JWT via
// sf-api-token-service (SAP signed-actions), falling back to ampapi's
// web-player scraper.
func (c *Client) DeveloperToken(ctx context.Context) (string, error) {
	c.tokMu.Lock()
	cached := c.apiToken
	cachedExp := c.apiTokenExp
	c.tokMu.Unlock()
	if account.IsAPITokenFresh(cached, cachedExp, time.Now(), account.DefaultTokenExpirySkew) {
		return cached, nil
	}
	if _, err := c.store.EnsureSAP(ctx); err == nil {
		if tok, err := c.store.ExchangeAPIToken(ctx, c.session, account.DefaultClientID, 1); err == nil && tok != "" {
			exp, _ := account.ParseJWTExp(tok)
			c.tokMu.Lock()
			c.apiToken = tok
			c.apiTokenExp = exp
			c.tokMu.Unlock()
			return tok, nil
		}
	}
	return c.amp.DeveloperToken(ctx)
}

// MediaUserToken returns a cached or freshly minted Apple Music media-user-token
// along with its fetched and next-refresh timestamps. Concurrent mint requests
// are deduplicated via singleflight, and fresh tokens acquired via the Android
// apiToken (signed-actions) -> createMusicToken chain are cached in memory and
// persisted atomically to session.json when available.
func (c *Client) MediaUserToken(ctx context.Context, forceRefresh bool) (token string, refreshedAt, nextRefreshAt time.Time, err error) {
	c.tokMu.Lock()
	if !forceRefresh && c.mediaToken != "" && (c.tokExpires.IsZero() || time.Now().Before(c.tokExpires)) {
		tok, ref, exp := c.mediaToken, c.tokFetched, c.tokExpires
		c.tokMu.Unlock()
		if exp.IsZero() {
			exp = time.Now().Add(mediaTokenTTL)
		}
		return tok, ref, exp, nil
	}
	if f := c.tokFlight; f != nil {
		c.tokMu.Unlock()
		select {
		case <-f.done:
			return f.token, f.refreshed, f.nextExpiry, f.err
		case <-ctx.Done():
			return "", time.Time{}, time.Time{}, ctx.Err()
		}
	}
	f := &tokenFlight{done: make(chan struct{})}
	c.tokFlight = f
	c.tokMu.Unlock()

	defer func() {
		c.tokMu.Lock()
		if c.tokFlight == f {
			c.tokFlight = nil
		}
		c.tokMu.Unlock()
		close(f.done)
	}()

	tokens, err := c.store.AcquireAMPTokens(ctx, c.session)
	if err != nil {
		f.err = err
		return "", time.Time{}, time.Time{}, err
	}

	now := time.Now()
	if tokens.AcquiredAt > 0 {
		now = time.UnixMilli(int64(tokens.AcquiredAt * 1000))
	}
	exp := now.Add(mediaTokenTTL)

	c.tokMu.Lock()
	c.mediaToken = tokens.MediaUserToken
	c.apiToken = tokens.APIToken
	c.apiTokenExp = tokens.APITokenExpiresAt
	c.tokFetched = now
	c.tokExpires = exp
	c.session.MediaUserToken = tokens.MediaUserToken
	c.session.APIToken = tokens.APIToken
	c.session.APITokenExpiresAt = tokens.APITokenExpiresAt
	c.session.MediaUserTokenAcquiredAt = tokens.AcquiredAt
	sessPath := c.sessionPath
	c.tokMu.Unlock()

	if sessPath != "" {
		_ = account.UpdateSessionAMPTokens(sessPath, tokens)
	}
	f.token = tokens.MediaUserToken
	f.refreshed = now
	f.nextExpiry = exp
	return tokens.MediaUserToken, now, exp, nil
}

// WebPlaybackURL returns the AAC-LC web-player HLS URL for adamID, retrying once
// with a freshly minted Media-User-Token if Apple rejects a cached token.
func (c *Client) WebPlaybackURL(ctx context.Context, adamID string) (string, error) {
	mut, _, _, err := c.MediaUserToken(ctx, false)
	if err != nil {
		return "", err
	}
	out, err := c.amp.WebPlayback(ctx, mut, adamID)
	if err != nil && ampapi.IsUserTokenRejected(err) {
		mut2, _, _, rerr := c.MediaUserToken(ctx, true)
		if rerr == nil && mut2 != "" && mut2 != mut {
			return c.amp.WebPlayback(ctx, mut2, adamID)
		}
	}
	return out, err
}

// SongLyrics fetches TTML lyrics for adamID via AMP API using this account's token,
// retrying once with a freshly minted Media-User-Token if Apple rejects a cached token.
func (c *Client) SongLyrics(ctx context.Context, adamID string, opts LyricsOptions) (string, error) {
	mut, _, _, err := c.MediaUserToken(ctx, false)
	if err != nil {
		return "", err
	}
	region := c.Region(ctx)
	ampOpts := ampapi.LyricsOptions{
		Language: opts.Language,
		Script:   opts.Script,
	}
	out, err := c.amp.SongLyrics(ctx, mut, region, adamID, ampOpts)
	if err != nil && ampapi.IsUserTokenRejected(err) {
		mut2, _, _, rerr := c.MediaUserToken(ctx, true)
		if rerr == nil && mut2 != "" && mut2 != mut {
			return c.amp.SongLyrics(ctx, mut2, region, adamID, ampOpts)
		}
	}
	return out, err
}

// License acquires a Widevine license response for adamID via AMP API, retrying
// once with a freshly minted Media-User-Token if Apple rejects a cached token.
func (c *Client) License(ctx context.Context, adamID, challengeB64, uri string) (string, error) {
	mut, _, _, err := c.MediaUserToken(ctx, false)
	if err != nil {
		return "", err
	}
	out, err := c.amp.License(ctx, mut, adamID, challengeB64, uri)
	if err != nil && ampapi.IsUserTokenRejected(err) {
		mut2, _, _, rerr := c.MediaUserToken(ctx, true)
		if rerr == nil && mut2 != "" && mut2 != mut {
			return c.amp.License(ctx, mut2, adamID, challengeB64, uri)
		}
	}
	return out, err
}

// SubscriptionStatus checks the account's Apple Music subscription status.
func (c *Client) SubscriptionStatus(ctx context.Context) (SubscriptionStatus, error) {
	return c.store.SubscriptionStatus(ctx, c.session)
}

// ListDeviceSlots lists all remote device slots bound to this Apple ID (max 10).
func (c *Client) ListDeviceSlots(ctx context.Context) (*DeviceSlotList, error) {
	return c.store.ListDeviceSlots(ctx, c.session)
}

// RemoveDeviceSlot unbinds a remote device slot by GUID from this Apple ID.
func (c *Client) RemoveDeviceSlot(ctx context.Context, guid string) error {
	return c.store.RemoveDeviceSlot(ctx, c.session, guid)
}

// CDNHeaders returns the User-Agent and Cookie headers used when fetching CDN playlists/segments.
func (c *Client) CDNHeaders() map[string]string {
	ua := c.session.UserAgent
	if ua == "" {
		ua = account.DefaultAgent
	}
	h := map[string]string{"User-Agent": ua}
	if c.session.Cookies != nil {
		if ch := c.session.Cookies.CDNHeader(); ch != "" {
			h["Cookie"] = ch
		}
	}
	return h
}

func extractTrackTitle(doc map[string]any) string {
	list, _ := doc["songList"].([]any)
	var item map[string]any
	if len(list) > 0 {
		item, _ = list[0].(map[string]any)
	}
	var meta map[string]any
	if item != nil {
		meta, _ = item["metadata"].(map[string]any)
	}
	for _, container := range []map[string]any{meta, item, doc} {
		if container == nil {
			continue
		}
		for _, k := range []string{"itemName", "songName", "name", "title"} {
			if s, ok := container[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}
