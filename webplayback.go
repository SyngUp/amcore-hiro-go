package amcore

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

// IsWebPlaybackKeyURI reports whether keyURI is a WebPlayback FairPlay content
// key URI (skd://itunes.apple.com/afs_...) acquired via
// acquireWebPlaybackLicense rather than /music/fps.
func IsWebPlaybackKeyURI(keyURI string) bool {
	return strings.HasPrefix(strings.TrimSpace(keyURI), WebPlaybackKeyURIPrefix)
}

func (c *Client) fetchWebPlaybackKey(ctx context.Context, adamID, keyURI string) (*KeyMaterial, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID for webPlayback FairPlay key")
	}
	certDER, err := c.FPSCertificate(ctx)
	if err != nil {
		return nil, err
	}
	var numericAdam uint64
	numericAdam, _ = strconv.ParseUint(adamID, 10, 64)
	art, err := fairplay.BuildSPC(fairplay.SPCRequest{
		CertDER: certDER,
		KeyURI:  keyURI,
		AdamID:  numericAdam,
	})
	if err != nil {
		return nil, fmt.Errorf("amcore: build webPlayback SPC: %w", err)
	}

	var ckcBytes []byte
	for attempt := 0; attempt < 2; attempt++ {
		mut, _, _, err := c.MediaUserToken(ctx, attempt > 0)
		if err != nil {
			return nil, fmt.Errorf("amcore: webPlayback media-user-token: %w", err)
		}
		ckcBytes, err = c.amp.AcquireWebPlaybackFairPlayLicense(ctx, mut, adamID, keyURI, art.Data)
		if err == nil {
			break
		}
		if attempt == 0 && ampapi.IsUserTokenRejected(err) {
			continue
		}
		if ampapi.IsRegionUnavailable(err) {
			return nil, &regionalUnavailableError{msg: err.Error()}
		}
		if ampapi.IsUserTokenRejected(err) {
			return nil, fmt.Errorf("%w: %v", ErrSessionExpired, err)
		}
		return nil, fmt.Errorf("amcore: %w", err)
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

// WebPlaybackVariants resolves legacy FairPlay HLS AAC media playlist variants
// (30:cbcp256 / 34:cbcp64) from Apple's webPlayback endpoint for catalog song
// adamID, mapped to canonical hls.AudioVariant entries for SelectAudioVariant.
func (c *Client) WebPlaybackVariants(ctx context.Context, adamID string) ([]hls.AudioVariant, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID")
	}
	var assets []ampapi.WebPlaybackAudioAsset
	for attempt := 0; attempt < 2; attempt++ {
		mut, _, _, err := c.MediaUserToken(ctx, attempt > 0)
		if err != nil {
			return nil, fmt.Errorf("amcore: webPlayback media-user-token: %w", err)
		}
		assets, err = c.amp.WebPlaybackFairPlayAssets(ctx, mut, adamID)
		if err == nil {
			break
		}
		if attempt == 0 && ampapi.IsUserTokenRejected(err) {
			continue
		}
		if ampapi.IsRegionUnavailable(err) {
			return nil, &regionalUnavailableError{msg: err.Error()}
		}
		if ampapi.IsUserTokenRejected(err) {
			return nil, fmt.Errorf("%w: %v", ErrSessionExpired, err)
		}
		return nil, fmt.Errorf("amcore: %w", err)
	}
	return webPlaybackAssetsToVariants(assets), nil
}

func webPlaybackAssetsToVariants(assets []ampapi.WebPlaybackAudioAsset) []hls.AudioVariant {
	if len(assets) == 0 {
		return nil
	}
	out := make([]hls.AudioVariant, 0, len(assets))
	for _, a := range assets {
		flavor := strings.ToLower(strings.TrimSpace(a.Flavor))
		if a.URL == "" {
			continue
		}
		switch {
		case strings.Contains(flavor, "cbcp256"):
			kbps := clampVariantBitrateKbps(a.BitRate, 256)
			out = append(out, hls.AudioVariant{
				URI:        a.URL,
				Audio:      fmt.Sprintf("audio-stereo-%d", kbps),
				Codecs:     "mp4a.40.2",
				Bandwidth:  kbps * 1000,
				SampleRate: a.SampleRate,
				Channels:   "2",
			})
		case strings.Contains(flavor, "cbcp64"):
			kbps := clampVariantBitrateKbps(a.BitRate, 64)
			out = append(out, hls.AudioVariant{
				URI:        a.URL,
				Audio:      fmt.Sprintf("audio-HE-stereo-%d", kbps),
				Codecs:     "mp4a.40.5",
				Bandwidth:  kbps * 1000,
				SampleRate: a.SampleRate,
				Channels:   "2",
			})
		}
	}
	return out
}

func clampVariantBitrateKbps(kbps, fallback int) int {
	if kbps < 10 || kbps > 999 {
		return fallback
	}
	return kbps
}

type webPlaybackFlight struct {
	done     chan struct{}
	promoter *ampapi.PriorityPromoter
	variants []hls.AudioVariant
	err      error
}

type webPlaybackCacheItem struct {
	key       string
	accountID string
	adamID    string
	variants  []hls.AudioVariant
	expires   time.Time
}

type webPlaybackCache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	now     func() time.Time
	ll      *list.List
	items   map[string]*list.Element
}

func newWebPlaybackCache(maxSize int, ttl time.Duration) *webPlaybackCache {
	if maxSize <= 0 {
		maxSize = defaultM3U8CacheSize
	}
	if ttl <= 0 {
		ttl = defaultM3U8CacheTTL
	}
	return &webPlaybackCache{
		maxSize: maxSize,
		ttl:     ttl,
		now:     time.Now,
		ll:      list.New(),
		items:   make(map[string]*list.Element, 32),
	}
}

func (c *webPlaybackCache) Get(accountID, adamID string) ([]hls.AudioVariant, bool) {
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
	item := el.Value.(*webPlaybackCacheItem)
	if !c.now().Before(item.expires) {
		c.ll.Remove(el)
		delete(c.items, k)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return slices.Clone(item.variants), true
}

func (c *webPlaybackCache) Put(accountID, adamID string, variants []hls.AudioVariant) {
	if c == nil {
		return
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return
	}
	k := m3u8CacheKey(accountID, adamID)
	now := c.now()
	exp := now.Add(c.ttl)
	cp := slices.Clone(variants)

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		item := el.Value.(*webPlaybackCacheItem)
		item.variants = cp
		item.expires = exp
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&webPlaybackCacheItem{
		key:       k,
		accountID: accountID,
		adamID:    adamID,
		variants:  cp,
		expires:   exp,
	})
	c.items[k] = el
	for c.ll.Len() > c.maxSize {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.ll.Remove(back)
		delete(c.items, back.Value.(*webPlaybackCacheItem).key)
	}
}

func (c *webPlaybackCache) Delete(accountID, adamID string) {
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

func (c *webPlaybackCache) DeleteAdamID(adamID string) {
	if c == nil {
		return
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*webPlaybackCacheItem).adamID == adamID {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

func (c *webPlaybackCache) DeleteAccount(accountID string) {
	if c == nil || accountID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*webPlaybackCacheItem).accountID == accountID {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

// WebPlaybackVariants returns legacy FairPlay HLS AAC media playlist variants
// (30:cbcp256 / 34:cbcp64) for adamID, serving from the bounded TTL cache,
// deduplicating concurrent requests via singleflight, and load-balancing across
// the same account pool used by [Manager.M3U8] and [Manager.Key].
func (m *Manager) WebPlaybackVariants(ctx context.Context, adamID string) ([]hls.AudioVariant, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID")
	}
	pool, err := m.pickPlaybackPool(accountFromContext(ctx), adamID, true)
	if err != nil {
		return nil, err
	}
	return m.webVariants(ctx, adamID, pool)
}

// WebPlaybackVariants uses the same immutable login as the original manifest
// request, even if the manager's default changes between calls.
func (b *PlaybackAccount) WebPlaybackVariants(ctx context.Context, adamID string) ([]hls.AudioVariant, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("amcore: empty adamID")
	}
	return b.manager.webVariants(WithAccount(ctx, b.account.id), adamID, b.account.playbackPool())
}

func (m *Manager) webVariants(ctx context.Context, adamID string, pool playbackPool) ([]hls.AudioVariant, error) {
	if variants, ok := m.webPlayback.Get(pool.scope, adamID); ok {
		return variants, nil
	}

	flightKey := m3u8CacheKey(pool.scope, adamID)
	m.wpFlightMu.Lock()
	if f, ok := m.wpFlights[flightKey]; ok {
		m.wpFlightMu.Unlock()
		f.promoter.PromoteFromContext(ctx)
		select {
		case <-f.done:
			return slices.Clone(f.variants), f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	baseFetchCtx, cancel := detachedFlightContext(ctx, detachedFlightTimeout)
	promoter, fetchCtx := ampapi.NewPriorityPromoter(baseFetchCtx)
	f := &webPlaybackFlight{done: make(chan struct{}), promoter: promoter}
	m.wpFlights[flightKey] = f
	m.wpFlightMu.Unlock()

	go func() {
		defer cancel()
		variants, ferr := runWithPlaybackPool(fetchCtx, ctx, m, "webplayback", pool, adamID, func(a *managedAccount) ([]hls.AudioVariant, error) {
			return a.client.WebPlaybackVariants(fetchCtx, adamID)
		})
		f.variants, f.err = variants, ferr
		m.wpFlightMu.Lock()
		if m.wpFlights[flightKey] == f {
			if ferr == nil {
				m.webPlayback.Put(pool.scope, adamID, variants)
			}
			delete(m.wpFlights, flightKey)
		}
		m.wpFlightMu.Unlock()
		close(f.done)
	}()

	select {
	case <-f.done:
		return slices.Clone(f.variants), f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
