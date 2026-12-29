package player

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

var resolveRetryBaseDelay = 150 * time.Millisecond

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
		st, resolveErr := resolveWithRetry(ctx, s, req, recovery)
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
			if req.Ahead {
				// Speculative prefetch must perform zero extra media retries
				// and must not escalate into a foreground Resolve refresh.
				track.Recovery = Recovery{Retries: -1}
			} else {
				track.Recovery = recovery
				if track.Recovery.Refresh == nil {
					track.Recovery.Refresh = RefreshStream(s, req, st)
				}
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

// resolveWithRetry retries transient network/timeout resolution errors for
// foreground and natural auto-next starts when recovery retries are enabled.
// Speculative prefetch (req.Ahead) never retries so background work stays zero-extra-retry.
func resolveWithRetry(ctx context.Context, s Session, req playback.Request, recovery Recovery) (*playback.Stream, error) {
	retries := 0
	if !req.Ahead && recovery.Retries > 0 {
		retries = min(recovery.Retries, 2)
	}
	for attempt := 0; ; attempt++ {
		st, err := s.Resolve(ctx, req)
		if err == nil {
			return st, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !s.Ready() {
			return nil, amsdk.ErrStaleAccount
		}
		if attempt >= retries {
			return nil, err
		}
		cause := playback.Diagnose(err)
		if !cause.Retryable && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			return nil, err
		}
		delay := max(cause.RetryAfter, resolveRetryBaseDelay<<attempt)
		if delay > 15*time.Second {
			return nil, err
		}
		if fn := recovery.OnRetry; fn != nil {
			fn(RetryEvent{Attempt: attempt + 1, Offset: 0, Cause: cause, Refresh: false, Delay: delay})
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-s.Done():
			timer.Stop()
			return nil, amsdk.ErrStaleAccount
		case <-timer.C:
		}
	}
}
