package amcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/tokenctx"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// PlaybackAccount binds playback to one signed-in identity even when the
// manager's default changes. Its key cache is separate from the manager's
// load-balanced pool. It borrows the manager and does not own its lifetime.
type PlaybackAccount struct {
	manager *Manager
	account *managedAccount
	keys    *KeyStore
	mvKeys  *schedule.Cache[string, *KeyMaterial]
}

// BindPlayback resolves a selector once. New logins, including a replacement
// for the same account, need a new binding.
func (m *Manager) BindPlayback(selector string) (*PlaybackAccount, error) {
	m.mu.Lock()
	if m.bindingsClosed {
		m.mu.Unlock()
		return nil, os.ErrClosed
	}
	a, err := m.pickLocked(selector)
	if err == nil && a.lifetime == nil {
		a.lifetime, a.retire = context.WithCancel(context.Background())
	}
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.keys.mu.Lock()
	dir, mem, disk := m.keys.diskDir, m.keys.maxMem, m.keys.maxDisk
	m.keys.mu.Unlock()
	if region := a.regionCode(); region == "" {
		// No disk namespace until the bound account's storefront is known.
		dir = ""
	} else if dir != "" {
		h := sha256.Sum256([]byte(a.id + "\x00" + region))
		dir = filepath.Join(dir, hex.EncodeToString(h[:16]))
	}
	keys := NewKeyStore(dir, mem)
	keys.SetMaxDisk(disk)
	return &PlaybackAccount{
		manager: m,
		account: a,
		keys:    keys,
		mvKeys:  schedule.NewCache[string, *KeyMaterial](defaultMVKeyCacheBytes),
	}, nil
}

// Lifetime is canceled when this particular login is removed, replaced,
// or the manager closes. It is not a request context.
func (b *PlaybackAccount) Lifetime() context.Context { return b.account.lifetime }

// Info returns the bound identity. A removed account cannot use cached keys.
func (b *PlaybackAccount) Info() (AccountInfo, error) {
	b.manager.mu.RLock()
	defer b.manager.mu.RUnlock()
	for _, a := range b.manager.accounts {
		if a == b.account && a.lifetime.Err() == nil {
			return b.manager.infoOf(a, b.manager.defaultAccount), nil
		}
	}
	return AccountInfo{}, ErrAccountNotFound
}

func (b *PlaybackAccount) Ready() bool { _, err := b.Info(); return err == nil }
func (b *PlaybackAccount) Accounts() []AccountInfo {
	if a, err := b.Info(); err == nil {
		return []AccountInfo{a}
	}
	return nil
}
func (b *PlaybackAccount) Regions() []string {
	if a, err := b.Info(); err == nil && a.Region != "" {
		return []string{a.Region}
	}
	return nil
}
func (b *PlaybackAccount) MediaUserToken(ctx context.Context, _ string, refresh bool) (Token, error) {
	if _, err := b.Info(); err != nil {
		return Token{}, err
	}
	return b.account.mediaUserToken(ctx, refresh)
}
func (b *PlaybackAccount) M3U8(ctx context.Context, id string) (string, error) {
	if _, err := b.Info(); err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("amcore: empty adamID")
	}
	return b.manager.manifest(WithAccount(ctx, b.account.id), id, b.account.playbackPool())
}
func (b *PlaybackAccount) InvalidateM3U8(_ context.Context, id string) {
	b.manager.invalidateManifests([]string{b.account.playbackScope()}, strings.TrimSpace(id))
}
func (b *PlaybackAccount) Key(ctx context.Context, id, uri string) (*fairplay.Key, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.manager.key(WithAccount(ctx, b.account.id), id, uri, b.keys, b.account)
}
func (b *PlaybackAccount) InvalidateKey(uri string) { b.keys.Delete(uri) }
func (b *PlaybackAccount) RadioStation(ctx context.Context, _, id, sf string) (*RadioStationInfo, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.account.client.RadioStation(ctx, id, sf)
}
func (b *PlaybackAccount) RadioPlayAsset(ctx context.Context, _ string, params map[string]any) (*RadioAsset, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.account.client.RadioPlayAsset(ctx, params)
}
func (b *PlaybackAccount) RadioKey(ctx context.Context, _, uri, cert, server, event string) (*fairplay.Key, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.manager.radioKey(ctx, b.account.id, uri, cert, server, event, b.keys, b.account)
}
func (b *PlaybackAccount) RadioKeyWithOptions(ctx context.Context, _, uri, cert string, opts RadioKeyOptions) (*fairplay.Key, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.manager.radioKeyWithOptions(ctx, b.account.id, uri, cert, opts, b.keys, b.account)
}

// UploadAsset resolves the unencrypted blobstore asset URL and authoritative
// Apple metadata for an uploaded library song (i.*) on the bound account,
// refreshing the media-user-token once if Apple rejects it.
func (b *PlaybackAccount) UploadAsset(ctx context.Context, libraryID string) (ampapi.UploadAssetInfo, error) {
	if _, err := b.Info(); err != nil {
		return ampapi.UploadAssetInfo{}, err
	}
	libraryID = strings.TrimSpace(libraryID)
	if !ampapi.IsLibrarySongID(libraryID) {
		return ampapi.UploadAssetInfo{}, errors.New("amcore: invalid library song ID")
	}
	api := b.manager.AMPClient()
	tok, err := b.MediaUserToken(ctx, b.account.id, false)
	if err != nil {
		return ampapi.UploadAssetInfo{}, err
	}
	info, err := api.UploadAssetInfo(ctx, tok.MusicToken, libraryID)
	if err == nil || !ampapi.IsUserTokenRejected(err) {
		return info, err
	}
	fresh, ferr := b.MediaUserToken(tokenctx.WithRejection(ctx, tok.MusicToken), b.account.id, true)
	if ferr != nil || fresh.MusicToken == "" || fresh.MusicToken == tok.MusicToken {
		return ampapi.UploadAssetInfo{}, err
	}
	return api.UploadAssetInfo(ctx, fresh.MusicToken, libraryID)
}

// WebPlaybackMusicVideo resolves the enhanced-HLS music-video manifest for the
// bound account using its isolated cache scope and singleflight group without
// cross-region trials or pool spillover.
func (b *PlaybackAccount) WebPlaybackMusicVideo(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	if _, err := b.Info(); err != nil {
		return ampapi.WebPlaybackVideo{}, err
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return ampapi.WebPlaybackVideo{}, errors.New("amcore: empty adamID")
	}
	pool := b.account.playbackPool()
	pool.asset = assetMV
	return b.manager.webPlaybackMusicVideo(WithAccount(ctx, b.account.id), adamID, pool)
}

// InvalidateWebPlaybackMusicVideo evicts this bound account's cached
// music-video webPlayback entry for adamID.
func (b *PlaybackAccount) InvalidateWebPlaybackMusicVideo(_ context.Context, adamID string) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" || b.manager.mvWebPlayback == nil {
		return
	}
	k := m3u8CacheKey(b.account.playbackScope(), adamID)
	b.manager.mvWebPlayback.DeleteFunc(func(key string) bool { return key == k })
}

// FetchRadioKeyWithOptions acquires a FairPlay key for the bound account,
// including ExtendedCK video keys and allowlisted HLS license endpoints.
func (b *PlaybackAccount) FetchRadioKeyWithOptions(ctx context.Context, keyURI string, certDER []byte, opts RadioKeyOptions) (*KeyMaterial, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.account.client.FetchRadioKeyWithOptions(ctx, keyURI, certDER, opts)
}

// AcquireFairPlayMusicVideoKey acquires and unwraps a FairPlay content key for
// an enhanced-HLS music video track on this bound login, using its isolated
// in-memory LRU cache and singleflight without cross-region spillover.
func (b *PlaybackAccount) AcquireFairPlayMusicVideoKey(ctx context.Context, adamID, keyURI string, opts FairPlayMusicVideoKeyOptions) (*KeyMaterial, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	adamID = strings.TrimSpace(adamID)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keyURI == "" {
		return nil, errors.New("amcore: adamID and keyURI are required")
	}
	return b.manager.acquireFairPlayMusicVideoKey(WithAccount(ctx, b.account.id), adamID, keyURI, opts, b.mvKeys, b.account)
}

// InvalidateMusicVideoKey evicts keyURI from this bound account's in-memory
// music-video FairPlay key cache.
func (b *PlaybackAccount) InvalidateMusicVideoKey(keyURI string) {
	keyURI = strings.TrimSpace(keyURI)
	if keyURI == "" || b.mvKeys == nil {
		return
	}
	needle := "\x00" + keyURI + "\x00"
	b.mvKeys.DeleteFunc(func(k string) bool { return strings.Contains(k, needle) })
}

// AcquireDRMLicense exchanges a PlayReady or Widevine challenge on this bound
// login without cross-region trials or pool spillover.
func (b *PlaybackAccount) AcquireDRMLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	adamID = strings.TrimSpace(adamID)
	keySystem = strings.TrimSpace(keySystem)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keySystem == "" || keyURI == "" || len(challenge) == 0 {
		return nil, errors.New("amcore: adamID, keySystem, keyURI, and challenge are required")
	}
	pool := b.account.playbackPool()
	pool.asset = assetMV
	return runWithPlaybackPool(ctx, ctx, b.manager, "mv_license", pool, adamID, func(attemptCtx context.Context, a *managedAccount) ([]byte, error) {
		return a.client.AcquireDRMLicense(attemptCtx, adamID, keySystem, keyURI, challenge)
	})
}

// FPSCertificate returns the bound account's FPS certificate bundle.
func (b *PlaybackAccount) FPSCertificate(ctx context.Context) ([]byte, error) {
	if _, err := b.Info(); err != nil {
		return nil, err
	}
	return b.account.client.FPSCertificate(ctx)
}

// CDNHeaders returns public CDN headers for the bound account.
func (b *PlaybackAccount) CDNHeaders() map[string]string {
	if _, err := b.Info(); err != nil {
		return nil
	}
	return b.account.client.CDNHeaders()
}

// HTTPClient returns the bound account's HTTP client.
func (b *PlaybackAccount) HTTPClient() *http.Client {
	if _, err := b.Info(); err != nil {
		return nil
	}
	return b.account.client.HTTPClient()
}
