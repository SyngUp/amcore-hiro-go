// Package fmp4 provides a reusable dual-track HLS fragmented-MP4 reader,
// decrypter, timeline merger, and bounded startup init-segment cache shared
// across streaming playback and multi-segment downloads.
package fmp4

import (
	"bytes"
	"context"
	"sync"

	"github.com/SyngUp/amcore-hiro-go/hls"
)

const (
	defaultInitCacheMaxEntries = 24
	defaultInitCacheMaxBytes   = 4 << 20
	defaultInitCacheMaxItem    = 1 << 20
)

type initCacheKey struct {
	url    string
	offset int64
	length int64
}

// InitCache is a bounded, per-session in-memory cache for unmodified CDN
// initialization segments (or small Classic prefixes) needed to reopen or
// switch decoders. A different signed URL or byte range is always a miss.
// The zero value is ready for use.
type InitCache struct {
	mu   sync.Mutex
	data map[initCacheKey][]byte
	size int
}

// Read returns cached bytes for (rawURL, br) or invokes fetch on a miss.
// Errors, empty responses, oversized items (>1 MiB), or range-length mismatches
// are never cached. Returned slices are cloned so callers may mutate them safely.
func (c *InitCache) Read(ctx context.Context, rawURL string, br *hls.ByteRange, fetch func() ([]byte, error)) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c == nil {
		return fetch()
	}
	var key initCacheKey
	key.url = rawURL
	if br != nil && br.Length > 0 {
		key.offset = br.Offset
		key.length = br.Length
	}
	c.mu.Lock()
	hit := c.data[key]
	c.mu.Unlock()
	if hit != nil {
		return bytes.Clone(hit), nil
	}
	b, err := fetch()
	if err != nil || len(b) == 0 || len(b) > defaultInitCacheMaxItem ||
		(key.length != 0 && int64(len(b)) != key.length) || ctx.Err() != nil {
		return b, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.data = make(map[initCacheKey][]byte)
	}
	if c.data[key] == nil && len(c.data) < defaultInitCacheMaxEntries && c.size+len(b) <= defaultInitCacheMaxBytes {
		c.data[key] = bytes.Clone(b)
		c.size += len(b)
	}
	return b, nil
}
