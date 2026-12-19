package player

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Session is the playback-only part of an [amsdk.Session]. It must stay
// bound to one login and storefront; Done closes when that binding expires.
type Session interface {
	StreamResolver
	HTTPClient() *http.Client
	Scope() playback.Scope
	Ready() bool
	Done() <-chan struct{}
}

func ready(s Session) bool {
	if native, ok := s.(*amsdk.Session); ok && native == nil {
		return false
	}
	return s != nil && s.Ready()
}

// PrepareSong opens a song for a host-managed Engine. Call SetHTTPClient
// with s.HTTPClient() first. Use a unique key per occurrence and set req.Ahead
// for speculative work. As with PrepareTrack, ctx only bounds startup.
// Close the handle or transfer it to the engine before closing the session.
func (e *Engine) PrepareSong(ctx, lifetime context.Context, s Session, key string, req playback.Request) (*TrackHandle, error) {
	return e.prepareSong(ctx, lifetime, s, key, req, Recovery{}, nil)
}

func (e *Engine) prepareSong(ctx, lifetime context.Context, s Session, key string, req playback.Request, recovery Recovery, store AudioStore) (*TrackHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ready(s) {
		return nil, amsdk.ErrStaleAccount
	}
	req.ID = strings.TrimSpace(req.ID)
	req.Quality = strings.ToLower(strings.TrimSpace(req.Quality))
	if req.Quality == "" {
		req.Quality = "high"
	}
	scope := s.Scope().AudioKey(req.Policy, req.Quality)
	probe := TrackRequest{Key: key, TrackID: req.ID, Quality: req.Quality, CacheID: playback.ScopedID(scope, req.ID), Store: store}
	if req.Kind == playback.KindRadio || req.Kind == "" && strings.HasPrefix(req.ID, "ra.") {
		probe.Quality = "live" // skip offline song lookups even for a numeric station ID
	}
	h, err := e.PrepareTrack(ctx, lifetime, probe)
	if errors.Is(err, ErrCacheMiss) {
		st, resolveErr := s.Resolve(ctx, req)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if st == nil || (st.URL == "" && st.Open == nil) {
			return nil, errors.New("player: session returned no stream")
		}
		if st.CacheScope != "" && st.CacheScope != scope {
			return nil, amsdk.ErrStaleAccount
		}
		track := TrackRequestFromStream(key, req.ID, st)
		track.Store = store
		track.CacheID = probe.CacheID // custom sessions may omit the redundant scope
		if st.Quality != "live" {
			track.Quality = req.Quality // the lookup uses the ask, not the returned rendition
			track.Recovery = recovery
			if track.Recovery.Refresh == nil {
				track.Recovery.Refresh = RefreshStream(s, req, st)
			}
		}
		h, err = e.PrepareTrack(ctx, lifetime, track)
	}
	if err != nil {
		return nil, err
	}
	if !s.Ready() {
		h.Close()
		return nil, amsdk.ErrStaleAccount
	}
	return h, nil
}
