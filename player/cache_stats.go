package player

import (
	"context"
	"encoding/hex"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/cache"
	"github.com/SyngUp/amcore-hiro-go/internal/cachefiles"
)

func audioCacheFile(name string) bool {
	hash, rest, ok := strings.Cut(name, "-")
	if !ok || len(hash) != 32 {
		return false
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return false
	}
	quality, ext, _ := strings.Cut(rest, ".")
	return (ext == "m4a" || ext == "json") && keepable(quality, "m4a")
}

// CacheStats counts completed tracks and sidecars, excluding active parts.
func (c *Cache) CacheStats(ctx context.Context) (cache.Report, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u, err := cachefiles.Scan(ctx, c.dir, audioCacheFile, false)
	return cache.Report{cache.Audio: u}, err
}

// ClearCache removes completed audio files. In-flight downloads are untouched.
func (c *Cache) ClearCache(ctx context.Context, kinds ...cache.Kind) error {
	if err := cache.Validate(kinds); err != nil {
		return err
	}
	if !cache.Includes(kinds, cache.Audio) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := cachefiles.Scan(ctx, c.dir, audioCacheFile, true)
	return err
}
