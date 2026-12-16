package amcore

import (
	"context"
	"encoding/hex"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/cache"
)

func isKeyFile(name string) bool {
	if len(name) != 68 || !strings.HasSuffix(name, ".key") {
		return false
	}
	_, err := hex.DecodeString(name[:64])
	return err == nil
}

// CacheStats reports only this binding's native keys and master playlists.
func (b *PlaybackAccount) CacheStats(ctx context.Context) (cache.Report, error) {
	b.keys.mu.Lock()
	n, dir := len(b.keys.items), b.keys.diskDir
	b.keys.mu.Unlock()
	keys, err := (cache.Files{Dir: dir, Match: isKeyFile}).Usage(ctx)
	keys.Entries = n
	var manifests cache.Usage
	if m := b.manager.m3u8; m != nil {
		m.mu.Lock()
		for _, el := range m.items {
			if el.Value.(*m3u8CacheItem).accountID == b.account.playbackScope() {
				manifests.Entries++
			}
		}
		m.mu.Unlock()
	}
	if w := b.manager.webPlayback; w != nil {
		w.mu.Lock()
		for _, el := range w.items {
			if el.Value.(*webPlaybackCacheItem).accountID == b.account.playbackScope() {
				manifests.Entries++
			}
		}
		w.mu.Unlock()
	}
	if cl := b.manager.classicCache; cl != nil {
		cl.mu.Lock()
		for _, el := range cl.items {
			if el.Value.(*classicCacheItem).accountID == b.account.playbackScope() {
				manifests.Entries++
			}
		}
		cl.mu.Unlock()
	}
	return cache.Report{cache.Keys: keys, cache.Manifests: manifests}, err
}

// ClearCache drops only the selected account's native data.
func (b *PlaybackAccount) ClearCache(ctx context.Context, kinds ...cache.Kind) error {
	if err := cache.Validate(kinds); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cache.Includes(kinds, cache.Manifests) {
		b.manager.clearManifestScope(b.account.playbackScope())
	}
	if cache.Includes(kinds, cache.Keys) {
		b.keys.Clear()
		_, err := (cache.Files{Dir: b.keys.diskDir, Match: isKeyFile}).Clear(ctx)
		return err
	}
	return nil
}
