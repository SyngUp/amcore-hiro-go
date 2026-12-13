package cache

import (
	"context"
	"errors"
	"os"
)

// Files is a flat set of completed cache files. Match receives base names;
// it must exclude temporary files and unrelated data. The owner coordinates
// concurrent writers. An empty or absent directory represents an empty cache.
type Files struct {
	Dir   string
	Match func(name string) bool
}

// Usage counts matching regular files, ignoring links and subdirectories.
func (s Files) Usage(ctx context.Context) (Usage, error) {
	return s.scan(ctx, false)
}

// Clear removes matching files and reports what was removed, even on error.
func (s Files) Clear(ctx context.Context) (Usage, error) {
	return s.scan(ctx, true)
}

func (s Files) scan(ctx context.Context, remove bool) (Usage, error) {
	var out Usage
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if s.Dir == "" {
		return out, nil
	}
	if s.Match == nil {
		return out, errors.New("cache: missing file matcher")
	}
	info, err := os.Lstat(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if !info.IsDir() {
		return out, errors.New("cache: expected a directory")
	}
	root, err := os.OpenRoot(s.Dir)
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
		if !entry.Type().IsRegular() || !s.Match(entry.Name()) {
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
			if err := root.Remove(entry.Name()); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return out, err
			}
		}
		out.Files++
		out.Bytes += st.Size()
	}
	return out, nil
}
