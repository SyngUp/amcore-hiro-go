package amcore

import (
	"context"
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
	// in the target region and all non-denied peer regions without requiring
	// upfront catalog verification (Easier to Ask for Forgiveness than
	// Permission). When a peer returns [ErrRegionalUnavailable], the
	// (target, peer, adamID) entry is negative-cached without degrading peer
	// health, the request immediately falls back to primary accounts first, and
	// [ManagerOptions.OnCrossRegionRefusal] is invoked so batch callers can
	// verify remaining tracks on demand.
	CrossRegionEAFP
)

const (
	defaultCrossRegionMaxEntries = 8192
	defaultCrossRegionPosTTL     = 6 * time.Hour
	defaultCrossRegionNegTTL     = 15 * time.Minute
)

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

type crossRegionCache struct {
	mu      sync.RWMutex
	entries map[eligKey]eligEntry
	maxSize int
	posTTL  time.Duration
	negTTL  time.Duration
}

func newCrossRegionCache() *crossRegionCache {
	return &crossRegionCache{
		entries: make(map[eligKey]eligEntry),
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
	c.mu.Unlock()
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
