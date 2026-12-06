package amcore

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

const maxManagedAccounts = 10

type accountContextKey struct{}

// WithAccount attaches an account selector (account ID, Apple ID, or region) to
// ctx so [Manager] operations route to that account.
func WithAccount(ctx context.Context, selector string) context.Context {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return ctx
	}
	return context.WithValue(ctx, accountContextKey{}, selector)
}

func accountFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(accountContextKey{}).(string)
	return strings.TrimSpace(v)
}

// ManagerOptions configures [Open].
type ManagerOptions struct {
	// KeyCacheDir optionally persists 32-byte FairPlay keys on disk.
	// When empty, keys are stored under <stateDir>/keys.
	KeyCacheDir string
	// DisableDiskKeyCache keeps FairPlay keys in memory only.
	DisableDiskKeyCache bool
	// HTTPClient optionally overrides the outbound HTTP client.
	HTTPClient *http.Client
}

type managedAccount struct {
	id     string
	name   string
	dir    string
	region string
	dsid   string
	client *Client
}

type pendingLogin struct {
	id       string
	username string
	password string
	dir      string
	profile  *account.DeviceProfile
	client   *account.StoreClient
	busy     bool
	created  time.Time
}

type keyFlight struct {
	done chan struct{}
	key  *fairplay.Key
	err  error
}

// Manager is the in-process multi-account native Apple Music engine.
// It replaces all out-of-process wrapper clients, runtime hosts, and loopback
// HTTP shims with direct Go method calls and hardware-accelerated decryption.
type Manager struct {
	stateDir string
	http     *http.Client
	keys     *KeyStore

	mu             sync.RWMutex
	accounts       []*managedAccount
	defaultAccount string
	logins         map[string]*pendingLogin

	flightMu sync.Mutex
	flights  map[string]*keyFlight
}

// Open opens (or initializes) a native Apple Music state directory, loading any
// previously authenticated accounts from <stateDir>/accounts/<id>/,
// <stateDir>/instances/<id>/, or a single-account root state directory.
func Open(stateDir string, opts ManagerOptions) (*Manager, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("amcore: stateDir is required")
	}
	absDir, err := filepath.Abs(strings.TrimSpace(stateDir))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, err
	}

	keyDir := strings.TrimSpace(opts.KeyCacheDir)
	if opts.DisableDiskKeyCache {
		keyDir = ""
	} else if keyDir == "" {
		keyDir = filepath.Join(absDir, "keys")
	}

	m := &Manager{
		stateDir: absDir,
		http:     opts.HTTPClient,
		keys:     NewKeyStore(keyDir, defaultKeyCacheSize),
		logins:   map[string]*pendingLogin{},
		flights:  map[string]*keyFlight{},
	}
	m.loadAccounts()
	m.loadDefaultAccount()
	return m, nil
}

// StateDir returns the absolute root state directory of m.
func (m *Manager) StateDir() string { return m.stateDir }

// Close releases resources held by m.
func (m *Manager) Close() error { return nil }

// AccountID derives a deterministic account identifier for username.
func AccountID(username string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
	return hex.EncodeToString(sum[:16])
}

// legacyInstanceUUID matches historical UUID v5 selectors derived from an Apple ID.
func legacyInstanceUUID(username string) string {
	h := sha1.New()
	h.Write(make([]byte, 16))
	h.Write([]byte(username))
	b := h.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b)
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func (m *Manager) loadAccounts() {
	seen := map[string]bool{}
	// 1. Direct single-account state directory (device.json + session.json/store.json)
	if cl, err := OpenStateDir(m.stateDir, ClientOptions{HTTPClient: m.http}); err == nil {
		name := readAccountName(m.stateDir, cl)
		id := AccountID(name)
		seen[id] = true
		m.accounts = append(m.accounts, &managedAccount{
			id:     id,
			name:   name,
			dir:    m.stateDir,
			region: cl.Region(context.Background()),
			dsid:   cl.Session().DSID,
			client: cl,
		})
	}
	// 2. Multi-account directories: accounts/<id>/ (canonical) and instances/<id>/ (legacy Hiro layout)
	for _, sub := range []string{"accounts", "instances"} {
		parent := filepath.Join(m.stateDir, sub)
		entries, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || seen[e.Name()] {
				continue
			}
			dir := filepath.Join(parent, e.Name())
			cl, err := OpenStateDir(dir, ClientOptions{HTTPClient: m.http})
			if err != nil {
				continue
			}
			name := readAccountName(dir, cl)
			seen[e.Name()] = true
			m.accounts = append(m.accounts, &managedAccount{
				id:     e.Name(),
				name:   name,
				dir:    dir,
				region: cl.Region(context.Background()),
				dsid:   cl.Session().DSID,
				client: cl,
			})
		}
	}
}

func (m *Manager) defaultStatePath() string {
	return filepath.Join(m.stateDir, "default_account.txt")
}

func (m *Manager) loadDefaultAccount() {
	raw, err := os.ReadFile(m.defaultStatePath())
	if err == nil {
		m.defaultAccount = strings.TrimSpace(string(raw))
	}
}

func readAccountName(dir string, cl *Client) string {
	if raw, err := os.ReadFile(filepath.Join(dir, "identity.json")); err == nil {
		var idDoc struct {
			Username string `json:"username"`
		}
		if json.Unmarshal(raw, &idDoc) == nil && strings.TrimSpace(idDoc.Username) != "" {
			return strings.TrimSpace(idDoc.Username)
		}
	}
	if cl != nil && cl.Session() != nil && cl.Session().DSID != "" {
		return cl.Session().DSID
	}
	return filepath.Base(dir)
}

func (m *Manager) infoOf(a *managedAccount, defSel string) AccountInfo {
	isDef := false
	if defSel != "" {
		isDef = a.matches(defSel)
	}
	return AccountInfo{
		ID:      a.id,
		Name:    a.name,
		Region:  a.region,
		DSID:    a.dsid,
		Ready:   true,
		Default: isDef,
	}
}

func (a *managedAccount) matches(selector string) bool {
	s := strings.TrimSpace(selector)
	if s == "" {
		return false
	}
	if strings.EqualFold(a.id, s) || strings.EqualFold(a.name, s) {
		return true
	}
	if a.dsid != "" && a.dsid == s {
		return true
	}
	if a.name != "" && strings.EqualFold(legacyInstanceUUID(a.name), s) {
		return true
	}
	return false
}

// Accounts lists all authenticated accounts managed by m.
func (m *Manager) Accounts() []AccountInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AccountInfo, 0, len(m.accounts))
	def := m.defaultAccount
	if def == "" && len(m.accounts) > 0 {
		def = m.accounts[0].id
	}
	for _, a := range m.accounts {
		out = append(out, m.infoOf(a, def))
	}
	return out
}

// Ready reports whether at least one authenticated account is available.
func (m *Manager) Ready() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.accounts) > 0
}

// Regions returns the deduplicated list of lowercase storefronts across all accounts.
func (m *Manager) Regions() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var regions []string
	for _, a := range m.accounts {
		if a.region != "" && !slices.Contains(regions, a.region) {
			regions = append(regions, a.region)
		}
	}
	if regions == nil {
		return []string{}
	}
	return regions
}

// SetDefault selects the preferred account used when no explicit selector is supplied.
func (m *Manager) SetDefault(selector string) error {
	sel := strings.TrimSpace(selector)
	m.mu.Lock()
	defer m.mu.Unlock()
	if sel != "" {
		found := false
		for _, a := range m.accounts {
			if a.matches(sel) {
				sel = a.id
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
		}
	}
	m.defaultAccount = sel
	_ = writeAtomic(m.defaultStatePath(), []byte(sel+"\n"), 0o600)
	return nil
}

func (m *Manager) pick(selector string) (*managedAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.accounts) == 0 {
		return nil, ErrNoAccount
	}
	sel := strings.TrimSpace(selector)
	if sel != "" {
		for _, a := range m.accounts {
			if a.matches(sel) {
				return a, nil
			}
		}
		for _, a := range m.accounts {
			if strings.EqualFold(a.region, sel) {
				return a, nil
			}
		}
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
	}
	if m.defaultAccount != "" {
		for _, a := range m.accounts {
			if a.matches(m.defaultAccount) {
				return a, nil
			}
		}
	}
	return m.accounts[0], nil
}

// Account returns the underlying single-account [Client] and metadata matching
// selector (account ID, Apple ID, DSID, or region; empty uses the default account).
func (m *Manager) Account(selector string) (*Client, AccountInfo, error) {
	a, err := m.pick(selector)
	if err != nil {
		return nil, AccountInfo{}, err
	}
	m.mu.RLock()
	def := m.defaultAccount
	m.mu.RUnlock()
	return a.client, m.infoOf(a, def), nil
}

// StartLogin authenticates an Apple ID natively in pure Go, provisioning a
// device profile automatically on first login. When Apple requests two-factor
// verification, StartLogin returns LoginStatusNeedsTwoStep and a LoginID to pass
// to [Manager.SubmitTwoFactor].
func (m *Manager) StartLogin(ctx context.Context, username, password string) (LoginResult, error) {
	user := strings.TrimSpace(username)
	if user == "" || password == "" {
		return LoginResult{}, ErrCredentialsUnusable
	}
	if strings.ContainsAny(user, "\r\n\x00:") || strings.ContainsAny(password, "\r\n\x00") {
		return LoginResult{}, ErrCredentialsUnusable
	}

	id := AccountID(user)
	acctDir := filepath.Join(m.stateDir, "accounts", id)

	m.mu.Lock()
	existing := false
	for _, a := range m.accounts {
		if a.id == id {
			existing = true
			break
		}
	}
	if !existing && len(m.accounts) >= maxManagedAccounts {
		m.mu.Unlock()
		return LoginResult{}, ErrAccountLimit
	}
	m.mu.Unlock()

	profile, err := account.LoadProfile(filepath.Join(acctDir, "device.json"))
	if err != nil {
		devID, idErr := fairplay.IdentityFromUsername(user)
		if idErr != nil {
			return LoginResult{}, fmt.Errorf("%w: %v", ErrAuthenticationFailed, idErr)
		}
		profile, err = account.ProvisionStore(ctx, m.http, devID, account.DefaultStorefront)
		if err != nil {
			return LoginResult{}, fmt.Errorf("amcore: provision device: %w", err)
		}
		_ = account.SaveProfile(filepath.Join(acctDir, "device.json"), profile)
	}
	sc, err := account.NewStoreClient(m.http, profile)
	if err != nil {
		return LoginResult{}, err
	}

	sess, err := sc.Login(ctx, user, password, "", nil)
	if errors.Is(err, account.ErrTwoFactorRequired) {
		m.mu.Lock()
		m.logins[id] = &pendingLogin{
			id:       id,
			username: user,
			password: password,
			dir:      acctDir,
			profile:  profile,
			client:   sc,
			created:  time.Now(),
		}
		m.mu.Unlock()
		return LoginResult{
			Status:  LoginStatusNeedsTwoStep,
			LoginID: id,
		}, nil
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: %v", ErrAuthenticationFailed, err)
	}
	info, err := m.finalizeAccount(ctx, id, user, acctDir, profile, sess)
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{
		Status:  LoginStatusLoggedIn,
		LoginID: id,
		Account: &info,
	}, nil
}

// SubmitTwoFactor completes a pending two-factor authentication flow started by
// [Manager.StartLogin].
func (m *Manager) SubmitTwoFactor(ctx context.Context, loginID, code string) (LoginResult, error) {
	sel := strings.TrimSpace(loginID)
	code = strings.TrimSpace(code)
	if sel == "" {
		return LoginResult{}, ErrLoginSessionNotFound
	}
	if code == "" {
		return LoginResult{}, ErrInvalidTwoStepCode
	}

	m.mu.Lock()
	pending := m.logins[sel]
	if pending == nil {
		pending = m.logins[AccountID(sel)]
	}
	if pending == nil {
		m.mu.Unlock()
		return LoginResult{}, ErrLoginSessionNotFound
	}
	if pending.busy {
		m.mu.Unlock()
		return LoginResult{}, ErrLoginSessionBusy
	}
	pending.busy = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if cur := m.logins[pending.id]; cur == pending {
			cur.busy = false
		}
		m.mu.Unlock()
	}()

	sess, err := pending.client.Login(ctx, pending.username, pending.password, code, nil)
	if err != nil {
		if errors.Is(err, account.ErrTwoFactorRequired) {
			return LoginResult{}, ErrInvalidTwoStepCode
		}
		return LoginResult{}, fmt.Errorf("%w: %v", ErrAuthenticationFailed, err)
	}
	info, err := m.finalizeAccount(ctx, pending.id, pending.username, pending.dir, pending.profile, sess)
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{
		Status:  LoginStatusLoggedIn,
		LoginID: pending.id,
		Account: &info,
	}, nil
}

func (m *Manager) finalizeAccount(ctx context.Context, id, username, dir string, profile *account.DeviceProfile, sess *account.StoreSession) (AccountInfo, error) {
	if err := account.SaveProfile(filepath.Join(dir, "device.json"), profile); err != nil {
		return AccountInfo{}, err
	}
	if err := account.SaveRunSession(filepath.Join(dir, "session.json"), sess); err != nil {
		return AccountInfo{}, err
	}
	if idJSON, err := json.MarshalIndent(map[string]string{
		"username":   username,
		"android_id": profile.AndroidID,
		"guid":       profile.GUID,
		"device_id":  profile.DeviceID,
	}, "", "  "); err == nil {
		_ = writeAtomic(filepath.Join(dir, "identity.json"), idJSON, 0o600)
	}
	cl, err := NewClient(profile, sess, ClientOptions{StateDir: dir, HTTPClient: m.http})
	if err != nil {
		return AccountInfo{}, err
	}
	reg := cl.Region(ctx)

	ma := &managedAccount{
		id:     id,
		name:   username,
		dir:    dir,
		region: reg,
		dsid:   sess.DSID,
		client: cl,
	}

	m.mu.Lock()
	delete(m.logins, id)
	replaced := false
	for i, a := range m.accounts {
		if a.id == id {
			m.accounts[i] = ma
			replaced = true
			break
		}
	}
	if !replaced {
		m.accounts = append(m.accounts, ma)
	}
	if m.defaultAccount == "" {
		m.defaultAccount = id
		_ = writeAtomic(m.defaultStatePath(), []byte(id+"\n"), 0o600)
	}
	def := m.defaultAccount
	m.mu.Unlock()
	return m.infoOf(ma, def), nil
}

// RemoveAccount logs out and removes the stored account matching selector.
func (m *Manager) RemoveAccount(selector string) error {
	sel := strings.TrimSpace(selector)
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, a := range m.accounts {
		if a.matches(sel) {
			m.accounts = append(m.accounts[:i], m.accounts[i+1:]...)
			if a.dir != m.stateDir {
				_ = os.RemoveAll(a.dir)
			}
			if m.defaultAccount == a.id {
				if len(m.accounts) > 0 {
					m.defaultAccount = m.accounts[0].id
				} else {
					m.defaultAccount = ""
				}
				_ = writeAtomic(m.defaultStatePath(), []byte(m.defaultAccount+"\n"), 0o600)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
}

// Dispatch posts subPlaybackDispatch for adamID using the context-selected (or default) account.
func (m *Manager) Dispatch(ctx context.Context, adamID string) (*DispatchResult, error) {
	a, err := m.pick(accountFromContext(ctx))
	if err != nil {
		return nil, err
	}
	return a.client.Dispatch(ctx, adamID)
}

// M3U8 returns the device master HLS playlist URL for adamID.
func (m *Manager) M3U8(ctx context.Context, adamID string) (string, error) {
	res, err := m.Dispatch(ctx, adamID)
	if err != nil {
		return "", err
	}
	return res.MasterURL, nil
}

// Key returns a hardware-accelerated *fairplay.Key for (adamID, keyURI),
// serving from the in-memory/disk 32-byte key cache and deduplicating
// concurrent requests for the same keyURI via singleflight.
func (m *Manager) Key(ctx context.Context, adamID, keyURI string) (*fairplay.Key, error) {
	keyURI = strings.TrimSpace(keyURI)
	if keyURI == "" {
		return nil, errors.New("amcore: empty keyURI")
	}
	if k, ok := m.keys.Get(keyURI); ok {
		return k, nil
	}
	a, err := m.pick(accountFromContext(ctx))
	if err != nil {
		return nil, err
	}

	m.flightMu.Lock()
	if f, ok := m.flights[keyURI]; ok {
		m.flightMu.Unlock()
		select {
		case <-f.done:
			return f.key, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &keyFlight{done: make(chan struct{})}
	m.flights[keyURI] = f
	m.flightMu.Unlock()

	go func() {
		// Use a detached timeout so one cancelled caller doesn't fail coalesced peers.
		fetchCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		km, ferr := a.client.FetchKey(fetchCtx, adamID, keyURI)
		if ferr == nil {
			f.key = km.Key
			m.keys.Put(keyURI, km.Key)
		} else {
			f.err = ferr
		}
		m.flightMu.Lock()
		delete(m.flights, keyURI)
		m.flightMu.Unlock()
		close(f.done)
	}()

	select {
	case <-f.done:
		return f.key, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// InvalidateKey evicts keyURI from memory and disk key caches.
func (m *Manager) InvalidateKey(keyURI string) {
	m.keys.Delete(strings.TrimSpace(keyURI))
}

// MediaUserToken returns a cached or freshly minted media-user-token for the
// account selected by selector (or the default account if selector is empty).
func (m *Manager) MediaUserToken(ctx context.Context, selector string, forceRefresh bool) (Token, error) {
	if selector == "" {
		selector = accountFromContext(ctx)
	}
	a, err := m.pick(selector)
	if err != nil {
		return Token{}, err
	}
	tok, ref, exp, err := a.client.MediaUserToken(ctx, forceRefresh)
	if err != nil {
		return Token{}, err
	}
	return Token{
		MusicToken:    tok,
		Region:        a.region,
		AccountID:     a.id,
		AccountName:   a.name,
		RefreshedAt:   ref,
		NextRefreshAt: exp,
	}, nil
}

// WebPlaybackURL returns the AAC-LC web-player HLS URL for adamID.
func (m *Manager) WebPlaybackURL(ctx context.Context, adamID string) (string, error) {
	a, err := m.pick(accountFromContext(ctx))
	if err != nil {
		return "", err
	}
	return a.client.WebPlaybackURL(ctx, adamID)
}

// Lyrics fetches TTML lyrics for adamID via AMP API.
func (m *Manager) Lyrics(ctx context.Context, adamID string, opts LyricsOptions) (string, error) {
	a, err := m.pick(accountFromContext(ctx))
	if err != nil {
		return "", err
	}
	return a.client.SongLyrics(ctx, adamID, opts)
}

// License fetches a Widevine license response via AMP API.
func (m *Manager) License(ctx context.Context, adamID, challengeB64, uri string) (string, error) {
	a, err := m.pick(accountFromContext(ctx))
	if err != nil {
		return "", err
	}
	return a.client.License(ctx, adamID, challengeB64, uri)
}

// Check runs a live FairPlay key probe on the selected (or default) account.
func (m *Manager) Check(ctx context.Context, selector string) (CheckResult, error) {
	a, err := m.pick(selector)
	if err != nil {
		return CheckResult{}, err
	}
	start := time.Now()
	if _, err := a.client.FetchKey(ctx, PrefetchAdamID, PrefetchKeyURI); err != nil {
		return CheckResult{}, err
	}
	return CheckResult{
		AccountID: a.id,
		Region:    a.region,
		Latency:   time.Since(start),
	}, nil
}

// SubscriptionStatus checks the subscription state of the selected (or default) account.
func (m *Manager) SubscriptionStatus(ctx context.Context, selector string) (SubscriptionStatus, error) {
	a, err := m.pick(selector)
	if err != nil {
		return SubscriptionStatus{}, err
	}
	return a.client.SubscriptionStatus(ctx)
}

// ListDeviceSlots queries all remote device slots bound to the selected (or default) account.
func (m *Manager) ListDeviceSlots(ctx context.Context, selector string) (*DeviceSlotList, error) {
	a, err := m.pick(selector)
	if err != nil {
		return nil, err
	}
	return a.client.ListDeviceSlots(ctx)
}

// RemoveDeviceSlot unbinds a remote device slot by GUID from the selected (or default) account.
func (m *Manager) RemoveDeviceSlot(ctx context.Context, selector, guid string) error {
	a, err := m.pick(selector)
	if err != nil {
		return err
	}
	return a.client.RemoveDeviceSlot(ctx, guid)
}
