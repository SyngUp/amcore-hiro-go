package amsdk

import (
	"context"
	"errors"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/cache"
)

func cacheFiles(playback, tracks, covers, uploads string) map[cache.Kind]cache.Files {
	return map[cache.Kind]cache.Files{
		cache.Playback:  {Dir: playback, Match: func(n string) bool { return n == "playback.json" }},
		cache.Manifests: {Dir: tracks, Match: func(n string) bool { return n == "tracks.json" }},
		cache.Covers:    {Dir: covers, Match: func(n string) bool { return strings.HasPrefix(n, "cover-") && strings.HasSuffix(n, ".jpg") }},
		cache.Uploads:   {Dir: uploads, Match: func(n string) bool { return strings.HasPrefix(n, "upload-") && strings.HasSuffix(n, ".m4a") }},
	}
}

// CacheStats reports active playback data for the selected identity. Use
// cache.Group with a player cache to also count locally retained audio.
func (c *Client) CacheStats(ctx context.Context) (cache.Report, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	return s.CacheStats(ctx)
}

func isAudioOnlyKinds(kinds []cache.Kind) bool {
	if len(kinds) == 0 {
		return false
	}
	for _, k := range kinds {
		if k != cache.Audio {
			return false
		}
	}
	return true
}

// ClearCache invalidates the affected session and its URLs. Obtain a new
// session (or just call Resolve) before using this account again.
func (c *Client) ClearCache(ctx context.Context, kinds ...cache.Kind) error {
	if err := cache.Validate(kinds); err != nil {
		return err
	}
	s, err := c.Session(ctx)
	if err != nil {
		return err
	}
	key := s.scope.Key()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if c.sessions[key] != s {
		return ErrStaleAccount
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if isAudioOnlyKinds(kinds) {
		return nil
	}
	delete(c.sessions, key)
	return s.ClearCache(ctx, kinds...)
}

// CacheStats returns the current session's known files and live entries.
func (s *Session) CacheStats(ctx context.Context) (cache.Report, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	out := cache.Report{}
	var errs []error
	if s.native != nil {
		r, err := s.native.CacheStats(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		for k, v := range r {
			out[k] = v
		}
	}
	for k, files := range s.files {
		u, err := files.Usage(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		u.Entries = out[k].Entries
		if k == cache.Playback {
			u.Entries = s.resolver.CacheEntries()
		}
		out[k] = u
	}
	return out, errors.Join(append(errs, s.resolver.CacheError())...)
}

// ClearCache closes the session before deleting its selected files so old
// local URLs and prepared streams cannot outlive an explicit purge.
func (s *Session) ClearCache(ctx context.Context, kinds ...cache.Kind) error {
	if err := cache.Validate(kinds); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	allAudio := len(kinds) > 0
	for _, k := range kinds {
		if k != cache.Audio {
			allAudio = false
		}
	}
	if allAudio {
		return nil
	}
	if err := s.Close(); err != nil {
		return err
	}
	var errs []error
	if s.native != nil {
		if err := s.native.ClearCache(ctx, kinds...); err != nil {
			errs = append(errs, err)
		}
	}
	for k, files := range s.files {
		if cache.Includes(kinds, k) {
			if _, err := files.Clear(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
