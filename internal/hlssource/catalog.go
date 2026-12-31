package hlssource

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/schedule"
)

type catalogKey struct {
	storefront, songID, url string
}

// CatalogCache holds successful, parsed public catalog masters in memory.
// Device manifests, media playlists, selection results and errors bypass it.
type CatalogCache struct {
	entries *schedule.Cache[catalogKey, Set]
}

func NewCatalogCache() *CatalogCache {
	return &CatalogCache{entries: schedule.NewCache[catalogKey, Set](4 << 20)}
}

// Forget discards a catalog master before retrying a failed transfer.
func (c *CatalogCache) Forget(storefront, songID, url string) {
	if c != nil {
		c.entries.Delete(catalogKey{storefront, songID, strings.TrimSpace(url)})
	}
}

func (r *resolver) catalogMaster(ctx context.Context, uri string) (Set, error) {
	if r.Timings != nil {
		defer elapsed(&r.Timings.CatalogMaster, time.Now())
	}
	if r.CatalogCache == nil || r.Storefront == "" || r.SongID == "" {
		return r.master(ctx, "catalog", uri)
	}
	key := catalogKey{r.Storefront, r.SongID, uri}
	cache := r.CatalogCache.entries
	set, ok := cache.Get(key)
	if ok {
		r.catalogHit = true
		if r.Timings != nil {
			r.Timings.CatalogHits++
		}
	} else {
		// Own the fetch independently of any one waiter's cancellation. Keep
		// the per-caller resolver and its timing counters out of the flight.
		opts := r.Options
		var err error
		set, err = cache.Do(ctx, key, 30*time.Second, func(set Set) int64 {
			n := 256 + len(uri) + len(key.storefront) + len(key.songID)
			for _, v := range set.Variants {
				n += 128 + len(v.URI) + len(v.Audio) + len(v.Codecs) + len(v.Channels)
			}
			return int64(n)
		}, func(ctx context.Context) (Set, error) {
			set, err := opts.master(ctx, "catalog", uri)
			if err != nil {
				return Set{}, err
			}
			// Small slices of the playlist must not retain its entire body.
			for i := range set.Variants {
				v := &set.Variants[i]
				v.Audio, v.Codecs, v.Channels = strings.Clone(v.Audio), strings.Clone(v.Codecs), strings.Clone(v.Channels)
			}
			return set, nil
		})
		if err != nil {
			return Set{}, err
		}
	}
	set.Variants = slices.Clone(set.Variants)
	return set, nil
}
