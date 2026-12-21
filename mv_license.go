package amcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	defaultMusicVideoLicenseURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"

	defaultMVWebPlaybackCacheBytes int64 = 2 << 20
	defaultMVWebPlaybackCacheTTL         = 15 * time.Minute
	defaultMVKeyCacheBytes         int64 = 4 << 20
	defaultMVKeyCacheTTL                 = 30 * time.Minute
)

// classifyMVPlaybackError wraps Apple webPlayback / acquireWebPlaybackLicense
// errors into amcore's canonical account/regional sentinels while preserving
// the underlying ampapi error chain for errors.Is / errors.As callers.
func classifyMVPlaybackError(err error) error {
	if err == nil {
		return nil
	}
	if ampapi.IsRegionUnavailable(err) {
		return &regionalUnavailableError{msg: err.Error(), cause: err}
	}
	if ampapi.IsUserTokenRejected(err) {
		return fmt.Errorf("%w: %w", ErrSessionExpired, err)
	}
	var pe ampapi.PlaybackError
	if errors.As(err, &pe) && pe.FailureType != "" {
		doc := map[string]any{"failureType": pe.FailureType}
		if account.IsDeviceLimitDoc(doc) {
			return fmt.Errorf("%w: %w", ErrDeviceLimitReached, err)
		}
		if account.ClassifySessionFailure(0, doc) != nil {
			return fmt.Errorf("%w: %w", ErrSessionExpired, err)
		}
		if isRegionalRefusalDoc(doc) {
			return &regionalUnavailableError{msg: err.Error(), cause: err}
		}
	}
	var le ampapi.LicenseError
	if errors.As(err, &le) {
		doc := map[string]any{"status": le.Status, "errorCode": le.ErrorCode}
		if account.IsDeviceLimitDoc(doc) {
			return fmt.Errorf("%w: %w", ErrDeviceLimitReached, err)
		}
		if account.ClassifySessionFailure(0, doc) != nil {
			return fmt.Errorf("%w: %w", ErrSessionExpired, err)
		}
		if isRegionalRefusalDoc(doc) {
			return &regionalUnavailableError{msg: err.Error(), cause: err}
		}
	}
	return fmt.Errorf("amcore: %w", err)
}

func wrapMVMediaTokenError(attempt int, err error) error {
	if attempt > 0 && errors.Is(err, ErrUnauthorized) {
		return fmt.Errorf("%w: webPlayback media-user-token: %w", ErrSessionExpired, err)
	}
	return fmt.Errorf("amcore: webPlayback media-user-token: %w", err)
}

// WebPlaybackMusicVideo resolves the HLS master playlist metadata for catalog
// music video adamID via Apple's webPlayback endpoint, refreshing the account's
// media-user-token once if rejected.
func (c *Client) WebPlaybackMusicVideo(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return ampapi.WebPlaybackVideo{}, errors.New("amcore: empty adamID")
	}
	var rejected string
	for attempt := 0; attempt < 2; attempt++ {
		mut, _, _, err := c.mediaUserToken(ctx, false, rejected)
		if err != nil {
			return ampapi.WebPlaybackVideo{}, wrapMVMediaTokenError(attempt, err)
		}
		video, err := c.amp.WebPlaybackMusicVideo(ctx, mut, adamID)
		if err == nil {
			return video, nil
		}
		if attempt == 0 && ampapi.IsUserTokenRejected(err) {
			rejected = mut
			continue
		}
		if ampapi.IsUserTokenRejected(err) {
			c.rejectMediaToken(mut)
		}
		return ampapi.WebPlaybackVideo{}, classifyMVPlaybackError(err)
	}
	return ampapi.WebPlaybackVideo{}, errors.New("amcore: webPlayback music video retries exhausted")
}

// AcquireDRMLicense exchanges a PlayReady or Widevine challenge against Apple's
// acquireWebPlaybackLicense endpoint using this account's media-user-token.
func (c *Client) AcquireDRMLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	adamID = strings.TrimSpace(adamID)
	keySystem = strings.TrimSpace(keySystem)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keySystem == "" || keyURI == "" || len(challenge) == 0 {
		return nil, errors.New("amcore: adamID, keySystem, keyURI, and challenge are required")
	}
	var rejected string
	for attempt := 0; attempt < 2; attempt++ {
		mut, _, _, err := c.mediaUserToken(ctx, false, rejected)
		if err != nil {
			return nil, wrapMVMediaTokenError(attempt, err)
		}
		raw, err := c.amp.AcquireWebPlaybackLicense(ctx, mut, adamID, keySystem, keyURI, challenge)
		if err == nil {
			return raw, nil
		}
		if attempt == 0 && ampapi.IsUserTokenRejected(err) {
			rejected = mut
			continue
		}
		if ampapi.IsUserTokenRejected(err) {
			c.rejectMediaToken(mut)
		}
		return nil, classifyMVPlaybackError(err)
	}
	return nil, errors.New("amcore: DRM license retries exhausted")
}

// FairPlayMusicVideoKeyOptions optionally overrides the license server or
// FairPlay certificate used by [Client.AcquireFairPlayMusicVideoKey].
type FairPlayMusicVideoKeyOptions struct {
	KeyServerURL string
	KeyCertURL   string
	CertDER      []byte
}

// AcquireFairPlayMusicVideoKey acquires and unwraps a FairPlay content key for
// an enhanced-HLS music video track (handling both ExtendedCK video payloads
// and standard EncryptedCK audio licenses).
func (c *Client) AcquireFairPlayMusicVideoKey(ctx context.Context, adamID, keyURI string, opts FairPlayMusicVideoKeyOptions) (*KeyMaterial, error) {
	adamID = strings.TrimSpace(adamID)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keyURI == "" {
		return nil, errors.New("amcore: adamID and keyURI are required")
	}
	keyServerURL := strings.TrimSpace(opts.KeyServerURL)
	if keyServerURL == "" {
		keyServerURL = defaultMusicVideoLicenseURL
	}
	certDER := append([]byte(nil), opts.CertDER...)
	if len(certDER) == 0 {
		if certURL := strings.TrimSpace(opts.KeyCertURL); certURL != "" && IsAllowedRadioCertURL(certURL) {
			der, err := c.RadioCertificate(ctx, certURL)
			if err != nil && ctx.Err() != nil {
				return nil, err
			}
			if err == nil && len(der) > 0 {
				certDER = der
			}
		}
	}
	if len(certDER) == 0 {
		var err error
		certDER, err = c.FPSCertificate(ctx)
		if err != nil {
			return nil, fmt.Errorf("amcore: music video FPS certificate: %w", err)
		}
	}
	return c.FetchRadioKeyWithOptions(ctx, keyURI, certDER, RadioKeyOptions{
		KeyServerURL: keyServerURL,
		StationID:    adamID,
	})
}

func mvWebPlaybackCost(v ampapi.WebPlaybackVideo) int64 {
	return int64(len(v.HLSPlaylistURL)+len(v.KeyCertURL)+len(v.KeyServerURL)) + 128
}

func mvKeyMaterialCost(km *KeyMaterial) int64 {
	if km == nil {
		return 128
	}
	return int64(len(km.KeyURI)+len(km.CKC)+len(km.ContentIV)+len(km.ExtendedPayload)) + 256
}

func mvKeyCacheKey(scope, keyURI, keyServerURL string, certDER []byte) string {
	srv := strings.TrimSpace(keyServerURL)
	if srv == "" {
		srv = defaultMusicVideoLicenseURL
	}
	k := scope + "\x00" + keyURI + "\x00" + srv
	if len(certDER) > 0 {
		sum := sha256.Sum256(certDER)
		k += "\x00" + hex.EncodeToString(sum[:8])
	}
	return k
}

// WebPlaybackMusicVideo resolves the HLS master playlist metadata for catalog
// music video adamID, serving from a bounded LRU TTL cache, coalescing
// concurrent misses via [schedule.FlightGroup], and scheduling across
// same-region (and eligible cross-region) accounts with health degradation and
// failover matching [Manager.M3U8].
func (m *Manager) WebPlaybackMusicVideo(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return ampapi.WebPlaybackVideo{}, errors.New("amcore: empty adamID")
	}
	pool, err := m.pickPlaybackPoolFromContext(ctx, adamID, true, assetMV)
	if err != nil {
		return ampapi.WebPlaybackVideo{}, err
	}
	return m.webPlaybackMusicVideo(ctx, adamID, pool)
}

func (m *Manager) webPlaybackMusicVideo(ctx context.Context, adamID string, pool playbackPool) (ampapi.WebPlaybackVideo, error) {
	key := m3u8CacheKey(pool.scope, adamID)
	if m.mvWebPlayback != nil && m.mvWebPlaybackTTL > 0 {
		if v, hit := m.mvWebPlayback.Get(key); hit {
			m.notifyPlaybackCacheHit(ctx, "mv_webplayback", adamID, "memory", pool.bound)
			return v, nil
		}
	}
	fetch := func(workCtx context.Context) (ampapi.WebPlaybackVideo, error) {
		return runWithPlaybackPool(workCtx, ctx, m, "mv_webplayback", pool, adamID, func(attemptCtx context.Context, a *managedAccount) (ampapi.WebPlaybackVideo, error) {
			return a.client.WebPlaybackMusicVideo(attemptCtx, adamID)
		})
	}
	if m.mvWebPlayback == nil {
		return fetch(ctx)
	}
	return m.mvWebPlayback.Do(ctx, key, m.mvWebPlaybackTTL, mvWebPlaybackCost, fetch)
}

// InvalidateWebPlaybackMusicVideo evicts cached music-video webPlayback entries
// (and detaches in-flight fetches) for adamID. When ctx carries an account or
// region selector via [WithAccount] or [WithRegion], only matching scopes are
// evicted; otherwise all scopes are evicted.
func (m *Manager) InvalidateWebPlaybackMusicVideo(ctx context.Context, adamID string) {
	adamID = strings.TrimSpace(adamID)
	if m == nil || adamID == "" || m.mvWebPlayback == nil {
		return
	}
	if sel, regionOnly := selectorFromContext(ctx); sel != "" {
		scopes := m.invalidationScopes(sel, regionOnly)
		if len(scopes) == 0 {
			return
		}
		m.mvWebPlayback.DeleteFunc(func(k string) bool {
			for _, s := range scopes {
				if k == m3u8CacheKey(s, adamID) {
					return true
				}
			}
			return false
		})
		return
	}
	m.mvWebPlayback.DeleteFunc(func(k string) bool {
		return strings.HasSuffix(k, "\x00"+adamID)
	})
}

// AcquireFairPlayMusicVideoKey acquires and unwraps a FairPlay content key for
// an enhanced-HLS music video track, serving from a bounded in-memory LRU TTL
// cache, coalescing concurrent misses via [schedule.FlightGroup], and scheduling
// across same-region (and eligible cross-region) accounts with health
// degradation and failover.
func (m *Manager) AcquireFairPlayMusicVideoKey(ctx context.Context, adamID, keyURI string, opts FairPlayMusicVideoKeyOptions) (*KeyMaterial, error) {
	adamID = strings.TrimSpace(adamID)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keyURI == "" {
		return nil, errors.New("amcore: adamID and keyURI are required")
	}
	return m.acquireFairPlayMusicVideoKey(ctx, adamID, keyURI, opts, m.mvKeys, nil)
}

func (m *Manager) acquireFairPlayMusicVideoKey(
	ctx context.Context,
	adamID, keyURI string,
	opts FairPlayMusicVideoKeyOptions,
	cache *schedule.Cache[string, *KeyMaterial],
	bound *managedAccount,
) (*KeyMaterial, error) {
	var pool playbackPool
	if bound != nil {
		pool = bound.playbackPool()
		pool.asset = assetMV
	} else {
		var err error
		pool, err = m.pickPlaybackPoolFromContext(ctx, adamID, true, assetMV)
		if err != nil {
			return nil, err
		}
	}

	// Always scope singleflight and cache entries to pool.scope so distinct
	// storefronts (especially under CrossRegionOff) and explicit/bound logins
	// never coalesce flights or leak errors across isolation boundaries.
	cacheKey := mvKeyCacheKey(pool.scope, keyURI, opts.KeyServerURL, opts.CertDER)
	if cache != nil && m.mvKeyTTL > 0 {
		if km, hit := cache.Get(cacheKey); hit {
			m.notifyPlaybackCacheHit(ctx, "mv_key", adamID, "memory", bound != nil)
			return km.Clone(), nil
		}
	}

	optsCopy := opts
	optsCopy.CertDER = append([]byte(nil), opts.CertDER...)
	fetch := func(workCtx context.Context) (*KeyMaterial, error) {
		km, err := runWithPlaybackPool(workCtx, ctx, m, "mv_key", pool, adamID, func(attemptCtx context.Context, a *managedAccount) (*KeyMaterial, error) {
			return a.client.AcquireFairPlayMusicVideoKey(attemptCtx, adamID, keyURI, optsCopy)
		})
		if err != nil {
			return nil, err
		}
		return km.Clone(), nil
	}
	if cache == nil {
		return fetch(ctx)
	}
	km, err := cache.Do(ctx, cacheKey, m.mvKeyTTL, mvKeyMaterialCost, fetch)
	if err != nil {
		return nil, err
	}
	return km.Clone(), nil
}

// InvalidateMusicVideoKey evicts cached in-memory FairPlay music-video keys
// matching keyURI.
func (m *Manager) InvalidateMusicVideoKey(keyURI string) {
	keyURI = strings.TrimSpace(keyURI)
	if m == nil || keyURI == "" || m.mvKeys == nil {
		return
	}
	needle := "\x00" + keyURI + "\x00"
	m.mvKeys.DeleteFunc(func(k string) bool {
		return strings.Contains(k, needle)
	})
}

// AcquireDRMLicense exchanges a PlayReady or Widevine challenge against Apple's
// acquireWebPlaybackLicense endpoint using the manager's account pool,
// storefront routing, CrossRegionEAFP eligibility, health degradation, and
// failover callbacks. Because each CDM challenge is session-bound, raw license
// blobs are never cached across calls.
func (m *Manager) AcquireDRMLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	adamID = strings.TrimSpace(adamID)
	keySystem = strings.TrimSpace(keySystem)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keySystem == "" || keyURI == "" || len(challenge) == 0 {
		return nil, errors.New("amcore: adamID, keySystem, keyURI, and challenge are required")
	}
	pool, err := m.pickPlaybackPoolFromContext(ctx, adamID, true, assetMV)
	if err != nil {
		return nil, err
	}
	return runWithPlaybackPool(ctx, ctx, m, "mv_license", pool, adamID, func(attemptCtx context.Context, a *managedAccount) ([]byte, error) {
		return a.client.AcquireDRMLicense(attemptCtx, adamID, keySystem, keyURI, challenge)
	})
}
