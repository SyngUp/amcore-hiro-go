// Package cachefiles keeps player/v1.3.0-rc.1 and rc.2 source-compatible.
// New consumers use cache.Files.
package cachefiles

import (
	"context"

	"github.com/SyngUp/amcore-hiro-go/cache"
)

func Scan(ctx context.Context, dir string, match func(string) bool, remove bool) (cache.Usage, error) {
	files := cache.Files{Dir: dir, Match: match}
	if remove {
		return files.Clear(ctx)
	}
	return files.Usage(ctx)
}
