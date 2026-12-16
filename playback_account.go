package amcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

// PlaybackAccount binds playback to one signed-in identity even when the
// manager's default changes. Its key cache is separate from the manager's
// load-balanced pool. It borrows the manager and does not own its lifetime.
type PlaybackAccount struct {
	manager *Manager
	account *managedAccount
	keys    *KeyStore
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
	return &PlaybackAccount{manager: m, account: a, keys: keys}, nil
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
