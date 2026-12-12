// Package cachefiles operates on completed, explicitly recognized files in a
// single cache directory. It never recurses or follows symlinks.
package cachefiles

import (
	"context"
	"errors"
	"os"

	"github.com/SyngUp/amcore-hiro-go/cache"
)

func Scan(ctx context.Context, dir string, match func(string) bool, remove bool) (cache.Usage, error) {
	var out cache.Usage
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if dir == "" {
		return out, nil
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if !info.IsDir() {
		return out, errors.New("cache: expected a directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return out, err
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return out, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return out, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !entry.Type().IsRegular() || !match(entry.Name()) {
			continue
		}
		st, err := root.Lstat(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		if !st.Mode().IsRegular() {
			continue
		}
		if remove {
			if err := root.Remove(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return out, err
			}
		}
		out.Files++
		out.Bytes += st.Size()
	}
	return out, nil
}
