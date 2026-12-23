package amcore

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/classic"
)

// ClassicDispatch holds Classic non-fragmented assets (.m4p/.m4v) returned by
// subPlaybackDispatch paired with the dispatching account's ClassicSeedContext
// so multi-account callers always derive keys against the exact account that
// issued the sinf2 entries.
type ClassicDispatch struct {
	MasterURL  string
	Title      string
	AccountID  string
	CDNHeaders map[string]string
	Assets     []classic.ClassicAsset
	seedCtx    *classic.ClassicSeedContext
	deriveKeys func(asset classic.ClassicAsset, includeSubtitles bool) (map[string]classic.TrackKey, error)
}

// ClassicDispatchConfig configures [NewClassicDispatch] for custom transports
// or deterministic downstream tests.
type ClassicDispatchConfig struct {
	MasterURL  string
	Title      string
	AccountID  string
	CDNHeaders map[string]string
	Assets     []classic.ClassicAsset
	SeedCtx    *classic.ClassicSeedContext
	// DeriveKeys optionally overrides sinf2 key derivation (for tests or custom
	// key sources). When nil, SeedCtx is used with classic.DeriveAssetKeysWithContext.
	DeriveKeys func(asset classic.ClassicAsset, includeSubtitles bool) (map[string]classic.TrackKey, error)
}

// NewClassicDispatch constructs a ClassicDispatch value.
func NewClassicDispatch(cfg ClassicDispatchConfig) *ClassicDispatch {
	return &ClassicDispatch{
		MasterURL:  cfg.MasterURL,
		Title:      cfg.Title,
		AccountID:  cfg.AccountID,
		CDNHeaders: maps.Clone(cfg.CDNHeaders),
		Assets:     cloneClassicAssets(cfg.Assets),
		seedCtx:    cfg.SeedCtx,
		deriveKeys: cfg.DeriveKeys,
	}
}

func cloneClassicAssets(assets []classic.ClassicAsset) []classic.ClassicAsset {
	if assets == nil {
		return nil
	}
	out := make([]classic.ClassicAsset, len(assets))
	for i, a := range assets {
		if a.TrackKeys != nil {
			tk := make(map[string]classic.TrackKey, len(a.TrackKeys))
			for name, k := range a.TrackKeys {
				tk[name] = classic.TrackKey{
					Key: bytes.Clone(k.Key),
					IV:  bytes.Clone(k.IV),
				}
			}
			a.TrackKeys = tk
		}
		if a.Sinfs != nil {
			sinfs := make([]classic.SinfEntry, len(a.Sinfs))
			for j, s := range a.Sinfs {
				sinfs[j] = classic.SinfEntry{
					ID:    s.ID,
					Sinf2: bytes.Clone(s.Sinf2),
				}
			}
			a.Sinfs = sinfs
		}
		if a.Chunks != nil {
			a.Chunks = &classic.ChunksInfo{
				ChunkSize: a.Chunks.ChunkSize,
				Hashes:    slices.Clone(a.Chunks.Hashes),
			}
		}
		if a.Metadata != nil {
			a.Metadata = maps.Clone(a.Metadata)
		}
		out[i] = a
	}
	return out
}

func newClassicDispatchFromClient(c *Client, accountID string, res *DispatchResult) *ClassicDispatch {
	if c == nil || res == nil {
		return nil
	}
	return &ClassicDispatch{
		MasterURL:  res.MasterURL,
		Title:      res.Title,
		AccountID:  accountID,
		CDNHeaders: c.CDNHeaders(),
		Assets:     cloneClassicAssets(res.ClassicAssets),
		seedCtx:    c.classicSeed,
	}
}

// Clone returns a copy whose Assets slice, per-asset TrackKeys, and CDNHeaders
// map are safe for callers to mutate independently while sharing the
// thread-safe seed context.
func (d *ClassicDispatch) Clone() *ClassicDispatch {
	if d == nil {
		return nil
	}
	return &ClassicDispatch{
		MasterURL:  d.MasterURL,
		Title:      d.Title,
		AccountID:  d.AccountID,
		CDNHeaders: maps.Clone(d.CDNHeaders),
		Assets:     cloneClassicAssets(d.Assets),
		seedCtx:    d.seedCtx,
		deriveKeys: d.deriveKeys,
	}
}

// HasSeedMaterial reports whether the dispatching account's seed context holds
// bound account fields/material, an explicit fallback seed, a custom key
// derivation hook, or any asset with pre-derived TrackKeys.
func (d *ClassicDispatch) HasSeedMaterial() bool {
	if d == nil {
		return false
	}
	if d.deriveKeys != nil {
		return true
	}
	if d.seedCtx != nil && (d.seedCtx.HasAccountMaterial() || d.seedCtx.FallbackSeed() != nil) {
		return true
	}
	for _, a := range d.Assets {
		if len(a.TrackKeys) > 0 {
			return true
		}
	}
	return false
}

// DeriveKeys derives per-track AES-128 keys/IVs for asset using the custom
// hook, pre-derived TrackKeys, or the exact dispatching account's
// ClassicSeedContext.
func (d *ClassicDispatch) DeriveKeys(asset classic.ClassicAsset, includeSubtitles bool) (map[string]classic.TrackKey, error) {
	if d == nil {
		return nil, errors.New("amcore: nil classic dispatch")
	}
	if d.deriveKeys != nil {
		return d.deriveKeys(asset, includeSubtitles)
	}
	if len(asset.TrackKeys) > 0 {
		out := make(map[string]classic.TrackKey, len(asset.TrackKeys))
		for name, tk := range asset.TrackKeys {
			if name == "subtitle" && !includeSubtitles {
				continue
			}
			if len(tk.Key) != 16 || len(tk.IV) != 16 {
				continue
			}
			out[name] = classic.TrackKey{
				Key: bytes.Clone(tk.Key),
				IV:  bytes.Clone(tk.IV),
			}
		}
		if len(out) == 0 {
			return nil, errors.New("amcore: classic asset has no valid pre-derived track keys")
		}
		return out, nil
	}
	derived, err := classic.DeriveAssetKeysWithContext(asset.Sinfs, asset.IsVideo(), includeSubtitles, d.seedCtx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]classic.TrackKey, len(derived))
	for name, km := range derived {
		out[name] = classic.TrackKey{Key: km.Key, IV: km.IV}
	}
	return out, nil
}

// ClassicDispatch dispatches adamID for Classic non-fragmented assets (.m4p/.m4v),
// automatically using a 628-byte bootstrap sbsync when the client has not yet
// bound account fields from subKeyBag so cold-start resolution completes in a
// single Store round-trip whenever possible.
func (c *Client) ClassicDispatch(ctx context.Context, adamID string) (*ClassicDispatch, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID")
	}
	needBoot := c.classicSeed != nil && !c.classicSeed.HasAccountMaterial() && c.classicSeed.FallbackSeed() == nil
	res, err := c.DispatchTrack(ctx, adamID, DispatchOptions{Bootstrap: needBoot})
	if err != nil {
		return nil, err
	}
	if len(res.ClassicAssets) == 0 {
		return nil, ErrNoClassicAssets
	}
	if !needBoot && c.classicSeed != nil && !c.classicSeed.HasAccountMaterial() && c.classicSeed.FallbackSeed() == nil {
		bootRes, berr := c.DispatchTrack(ctx, adamID, DispatchOptions{Bootstrap: true})
		if berr != nil {
			return nil, berr
		}
		if len(bootRes.ClassicAssets) > 0 {
			if bootRes.MasterURL == "" {
				bootRes.MasterURL = res.MasterURL
			}
			if bootRes.Title == "" {
				bootRes.Title = res.Title
			}
			res = bootRes
		}
	}
	return newClassicDispatchFromClient(c, "", res), nil
}

type classicFlight = manifestFlight[*ClassicDispatch]

type classicCacheItem struct {
	key       string
	accountID string
	adamID    string
	dispatch  *ClassicDispatch
	expires   time.Time
}

type classicCache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	now     func() time.Time
	ll      *list.List
	items   map[string]*list.Element
}

func newClassicCache(maxSize int, ttl time.Duration) *classicCache {
	if maxSize <= 0 {
		maxSize = defaultM3U8CacheSize
	}
	if ttl <= 0 {
		ttl = defaultM3U8CacheTTL
	}
	return &classicCache{
		maxSize: maxSize,
		ttl:     ttl,
		now:     time.Now,
		ll:      list.New(),
		items:   make(map[string]*list.Element, 32),
	}
}

func (c *classicCache) Get(accountID, adamID string) (*ClassicDispatch, bool) {
	if c == nil || adamID == "" {
		return nil, false
	}
	k := m3u8CacheKey(accountID, adamID)
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if !ok {
		return nil, false
	}
	item := el.Value.(*classicCacheItem)
	if !c.now().Before(item.expires) {
		c.ll.Remove(el)
		delete(c.items, k)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return item.dispatch.Clone(), true
}

func (c *classicCache) Put(accountID, adamID string, disp *ClassicDispatch) {
	if c == nil || disp == nil {
		return
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" || len(disp.Assets) == 0 {
		return
	}
	k := m3u8CacheKey(accountID, adamID)
	now := c.now()
	exp := now.Add(c.ttl)
	cp := disp.Clone()

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		item := el.Value.(*classicCacheItem)
		item.dispatch = cp
		item.expires = exp
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&classicCacheItem{
		key:       k,
		accountID: accountID,
		adamID:    adamID,
		dispatch:  cp,
		expires:   exp,
	})
	c.items[k] = el
	for c.ll.Len() > c.maxSize {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.ll.Remove(back)
		delete(c.items, back.Value.(*classicCacheItem).key)
	}
}

func (c *classicCache) Delete(accountID, adamID string) {
	if c == nil {
		return
	}
	k := m3u8CacheKey(accountID, adamID)
	c.mu.Lock()
	if el, ok := c.items[k]; ok {
		c.ll.Remove(el)
		delete(c.items, k)
	}
	c.mu.Unlock()
}

func (c *classicCache) DeleteAdamID(adamID string) {
	if c == nil {
		return
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*classicCacheItem).adamID == adamID {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

func (c *classicCache) DeleteAccount(accountID string) {
	if c == nil || accountID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*classicCacheItem).accountID == accountID {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

func (c *classicCache) DeleteDispatchAccount(accountID string) {
	if c == nil || accountID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		item := el.Value.(*classicCacheItem)
		if item.accountID == accountID || (item.dispatch != nil && item.dispatch.AccountID == accountID) {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

// ClassicDispatch resolves Classic non-fragmented assets (.m4p/.m4v) and their
// account-bound key derivation context for adamID, serving from the bounded TTL
// cache, deduplicating concurrent requests via singleflight, and load-balancing
// across the same account pool used by [Manager.M3U8] and [Manager.Key].
func (m *Manager) ClassicDispatch(ctx context.Context, adamID string) (*ClassicDispatch, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID")
	}
	pool, err := m.pickPlaybackPoolFromContext(ctx, adamID, true, assetClassic)
	if err != nil {
		return nil, err
	}
	return m.classicDispatch(ctx, adamID, pool)
}

// ClassicDispatch resolves Classic non-fragmented assets on this bound login
// without cross-region trials or pool spillover.
func (b *PlaybackAccount) ClassicDispatch(ctx context.Context, adamID string) (*ClassicDispatch, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID")
	}
	pool := b.account.playbackPool()
	pool.asset = assetClassic
	return b.manager.classicDispatch(WithAccount(ctx, b.account.id), adamID, pool)
}

func (m *Manager) classicDispatch(ctx context.Context, adamID string, pool playbackPool) (*ClassicDispatch, error) {
	disp, err := resolveManifest(ctx, m, m.classicFlights, pool, adamID, "classic",
		func() (*ClassicDispatch, error, bool) {
			d, hit := m.classicCache.Get(pool.scope, adamID)
			if !hit || d == nil || !d.HasSeedMaterial() {
				return nil, nil, false
			}
			return d, nil, true
		},
		func(work context.Context, a *managedAccount) (*ClassicDispatch, error) {
			res, err := a.client.ClassicDispatch(work, adamID)
			if err != nil {
				return nil, err
			}
			res.AccountID = a.id
			return res, nil
		},
		func(d *ClassicDispatch, err error) {
			if err == nil && d != nil {
				m.classicCache.Put(pool.scope, adamID, d)
				if d.MasterURL != "" {
					m.m3u8.Put(pool.scope, adamID, d.MasterURL)
				}
			}
		})
	return disp.Clone(), err
}
