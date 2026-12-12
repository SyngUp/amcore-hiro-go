// Package cache gives SDK and optional player caches a common inspection and
// eviction API. It never manages credentials, user preferences or downloads.
package cache

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// Kind selects an independently managed class of cached data.
type Kind string

const (
	Playback  Kind = "playback"
	Manifests Kind = "manifests"
	Keys      Kind = "keys"
	Covers    Kind = "covers"
	Uploads   Kind = "uploads"
	Audio     Kind = "audio"
)

// Usage counts memory entries separately from files. Bytes is the on-disk
// size, including sidecar metadata. The two counts may overlap.
type Usage struct {
	Entries int
	Files   int
	Bytes   int64
}

type Report map[Kind]Usage

func (r Report) Total() Usage {
	var u Usage
	for _, v := range r {
		u.Entries += v.Entries
		u.Files += v.Files
		u.Bytes += v.Bytes
	}
	return u
}

// Store is implemented by amsdk.Client, amsdk.Session and player.Cache.
// No kinds means all classes managed by this store.
type Store interface {
	CacheStats(context.Context) (Report, error)
	ClearCache(context.Context, ...Kind) error
}

// Group lets a caller combine a native client and its optional audio cache.
type Group []Store

func (g Group) CacheStats(ctx context.Context) (Report, error) {
	out := Report{}
	var errs []error
	for _, s := range g {
		if err := ctx.Err(); err != nil {
			return out, errors.Join(append(errs, err)...)
		}
		r, err := s.CacheStats(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		for k, v := range r {
			a := out[k]
			out[k] = Usage{Entries: a.Entries + v.Entries, Files: a.Files + v.Files, Bytes: a.Bytes + v.Bytes}
		}
	}
	return out, errors.Join(errs...)
}

func (g Group) ClearCache(ctx context.Context, kinds ...Kind) error {
	if err := Validate(kinds); err != nil {
		return err
	}
	var errs []error
	for _, s := range g {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := s.ClearCache(ctx, kinds...); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Validate rejects unknown kinds before any files are changed.
func Validate(kinds []Kind) error {
	for _, k := range kinds {
		switch k {
		case Playback, Manifests, Keys, Covers, Uploads, Audio:
		default:
			return fmt.Errorf("cache: unknown class %q", k)
		}
	}
	return nil
}

// Includes reports whether k is selected by the optional filter.
func Includes(kinds []Kind, k Kind) bool { return len(kinds) == 0 || slices.Contains(kinds, k) }
