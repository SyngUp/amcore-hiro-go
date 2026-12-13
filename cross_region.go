package amcore

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// CrossRegionMode controls whether stateless playback requests (FairPlay keys
// and verified master HLS playlists) may utilize accounts from other storefronts.
type CrossRegionMode int

const (
	// CrossRegionOff strictly isolates playback requests to accounts matching
	// the target storefront (default).
	CrossRegionOff CrossRegionMode = iota
	// CrossRegionSpillover keeps playback traffic on target-region accounts
	// first and spills over to catalog-verified peer-region accounts only when
	// all primary accounts are saturated, cooling down, degraded, or fail
	// transiently.
	CrossRegionSpillover
	// CrossRegionActive balances playback traffic equally across healthy
	// accounts in the target region and catalog-verified peer regions.
	CrossRegionActive
	// CrossRegionEAFP balances playback traffic equally across healthy accounts
	// in the target region and non-denied peer regions without upfront peer
	// catalog verification (Easier to Ask for Forgiveness than Permission),
	// while preserving the target storefront's availability boundary: peer
	// dispatch is enabled once the track is attested playable in the target
	// storefront (via [Manager.NoteTargetCatalog], [Manager.MarkTargetPlayable],
	// or a prior primary-storefront success). When a peer returns
	// [ErrRegionalUnavailable], the (target, peer, adamID) entry is
	// negative-cached, blind trials to that peer are immediately suspended for
	// the active [CrossRegionScope] (or a manager-level cooldown window when
	// unscoped) — cancelling queued unverified peer attempts before they hit
	// the network — and [ManagerOptions.OnCrossRegionRefusal] is invoked so
	// batch callers can verify remaining tracks on demand.
	CrossRegionEAFP
)

const (
	defaultCrossRegionMaxEntries = 8192
	defaultCrossRegionPosTTL     = 6 * time.Hour
	defaultCrossRegionNegTTL     = 15 * time.Minute
	defaultPeerBlindSuspendTTL   = 60 * time.Second
)

var errPeerBlindTrialSuspended = errors.New("amcore: cross-region peer blind trial suspended")

// songFingerprint captures the five catalog fields that must match identically
// across two storefronts before an adamID is considered content-identical for
// cross-region playback (M3U8/Dispatch and Key).
type songFingerprint struct {
	isrc             string
	contentRating    string
	durationInMillis int
	audioTraitsKey   string
	enhancedHLSPath  string
}

func normalizeEnhancedHLSPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if u, err := url.Parse(s); err == nil && u.Path != "" {
		return u.Path
	}
	return s
}

func fingerprintFromSong(s ampapi.Song) (songFingerprint, bool) {
	hlsPath := normalizeEnhancedHLSPath(s.EnhancedHLS)
	if hlsPath == "" || s.DurationInMillis <= 0 {
		return songFingerprint{}, false
	}
	traits := slices.Clone(s.AudioTraits)
	slices.Sort(traits)
	return songFingerprint{
		isrc:             strings.TrimSpace(s.ISRC),
		contentRating:    strings.TrimSpace(s.ContentRating),
		durationInMillis: s.DurationInMillis,
		audioTraitsKey:   strings.Join(traits, ","),
		enhancedHLSPath:  hlsPath,
	}, true
}

func (a songFingerprint) matches(b songFingerprint) bool {
	if a.enhancedHLSPath == "" || a.durationInMillis <= 0 {
		return false
	}
	return a.enhancedHLSPath == b.enhancedHLSPath &&
		a.isrc == b.isrc &&
		a.contentRating == b.contentRating &&
		a.durationInMillis == b.durationInMillis &&
		a.audioTraitsKey == b.audioTraitsKey
}

type eligEntry struct {
	allowed   bool
	expiresAt time.Time
}

type eligKey struct {
	targetRegion string
	peerRegion   string
	adamID       string
}

type targetKey struct {
	targetRegion string
	adamID       string
}

type targetEvidence uint8

const (
	targetEvidenceCatalog targetEvidence = iota
	targetEvidenceStore
)

type targetEntry struct {
	allowed   bool
	evidence  targetEvidence
	expiresAt time.Time
}

type crossRegionCache struct {
	mu      sync.RWMutex
	entries map[eligKey]eligEntry
	targets map[targetKey]targetEntry
	maxSize int
	posTTL  time.Duration
	negTTL  time.Duration
}

func newCrossRegionCache() *crossRegionCache {
	return &crossRegionCache{
		entries: make(map[eligKey]eligEntry),
		targets: make(map[targetKey]targetEntry),
		maxSize: defaultCrossRegionMaxEntries,
		posTTL:  defaultCrossRegionPosTTL,
		negTTL:  defaultCrossRegionNegTTL,
	}
}

func normRegion(r string) string {
	return strings.ToLower(strings.TrimSpace(r))
}

func (c *crossRegionCache) lookup(now time.Time, targetRegion, peerRegion, adamID string) (allowed bool, known bool) {
	if c == nil {
		return false, false
	}
	k := eligKey{
		targetRegion: normRegion(targetRegion),
		peerRegion:   normRegion(peerRegion),
		adamID:       strings.TrimSpace(adamID),
	}
	if k.targetRegion == "" || k.peerRegion == "" || k.adamID == "" || k.targetRegion == k.peerRegion {
		return false, false
	}
	c.mu.RLock()
	e, ok := c.entries[k]
	c.mu.RUnlock()
	if !ok || !now.Before(e.expiresAt) {
		return false, false
	}
	return e.allowed, true
}

func (c *crossRegionCache) isEligible(now time.Time, targetRegion, peerRegion, adamID string) bool {
	allowed, known := c.lookup(now, targetRegion, peerRegion, adamID)
	return known && allowed
}

func (c *crossRegionCache) isDenied(now time.Time, targetRegion, peerRegion, adamID string) bool {
	allowed, known := c.lookup(now, targetRegion, peerRegion, adamID)
	return known && !allowed
}

func (c *crossRegionCache) set(now time.Time, targetRegion, peerRegion, adamID string, allowed bool) {
	if c == nil {
		return
	}
	k := eligKey{
		targetRegion: normRegion(targetRegion),
		peerRegion:   normRegion(peerRegion),
		adamID:       strings.TrimSpace(adamID),
	}
	if k.targetRegion == "" || k.peerRegion == "" || k.adamID == "" || k.targetRegion == k.peerRegion {
		return
	}
	ttl := c.negTTL
	if allowed {
		ttl = c.posTTL
	}
	c.mu.Lock()
	if len(c.entries) >= c.maxSize {
		c.evictLocked(now)
	}
	c.entries[k] = eligEntry{allowed: allowed, expiresAt: now.Add(ttl)}
	c.mu.Unlock()
}

func (c *crossRegionCache) markDenied(now time.Time, targetRegion, peerRegion, adamID string) {
	c.set(now, targetRegion, peerRegion, adamID, false)
}

func (c *crossRegionCache) isTargetPlayable(now time.Time, targetRegion, adamID string) bool {
	if c == nil {
		return false
	}
	k := targetKey{
		targetRegion: normRegion(targetRegion),
		adamID:       strings.TrimSpace(adamID),
	}
	if k.targetRegion == "" || k.adamID == "" {
		return false
	}
	c.mu.RLock()
	e, ok := c.targets[k]
	c.mu.RUnlock()
	return ok && now.Before(e.expiresAt) && e.allowed
}

func (c *crossRegionCache) setTarget(now time.Time, targetRegion, adamID string, allowed bool, evidence targetEvidence) {
	if c == nil {
		return
	}
	k := targetKey{
		targetRegion: normRegion(targetRegion),
		adamID:       strings.TrimSpace(adamID),
	}
	if k.targetRegion == "" || k.adamID == "" {
		return
	}
	ttl := c.negTTL
	if allowed {
		ttl = c.posTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.targets[k]; ok && now.Before(cur.expiresAt) {
		// Live Store negative evidence (primary 3076/-1002) strictly outranks
		// catalog metadata so stale catalog snapshots cannot re-enable peer
		// dispatch while the negative TTL is active.
		if !cur.allowed && cur.evidence == targetEvidenceStore && evidence < targetEvidenceStore {
			return
		}
	}
	if len(c.targets) >= c.maxSize {
		c.evictTargetsLocked(now)
	}
	c.targets[k] = targetEntry{allowed: allowed, evidence: evidence, expiresAt: now.Add(ttl)}
}

func (c *crossRegionCache) markTargetPlayableCatalog(now time.Time, targetRegion, adamID string) {
	c.setTarget(now, targetRegion, adamID, true, targetEvidenceCatalog)
}

func (c *crossRegionCache) markTargetPlayableStore(now time.Time, targetRegion, adamID string) {
	c.setTarget(now, targetRegion, adamID, true, targetEvidenceStore)
}

func (c *crossRegionCache) markTargetUnavailableCatalog(now time.Time, targetRegion, adamID string) {
	c.setTarget(now, targetRegion, adamID, false, targetEvidenceCatalog)
}

func (c *crossRegionCache) markTargetUnavailableStore(now time.Time, targetRegion, adamID string) {
	c.setTarget(now, targetRegion, adamID, false, targetEvidenceStore)
}

func (c *crossRegionCache) deleteRegion(region string) {
	if c == nil {
		return
	}
	reg := normRegion(region)
	if reg == "" {
		return
	}
	c.mu.Lock()
	for k := range c.entries {
		if k.targetRegion == reg || k.peerRegion == reg {
			delete(c.entries, k)
		}
	}
	for k := range c.targets {
		if k.targetRegion == reg {
			delete(c.targets, k)
		}
	}
	c.mu.Unlock()
}

func (c *crossRegionCache) evictTargetsLocked(now time.Time) {
	for k, e := range c.targets {
		if !now.Before(e.expiresAt) {
			delete(c.targets, k)
		}
	}
	if len(c.targets) < c.maxSize {
		return
	}
	drop := len(c.targets) / 4
	if drop < 1 {
		drop = 1
	}
	for k := range c.targets {
		delete(c.targets, k)
		drop--
		if drop == 0 {
			break
		}
	}
}

type peerHoldKey struct {
	targetRegion string
	peerRegion   string
}

type peerHoldEntry struct {
	suspended bool
	until     time.Time // zero means suspended for the lifetime of this tracker (scope)
	proven    bool      // true once an unverified EAFP request succeeded in this tracker
	probing   bool      // true while the single initial unproven probe is in flight
	waitCh    chan struct{}
}

type peerHoldTracker struct {
	mu      sync.Mutex
	entries map[peerHoldKey]*peerHoldEntry
}

func newPeerHoldTracker() *peerHoldTracker {
	return &peerHoldTracker{
		entries: make(map[peerHoldKey]*peerHoldEntry),
	}
}

func (e *peerHoldEntry) expireLocked(now time.Time) {
	if e.suspended && !e.until.IsZero() && !now.Before(e.until) {
		e.suspended = false
		e.until = time.Time{}
		e.proven = false
		e.probing = false
		e.waitCh = nil
	}
}

func (t *peerHoldTracker) isSuspended(now time.Time, targetRegion, peerRegion string) bool {
	if t == nil {
		return false
	}
	k := peerHoldKey{targetRegion: normRegion(targetRegion), peerRegion: normRegion(peerRegion)}
	if k.targetRegion == "" || k.peerRegion == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[k]
	if !ok {
		return false
	}
	e.expireLocked(now)
	return e.suspended
}

// isBlindBlocked reports whether an unverified EAFP candidate should be skipped
// right now (either suspended after a refusal, or awaiting the single initial
// probe already in flight for an unproven peer).
func (t *peerHoldTracker) isBlindBlocked(now time.Time, targetRegion, peerRegion string) bool {
	if t == nil {
		return false
	}
	k := peerHoldKey{targetRegion: normRegion(targetRegion), peerRegion: normRegion(peerRegion)}
	if k.targetRegion == "" || k.peerRegion == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[k]
	if !ok {
		return false
	}
	e.expireLocked(now)
	return e.suspended || (!e.proven && e.probing)
}

// tryEnterBlindTrial atomically claims entry for an unverified EAFP peer
// attempt. For an unproven peer, only one probe may run at a time so a
// concurrent burst against a regional-exclusive album incurs at most 1 peer
// refusal even when StoreMaxParallel > 1. Once proven, concurrent attempts run
// freely and share watchCh so a later refusal still cancels queued waiters.
func (t *peerHoldTracker) tryEnterBlindTrial(now time.Time, targetRegion, peerRegion string) (watchCh <-chan struct{}, ownsProbe bool, allowed bool) {
	if t == nil {
		return nil, false, true
	}
	k := peerHoldKey{targetRegion: normRegion(targetRegion), peerRegion: normRegion(peerRegion)}
	if k.targetRegion == "" || k.peerRegion == "" {
		return nil, false, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[k]
	if e != nil {
		e.expireLocked(now)
		if e.suspended {
			return nil, false, false
		}
		if !e.proven && e.probing {
			return nil, false, false
		}
	} else {
		e = &peerHoldEntry{}
		t.entries[k] = e
	}
	if !e.proven {
		e.probing = true
		ownsProbe = true
	}
	if e.waitCh == nil {
		e.waitCh = make(chan struct{})
	}
	return e.waitCh, ownsProbe, true
}

func (t *peerHoldTracker) markProven(targetRegion, peerRegion string) {
	if t == nil {
		return
	}
	k := peerHoldKey{targetRegion: normRegion(targetRegion), peerRegion: normRegion(peerRegion)}
	if k.targetRegion == "" || k.peerRegion == "" {
		return
	}
	t.mu.Lock()
	if e := t.entries[k]; e != nil {
		e.probing = false
		if !e.suspended {
			e.proven = true
		}
	}
	t.mu.Unlock()
}

func (t *peerHoldTracker) releaseProbe(targetRegion, peerRegion string) {
	if t == nil {
		return
	}
	k := peerHoldKey{targetRegion: normRegion(targetRegion), peerRegion: normRegion(peerRegion)}
	if k.targetRegion == "" || k.peerRegion == "" {
		return
	}
	t.mu.Lock()
	if e := t.entries[k]; e != nil {
		e.probing = false
	}
	t.mu.Unlock()
}

func (t *peerHoldTracker) suspend(now time.Time, targetRegion, peerRegion string, ttl time.Duration) {
	if t == nil {
		return
	}
	k := peerHoldKey{targetRegion: normRegion(targetRegion), peerRegion: normRegion(peerRegion)}
	if k.targetRegion == "" || k.peerRegion == "" {
		return
	}
	t.mu.Lock()
	e := t.entries[k]
	if e == nil {
		e = &peerHoldEntry{}
		t.entries[k] = e
	}
	e.suspended = true
	e.proven = false
	e.probing = false
	if ttl > 0 {
		until := now.Add(ttl)
		if e.until.IsZero() || until.After(e.until) {
			e.until = until
		}
	} else {
		e.until = time.Time{}
	}
	ch := e.waitCh
	e.waitCh = nil
	t.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (t *peerHoldTracker) deleteRegion(region string) {
	if t == nil {
		return
	}
	reg := normRegion(region)
	if reg == "" {
		return
	}
	t.mu.Lock()
	var toClose []chan struct{}
	for k, e := range t.entries {
		if k.targetRegion == reg || k.peerRegion == reg {
			if e != nil && e.waitCh != nil {
				toClose = append(toClose, e.waitCh)
			}
			delete(t.entries, k)
		}
	}
	t.mu.Unlock()
	for _, ch := range toClose {
		close(ch)
	}
}

// CrossRegionScope isolates [CrossRegionEAFP] peer blind-trial suspension to a
// single logical job or batch so a regional-exclusive album pauses blind trials
// for that job immediately after the first refusal without penalizing unrelated
// concurrent jobs or requiring a long global cooldown before the next job.
type CrossRegionScope struct {
	holds *peerHoldTracker
}

type crossRegionScopeKey struct{}

// NewCrossRegionScope creates a fresh batch/job scope for [CrossRegionEAFP].
func NewCrossRegionScope() *CrossRegionScope {
	return &CrossRegionScope{holds: newPeerHoldTracker()}
}

// WithCrossRegionScope attaches a new [CrossRegionScope] to ctx (or returns ctx
// unchanged if it already carries one).
func WithCrossRegionScope(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(crossRegionScopeKey{}).(*CrossRegionScope); ok {
		return ctx
	}
	return context.WithValue(ctx, crossRegionScopeKey{}, NewCrossRegionScope())
}

func crossRegionScopeFromContext(ctx context.Context) *CrossRegionScope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(crossRegionScopeKey{}).(*CrossRegionScope)
	return s
}

// MarkTargetPlayable attests that adamIDs are known playable in targetRegion
// (zero HTTP calls), allowing [CrossRegionEAFP] to balance requests for those
// tracks across non-denied peer storefronts without violating target storefront
// availability boundaries.
func (m *Manager) MarkTargetPlayable(targetRegion string, adamIDs []string) {
	if m == nil || len(adamIDs) == 0 {
		return
	}
	target, _ := m.resolveTargetAndPeerRegions(targetRegion)
	if target == "" {
		target = normRegion(targetRegion)
	}
	if target == "" {
		return
	}
	now := m.now()
	for _, raw := range adamIDs {
		id := strings.TrimSpace(raw)
		if id == "" || id == PrefetchAdamID {
			continue
		}
		m.crossRegion.markTargetPlayableCatalog(now, target, id)
	}
}

// NoteTargetCatalog attests target-storefront playability for songs already
// fetched from targetRegion's AMP catalog (zero HTTP calls). Songs with valid
// playable catalog attributes (non-empty EnhancedHLS and DurationInMillis > 0)
// are attested unless live primary Store refusal evidence is active. Songs
// carrying placeholder attributes (missing EnhancedHLS or DurationInMillis <= 0)
// actively revoke prior positive attestation and evict cached target manifests
// so target unavailability stays deterministic.
func (m *Manager) NoteTargetCatalog(targetRegion string, targetSongs []ampapi.Song) {
	if m == nil || len(targetSongs) == 0 {
		return
	}
	target, _ := m.resolveTargetAndPeerRegions(targetRegion)
	if target == "" {
		target = normRegion(targetRegion)
	}
	if target == "" {
		return
	}
	now := m.now()
	for _, s := range targetSongs {
		id := strings.TrimSpace(s.ID)
		if id == "" || id == PrefetchAdamID {
			continue
		}
		if _, ok := fingerprintFromSong(s); ok {
			m.crossRegion.markTargetPlayableCatalog(now, target, id)
		} else {
			m.crossRegion.markTargetUnavailableCatalog(now, target, id)
			m.evictTargetManifestCache(target, id)
		}
	}
}

func (c *crossRegionCache) evictLocked(now time.Time) {
	for k, e := range c.entries {
		if !now.Before(e.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.maxSize {
		return
	}
	// Drop roughly a quarter of the map when still over capacity to amortize
	// cleanup without maintaining a separate list node per entry.
	drop := len(c.entries) / 4
	if drop < 1 {
		drop = 1
	}
	for k := range c.entries {
		delete(c.entries, k)
		drop--
		if drop == 0 {
			break
		}
	}
}

func (m *Manager) resolveTargetAndPeerRegions(targetRegion string) (target string, peers []string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.accounts) == 0 {
		return "", nil
	}
	target = normRegion(targetRegion)
	if target == "" {
		def := m.accounts[0]
		if m.defaultAccount != "" {
			for _, a := range m.accounts {
				if a.matches(m.defaultAccount) {
					def = a
					break
				}
			}
		}
		target = normRegion(def.region)
	}
	if target == "" {
		return "", nil
	}
	seen := map[string]bool{target: true}
	for _, a := range m.accounts {
		reg := normRegion(a.region)
		if reg == "" || seen[reg] {
			continue
		}
		seen[reg] = true
		peers = append(peers, reg)
	}
	return target, peers
}

// WarmCrossRegionEligibility pre-checks which adamIDs share an identical
// 5-field catalog asset fingerprint (ISRC, contentRating, durationInMillis,
// audioTraits, and enhancedHls asset path) between targetRegion and every
// loaded peer storefront. Subsequent M3U8, Dispatch, and Key calls can then
// spill over or balance across verified peer regions with zero wasted 3076 or
// -1002 Store requests and guaranteed bit-exact audio parity.
//
// This is a no-op when CrossRegionMode is CrossRegionOff or fewer than two
// distinct storefronts are loaded.
func (m *Manager) WarmCrossRegionEligibility(ctx context.Context, targetRegion string, adamIDs []string) error {
	return m.warmCrossRegionEligibility(ctx, targetRegion, "", adamIDs, nil)
}

// WarmCrossRegionEligibilityWithTarget behaves like [WarmCrossRegionEligibility]
// but reuses already-fetched target-storefront catalog songs (when they carry
// EnhancedHLS and DurationInMillis), saving the target-region AMP batch call.
func (m *Manager) WarmCrossRegionEligibilityWithTarget(ctx context.Context, targetRegion string, targetSongs []ampapi.Song) error {
	return m.WarmCrossRegionPeerWithTarget(ctx, targetRegion, "", targetSongs)
}

// WarmCrossRegionPeerWithTarget behaves like [WarmCrossRegionEligibilityWithTarget]
// but restricts verification to a single peer storefront when peerRegion is
// non-empty (ideal for on-demand EAFP verification after a peer refusal).
func (m *Manager) WarmCrossRegionPeerWithTarget(ctx context.Context, targetRegion, peerRegion string, targetSongs []ampapi.Song) error {
	if len(targetSongs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(targetSongs))
	knownTarget := make(map[string]songFingerprint, len(targetSongs))
	for _, s := range targetSongs {
		id := strings.TrimSpace(s.ID)
		if id == "" {
			continue
		}
		ids = append(ids, id)
		if fp, ok := fingerprintFromSong(s); ok {
			knownTarget[id] = fp
		}
	}
	return m.warmCrossRegionEligibility(ctx, targetRegion, peerRegion, ids, knownTarget)
}

func (m *Manager) warmCrossRegionEligibility(
	ctx context.Context,
	targetRegion string,
	onlyPeer string,
	adamIDs []string,
	knownTarget map[string]songFingerprint,
) error {
	if m == nil || m.crossRegionMode == CrossRegionOff || m.amp == nil || len(adamIDs) == 0 {
		return nil
	}
	target, peerRegions := m.resolveTargetAndPeerRegions(targetRegion)
	if target == "" || len(peerRegions) == 0 {
		return nil
	}
	if wantPeer := normRegion(onlyPeer); wantPeer != "" {
		if wantPeer == target || !slices.Contains(peerRegions, wantPeer) {
			return nil
		}
		peerRegions = []string{wantPeer}
	}

	now := m.now()
	seenID := make(map[string]struct{}, len(adamIDs))
	peerNeed := make(map[string][]string, len(peerRegions))
	targetNeedSet := make(map[string]struct{})
	var targetNeed []string

	for _, raw := range adamIDs {
		id := strings.TrimSpace(raw)
		if id == "" || id == PrefetchAdamID {
			continue
		}
		if _, dup := seenID[id]; dup {
			continue
		}
		seenID[id] = struct{}{}
		anyMissing := false
		for _, peer := range peerRegions {
			if _, ok := m.crossRegion.lookup(now, target, peer, id); !ok {
				peerNeed[peer] = append(peerNeed[peer], id)
				anyMissing = true
			}
		}
		if anyMissing {
			if _, hasFP := knownTarget[id]; !hasFP {
				if _, dup := targetNeedSet[id]; !dup {
					targetNeedSet[id] = struct{}{}
					targetNeed = append(targetNeed, id)
				}
			}
		}
	}

	activePeers := make([]string, 0, len(peerRegions))
	for _, peer := range peerRegions {
		if len(peerNeed[peer]) > 0 {
			activePeers = append(activePeers, peer)
		}
	}
	if len(activePeers) == 0 {
		return nil
	}

	// Fetch missing target-storefront fingerprints and each peer storefront's
	// batch concurrently using public AMP catalog endpoints (0 Store quota).
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		firstErr  error
		targetFPs = make(map[string]songFingerprint, len(knownTarget)+len(targetNeed))
		peerFPs   = make(map[string]map[string]songFingerprint, len(activePeers))
		peerOK    = make(map[string]bool, len(activePeers))
		targetOK  = len(targetNeed) == 0
	)
	for id, fp := range knownTarget {
		targetFPs[id] = fp
	}

	const batchChunkSize = 300
	fetchBatch := func(storefront string, ids []string) (map[string]songFingerprint, error) {
		fpMap := make(map[string]songFingerprint, len(ids))
		for start := 0; start < len(ids); start += batchChunkSize {
			end := min(start+batchChunkSize, len(ids))
			songs, err := m.amp.SongsBatch(ctx, storefront, ids[start:end])
			if err != nil {
				if ampapi.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			for _, s := range songs {
				if fp, ok := fingerprintFromSong(s); ok {
					fpMap[s.ID] = fp
				}
			}
		}
		return fpMap, nil
	}

	if len(targetNeed) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fps, err := fetchBatch(target, targetNeed)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			targetOK = true
			for id, fp := range fps {
				targetFPs[id] = fp
			}
		}()
	}

	for _, peer := range activePeers {
		peer := peer
		ids := peerNeed[peer]
		wg.Add(1)
		go func() {
			defer wg.Done()
			fps, err := fetchBatch(peer, ids)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			peerOK[peer] = true
			peerFPs[peer] = fps
		}()
	}

	wg.Wait()
	if !targetOK {
		return firstErr
	}

	recordNow := m.now()
	for id := range targetFPs {
		m.crossRegion.markTargetPlayableCatalog(recordNow, target, id)
	}
	for _, id := range targetNeed {
		if _, ok := targetFPs[id]; !ok {
			m.crossRegion.markTargetUnavailableCatalog(recordNow, target, id)
			m.evictTargetManifestCache(target, id)
		}
	}
	for _, peer := range activePeers {
		if !peerOK[peer] {
			continue
		}
		pMap := peerFPs[peer]
		for _, id := range peerNeed[peer] {
			tFP, okT := targetFPs[id]
			pFP, okP := pMap[id]
			eligible := okT && okP && tFP.matches(pFP)
			m.crossRegion.set(recordNow, target, peer, id, eligible)
			// Symmetry: an exact 5-field match is bidirectional between target and peer.
			if eligible {
				m.crossRegion.set(recordNow, peer, target, id, true)
			}
		}
	}
	return firstErr
}
