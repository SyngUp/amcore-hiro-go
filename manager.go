package amcore

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	maxManagedAccounts             = 10
	defaultPendingLoginTTL         = 5 * time.Minute
	defaultPendingLoginMaxFailures = 5
	defaultAccountDegradeCooldown  = 60 * time.Second
	detachedFlightTimeout          = 3 * time.Minute
)

// PlaybackRouteEvent describes which account served a pooled playback call
// (Dispatch, M3U8, or Key), allowing callers to surface same-region load
// balancing and cross-region spillover activity.
type PlaybackRouteEvent struct {
	Op            string // "dispatch", "m3u8", or "key"
	AdamID        string
	TargetRegion  string
	AccountID     string
	AccountName   string
	AccountRegion string
	PoolSize      int  // total eligible candidates (primary + verified peers)
	PrimaryCount  int  // candidates in TargetRegion
	CrossRegion   bool // true when served by a peer-storefront account
	Failover      bool // true when an earlier candidate failed before success
}

// PlaybackCacheEvent reports a playback manifest or FairPlay key served from
// Manager or PlaybackAccount cache before account-pool dispatch.
// For [PrefetchKeyURI] key hits, AdamID is normalized to [PrefetchAdamID] to
// match [PlaybackRouteEvent]. No URLs, key material, cookies, or tokens are
// ever included in this event.
type PlaybackCacheEvent struct {
	Op     string // "m3u8", "classic", or "key"
	AdamID string
	Tier   string // "memory" or "disk"
	Bound  bool   // true when served on a bound PlaybackAccount rather than pooled Manager
}

// CrossRegionRefusalEvent describes a peer-storefront regional refusal
// (3076/3077/3046/-1002) observed during pooled playback dispatch, allowing
// callers (such as EAFP batch downloaders) to trigger on-demand eligibility
// verification for remaining tracks after a failure.
type CrossRegionRefusalEvent struct {
	Op            string // "dispatch", "m3u8", "classic", or "key"
	AdamID        string
	TargetRegion  string
	AccountID     string
	AccountName   string
	AccountRegion string
}

type accountContextKey struct{}

type contextSelector struct {
	value      string
	regionOnly bool
}

// WithAccount attaches an account selector (account ID, Apple ID, DSID, or
// fallback region) to ctx so [Manager] operations route to that account,
// overriding any outer [WithAccount] or [WithRegion].
func WithAccount(ctx context.Context, selector string) context.Context {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return ctx
	}
	return context.WithValue(ctx, accountContextKey{}, contextSelector{value: selector})
}

// AccountFromContext returns the explicit account selector attached to ctx via
// [WithAccount], or "" if none (or if [WithRegion] is active).
func AccountFromContext(ctx context.Context) string {
	return accountFromContext(ctx)
}

// WithRegion attaches a storefront region selector to ctx so [Manager]
// operations route across non-excluded accounts in region (and verified
// cross-region peers when enabled), even when an account directory or ID
// literally matches a two-letter storefront code (e.g. "jp" or "cn"). A nested
// [WithAccount] overrides an outer WithRegion.
func WithRegion(ctx context.Context, region string) context.Context {
	region = strings.TrimSpace(region)
	if region == "" {
		return ctx
	}
	return context.WithValue(ctx, accountContextKey{}, contextSelector{value: region, regionOnly: true})
}

// RegionFromContext returns the storefront region attached to ctx via
// [WithRegion], or "" if none (or if [WithAccount] is active).
func RegionFromContext(ctx context.Context) string {
	sel, regionOnly := selectorFromContext(ctx)
	if !regionOnly {
		return ""
	}
	return sel
}

func accountFromContext(ctx context.Context) string {
	sel, regionOnly := selectorFromContext(ctx)
	if regionOnly {
		return ""
	}
	return sel
}

func selectorFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	switch v := ctx.Value(accountContextKey{}).(type) {
	case contextSelector:
		return strings.TrimSpace(v.value), v.regionOnly
	case string:
		return strings.TrimSpace(v), false
	default:
		return "", false
	}
}

// ManagerOptions configures [Open].
type ManagerOptions struct {
	// KeyCacheDir optionally persists 32-byte FairPlay keys on disk.
	// When empty, keys are stored under <stateDir>/keys.
	KeyCacheDir string
	// DisableDiskKeyCache keeps FairPlay keys in memory only.
	DisableDiskKeyCache bool
	// MaxMemKeys configures the in-memory FairPlay key LRU capacity (<= 0 uses default).
	MaxMemKeys int
	// MaxDiskKeys configures the on-disk FairPlay .key file retention cap (<= 0 uses default).
	MaxDiskKeys int
	// M3U8CacheSize configures the in-memory master M3U8 LRU capacity (<= 0 uses default).
	M3U8CacheSize int
	// M3U8CacheTTL configures how long resolved master M3U8 URLs are cached (<= 0 uses default).
	M3U8CacheTTL time.Duration
	// DisableM3U8Cache disables the Manager-level master M3U8 cache.
	DisableM3U8Cache bool
	// MVWebPlaybackCacheTTL configures how long resolved music-video webPlayback
	// manifests are cached in memory (<= 0 uses default 15m). Disabled when
	// DisableM3U8Cache is true (concurrent requests still coalesce via singleflight).
	MVWebPlaybackCacheTTL time.Duration
	// MVKeyCacheTTL configures how long unwrapped music-video FairPlay keys are
	// cached in bounded in-memory LRU storage (<= 0 uses default 30m).
	MVKeyCacheTTL time.Duration
	// StoreMaxParallel, StoreRequestsPerSecond, and StoreRequestBurst configure
	// each account's StoreGate pacing subPlaybackDispatch and /music/fps calls
	// (<= 0 falls back to DefaultStore* conservative defaults).
	StoreMaxParallel       int
	StoreRequestsPerSecond int
	StoreRequestBurst      int
	// DisableStoreGate disables automatic per-account StoreGate pacing.
	DisableStoreGate bool
	// HTTPClient optionally overrides the outbound HTTP client shared across
	// managed accounts. Callers supplying a custom non-*http.Transport
	// RoundTripper should route [IsAppleGSAHost] requests through a transport
	// configured with [WithAppleRootCAs] so gsa.apple.com device provisioning
	// succeeds on Linux and Windows without broadening root trust globally.
	HTTPClient *http.Client
	// AMPClient optionally overrides the shared AMP API client used across all
	// managed accounts (sharing one web-player JWT cache and AMP RequestGate).
	// When nil, Manager creates one shared ampapi.Client automatically.
	AMPClient *ampapi.Client
	// CrossRegionMode controls whether stateless playback requests (Dispatch,
	// M3U8, Key) may spill over or load-balance across catalog-verified peer
	// storefronts. Default CrossRegionOff strictly isolates requests to the
	// target storefront.
	CrossRegionMode CrossRegionMode
	// Health optionally supplies additional host observations when ranking
	// pooled candidates. Feed it from OnAccountOutcome and other host calls.
	// Explicit account selection is never overridden.
	Health *AccountHealth
	// OnAccountOutcome is an optional callback invoked after a pooled playback
	// call succeeds (err == nil) or hits an account-level error
	// (ErrSessionExpired, ErrDeviceLimitReached, ErrSubscriptionInactive).
	OnAccountOutcome func(accountID string, err error)
	// OnPlaybackRoute is an optional callback invoked after a pooled playback
	// call (Dispatch, M3U8, or Key) succeeds, carrying caller ctx and routing
	// details for same-region and cross-region load balancing observability.
	OnPlaybackRoute func(ctx context.Context, ev PlaybackRouteEvent)
	// OnCrossRegionRefusal is an optional callback invoked when a peer-region
	// account returns [ErrRegionalUnavailable] during pooled playback dispatch.
	OnCrossRegionRefusal func(ctx context.Context, ev CrossRegionRefusalEvent)
	// OnPlaybackCacheHit is an optional callback invoked when a playback
	// manifest (M3U8, ClassicDispatch) or FairPlay key (Key, PrepareKeys,
	// PrefetchKeys) is served directly from Manager or PlaybackAccount cache
	// before account-pool dispatch. When nil, cache lookups incur zero extra
	// allocations or lock contention.
	OnPlaybackCacheHit func(ctx context.Context, ev PlaybackCacheEvent)
	// StorageCodec optionally seals and opens persisted device.json and
	// session.json files. When non-nil, plaintext files loaded on Open are
	// eagerly migrated to encrypted envelopes after whole-account preflight.
	StorageCodec StorageCodec
}

type managedAccount struct {
	// Created for pending discovery or the first playback binding. Each login
	// owns a different lifetime, even if the storefront and ID are unchanged.
	lifetime      context.Context
	retire        context.CancelFunc
	loginRevision uint64
	id            string
	name          string
	dir           string
	duplicateDirs []string // older managers could persist both canonical and legacy sessions
	region        string   // fixed for the lifetime of the account's cache scope
	discovered    atomic.Pointer[string]
	dsid          string
	client        *Client
	locked        bool
	degradedUntil atomic.Int64 // UnixNano deadline when marked degraded on account-level errors
	poolInFlight  atomic.Int64 // Active pool dispatches claimed before HTTP/StoreGate entry
}

func (a *managedAccount) effectiveLoad() int {
	if a == nil {
		return 0
	}
	load := int(a.poolInFlight.Load())
	if a.client != nil {
		if cl := a.client.storeLoad(); cl > load {
			load = cl
		}
	}
	return load
}

func (a *managedAccount) isSaturated(now time.Time) bool {
	if a == nil || a.client == nil {
		return true
	}
	if a.isDegraded(now) || a.client.storeCooldown() > 0 {
		return true
	}
	if a.effectiveLoad() >= a.client.storeParallelLimit() {
		return true
	}
	return a.client.storeTokenDepleted()
}

func (a *managedAccount) isDegraded(now time.Time) bool {
	if a == nil {
		return false
	}
	until := a.degradedUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (a *managedAccount) markDegraded(now time.Time, d time.Duration) {
	if a == nil || d <= 0 {
		return
	}
	until := now.Add(d).UnixNano()
	for {
		cur := a.degradedUntil.Load()
		if cur >= until {
			return
		}
		if a.degradedUntil.CompareAndSwap(cur, until) {
			return
		}
	}
}

func (a *managedAccount) clearDegraded() {
	if a != nil && a.degradedUntil.Load() != 0 {
		a.degradedUntil.Store(0)
	}
}

type pendingLogin struct {
	id         string
	username   string
	password   []byte
	dir        string
	devID      fairplay.DeviceIdentity
	profile    *account.DeviceProfile
	client     *account.StoreClient
	loginFn    func(ctx context.Context, username, password, code string) (*account.StoreSession, error)
	busy       bool
	cancelled  bool
	failures   int
	created    time.Time
	baseRev    uint64
	hasBaseRev bool
}

func (p *pendingLogin) wipeSecret() {
	if p == nil {
		return
	}
	clear(p.password)
	p.password = nil
}

func (p *pendingLogin) wipe() {
	if p == nil {
		return
	}
	clear(p.password)
	p.password = nil
	p.username = ""
	p.dir = ""
	p.profile = nil
	p.client = nil
	p.loginFn = nil
}

type keyFlight struct {
	done     chan struct{}
	promoter *ampapi.PriorityPromoter
	key      *fairplay.Key
	err      error
}

type m3u8Flight = manifestFlight[string]

type leaseFlight struct {
	done  chan struct{}
	lease *LeaseState
	err   error
}

// Manager is the in-process multi-account native Apple Music engine.
// It replaces all out-of-process wrapper clients, runtime hosts, and loopback
// HTTP shims with direct Go method calls and hardware-accelerated decryption.
type Manager struct {
	stateDir             string
	http                 *http.Client
	amp                  *ampapi.Client
	keys                 *KeyStore
	m3u8                 *m3u8Cache
	classicCache         *classicCache
	mvWebPlayback        *schedule.Cache[string, ampapi.WebPlaybackVideo]
	mvWebPlaybackTTL     time.Duration
	mvKeys               *schedule.Cache[string, *KeyMaterial]
	mvKeyTTL             time.Duration
	disableStoreGate     bool
	storeMaxParallel     int
	storeRPS             int
	storeBurst           int
	crossRegionMode      CrossRegionMode
	crossRegion          *crossRegionCache
	peerHolds            *peerHoldTracker
	health               *AccountHealth
	onAccountOutcome     func(accountID string, err error)
	onPlaybackRoute      func(ctx context.Context, ev PlaybackRouteEvent)
	onCrossRegionRefusal func(ctx context.Context, ev CrossRegionRefusalEvent)
	onPlaybackCacheHit   func(ctx context.Context, ev PlaybackCacheEvent)
	storageCodec         StorageCodec

	mu                 sync.RWMutex
	bindingsClosed     bool
	discovery          sync.WaitGroup
	accounts           []*managedAccount
	poolRevision       uint64 // changes whenever a login is added, replaced or removed
	accountOrder       []string
	schedulingExcluded []string
	defaultAccount     string
	logins             map[string]*pendingLogin
	nowFn              func() time.Time
	pendingLoginTTL    time.Duration
	pendingMaxFails    int

	flightMu       sync.Mutex
	flights        map[string]*keyFlight
	manifestMu     sync.Mutex
	m3u8Flights    map[string]*m3u8Flight
	classicFlights map[string]*classicFlight
	leaseMu        sync.Mutex
	leases         map[string]*LeaseState
	leaseFlights   map[string]*leaseFlight
	lbMu           sync.Mutex
	lbCursor       atomic.Uint64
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
	maxMem := opts.MaxMemKeys
	if maxMem <= 0 {
		maxMem = defaultKeyCacheSize
	}
	ks := NewKeyStore(keyDir, maxMem)
	if opts.MaxDiskKeys > 0 {
		ks.SetMaxDisk(opts.MaxDiskKeys)
	}
	var m3u8Store *m3u8Cache
	var classicStore *classicCache
	if !opts.DisableM3U8Cache {
		m3u8Store = newM3U8Cache(opts.M3U8CacheSize, opts.M3U8CacheTTL)
		classicStore = newClassicCache(opts.M3U8CacheSize, opts.M3U8CacheTTL)
	}
	mvWPTTL := opts.MVWebPlaybackCacheTTL
	if mvWPTTL <= 0 {
		mvWPTTL = defaultMVWebPlaybackCacheTTL
		if opts.M3U8CacheTTL > 0 && opts.M3U8CacheTTL < mvWPTTL {
			mvWPTTL = opts.M3U8CacheTTL
		}
	}
	if opts.DisableM3U8Cache {
		mvWPTTL = 0
	}
	mvKeyTTL := opts.MVKeyCacheTTL
	if mvKeyTTL <= 0 {
		mvKeyTTL = defaultMVKeyCacheTTL
	}

	hc := opts.HTTPClient
	if hc == nil {
		hc = defaultStoreHTTPClient()
	}
	ampClient := opts.AMPClient
	if ampClient == nil {
		ampClient = ampapi.NewClient(ampapi.Config{HTTPClient: hc})
	}

	m := &Manager{
		stateDir:             absDir,
		http:                 hc,
		amp:                  ampClient,
		keys:                 ks,
		m3u8:                 m3u8Store,
		classicCache:         classicStore,
		mvWebPlayback:        schedule.NewCache[string, ampapi.WebPlaybackVideo](defaultMVWebPlaybackCacheBytes),
		mvWebPlaybackTTL:     mvWPTTL,
		mvKeys:               schedule.NewCache[string, *KeyMaterial](defaultMVKeyCacheBytes),
		mvKeyTTL:             mvKeyTTL,
		disableStoreGate:     opts.DisableStoreGate,
		storeMaxParallel:     opts.StoreMaxParallel,
		storeRPS:             opts.StoreRequestsPerSecond,
		storeBurst:           opts.StoreRequestBurst,
		crossRegionMode:      opts.CrossRegionMode,
		crossRegion:          newCrossRegionCache(),
		peerHolds:            newPeerHoldTracker(),
		health:               opts.Health,
		onAccountOutcome:     opts.OnAccountOutcome,
		onPlaybackRoute:      opts.OnPlaybackRoute,
		onCrossRegionRefusal: opts.OnCrossRegionRefusal,
		onPlaybackCacheHit:   opts.OnPlaybackCacheHit,
		storageCodec:         opts.StorageCodec,
		logins:               map[string]*pendingLogin{},
		flights:              map[string]*keyFlight{},
		m3u8Flights:          map[string]*m3u8Flight{},
		classicFlights:       map[string]*classicFlight{},
		leases:               map[string]*LeaseState{},
		leaseFlights:         map[string]*leaseFlight{},
	}
	if m.crossRegionMode == CrossRegionEAFP {
		m.lbCursor.Store(rand.Uint64())
	}
	m.loadAccounts()
	m.loadDefaultAccount()
	m.discoverStorefronts()
	return m, nil
}

func (m *Manager) clientOptions(stateDir string) ClientOptions {
	opts := ClientOptions{
		StateDir:         stateDir,
		HTTPClient:       m.http,
		AMPClient:        m.amp,
		DisableStoreGate: m.disableStoreGate,
		StorageCodec:     m.storageCodec,
	}
	if !m.disableStoreGate {
		maxPar := m.storeMaxParallel
		if maxPar <= 0 {
			maxPar = DefaultStoreMaxParallel
		}
		rps := m.storeRPS
		if rps <= 0 {
			rps = DefaultStoreRequestsPerSecond
		}
		burst := m.storeBurst
		if burst <= 0 {
			burst = DefaultStoreRequestBurst
		}
		gate := ampapi.NewRequestGate(maxPar, rps, burst)
		if m.storeRPS <= 0 {
			gate.EnableAdaptiveRate(defaultStoreAdaptiveMinRPS, defaultStoreAdaptiveMaxRPS)
		}
		opts.StoreGate = gate
	}
	return opts
}

// StateDir returns the absolute root state directory of m.
func (m *Manager) StateDir() string { return m.stateDir }

// AMPClient returns the shared AMP API client used across managed accounts.
func (m *Manager) AMPClient() *ampapi.Client { return m.amp }

// KeyStore returns the shared memory+disk FairPlay key store used by m.
func (m *Manager) KeyStore() *KeyStore {
	if m == nil {
		return nil
	}
	return m.keys
}

// Close releases resources held by m, clears pending login credentials, and
// stops all local playback leases. It revokes existing playback bindings
// and prevents creating new ones.
func (m *Manager) Close() error {
	now := m.now()
	m.mu.Lock()
	m.bindingsClosed = true
	for _, a := range m.accounts {
		if a.retire != nil {
			a.retire()
		}
		if a.client != nil {
			a.client.tokMu.Lock()
			a.client.retireTokensLocked()
			a.client.tokMu.Unlock()
		}
	}
	for id, p := range m.logins {
		delete(m.logins, id)
		if p != nil {
			if p.busy {
				p.cancelled = true
			} else {
				p.wipe()
			}
		}
	}
	m.leaseMu.Lock()
	for _, l := range m.leases {
		l.Stop(now)
	}
	clear(m.leases)
	clear(m.leaseFlights)
	m.leaseMu.Unlock()
	m.mu.Unlock()
	m.discovery.Wait()
	return nil
}

func (m *Manager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m *Manager) loginTTL() time.Duration {
	if m.pendingLoginTTL > 0 {
		return m.pendingLoginTTL
	}
	return defaultPendingLoginTTL
}

func (m *Manager) loginMaxFailures() int {
	if m.pendingMaxFails > 0 {
		return m.pendingMaxFails
	}
	return defaultPendingLoginMaxFailures
}

func (m *Manager) pruneExpiredLoginsLocked(now time.Time) {
	ttl := m.loginTTL()
	for id, p := range m.logins {
		if p == nil {
			delete(m.logins, id)
			continue
		}
		if !p.busy && now.Sub(p.created) > ttl {
			delete(m.logins, id)
			p.wipe()
		}
	}
}

func (m *Manager) clearPendingLoginLocked(id string) {
	p, ok := m.logins[id]
	if !ok {
		return
	}
	delete(m.logins, id)
	if p != nil {
		if p.busy {
			p.cancelled = true
		} else {
			p.wipe()
		}
	}
}

func cleanSixDigitCode(raw string) (string, bool) {
	clean := strings.Join(strings.Fields(raw), "")
	if len(clean) != 6 {
		return "", false
	}
	for i := 0; i < len(clean); i++ {
		if clean[i] < '0' || clean[i] > '9' {
			return "", false
		}
	}
	return clean, true
}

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
	// Preserve the existing precedence: single-account root, canonical,
	// legacy. Record duplicate session locations so logout covers them too.
	m.loadAccount(m.stateDir, "")
	for _, sub := range []string{"accounts", "instances"} {
		parent := filepath.Join(m.stateDir, sub)
		entries, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				m.loadAccount(filepath.Join(parent, e.Name()), e.Name())
			}
		}
	}
}

func (m *Manager) loadAccount(dir, id string) {
	pf := preflightAccountDir(dir, m.storageCodec)
	if pf.recoverErr != nil {
		slog.Warn("amcore: pending commit recovery failed", "dir", dir, "error", pf.recoverErr)
		m.recordLockedAccount(dir, id)
		return
	}
	if !pf.devExists && !pf.sessExists {
		return
	}
	if (pf.devExists && isLockedOrCorrupt(pf.devErr)) || (pf.sessExists && isLockedOrCorrupt(pf.sessErr)) {
		slog.Warn("amcore: saved account is locked or corrupt", "dir", dir, "device_err", pf.devErr, "session_err", pf.sessErr)
		m.recordLockedAccount(dir, id)
		return
	}
	if pf.devExists && pf.devErr == nil && !pf.sessExists {
		// Orphan device.json without an active session (e.g. after logout).
		if m.storageCodec != nil && !pf.devEncrypted && len(pf.devRaw) > 0 {
			if sealed, err := m.storageCodec.Seal(account.PurposeDevice, pf.devRaw); err != nil {
				slog.Warn("amcore: cannot migrate orphan device.json", "error", err)
				m.recordLockedAccount(dir, id)
			} else if err := writeAtomic(pf.devPath, sealed, 0o600); err != nil {
				slog.Warn("amcore: cannot write migrated orphan device.json", "error", err)
				m.recordLockedAccount(dir, id)
			}
		}
		return
	}
	if pf.devErr != nil || pf.sessErr != nil {
		err := pf.devErr
		if err == nil {
			err = pf.sessErr
		}
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("amcore: cannot load saved account", "error", err)
		}
		return
	}
	if m.storageCodec != nil {
		if err := migratePlaintextAccountDir(dir, pf, m.storageCodec); err != nil {
			slog.Warn("amcore: cannot migrate account credentials", "dir", dir, "error", err)
			m.recordLockedAccount(dir, id)
			return
		}
	}
	cl, err := newClient(pf.profile, pf.session, m.clientOptions(dir), pf.sessPath)
	if err != nil {
		slog.Warn("amcore: cannot initialize saved account client", "error", err)
		return
	}
	name, dsid := readAccountName(dir, cl), cl.Session().DSID
	if id == "" {
		id = AccountID(name)
	}
	for _, a := range m.accounts {
		if a.locked {
			if a.id == id || a.dir == dir {
				return
			}
			continue
		}
		// Never merge accounts solely on a display name, device or region.
		if a.dsid == dsid && (a.id == id ||
			(a.name != dsid && matchesLoginID(id, a.name)) ||
			(name != dsid && matchesLoginID(a.id, name))) {
			a.duplicateDirs = append(a.duplicateDirs, dir)
			if a.name == dsid {
				a.name = name
			}
			return
		}
		if a.id == id {
			return
		}
	}
	m.accounts = append(m.accounts, &managedAccount{
		id: id, name: name, dir: dir, region: cl.lookupRegion(nil),
		dsid: dsid, client: cl,
	})
}

func (m *Manager) defaultStatePath() string {
	return filepath.Join(m.stateDir, "default_account.txt")
}

func (m *Manager) loadDefaultAccount() {
	raw, err := os.ReadFile(m.defaultStatePath())
	if err == nil {
		if i := m.accountIndexLocked(strings.TrimSpace(string(raw))); i >= 0 && !m.accounts[i].locked {
			m.defaultAccount = m.accounts[i].id
		}
	}
}

func identityUsername(dir string) string {
	if raw, err := os.ReadFile(filepath.Join(dir, "identity.json")); err == nil {
		var idDoc struct {
			Username string `json:"username"`
		}
		if json.Unmarshal(raw, &idDoc) == nil && strings.TrimSpace(idDoc.Username) != "" {
			return strings.TrimSpace(idDoc.Username)
		}
	}
	return ""
}

func readAccountName(dir string, cl *Client) string {
	if name := identityUsername(dir); name != "" {
		return name
	}
	if cl != nil && cl.Session() != nil && cl.Session().DSID != "" {
		return cl.Session().DSID
	}
	return filepath.Base(dir)
}

func (m *Manager) infoOf(a *managedAccount, defSel string) AccountInfo {
	if a.locked {
		return AccountInfo{
			ID:     a.id,
			Name:   a.name,
			Ready:  false,
			Locked: true,
		}
	}
	return AccountInfo{
		ID:      a.id,
		Name:    a.name,
		Region:  a.regionCode(),
		DSID:    a.dsid,
		Ready:   true,
		Default: defSel != "" && a.id == defSel,
	}
}

func (a *managedAccount) matches(selector string) bool {
	s := strings.TrimSpace(selector)
	if s == "" {
		return false
	}
	if matchesAccountSelector(a.id, a.name, a.dsid, s) {
		return true
	}
	if a.locked && matchesLoginID(a.id, s) {
		return true
	}
	for _, dir := range a.duplicateDirs {
		if strings.EqualFold(filepath.Base(dir), s) {
			return true
		}
	}
	return false
}

// Keep selectors derived from account snapshots consistent with Manager,
// including legacy directories and logins that lack identity.json.
func matchesAccountSelector(id, name, dsid, sel string) bool {
	return strings.EqualFold(id, sel) || strings.EqualFold(name, sel) ||
		(dsid != "" && dsid == sel) || (name != "" && matchesLoginID(sel, name)) ||
		(name == dsid && matchesLoginID(id, sel))
}

// An actual directory ID takes precedence over derived aliases. Never
// choose between conflicting identities by account order during logout.
func (m *Manager) accountIndexLocked(sel string) int {
	if sel == "" {
		return -1
	}
	for i, a := range m.accounts {
		if strings.EqualFold(a.id, sel) {
			return i
		}
	}
	match := -1
	for i, a := range m.accounts {
		if a.matches(sel) {
			if match >= 0 {
				return -1
			}
			match = i
		}
	}
	return match
}

func matchesLoginID(id, username string) bool {
	switch len(id) {
	case 32:
		return strings.EqualFold(id, AccountID(username))
	case 36:
		return strings.EqualFold(id, legacyInstanceUUID(username)) ||
			strings.EqualFold(id, legacyInstanceUUID(strings.ToLower(username)))
	}
	return false
}

// A login accepts a username, not an arbitrary selector. In particular, a
// username that looks like another account's DSID must never select its device.
func (m *Manager) loginAccountLocked(user string) (*managedAccount, error) {
	var existing *managedAccount
	for _, a := range m.accounts {
		if a.locked {
			if strings.EqualFold(a.name, user) || matchesLoginID(a.id, user) ||
				(a.dir == m.stateDir && strings.EqualFold(identityUsername(a.dir), user)) {
				return nil, ErrCredentialLocked
			}
			if a.dir == m.stateDir && identityUsername(a.dir) == "" {
				if rootProf, rerr := account.LoadProfileWithCodec(filepath.Join(a.dir, "device.json"), m.storageCodec); rerr == nil && matchesLoginDevice(rootProf, user) {
					return nil, ErrCredentialLocked
				}
			}
			continue
		}
		matches := strings.EqualFold(a.name, user)
		if a.name == a.dsid {
			// When identity.json is absent the display name is just the DSID.
			if a.dir == m.stateDir {
				matches = a.client != nil && matchesLoginDevice(a.client.Profile(), user)
			} else {
				matches = matchesLoginID(a.id, user)
			}
		}
		if matches {
			if existing != nil {
				return nil, fmt.Errorf("%w: conflicting stored accounts", ErrCredentialsUnusable)
			}
			existing = a
		}
	}
	return existing, nil
}

func matchesLoginDevice(profile *account.DeviceProfile, user string) bool {
	aid, err := fairplay.AndroidIDFromUsername(user)
	return err == nil && profile != nil && strings.EqualFold(profile.AndroidID, aid)
}

// A profile can outlive a session, including after logout. Check deterministic
// legacy paths even if Open could not load an authenticated account there.
func (m *Manager) loginDevice(user string, existing *managedAccount) (string, *account.DeviceProfile, error) {
	if existing != nil {
		profile, err := account.LoadProfileWithCodec(filepath.Join(existing.dir, "device.json"), m.storageCodec)
		return existing.dir, profile, err
	}
	canonical := filepath.Join(m.stateDir, "accounts", AccountID(user))
	dirs := []string{canonical, filepath.Join(m.stateDir, "instances", legacyInstanceUUID(user))}
	if lower := strings.ToLower(user); lower != user {
		dirs = append(dirs, filepath.Join(m.stateDir, "instances", legacyInstanceUUID(lower)))
	}
	for _, dir := range dirs {
		if name := identityUsername(dir); name != "" && !strings.EqualFold(name, user) {
			return "", nil, fmt.Errorf("%w: conflicting stored username", ErrCredentialsUnusable)
		}
		profile, err := account.LoadProfileWithCodec(filepath.Join(dir, "device.json"), m.storageCodec)
		if !errors.Is(err, os.ErrNotExist) {
			return dir, profile, err
		}
	}
	// A single-account root may coexist with unrelated managed accounts.
	// Never use its device for an unidentified or different user.
	name := identityUsername(m.stateDir)
	if name == "" || strings.EqualFold(name, user) {
		profile, err := account.LoadProfileWithCodec(filepath.Join(m.stateDir, "device.json"), m.storageCodec)
		if (name != "" && !errors.Is(err, os.ErrNotExist)) || matchesLoginDevice(profile, user) {
			return m.stateDir, profile, err
		}
	}
	return canonical, nil, nil
}

func (m *Manager) firstUnlockedAccountLocked() *managedAccount {
	for _, a := range m.accounts {
		if !a.locked {
			return a
		}
	}
	return nil
}

// Accounts lists all accounts managed by m (including locked accounts).
func (m *Manager) Accounts() []AccountInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AccountInfo, 0, len(m.accounts))
	def := m.defaultAccount
	if def == "" {
		if first := m.firstUnlockedAccountLocked(); first != nil {
			def = first.id
		}
	}
	for _, a := range m.accounts {
		out = append(out, m.infoOf(a, def))
	}
	return out
}

// Ready reports whether at least one unlocked authenticated account is available.
func (m *Manager) Ready() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.firstUnlockedAccountLocked() != nil
}

// Regions returns the deduplicated list of lowercase storefronts across all unlocked accounts.
func (m *Manager) Regions() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var regions []string
	for _, a := range m.accounts {
		if a.locked {
			continue
		}
		if region := a.regionCode(); region != "" && !slices.Contains(regions, region) {
			regions = append(regions, region)
		}
	}
	if regions == nil {
		return []string{}
	}
	return regions
}

// SetDefault selects the preferred account used when no explicit selector is
// supplied or when a region selector matches multiple accounts.
func (m *Manager) SetDefault(selector string) error {
	sel := strings.TrimSpace(selector)
	m.mu.Lock()
	defer m.mu.Unlock()
	if sel != "" {
		i := m.accountIndexLocked(sel)
		if i < 0 {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
		}
		if m.accounts[i].locked {
			return ErrCredentialLocked
		}
		sel = m.accounts[i].id
	}
	m.defaultAccount = sel
	_ = writeAtomic(m.defaultStatePath(), []byte(sel+"\n"), 0o600)
	return nil
}

// SetAccountOrder arranges accounts in caller-specified priority order (by
// account ID, Apple ID, DSID, or legacy UUID) for same-region pools, region
// selection, and default fallback without altering an explicit [SetDefault]
// choice. Accounts not listed in ids retain their relative order after listed
// accounts. Safe for concurrent use.
func (m *Manager) SetAccountOrder(ids []string) {
	if m == nil {
		return
	}
	order := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		order = append(order, id)
	}
	m.mu.Lock()
	m.accountOrder = order
	m.applyAccountOrderLocked()
	m.mu.Unlock()
	if m.crossRegionMode != CrossRegionEAFP {
		m.lbCursor.Store(0)
	}
}

func (m *Manager) applyAccountOrderLocked() {
	if len(m.accountOrder) == 0 || len(m.accounts) <= 1 {
		return
	}
	rankOf := func(a *managedAccount) int {
		if a == nil {
			return len(m.accountOrder) + 1
		}
		for i, sel := range m.accountOrder {
			if a.matches(sel) {
				return i
			}
		}
		return len(m.accountOrder)
	}
	slices.SortStableFunc(m.accounts, func(a, b *managedAccount) int {
		return rankOf(a) - rankOf(b)
	})
}

// SetSchedulingExcluded marks the listed accounts (by account ID, Apple ID,
// DSID, or legacy UUID) as disabled for pooled playback scheduling. Excluded
// accounts are strictly omitted from both same-region primary pools and
// cross-region peer pools (EAFP, Spillover, Active); if every account for a
// requested storefront is excluded, pooled selection returns ErrAccountNotFound
// (or ErrNoAccount when no selector is given and all accounts are excluded).
// Explicit single-account selectors (including [WithAccount] with an account
// ID and [Manager.BindPlayback]) are unaffected. Calling SetSchedulingExcluded
// replaces the previous exclusion set; nil or an empty slice re-enables
// scheduling for all accounts. Safe for concurrent use.
func (m *Manager) SetSchedulingExcluded(ids []string) {
	if m == nil {
		return
	}
	excluded := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		excluded = append(excluded, id)
	}
	m.mu.Lock()
	m.schedulingExcluded = excluded
	m.mu.Unlock()
}

func (m *Manager) isSchedulingExcludedLocked(a *managedAccount) bool {
	if a == nil {
		return false
	}
	if a.locked {
		return true
	}
	if len(m.schedulingExcluded) == 0 {
		return false
	}
	for _, sel := range m.schedulingExcluded {
		if a.matches(sel) {
			return true
		}
	}
	return false
}

func (m *Manager) isAccountSchedulingExcluded(a *managedAccount) bool {
	if m == nil || a == nil {
		return false
	}
	m.mu.RLock()
	excluded := m.isSchedulingExcludedLocked(a)
	m.mu.RUnlock()
	return excluded
}

func (m *Manager) pick(selector string) (*managedAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.pickLocked(selector)
}

func (m *Manager) pickLocked(selector string) (*managedAccount, error) {
	if len(m.accounts) == 0 {
		return nil, ErrNoAccount
	}
	sel := strings.TrimSpace(selector)
	if sel != "" {
		if i := m.accountIndexLocked(sel); i >= 0 {
			if m.accounts[i].locked {
				return nil, ErrCredentialLocked
			}
			return m.accounts[i], nil
		}
		var firstRegion *managedAccount
		for _, a := range m.accounts {
			if a.locked || !strings.EqualFold(a.regionCode(), sel) {
				continue
			}
			if m.defaultAccount != "" && a.id == m.defaultAccount {
				return a, nil
			}
			if firstRegion == nil {
				firstRegion = a
			}
		}
		if firstRegion != nil {
			return firstRegion, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
	}
	if m.defaultAccount != "" {
		for _, a := range m.accounts {
			if !a.locked && a.id == m.defaultAccount {
				return a, nil
			}
		}
	}
	if first := m.firstUnlockedAccountLocked(); first != nil {
		return first, nil
	}
	return nil, ErrNoAccount
}

func (m *Manager) pickRegion(region string) (*managedAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.pickRegionLocked(region)
}

func (m *Manager) pickRegionLocked(region string) (*managedAccount, error) {
	if m.firstUnlockedAccountLocked() == nil {
		return nil, ErrNoAccount
	}
	reg := strings.TrimSpace(region)
	if reg != "" {
		var firstRegion *managedAccount
		for _, a := range m.accounts {
			if a.locked || m.isSchedulingExcludedLocked(a) {
				continue
			}
			if !strings.EqualFold(a.regionCode(), reg) {
				continue
			}
			if m.defaultAccount != "" && a.id == m.defaultAccount {
				return a, nil
			}
			if firstRegion == nil {
				firstRegion = a
			}
		}
		if firstRegion != nil {
			return firstRegion, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, region)
	}
	if m.defaultAccount != "" {
		for _, a := range m.accounts {
			if !a.locked && a.id == m.defaultAccount && !m.isSchedulingExcludedLocked(a) {
				return a, nil
			}
		}
	}
	for _, a := range m.accounts {
		if !a.locked && !m.isSchedulingExcludedLocked(a) {
			return a, nil
		}
	}
	return nil, ErrNoAccount
}

func (m *Manager) pickScheduled(ctx context.Context) (*managedAccount, error) {
	sel, regionOnly := selectorFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.accounts) == 0 {
		return nil, ErrNoAccount
	}
	if !regionOnly && sel != "" {
		if i := m.accountIndexLocked(sel); i >= 0 {
			if m.accounts[i].locked {
				return nil, ErrCredentialLocked
			}
			return m.accounts[i], nil
		}
	}
	return m.pickRegionLocked(sel)
}

// Cache and flight keys must change together. A dispatch that finishes
// after another login can only populate its original, now retired scope.
func (a *managedAccount) playbackScope() string {
	return fmt.Sprintf("account:%d:%s:%s", a.loginRevision, a.region, a.id)
}

// regionScopeLocked identifies a snapshot of the load-balanced pool.
func (m *Manager) regionScopeLocked(region string) string {
	return fmt.Sprintf("region:%d:%s", m.poolRevision, normRegion(region))
}

func (a *managedAccount) playbackPool() playbackPool {
	return playbackPool{primary: []*managedAccount{a}, scope: a.playbackScope(), explicit: true, bound: true}
}

type playbackPool struct {
	primary  []*managedAccount
	peers    []*managedAccount
	scope    string
	region   string
	asset    playbackAsset
	explicit bool
	bound    bool
}

func (m *Manager) crossRegionAsset(asset playbackAsset) playbackAsset {
	if m != nil && m.crossRegionMode == CrossRegionEAFP {
		return asset
	}
	return assetHLS
}

func (m *Manager) peerHoldFor(scope *CrossRegionScope) (*peerHoldTracker, time.Duration) {
	if scope != nil && scope.holds != nil {
		return scope.holds, 0
	}
	return m.peerHolds, defaultPeerBlindSuspendTTL
}

func (m *Manager) isPeerBlindSuspended(scope *CrossRegionScope, now time.Time, targetRegion, peerRegion string, asset playbackAsset) bool {
	h, _ := m.peerHoldFor(scope)
	return h.isSuspended(now, targetRegion, peerRegion, asset)
}

func (m *Manager) isPeerBlindBlocked(scope *CrossRegionScope, now time.Time, targetRegion, peerRegion string, asset playbackAsset) bool {
	h, _ := m.peerHoldFor(scope)
	return h.isBlindBlocked(now, targetRegion, peerRegion, asset)
}

func (m *Manager) tryEnterPeerBlindTrial(scope *CrossRegionScope, now time.Time, targetRegion, peerRegion string, asset playbackAsset) (<-chan struct{}, bool, bool) {
	h, _ := m.peerHoldFor(scope)
	return h.tryEnterBlindTrial(now, targetRegion, peerRegion, asset)
}

func (m *Manager) markPeerBlindProven(scope *CrossRegionScope, targetRegion, peerRegion string, asset playbackAsset) {
	h, _ := m.peerHoldFor(scope)
	h.markProven(targetRegion, peerRegion, asset)
}

func (m *Manager) releasePeerBlindProbe(scope *CrossRegionScope, targetRegion, peerRegion string, asset playbackAsset) {
	h, _ := m.peerHoldFor(scope)
	h.releaseProbe(targetRegion, peerRegion, asset)
}

func (m *Manager) suspendPeerBlindTrial(scope *CrossRegionScope, now time.Time, targetRegion, peerRegion string, asset playbackAsset) {
	h, ttl := m.peerHoldFor(scope)
	h.suspend(now, targetRegion, peerRegion, asset, ttl)
}

// pickPlaybackPool resolves selector into the candidate accounts for stateless
// playback content requests (Dispatch, M3U8, ClassicDispatch, Key, RadioKey).
//
//   - An explicit account selector (ID, Apple ID, DSID, legacy UUID) routes
//     strictly to that single account (no load balancing, no cross-region).
//   - A region selector routes across all accounts in that region.
//   - An empty selector routes across all accounts sharing the default
//     account's region.
//   - When allowCrossRegion is true and CrossRegionMode is enabled, verified
//     (or, under CrossRegionEAFP, target-attested non-denied and non-suspended)
//     peer-region accounts for asset are attached in pool.peers.
func (m *Manager) pickPlaybackPool(ctx context.Context, selector, adamID string, allowCrossRegion bool, asset playbackAsset) (playbackPool, error) {
	return m.pickPlaybackPoolWithMode(ctx, selector, false, adamID, allowCrossRegion, asset)
}

func (m *Manager) pickPlaybackPoolFromContext(ctx context.Context, adamID string, allowCrossRegion bool, asset playbackAsset) (playbackPool, error) {
	sel, regionOnly := selectorFromContext(ctx)
	return m.pickPlaybackPoolWithMode(ctx, sel, regionOnly, adamID, allowCrossRegion, asset)
}

func (m *Manager) pickPlaybackPoolWithMode(ctx context.Context, selector string, regionOnly bool, adamID string, allowCrossRegion bool, asset playbackAsset) (playbackPool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.accounts) == 0 {
		return playbackPool{}, ErrNoAccount
	}
	sel := strings.TrimSpace(selector)
	now := m.now()
	var targetRegion string
	var primary []*managedAccount
	if sel != "" {
		if !regionOnly {
			if i := m.accountIndexLocked(sel); i >= 0 {
				if m.accounts[i].locked {
					return playbackPool{}, ErrCredentialLocked
				}
				p := m.accounts[i].playbackPool()
				p.bound = false
				p.asset = asset
				return p, nil
			}
		}
		for _, a := range m.accounts {
			if a.locked || m.isSchedulingExcludedLocked(a) {
				continue
			}
			if strings.EqualFold(a.regionCode(), sel) {
				primary = append(primary, a)
			}
		}
		if len(primary) == 0 {
			return playbackPool{}, fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
		}
		targetRegion = normRegion(sel)
	} else {
		var def *managedAccount
		if m.defaultAccount != "" {
			for _, a := range m.accounts {
				if !a.locked && a.id == m.defaultAccount && !m.isSchedulingExcludedLocked(a) {
					def = a
					break
				}
			}
		}
		if def == nil {
			for _, a := range m.accounts {
				if !a.locked && !m.isSchedulingExcludedLocked(a) {
					def = a
					break
				}
			}
		}
		if def == nil {
			return playbackPool{}, ErrNoAccount
		}
		if reg := normRegion(def.regionCode()); reg != "" {
			for _, a := range m.accounts {
				if a.locked || m.isSchedulingExcludedLocked(a) {
					continue
				}
				if strings.EqualFold(a.regionCode(), reg) {
					primary = append(primary, a)
				}
			}
			targetRegion = reg
		}
		if len(primary) == 0 {
			return playbackPool{
				primary: []*managedAccount{def},
				scope:   def.playbackScope(),
				asset:   asset,
			}, nil
		}
	}

	pool := playbackPool{
		primary: primary,
		scope:   m.regionScopeLocked(targetRegion),
		region:  targetRegion,
		asset:   asset,
	}
	if !allowCrossRegion || m.crossRegionMode == CrossRegionOff || targetRegion == "" {
		return pool, nil
	}
	id := strings.TrimSpace(adamID)
	isGlobalPrefetch := id == PrefetchAdamID
	eafpScope := crossRegionScopeFromContext(ctx)
	crAsset := m.crossRegionAsset(asset)
	targetAttested := isGlobalPrefetch || (id != "" && m.crossRegion.isTargetPlayable(now, targetRegion, id, crAsset))
	for _, a := range m.accounts {
		if a.locked || m.isSchedulingExcludedLocked(a) {
			continue
		}
		peerReg := normRegion(a.regionCode())
		if peerReg == "" || peerReg == targetRegion {
			continue
		}
		switch m.crossRegionMode {
		case CrossRegionEAFP:
			if !targetAttested {
				continue
			}
			if isGlobalPrefetch || m.crossRegion.isEligible(now, targetRegion, peerReg, id, crAsset) {
				pool.peers = append(pool.peers, a)
				continue
			}
			if id != "" && !m.crossRegion.isDenied(now, targetRegion, peerReg, id, crAsset) && !m.isPeerBlindSuspended(eafpScope, now, targetRegion, peerReg, crAsset) {
				pool.peers = append(pool.peers, a)
			}
		default:
			if isGlobalPrefetch || (id != "" && m.crossRegion.isEligible(now, targetRegion, peerReg, id, crAsset)) {
				pool.peers = append(pool.peers, a)
			}
		}
	}
	return pool, nil
}

// selectPoolCandidateLocked chooses the best untried candidate from cands using:
//  1. Health tier: healthy (not degraded, not cooling down) > cooling down (shortest remaining) > degraded.
//  2. Least current effective Store load (poolInFlight / in-flight + queued requests).
//  3. Atomic round-robin cursor for fair tie-breaking across equal-load peers.
func (m *Manager) selectPoolCandidateLocked(cands []*managedAccount, tried map[string]bool, now time.Time, requireUnsaturated bool) *managedAccount {
	return m.selectPoolCandidateWithSkipLocked(cands, tried, now, requireUnsaturated, nil)
}

func (m *Manager) selectPoolCandidateWithSkipLocked(cands []*managedAccount, tried map[string]bool, now time.Time, requireUnsaturated bool, skip func(*managedAccount) bool) *managedAccount {
	if len(cands) == 0 {
		return nil
	}
	start := 0
	if len(cands) > 1 {
		start = int((m.lbCursor.Add(1) - 1) % uint64(len(cands)))
	}

	var (
		best         *managedAccount
		bestTier     = 3
		bestCooldown time.Duration
		bestLoad     int
	)
	for offset := 0; offset < len(cands); offset++ {
		a := cands[(start+offset)%len(cands)]
		if a == nil || (tried != nil && tried[a.id]) || (skip != nil && skip(a)) {
			continue
		}
		degraded := a.isDegraded(now) || m.health.State(a.id).Degraded(now)
		if requireUnsaturated && (degraded || a.isSaturated(now)) {
			continue
		}
		cooldown := a.client.storeCooldown()
		load := a.effectiveLoad()
		tier := 0
		if degraded {
			tier = 2
		} else if cooldown > 0 {
			tier = 1
		}
		better := false
		if best == nil || tier < bestTier {
			better = true
		} else if tier == bestTier {
			switch tier {
			case 1:
				if cooldown < bestCooldown || (cooldown == bestCooldown && load < bestLoad) {
					better = true
				}
			default:
				if load < bestLoad {
					better = true
				}
			}
		}
		if better {
			best = a
			bestTier = tier
			bestCooldown = cooldown
			bestLoad = load
		}
	}
	return best
}

func (m *Manager) claimPoolCandidate(pool playbackPool, allCands []*managedAccount, tried map[string]bool, preferPrimary bool, skipPeer func(*managedAccount) bool) *managedAccount {
	var excluded map[string]bool
	if !pool.explicit && m != nil {
		m.mu.RLock()
		if len(m.schedulingExcluded) > 0 {
			for _, a := range allCands {
				if m.isSchedulingExcludedLocked(a) {
					if excluded == nil {
						excluded = make(map[string]bool, len(allCands))
					}
					excluded[a.id] = true
				}
			}
		}
		m.mu.RUnlock()
	}
	var skipPrimary func(*managedAccount) bool
	if len(excluded) > 0 {
		skipPrimary = func(a *managedAccount) bool {
			return excluded[a.id]
		}
	}
	skipAll := skipPeer
	if len(excluded) > 0 {
		skipAll = func(a *managedAccount) bool {
			return excluded[a.id] || (skipPeer != nil && skipPeer(a))
		}
	}

	m.lbMu.Lock()
	defer m.lbMu.Unlock()
	now := m.now()
	var chosen *managedAccount
	switch {
	case preferPrimary:
		// After a peer regional refusal or blind-trial suspension, jump
		// straight to untried primary-region accounts first so an exclusive
		// track incurs at most one wasted peer attempt even when several peer
		// regions are loaded.
		chosen = m.selectPoolCandidateWithSkipLocked(pool.primary, tried, now, false, skipPrimary)
		if chosen == nil {
			chosen = m.selectPoolCandidateWithSkipLocked(allCands, tried, now, false, skipAll)
		}
	case len(pool.peers) > 0 && m.crossRegionMode == CrossRegionSpillover:
		// Spillover: keep traffic on unsaturated primary accounts first; spill
		// over to unsaturated verified peers only when all primaries are busy,
		// cooling down, degraded, or already tried. When every candidate is
		// saturated, balance across the full eligible pool by least load.
		chosen = m.selectPoolCandidateWithSkipLocked(pool.primary, tried, now, true, skipPrimary)
		if chosen == nil {
			chosen = m.selectPoolCandidateWithSkipLocked(pool.peers, tried, now, true, skipAll)
		}
		if chosen == nil {
			chosen = m.selectPoolCandidateWithSkipLocked(allCands, tried, now, false, skipAll)
		}
	default:
		chosen = m.selectPoolCandidateWithSkipLocked(allCands, tried, now, false, skipAll)
	}
	if chosen != nil {
		chosen.poolInFlight.Add(1)
	}
	return chosen
}

func isPoolFailoverError(ctx context.Context, err error) bool {
	if err == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if IsAccountFailure(err) {
		return true
	}
	var se *storeStatusError
	if errors.As(err, &se) {
		return isRetryableStoreStatus(se.status)
	}
	var ampErr *ampapi.RequestError
	if errors.As(err, &ampErr) {
		return isRetryableStoreStatus(ampErr.StatusCode)
	}
	return isRetryableStoreError(ctx, err)
}

func (m *Manager) recordOutcome(a *managedAccount, err error) {
	if err == nil {
		a.clearDegraded()
	} else if IsAccountFailure(err) {
		a.markDegraded(m.now(), defaultAccountDegradeCooldown)
	} else {
		return
	}
	if m.onAccountOutcome != nil && (a.lifetime == nil || a.lifetime.Err() == nil) {
		m.onAccountOutcome(a.id, err)
	}
}

func (m *Manager) notifyPlaybackRoute(ctx context.Context, op, adamID string, pool playbackPool, a *managedAccount, crossRegion, failover bool) {
	if m == nil || m.onPlaybackRoute == nil || a == nil || pool.explicit || op == "" {
		return
	}
	total := len(pool.primary) + len(pool.peers)
	m.onPlaybackRoute(ctx, PlaybackRouteEvent{
		Op:            op,
		AdamID:        adamID,
		TargetRegion:  pool.region,
		AccountID:     a.id,
		AccountName:   a.name,
		AccountRegion: a.regionCode(),
		PoolSize:      total,
		PrimaryCount:  len(pool.primary),
		CrossRegion:   crossRegion,
		Failover:      failover,
	})
}

func (m *Manager) notifyCrossRegionRefusal(ctx context.Context, op, adamID string, pool playbackPool, a *managedAccount) {
	if m == nil || m.onCrossRegionRefusal == nil || a == nil || pool.explicit || op == "" {
		return
	}
	m.onCrossRegionRefusal(ctx, CrossRegionRefusalEvent{
		Op:            op,
		AdamID:        adamID,
		TargetRegion:  pool.region,
		AccountID:     a.id,
		AccountName:   a.name,
		AccountRegion: a.regionCode(),
	})
}

func (m *Manager) notifyPlaybackCacheHit(ctx context.Context, op, adamID, tier string, bound bool) {
	if m == nil || m.onPlaybackCacheHit == nil || op == "" || tier == "" {
		return
	}
	m.onPlaybackCacheHit(ctx, PlaybackCacheEvent{
		Op:     op,
		AdamID: adamID,
		Tier:   tier,
		Bound:  bound,
	})
}

// runWithPlaybackPool executes fn against the healthiest/least-loaded candidate
// in pool, transparently failing over to untried same-region or verified
// peer-region candidates on account-level, transient, or peer regional-refusal
// errors.
func runWithPlaybackPool[T any](
	ctx context.Context,
	callerCtx context.Context,
	m *Manager,
	op string,
	pool playbackPool,
	adamID string,
	fn func(attemptCtx context.Context, a *managedAccount) (T, error),
) (T, error) {
	var zero T
	total := len(pool.primary) + len(pool.peers)
	if total == 0 {
		return zero, ErrNoAccount
	}
	id := strings.TrimSpace(adamID)
	crAsset := m.crossRegionAsset(pool.asset)
	if total == 1 {
		a := pool.primary[0]
		if !pool.explicit && m.isAccountSchedulingExcluded(a) {
			if pool.region != "" {
				return zero, fmt.Errorf("%w: %s", ErrAccountNotFound, pool.region)
			}
			return zero, ErrNoAccount
		}
		a.poolInFlight.Add(1)
		res, err := fn(ctx, a)
		a.poolInFlight.Add(-1)
		m.recordOutcome(a, err)
		if err == nil {
			if id != "" && id != PrefetchAdamID && pool.region != "" {
				m.crossRegion.markTargetPlayableStore(m.now(), pool.region, id, crAsset)
			}
			m.notifyPlaybackRoute(callerCtx, op, adamID, pool, a, false, false)
		} else if errors.Is(err, ErrRegionalUnavailable) && id != "" && id != PrefetchAdamID && pool.region != "" {
			m.crossRegion.markTargetUnavailableStore(m.now(), pool.region, id, crAsset)
			m.evictTargetManifestCache(pool.region, id, pool.asset)
		}
		return res, err
	}

	allCands := make([]*managedAccount, 0, total)
	allCands = append(allCands, pool.primary...)
	allCands = append(allCands, pool.peers...)
	isPeer := make(map[string]bool, len(pool.peers))
	for _, p := range pool.peers {
		isPeer[p.id] = true
	}
	eafpScope := crossRegionScopeFromContext(callerCtx)
	var skipPeer func(*managedAccount) bool
	if m.crossRegionMode == CrossRegionEAFP && id != "" && id != PrefetchAdamID {
		skipPeer = func(a *managedAccount) bool {
			if !isPeer[a.id] {
				return false
			}
			now := m.now()
			if m.crossRegion.isEligible(now, pool.region, a.regionCode(), id, crAsset) {
				return false
			}
			return m.crossRegion.isDenied(now, pool.region, a.regionCode(), id, crAsset) ||
				m.isPeerBlindBlocked(eafpScope, now, pool.region, a.regionCode(), crAsset)
		}
	}

	tried := make(map[string]bool, total)
	var (
		lastErr             error
		lastPrimaryErr      error
		peerRegionalRefused bool
	)
	for len(tried) < total {
		a := m.claimPoolCandidate(pool, allCands, tried, peerRegionalRefused, skipPeer)
		if a == nil {
			break
		}
		tried[a.id] = true

		attemptCtx := ctx
		var stopWatch func()
		var unverifiedPeerTrial bool
		var ownsProbe bool
		if m.crossRegionMode == CrossRegionEAFP && isPeer[a.id] && id != "" && id != PrefetchAdamID {
			now := m.now()
			if !m.crossRegion.isEligible(now, pool.region, a.regionCode(), id, crAsset) {
				watchCh, probe, allowed := m.tryEnterPeerBlindTrial(eafpScope, now, pool.region, a.regionCode(), crAsset)
				if !allowed {
					a.poolInFlight.Add(-1)
					peerRegionalRefused = true
					continue
				}
				unverifiedPeerTrial = true
				ownsProbe = probe
				if watchCh != nil {
					var cancelAttempt context.CancelCauseFunc
					attemptCtx, cancelAttempt = context.WithCancelCause(ctx)
					done := make(chan struct{})
					go func() {
						select {
						case <-watchCh:
							cancelAttempt(errPeerBlindTrialSuspended)
						case <-done:
						case <-attemptCtx.Done():
						}
					}()
					stopWatch = func() {
						close(done)
						cancelAttempt(nil)
					}
				}
			}
		}

		res, err := fn(attemptCtx, a)
		if stopWatch != nil {
			stopWatch()
		}
		a.poolInFlight.Add(-1)
		if err != nil && ctx.Err() == nil && errors.Is(context.Cause(attemptCtx), errPeerBlindTrialSuspended) {
			if ownsProbe {
				m.releasePeerBlindProbe(eafpScope, pool.region, a.regionCode(), crAsset)
			}
			if isPeer[a.id] && errors.Is(err, ErrRegionalUnavailable) && id != "" && id != PrefetchAdamID {
				m.crossRegion.markDeniedStore(m.now(), pool.region, a.regionCode(), id, crAsset)
			}
			peerRegionalRefused = true
			continue
		}
		m.recordOutcome(a, err)
		if err == nil {
			if unverifiedPeerTrial {
				m.markPeerBlindProven(eafpScope, pool.region, a.regionCode(), crAsset)
			}
			if !isPeer[a.id] && id != "" && id != PrefetchAdamID && pool.region != "" {
				m.crossRegion.markTargetPlayableStore(m.now(), pool.region, id, crAsset)
			}
			m.notifyPlaybackRoute(callerCtx, op, adamID, pool, a, isPeer[a.id], len(tried) > 1)
			return res, nil
		}
		if ownsProbe && !errors.Is(err, ErrRegionalUnavailable) {
			m.releasePeerBlindProbe(eafpScope, pool.region, a.regionCode(), crAsset)
		}
		lastErr = err
		if !isPeer[a.id] {
			lastPrimaryErr = err
			if errors.Is(err, ErrRegionalUnavailable) && id != "" && id != PrefetchAdamID && pool.region != "" {
				m.crossRegion.markTargetUnavailableStore(m.now(), pool.region, id, crAsset)
				m.evictTargetManifestCache(pool.region, id, pool.asset)
			}
		}
		// Peer regional refusal (3076/3077/3046/-1002): negative-cache this
		// (target, peer, adamID, asset) with Store precedence, immediately
		// suspend blind trials to this peer for this asset class in the active
		// scope (or manager cooldown) without penalizing peer health, and
		// transparently fall back to primary accounts first.
		if isPeer[a.id] && errors.Is(err, ErrRegionalUnavailable) {
			peerRegionalRefused = true
			now := m.now()
			if id != "" && id != PrefetchAdamID {
				m.crossRegion.markDeniedStore(now, pool.region, a.regionCode(), id, crAsset)
				if m.crossRegionMode == CrossRegionEAFP {
					m.suspendPeerBlindTrial(eafpScope, now, pool.region, a.regionCode(), crAsset)
				}
			}
			m.notifyCrossRegionRefusal(callerCtx, op, adamID, pool, a)
			continue
		}
		if !isPoolFailoverError(ctx, err) {
			return zero, err
		}
	}
	if lastPrimaryErr != nil {
		return zero, lastPrimaryErr
	}
	if lastErr != nil {
		return zero, lastErr
	}
	if pool.region != "" {
		return zero, fmt.Errorf("%w: %s", ErrAccountNotFound, pool.region)
	}
	return zero, ErrNoAccount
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

// AccountForRegion returns a non-excluded [Client] and metadata matching
// storefront region (empty uses the default non-excluded account), never
// matching an account ID, Apple ID, or DSID that happens to share a two-letter
// storefront code.
func (m *Manager) AccountForRegion(region string) (*Client, AccountInfo, error) {
	a, err := m.pickRegion(region)
	if err != nil {
		return nil, AccountInfo{}, err
	}
	m.mu.RLock()
	def := m.defaultAccount
	m.mu.RUnlock()
	return a.client, m.infoOf(a, def), nil
}

func resolveLoginIdentity(acctDir, username string, existingProfile *account.DeviceProfile) (fairplay.DeviceIdentity, error) {
	if existingProfile != nil && existingProfile.AndroidID != "" {
		if f2, ok := fairplay.GUIDF2(existingProfile.GUID); ok {
			return fairplay.BuildIdentity(existingProfile.AndroidID, f2, "stored")
		}
		return fairplay.BuildIdentity(existingProfile.AndroidID, "", "stored")
	}

	var storedID struct {
		Username  string `json:"username"`
		AndroidID string `json:"android_id"`
		GUID      string `json:"guid"`
	}
	if raw, err := os.ReadFile(filepath.Join(acctDir, "identity.json")); err == nil {
		_ = json.Unmarshal(raw, &storedID)
	}
	if storedID.AndroidID != "" {
		if f2, ok := fairplay.GUIDF2(storedID.GUID); ok {
			return fairplay.BuildIdentity(storedID.AndroidID, f2, "stored")
		}
		return fairplay.BuildIdentity(storedID.AndroidID, "", "stored")
	}

	expectedAID, err := fairplay.AndroidIDFromUsername(username)
	if err != nil {
		return fairplay.DeviceIdentity{}, err
	}
	f2 := ""
	if existingProfile != nil && existingProfile.AndroidID == expectedAID {
		if existingF2, ok := fairplay.GUIDF2(existingProfile.GUID); ok {
			f2 = existingF2
		}
	}
	return fairplay.IdentityFromUsernameWithF2(username, f2)
}

func (m *Manager) attachLoginProvisioner(sc *account.StoreClient, devID fairplay.DeviceIdentity, acctDir string) {
	sc.SetProvisioner(func(ctx context.Context, spim []byte, _ map[string]any, hdr http.Header) (*account.DeviceProfile, error) {
		finishURL := ""
		if bag, err := sc.LoadBag(ctx); err == nil {
			finishURL, _ = bag["amd-finish-provisioning"].(string)
		}
		spStorefront := ""
		if hdr != nil {
			if v := strings.TrimSpace(hdr.Get("X-Set-Apple-Store-Front")); v != "" {
				spStorefront = v
			} else if v := strings.TrimSpace(hdr.Get("X-Apple-Store-Front")); v != "" {
				spStorefront = v
			}
		}
		if spStorefront == "" {
			spStorefront = strings.TrimSpace(sc.Storefront())
		}
		if spStorefront == "" {
			spStorefront = account.DefaultStorefront
		}
		prof, err := account.ProvisionStoreFromChallenge(ctx, m.http, devID, spim, account.ProvisionChallengeOptions{
			Storefront: spStorefront,
			FinishURL:  finishURL,
			UserAgent:  sc.UserAgent(),
			Now:        sc.ServerNow(),
		})
		if err != nil {
			return nil, err
		}
		if err := account.SaveProfileWithCodec(filepath.Join(acctDir, "device.json"), prof, m.storageCodec); err != nil {
			return nil, err
		}
		return prof, nil
	})
}

// StartLogin authenticates an Apple ID natively in pure Go. For fresh accounts
// without an existing device.json, StartLogin uses first-boot AMD-Action::SP
// challenge provisioning during login (Hiro 9bc4b00) and persists device.json
// atomically with 0600 permissions. When Apple requests two-factor verification,
// StartLogin returns LoginStatusNeedsTwoStep and a LoginID to pass to
// [Manager.SubmitTwoFactor].
func (m *Manager) StartLogin(ctx context.Context, username, password string) (LoginResult, error) {
	user := strings.TrimSpace(username)
	if user == "" || password == "" {
		return LoginResult{}, ErrCredentialsUnusable
	}
	if strings.ContainsAny(user, "\r\n\x00:") || strings.ContainsAny(password, "\r\n\x00") {
		return LoginResult{}, ErrCredentialsUnusable
	}

	id := AccountID(user)

	m.mu.Lock()
	if m.bindingsClosed {
		m.mu.Unlock()
		return LoginResult{}, os.ErrClosed
	}
	m.pruneExpiredLoginsLocked(m.now())
	if cur := m.logins[id]; cur != nil {
		if cur.busy {
			m.mu.Unlock()
			return LoginResult{}, ErrLoginSessionBusy
		}
		delete(m.logins, id)
		cur.wipe()
	}
	existing, matchErr := m.loginAccountLocked(user)
	if matchErr != nil {
		m.mu.Unlock()
		return LoginResult{}, matchErr
	}
	if existing == nil && len(m.accounts) >= maxManagedAccounts {
		m.mu.Unlock()
		return LoginResult{}, ErrAccountLimit
	}
	startRev := m.poolRevision
	m.mu.Unlock()

	acctDir, profile, loadErr := m.loginDevice(user, existing)
	if loadErr != nil {
		// Provisioning over an unreadable profile could consume another device
		// slot and destroy the only copy of this device's state.
		return LoginResult{}, fmt.Errorf("amcore: load login device: %w", loadErr)
	}
	m.mu.RLock()
	dirLocked := m.isDirLockedInMemoryLocked(acctDir)
	m.mu.RUnlock()
	if dirLocked {
		return LoginResult{}, ErrCredentialLocked
	}
	if err := m.checkDirLockedOnDisk(acctDir); err != nil {
		return LoginResult{}, err
	}
	devID, idErr := resolveLoginIdentity(acctDir, user, profile)
	if idErr != nil {
		return LoginResult{}, fmt.Errorf("%w: %w", ErrAuthenticationFailed, idErr)
	}

	var (
		sc  *account.StoreClient
		err error
	)
	if profile == nil {
		sc, err = account.NewFirstBootStoreClient(m.http, devID, account.DefaultStorefront)
	} else {
		sc, err = account.NewStoreClient(m.http, profile)
	}
	if err != nil {
		return LoginResult{}, err
	}
	// An existing provisioned profile must NOT be given a login-time provisioner:
	// an unexpected SP challenge would otherwise overwrite a working device.json (Hiro 5b25dbe).
	hadExistingProfile := profile != nil
	if !hadExistingProfile {
		m.attachLoginProvisioner(sc, devID, acctDir)
	}

	sess, err := sc.Login(ctx, user, password, "", nil)
	if curProf := sc.Profile(); curProf != nil {
		profile = curProf
	}
	if errors.Is(err, account.ErrTwoFactorRequired) {
		now := m.now()
		m.mu.Lock()
		if m.bindingsClosed {
			m.mu.Unlock()
			return LoginResult{}, os.ErrClosed
		}
		m.pruneExpiredLoginsLocked(now)
		if prev := m.logins[id]; prev != nil && !prev.busy {
			prev.wipe()
		}
		m.logins[id] = &pendingLogin{
			id:         id,
			username:   user,
			password:   []byte(password),
			dir:        acctDir,
			devID:      devID,
			profile:    profile,
			client:     sc,
			created:    now,
			baseRev:    startRev,
			hasBaseRev: true,
		}
		m.mu.Unlock()
		return LoginResult{
			Status:  LoginStatusNeedsTwoStep,
			LoginID: id,
		}, nil
	}
	if err != nil {
		if !hadExistingProfile && profile != nil &&
			(strings.Contains(err.Error(), "AMD-Action::SM") || strings.Contains(err.Error(), "AMD-Action::RP")) {
			_ = os.Remove(filepath.Join(acctDir, "device.json"))
		}
		return LoginResult{}, fmt.Errorf("%w: %w", ErrAuthenticationFailed, err)
	}
	if profile == nil {
		// Fallback to explicit GSA/GSD provisioning only if login succeeded
		// without Apple issuing an AMD-Action::SP challenge.
		profile, err = account.ProvisionStoreWithOptions(ctx, m.http, devID, account.ProvisionStoreOptions{
			Storefront: sess.Storefront,
			Now:        sc.ServerNow(),
		})
		if err != nil {
			return LoginResult{}, fmt.Errorf("amcore: provision device: %w", err)
		}
	}
	if sess.Storefront != "" {
		profile.Storefront = sess.Storefront
	}
	info, err := m.finalizeAccountChecked(ctx, id, user, acctDir, profile, sess, finalizeGuard{
		hasBaseRev: true,
		baseRev:    startRev,
	})
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{
		Status:  LoginStatusLoggedIn,
		LoginID: id,
		Account: &info,
	}, nil
}

// CancelLogin aborts a pending two-factor authentication session and wipes its
// in-memory credentials. Returns true if a pending login matched loginID.
func (m *Manager) CancelLogin(loginID string) bool {
	sel := strings.TrimSpace(loginID)
	if sel == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLoginsLocked(m.now())
	pending := m.logins[sel]
	if pending == nil {
		pending = m.logins[AccountID(sel)]
	}
	if pending == nil {
		return false
	}
	m.clearPendingLoginLocked(pending.id)
	return true
}

// SubmitTwoFactor completes a pending two-factor authentication flow started by
// [Manager.StartLogin]. Pending sessions expire after a short TTL and are wiped
// immediately on cancellation, fatal failure, completion, or too many invalid
// verification code attempts.
func (m *Manager) SubmitTwoFactor(ctx context.Context, loginID, code string) (LoginResult, error) {
	sel := strings.TrimSpace(loginID)
	if sel == "" {
		return LoginResult{}, ErrLoginSessionNotFound
	}

	m.mu.Lock()
	now := m.now()
	m.pruneExpiredLoginsLocked(now)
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
	cleanCode, validCode := cleanSixDigitCode(code)
	if !validCode {
		pending.failures++
		if pending.failures >= m.loginMaxFailures() {
			delete(m.logins, pending.id)
			pending.wipe()
		}
		m.mu.Unlock()
		return LoginResult{}, ErrInvalidTwoStepCode
	}
	pending.busy = true
	id := pending.id
	username := pending.username
	password := string(pending.password)
	dir := pending.dir
	devID := pending.devID
	profile := pending.profile
	client := pending.client
	loginFn := pending.loginFn
	baseRev := m.poolRevision
	if pending.hasBaseRev {
		baseRev = pending.baseRev
	}
	m.mu.Unlock()

	var (
		sess *account.StoreSession
		err  error
	)
	if loginFn != nil {
		sess, err = loginFn(ctx, username, password, cleanCode)
	} else {
		sess, err = client.Login(ctx, username, password, cleanCode, nil)
		if curProf := client.Profile(); curProf != nil {
			profile = curProf
		}
	}

	m.mu.Lock()
	doneNow := m.now()
	cancelled := pending.cancelled
	expired := doneNow.Sub(pending.created) > m.loginTTL()
	stillActive := m.logins[id] == pending
	if profile != nil && stillActive {
		pending.profile = profile
	}
	if err != nil {
		pending.busy = false
		retryableCodeErr := !cancelled && ctx.Err() == nil &&
			(errors.Is(err, account.ErrTwoFactorCodeRejected) || errors.Is(err, account.ErrTwoFactorRequired))
		if retryableCodeErr {
			pending.failures++
			if expired || pending.failures >= m.loginMaxFailures() || !stillActive {
				if stillActive {
					delete(m.logins, id)
				}
				pending.wipe()
			}
			m.mu.Unlock()
			return LoginResult{}, ErrInvalidTwoStepCode
		}
		if stillActive {
			delete(m.logins, id)
		}
		pending.wipe()
		m.mu.Unlock()
		if cancelled {
			return LoginResult{}, ErrLoginSessionNotFound
		}
		if ctx.Err() != nil {
			return LoginResult{}, ctx.Err()
		}
		return LoginResult{}, fmt.Errorf("%w: %w", ErrAuthenticationFailed, err)
	}
	// Wipe the plaintext password immediately, but keep pending registered
	// (busy=true) until finalizeAccountChecked commits under m.mu so any
	// concurrent ImportAccountFiles/CancelLogin supersedes this 2FA flow.
	pending.wipeSecret()
	if cancelled || expired || !stillActive {
		if stillActive {
			delete(m.logins, id)
		}
		pending.busy = false
		pending.wipe()
		m.mu.Unlock()
		return LoginResult{}, ErrLoginSessionNotFound
	}
	m.mu.Unlock()

	releasePending := func() {
		m.mu.Lock()
		if m.logins[id] == pending {
			delete(m.logins, id)
		}
		pending.busy = false
		pending.wipe()
		m.mu.Unlock()
	}

	if profile == nil {
		provOpts := account.ProvisionStoreOptions{Storefront: sess.Storefront}
		if client != nil {
			provOpts.Now = client.ServerNow()
		}
		profile, err = account.ProvisionStoreWithOptions(ctx, m.http, devID, provOpts)
		if err != nil {
			releasePending()
			return LoginResult{}, fmt.Errorf("amcore: provision device: %w", err)
		}
	}
	if sess.Storefront != "" {
		profile.Storefront = sess.Storefront
	}
	info, err := m.finalizeAccountChecked(ctx, id, username, dir, profile, sess, finalizeGuard{
		pending:    pending,
		hasBaseRev: true,
		baseRev:    baseRev,
	})
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{
		Status:  LoginStatusLoggedIn,
		LoginID: id,
		Account: &info,
	}, nil
}

type finalizeGuard struct {
	pending    *pendingLogin
	hasBaseRev bool
	baseRev    uint64
}

func (m *Manager) finalizeAccount(ctx context.Context, id, username, dir string, profile *account.DeviceProfile, sess *account.StoreSession) (AccountInfo, error) {
	return m.finalizeAccountChecked(ctx, id, username, dir, profile, sess, finalizeGuard{})
}

func (m *Manager) finalizeAccountChecked(ctx context.Context, id, username, dir string, profile *account.DeviceProfile, sess *account.StoreSession, guard finalizeGuard) (AccountInfo, error) {
	if profile != nil && strings.TrimSpace(profile.Agent) != "" {
		profile.Agent = profile.UserAgent()
	}
	// Region discovery may need HTTP. Do it before locking the manager or
	// exposing a session path that still belongs to the previous login.
	cl, err := NewClient(profile, sess, m.clientOptions(""))
	if err != nil {
		if guard.pending != nil {
			m.mu.Lock()
			if m.logins[id] == guard.pending {
				delete(m.logins, id)
			}
			guard.pending.busy = false
			guard.pending.wipe()
			m.mu.Unlock()
		}
		return AccountInfo{}, err
	}
	reg := cl.lookupRegion(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	loginID := id
	if guard.pending != nil {
		defer func() {
			if m.logins[loginID] == guard.pending {
				delete(m.logins, loginID)
			}
			guard.pending.busy = false
			guard.pending.wipe()
		}()
		if guard.pending.cancelled || m.logins[loginID] != guard.pending {
			return AccountInfo{}, ErrLoginSessionNotFound
		}
	}
	// Keep legacy accounts in place. Their public ID, default selection and
	// device all survive a replacement, including when given a canonical path.
	if m.bindingsClosed {
		return AccountInfo{}, os.ErrClosed
	}
	old, err := m.loginAccountLocked(username)
	if err != nil {
		return AccountInfo{}, err
	}
	if guard.hasBaseRev {
		superseded := old != nil && old.loginRevision > guard.baseRev
		if !superseded {
			for _, a := range m.accounts {
				if !a.locked && a.dsid != "" && a.dsid == sess.DSID && a.loginRevision > guard.baseRev {
					superseded = true
					break
				}
			}
		}
		if superseded {
			if guard.pending != nil {
				return AccountInfo{}, ErrLoginSessionNotFound
			}
			return AccountInfo{}, ErrAccountExists
		}
	}
	if old != nil {
		if old.dsid != "" && old.dsid != sess.DSID {
			return AccountInfo{}, fmt.Errorf("%w: conflicting stored account", ErrCredentialsUnusable)
		}
		dir = old.dir
	} else if len(m.accounts) >= maxManagedAccounts {
		return AccountInfo{}, ErrAccountLimit
	}
	if dir != m.stateDir {
		id = filepath.Base(dir)
	}
	for _, a := range m.accounts {
		if a != old && (a.id == id || a.dir == dir) {
			if a.locked {
				return AccountInfo{}, ErrCredentialLocked
			}
			return AccountInfo{}, fmt.Errorf("%w: conflicting login directory", ErrCredentialsUnusable)
		}
	}
	if old == nil {
		if err := m.checkDirLockedOnDisk(dir); err != nil {
			return AccountInfo{}, err
		}
	}
	if old != nil && old.client != nil {
		old.client.tokMu.Lock()
		defer old.client.tokMu.Unlock()
	}

	// Serialize and seal all files in memory before touching disk.
	devPlain, err := profile.MarshalJSON()
	if err != nil {
		return AccountInfo{}, err
	}
	devData, err := sealWithCodec(account.PurposeDevice, devPlain, m.storageCodec)
	if err != nil {
		return AccountInfo{}, err
	}
	idJSON, err := json.MarshalIndent(map[string]string{
		"username":   username,
		"android_id": profile.AndroidID,
		"guid":       profile.GUID,
		"device_id":  profile.DeviceID,
	}, "", "  ")
	if err != nil {
		return AccountInfo{}, err
	}
	sessPlain, err := account.MarshalRunSession(sess)
	if err != nil {
		return AccountInfo{}, err
	}
	sessData, err := sealWithCodec(account.PurposeSession, sessPlain, m.storageCodec)
	if err != nil {
		return AccountInfo{}, err
	}

	sessionPath := filepath.Join(dir, "session.json")
	if err := account.WithSessionWriteLock(func() error {
		if err := commitAccountFiles(dir, []stagedFile{
			{name: "device.json", data: devData},
			{name: "identity.json", data: idJSON},
			{name: "session.json", data: sessData},
		}); err != nil {
			return err
		}
		if m.storageCodec != nil {
			if err := os.Remove(filepath.Join(dir, "store.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("amcore: cannot remove legacy store.json shadow", "error", err)
			}
		}
		return nil
	}); err != nil {
		return AccountInfo{}, err
	}
	cl.stateDir = dir
	cl.tokMu.Lock()
	cl.sessionPath = sessionPath
	cl.tokMu.Unlock()

	ma := &managedAccount{
		id:     id,
		name:   username,
		dir:    dir,
		region: reg,
		dsid:   sess.DSID,
		client: cl,
	}

	if reg == "" {
		m.observeStorefront(ma)
	}
	if guard.pending == nil {
		m.clearPendingLoginLocked(loginID)
	}
	m.poolRevision++
	ma.loginRevision = m.poolRevision
	if old != nil {
		ma.duplicateDirs = old.duplicateDirs
		m.retireAccountLocked(old)
		m.accounts[slices.Index(m.accounts, old)] = ma
	} else {
		m.accounts = append(m.accounts, ma)
	}
	m.applyAccountOrderLocked()
	if m.defaultAccount == "" || (old != nil && old.id != id && old.id == m.defaultAccount) {
		m.defaultAccount = id
		_ = writeAtomic(m.defaultStatePath(), []byte(id+"\n"), 0o600)
	}
	return m.infoOf(ma, m.defaultAccount), nil
}

// Caller holds m.mu and the old client's tokMu from before replacing or
// removing the session file, so a late token write cannot restore it.
func (m *Manager) retireAccountLocked(a *managedAccount) {
	if a.retire != nil {
		a.retire()
	}
	if a.client != nil {
		a.client.retireTokensLocked()
	}
	m.stopLeaseLocked(a.id)
	m.clearManifestScope(a.playbackScope())
	m.classicCache.DeleteDispatchAccount(a.id)
}

// RemoveAccount logs out the stored account matching selector. Keep the
// provisioned device and unrelated files, including in a single-account root.
func (m *Manager) RemoveAccount(selector string) error {
	sel := strings.TrimSpace(selector)
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.accountIndexLocked(sel)
	if i < 0 {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
	}
	a := m.accounts[i]
	if a.locked {
		return ErrCredentialLocked
	}
	wasDefault := a.id == m.defaultAccount
	if a.client != nil {
		a.client.tokMu.Lock()
		defer a.client.tokMu.Unlock()
	}
	// Remove fallbacks first so a failed logout leaves the primary
	// session intact. Never recursively delete a caller-owned directory.
	if err := account.WithSessionWriteLock(func() error {
		for _, dir := range append(slices.Clone(a.duplicateDirs), a.dir) {
			if dir == "" {
				continue
			}
			if err := removeSessionAndCommitMarkers(dir); err != nil {
				return fmt.Errorf("amcore: remove login: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	m.clearPendingLoginLocked(a.id)
	for id, p := range m.logins {
		if p != nil && a.dir != "" && p.dir == a.dir {
			m.clearPendingLoginLocked(id)
		}
	}
	m.retireAccountLocked(a)
	m.accounts = append(m.accounts[:i], m.accounts[i+1:]...)
	if a.regionCode() != "" {
		stillHasRegion := false
		for _, rem := range m.accounts {
			if strings.EqualFold(rem.regionCode(), a.regionCode()) {
				stillHasRegion = true
				break
			}
		}
		if !stillHasRegion {
			m.clearManifestScope(m.regionScopeLocked(a.regionCode()))
			m.crossRegion.deleteRegion(a.regionCode())
			m.peerHolds.deleteRegion(a.regionCode())
		}
	}
	m.poolRevision++
	if wasDefault {
		if first := m.firstUnlockedAccountLocked(); first != nil {
			m.defaultAccount = first.id
		} else {
			m.defaultAccount = ""
		}
		_ = writeAtomic(m.defaultStatePath(), []byte(m.defaultAccount+"\n"), 0o600)
	}
	return nil
}

func detachedFlightContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	base := ampapi.InheritPriority(context.Background(), parent)
	if limit, ok := schedule.MaxRetriesFromContext(parent); ok {
		base = schedule.WithMaxRetries(base, limit)
	}
	return context.WithTimeout(base, timeout)
}

// Dispatch posts subPlaybackDispatch for adamID using the context-selected
// account or load-balanced across same-region (and verified cross-region when
// enabled) accounts when routed by region or default selector.
func (m *Manager) Dispatch(ctx context.Context, adamID string) (*DispatchResult, error) {
	adamID = strings.TrimSpace(adamID)
	pool, err := m.pickPlaybackPoolFromContext(ctx, adamID, true, assetHLS)
	if err != nil {
		return nil, err
	}
	var fetchedClassic *ClassicDispatch
	res, err := runWithPlaybackPool(ctx, ctx, m, "dispatch", pool, adamID, func(attemptCtx context.Context, a *managedAccount) (*DispatchResult, error) {
		r, rerr := a.client.Dispatch(attemptCtx, adamID)
		if rerr == nil && r != nil && len(r.ClassicAssets) > 0 {
			fetchedClassic = newClassicDispatchFromClient(a.client, a.id, r)
		}
		return r, rerr
	})
	if err == nil && res != nil {
		if res.MasterURL != "" {
			m.m3u8.Put(pool.scope, adamID, res.MasterURL)
		}
		if fetchedClassic != nil && m.classicCache != nil {
			m.classicCache.Put(pool.scope, adamID, fetchedClassic)
		}
	}
	return res, err
}

// M3U8 returns the device master HLS playlist URL for adamID, serving from the
// bounded TTL cache, deduplicating concurrent requests via singleflight, and
// load-balancing across same-region (and verified cross-region when enabled)
// accounts when routed by region or default selector.
func (m *Manager) M3U8(ctx context.Context, adamID string) (string, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return "", errors.New("amcore: empty adamID")
	}
	pool, err := m.pickPlaybackPoolFromContext(ctx, adamID, true, assetHLS)
	if err != nil {
		return "", err
	}
	return m.manifest(ctx, adamID, pool)
}

func (m *Manager) manifest(ctx context.Context, adamID string, pool playbackPool) (string, error) {
	var fetchedClassic *ClassicDispatch
	return resolveManifest(ctx, m, m.m3u8Flights, pool, adamID, "m3u8",
		func() (string, error, bool) {
			u, noHLS, hit := m.m3u8.GetState(pool.scope, adamID)
			if noHLS {
				return "", fmt.Errorf("amcore: %w", ErrNoHLSPlaylist), true
			}
			return u, nil, hit
		},
		func(work context.Context, a *managedAccount) (string, error) {
			res, err := a.client.DispatchTrack(work, adamID, DispatchOptions{})
			if err != nil {
				return "", err
			}
			if len(res.ClassicAssets) > 0 {
				fetchedClassic = newClassicDispatchFromClient(a.client, a.id, res)
			}
			if res.MasterURL == "" {
				return "", fmt.Errorf("amcore: %w", fairplay.ErrNoHLSPlaylist)
			}
			return res.MasterURL, nil
		},
		func(url string, err error) {
			if fetchedClassic != nil && m.classicCache != nil {
				m.classicCache.Put(pool.scope, adamID, fetchedClassic)
			}
			if err == nil {
				m.m3u8.Put(pool.scope, adamID, url)
			} else if errors.Is(err, fairplay.ErrNoHLSPlaylist) {
				m.m3u8.PutNoHLS(pool.scope, adamID)
			}
		})
}

func (m *Manager) invalidateFlightsForScopes(scopes []string, adamID string) {
	all := len(scopes) == 0
	matchKey := func(k string) bool {
		if all {
			return strings.HasSuffix(k, "\x00"+adamID)
		}
		for _, s := range scopes {
			if k == m3u8CacheKey(s, adamID) {
				return true
			}
		}
		return false
	}
	m.forgetManifestFlightsLocked(matchKey)
}

// InvalidateM3U8 evicts cached master playlist URLs for adamID. When ctx carries
// an account or region selector via [WithAccount] or [WithRegion] that matches a
// loaded account or region, only that scope's entries are removed; otherwise
// entries across all scopes are removed.
func (m *Manager) InvalidateM3U8(ctx context.Context, adamID string) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return
	}
	if sel, regionOnly := selectorFromContext(ctx); sel != "" {
		if scopes := m.invalidationScopes(sel, regionOnly); len(scopes) > 0 {
			m.invalidateManifests(scopes, adamID)
			return
		}
	}
	m.invalidateManifests(nil, adamID)
}

func (m *Manager) invalidationScopes(sel string, regionOnly bool) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !regionOnly {
		if i := m.accountIndexLocked(sel); i >= 0 && !m.accounts[i].locked {
			a := m.accounts[i]
			scopes := []string{a.playbackScope()}
			if a.regionCode() != "" {
				scopes = append(scopes, m.regionScopeLocked(a.regionCode()))
			}
			return scopes
		}
	}
	var scopes []string
	for _, a := range m.accounts {
		if a.locked {
			continue
		}
		if strings.EqualFold(a.regionCode(), sel) {
			if len(scopes) == 0 {
				scopes = append(scopes, m.regionScopeLocked(sel))
			}
			scopes = append(scopes, a.playbackScope())
		}
	}
	if len(scopes) == 0 && regionOnly {
		return []string{m.regionScopeLocked(sel)}
	}
	return scopes
}

func (m *Manager) evictTargetManifestCache(targetRegion, adamID string, asset playbackAsset) {
	reg := normRegion(targetRegion)
	id := strings.TrimSpace(adamID)
	if m == nil || reg == "" || id == "" {
		return
	}
	m.mu.RLock()
	scopes := make([]string, 0, 1+len(m.accounts))
	scopes = append(scopes, m.regionScopeLocked(reg))
	for _, a := range m.accounts {
		if a.locked {
			continue
		}
		if strings.EqualFold(a.regionCode(), reg) {
			scopes = append(scopes, a.playbackScope())
		}
	}
	m.mu.RUnlock()
	m.manifestMu.Lock()
	for _, scope := range scopes {
		switch asset {
		case assetHLS:
			m.m3u8.Delete(scope, id)
		case assetClassic:
			m.classicCache.Delete(scope, id)
		case assetMV:
			k := m3u8CacheKey(scope, id)
			m.mvWebPlayback.DeleteFunc(func(key string) bool { return key == k })
		}
	}
	m.manifestMu.Unlock()
}

func (m *Manager) invalidateManifests(scopes []string, adamID string) {
	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()
	m.invalidateFlightsForScopes(scopes, adamID)
	if len(scopes) == 0 {
		m.m3u8.DeleteAdamID(adamID)
		m.classicCache.DeleteAdamID(adamID)
		m.mvWebPlayback.DeleteFunc(func(k string) bool {
			return strings.HasSuffix(k, "\x00"+adamID)
		})
		return
	}
	for _, scope := range scopes {
		m.m3u8.Delete(scope, adamID)
		m.classicCache.Delete(scope, adamID)
		k := m3u8CacheKey(scope, adamID)
		m.mvWebPlayback.DeleteFunc(func(key string) bool { return key == k })
	}
}

// Key returns a hardware-accelerated *fairplay.Key for (adamID, keyURI),
// serving from the in-memory/disk 32-byte key cache, deduplicating concurrent
// requests via singleflight, and load-balancing across same-region (and
// verified cross-region when enabled) accounts when routed by region or default
// selector.
func (m *Manager) Key(ctx context.Context, adamID, keyURI string) (*fairplay.Key, error) {
	return m.key(ctx, adamID, keyURI, m.keys, nil)
}

func (m *Manager) key(ctx context.Context, adamID, keyURI string, keys *KeyStore, bound *managedAccount) (*fairplay.Key, error) {
	keyURI = strings.TrimSpace(keyURI)
	if keyURI == "" {
		return nil, errors.New("amcore: empty keyURI")
	}
	reqAdam := strings.TrimSpace(adamID)
	if keyURI == PrefetchKeyURI {
		reqAdam = PrefetchAdamID
	}
	if k, tier, ok := keys.getWithTier(keyURI); ok {
		m.notifyPlaybackCacheHit(ctx, "key", reqAdam, tier, bound != nil)
		return k, nil
	}
	var pool playbackPool
	if bound != nil {
		pool = bound.playbackPool()
		pool.asset = assetHLS
	} else {
		var err error
		pool, err = m.pickPlaybackPoolFromContext(ctx, reqAdam, true, assetHLS)
		if err != nil {
			return nil, err
		}
	}

	flightKey := pool.scope + "\x00" + keyURI
	if !pool.explicit {
		flightKey = "global\x00" + keyURI
	}
	if keys != m.keys {
		flightKey = "bound\x00" + flightKey
	}
	m.flightMu.Lock()
	if f, ok := m.flights[flightKey]; ok {
		m.flightMu.Unlock()
		f.promoter.PromoteFromContext(ctx)
		select {
		case <-f.done:
			return f.key, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	baseFetchCtx, cancel := detachedFlightContext(ctx, detachedFlightTimeout)
	promoter, fetchCtx := ampapi.NewPriorityPromoter(baseFetchCtx)
	f := &keyFlight{done: make(chan struct{}), promoter: promoter}
	m.flights[flightKey] = f
	m.flightMu.Unlock()

	go func() {
		// Use a detached queue ceiling (preserving StoreGate priority and
		// allowing higher-priority decrypt callers to promote a queued
		// prefetch flight) while Client.doStoreRequest enforces the per-attempt
		// 30s network timeout after StoreGate admission.
		defer cancel()
		km, ferr := runWithPlaybackPool(fetchCtx, ctx, m, "key", pool, reqAdam, func(attemptCtx context.Context, a *managedAccount) (*KeyMaterial, error) {
			k, kerr := a.client.FetchKey(attemptCtx, reqAdam, keyURI)
			if kerr != nil && keyURI == PrefetchKeyURI && strings.TrimSpace(adamID) != "" && strings.TrimSpace(adamID) != PrefetchAdamID {
				if _, cooldown := mediahttp.Cooldown(kerr); cooldown {
					return nil, kerr
				}
				k, kerr = a.client.FetchKey(attemptCtx, strings.TrimSpace(adamID), keyURI)
			}
			return k, kerr
		})
		if ferr == nil {
			f.key = km.Key
			keys.Put(keyURI, km.Key)
		} else {
			f.err = ferr
		}
		m.flightMu.Lock()
		delete(m.flights, flightKey)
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
	keyURI = strings.TrimSpace(keyURI)
	m.keys.Delete(keyURI)
	m.InvalidateMusicVideoKey(keyURI)
}

func dedupeKeyURIs(keyURIs []string) []string {
	if len(keyURIs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keyURIs))
	uniq := make([]string, 0, len(keyURIs))
	for _, raw := range keyURIs {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		uniq = append(uniq, u)
	}
	return uniq
}

// PrepareKeys deduplicates keyURIs and concurrently fetches all FairPlay keys
// for adamID using selector (or ctx's [WithAccount] / default account when
// selector is empty).
func (m *Manager) PrepareKeys(ctx context.Context, selector string, adamID string, keyURIs []string) (map[string]*fairplay.Key, error) {
	if m == nil {
		return nil, ErrNoAccount
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if sel := strings.TrimSpace(selector); sel != "" {
		ctx = WithAccount(ctx, sel)
	}
	uniq := dedupeKeyURIs(keyURIs)
	if len(uniq) == 0 {
		return map[string]*fairplay.Key{}, nil
	}
	if len(uniq) == 1 {
		k, err := m.Key(ctx, adamID, uniq[0])
		if err != nil {
			return nil, err
		}
		return map[string]*fairplay.Key{uniq[0]: k}, nil
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		out      = make(map[string]*fairplay.Key, len(uniq))
		firstErr error
	)
	for _, uri := range uniq {
		wg.Add(1)
		go func(keyURI string) {
			defer wg.Done()
			k, err := m.Key(ctx, adamID, keyURI)
			mu.Lock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
			} else {
				out[keyURI] = k
			}
			mu.Unlock()
		}(uri)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// PrefetchKeys asynchronously pre-warms keyURIs for adamID with
// [schedule.WithPrefetch] ([schedule.BackgroundPriority] and zero extra
// retries) so speculative warming never preempts foreground decrypt key
// requests. Already-cached keys are skipped without spawning work.
func (m *Manager) PrefetchKeys(ctx context.Context, selector string, adamID string, keyURIs []string) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	uniq := dedupeKeyURIs(keyURIs)
	if len(uniq) == 0 {
		return
	}
	var uncached []string
	var hitCtx context.Context
	for _, uri := range uniq {
		if m.keys != nil {
			if _, tier, ok := m.keys.getWithTier(uri); ok {
				if m.onPlaybackCacheHit != nil {
					if hitCtx == nil {
						hitCtx = schedule.WithPrefetch(ctx)
						if sel := strings.TrimSpace(selector); sel != "" {
							hitCtx = WithAccount(hitCtx, sel)
						}
					}
					reqAdam := strings.TrimSpace(adamID)
					if uri == PrefetchKeyURI {
						reqAdam = PrefetchAdamID
					}
					m.notifyPlaybackCacheHit(hitCtx, "key", reqAdam, tier, false)
				}
				continue
			}
		}
		uncached = append(uncached, uri)
	}
	if len(uncached) == 0 {
		return
	}
	bgCtx := hitCtx
	if bgCtx == nil {
		bgCtx = schedule.WithPrefetch(ctx)
		if sel := strings.TrimSpace(selector); sel != "" {
			bgCtx = WithAccount(bgCtx, sel)
		}
	}
	for _, uri := range uncached {
		go func(keyURI string) {
			if bgCtx.Err() != nil {
				return
			}
			_, _ = m.Key(bgCtx, adamID, keyURI)
		}(uri)
	}
}

// MediaUserToken returns a cached or freshly minted media-user-token for the
// account selected by selector (or the default account if selector is empty).
func (m *Manager) MediaUserToken(ctx context.Context, selector string, forceRefresh bool) (Token, error) {
	regionOnly := false
	if strings.TrimSpace(selector) == "" {
		selector, regionOnly = selectorFromContext(ctx)
	}
	var (
		a   *managedAccount
		err error
	)
	if regionOnly {
		a, err = m.pickRegion(selector)
	} else {
		a, err = m.pick(selector)
	}
	if err != nil {
		return Token{}, err
	}
	return a.mediaUserToken(ctx, forceRefresh)
}

func (a *managedAccount) mediaUserToken(ctx context.Context, forceRefresh bool) (Token, error) {
	tok, ref, exp, err := a.client.MediaUserToken(ctx, forceRefresh)
	if err != nil {
		return Token{}, err
	}
	return Token{
		MusicToken:    tok,
		Region:        a.regionCode(),
		AccountID:     a.id,
		AccountName:   a.name,
		RefreshedAt:   ref,
		NextRefreshAt: exp,
	}, nil
}

// Lyrics fetches TTML lyrics for adamID via AMP API.
func (m *Manager) Lyrics(ctx context.Context, adamID string, opts LyricsOptions) (string, error) {
	a, err := m.pickScheduled(ctx)
	if err != nil {
		return "", err
	}
	return a.client.SongLyrics(ctx, adamID, opts)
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
		Region:    a.regionCode(),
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

// EnsurePlaybackLease returns a valid cached subscription playback lease for
// selector, starting one on first play and renewing it automatically once
// within DefaultLeaseRenewBuffer of expiration. Concurrent calls for the same
// account coalesce into a single subPlaybackDispatch request.
func (m *Manager) EnsurePlaybackLease(ctx context.Context, selector, adamID string) (*LeaseState, error) {
	regionOnly := false
	if strings.TrimSpace(selector) == "" {
		selector, regionOnly = selectorFromContext(ctx)
	}
	// Hold the login stable until we own leaseMu. A replacement must not
	// slip between picking the client and registering its flight.
	now := m.now()
	m.mu.RLock()
	if m.bindingsClosed {
		m.mu.RUnlock()
		return nil, os.ErrClosed
	}
	var (
		a   *managedAccount
		err error
	)
	if regionOnly {
		a, err = m.pickRegionLocked(selector)
	} else {
		a, err = m.pickLocked(selector)
	}
	if err != nil {
		m.mu.RUnlock()
		return nil, err
	}
	m.leaseMu.Lock()
	m.mu.RUnlock()
	if m.leases == nil {
		m.leases = map[string]*LeaseState{}
	}
	if m.leaseFlights == nil {
		m.leaseFlights = map[string]*leaseFlight{}
	}
	existing := m.leases[a.id]
	if existing != nil && !existing.IsExpired(now) && !existing.NeedsRenew(now, DefaultLeaseRenewBuffer) {
		cp := existing.Clone()
		m.leaseMu.Unlock()
		return cp, nil
	}
	if f, ok := m.leaseFlights[a.id]; ok {
		m.leaseMu.Unlock()
		select {
		case <-f.done:
			if f.lease == nil {
				return nil, f.err
			}
			return f.lease.Clone(), f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &leaseFlight{done: make(chan struct{})}
	m.leaseFlights[a.id] = f
	var prevCopy *LeaseState
	if existing != nil && !existing.IsExpired(now) {
		prevCopy = existing.Clone()
	}
	m.leaseMu.Unlock()

	go func() {
		fetchCtx, cancel := detachedFlightContext(ctx, 20*time.Second)
		defer cancel()
		var (
			next *LeaseState
			lerr error
		)
		if prevCopy != nil {
			next, lerr = a.client.RenewLease(fetchCtx, prevCopy, adamID)
		} else {
			next, lerr = a.client.StartLease(fetchCtx)
		}
		m.leaseMu.Lock()
		if m.leaseFlights[a.id] == f {
			delete(m.leaseFlights, a.id)
			if lerr == nil && next != nil {
				m.leases[a.id] = next
			}
		} else {
			// This login or lease was retired. Only its original waiters
			// receive a stopped snapshot, never the next login.
			next.Stop(m.now())
		}
		f.lease, f.err = next.Clone(), lerr
		m.leaseMu.Unlock()
		close(f.done)
	}()

	select {
	case <-f.done:
		if f.lease == nil {
			return nil, f.err
		}
		return f.lease.Clone(), f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// StopLease stops and drops the cached local playback lease for selector (zero HTTP calls).
func (m *Manager) StopLease(selector string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, err := m.pickLocked(selector); err == nil {
		m.stopLeaseLocked(a.id)
	}
}

// Caller holds m.mu. Detaching the flight also revokes its right to publish.
func (m *Manager) stopLeaseLocked(id string) {
	m.leaseMu.Lock()
	defer m.leaseMu.Unlock()
	m.leases[id].Stop(m.now())
	delete(m.leases, id)
	delete(m.leaseFlights, id)
}
