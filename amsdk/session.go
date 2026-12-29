// Package amsdk assembles native Apple Music services for applications. It
// depends only on the root module. A player can use Client.HTTPClient to open
// returned streams without a local listener.
package amsdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/cache"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// ErrClosed indicates an operation on a closed session or client.
var ErrClosed = errors.New("amsdk: closed")

// Host serves the local media routes used by a session.
type Host interface {
	Base() string
	WrapTransport(http.RoundTripper) http.RoundTripper
	Close() error
}

// SessionConfig is for applications with their own sign-in, catalog client
// or helper host. Open supplies these automatically for native accounts.
type SessionConfig struct {
	// Playback.Scope identifies the owner of every cache, including the
	// helper's track, upload and cover directories.
	Playback playback.Config
	Helper   amhelper.Config
	// Start defaults to amhelper.StartInProcess. The session owns the host.
	Start func(amhelper.Config) (Host, error)
}

// Session owns a resolver, in-process host and HTTP transport for one account.
// A session never closes the engine supplied in SessionConfig.Helper.
type Session struct {
	services
	files    map[cache.Kind]cache.Files
	native   *amcore.PlaybackAccount
	resolver *playback.Resolver
	host     Host
	http     *http.Client
	scope    playback.Scope
	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	closeErr error
}

// NewSession starts a single identity. Do not retarget token callbacks or
// change the account behind an active session. Close it and create another.
func NewSession(cfg SessionConfig) (*Session, error) {
	p, h := cfg.Playback, cfg.Helper
	scope := p.Scope
	h.Cache = scope.Dir(h.Cache)
	h.Covers = scope.Dir(h.Covers)
	h.Uploads = scope.Dir(h.Uploads)
	if p.MediaUserToken == nil && h.Engine != nil {
		p.MediaUserToken = func(ctx context.Context, refresh bool) (string, error) {
			t, err := h.Engine.MediaUserToken(ctx, scope.AccountID, refresh)
			return t.MusicToken, err
		}
	}
	if cfg.Start == nil {
		cfg.Start = func(h amhelper.Config) (Host, error) { return amhelper.StartInProcess(h) }
	}
	host, err := cfg.Start(h)
	if err != nil {
		return nil, err
	}
	parent := context.Background()
	bound, _ := h.Engine.(*amcore.PlaybackAccount)
	if bound != nil {
		parent = bound.Lifetime()
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Session{ctx: ctx, cancel: cancel, host: host, scope: scope, native: bound}
	s.files = cacheFiles(scope.Dir(p.CacheDir), h.Cache, h.Covers, h.Uploads)
	hc := http.Client{}
	if p.HTTPClient != nil {
		hc = *p.HTTPClient
	}
	hc.Transport = &sessionTransport{s: s, rt: host.WrapTransport(hc.Transport)}
	s.http = &hc
	p.HTTPClient = s.http
	p.HelperBase = func(context.Context) (string, error) { return host.Base(), s.check() }
	s.services = services{owner: s, hints: p.Hints, identity: scope, token: p.MediaUserToken, region: p.Storefront}
	if p.Hints != nil && scope.Storefront == "" {
		p.Storefront = func(ctx context.Context) (string, error) {
			if sf := s.knownStorefront(); sf != "" || s.region == nil {
				return sf, nil
			}
			return s.region(ctx)
		}
	}
	s.resolver, err = playback.New(p)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	s.api = s.resolver.AMPClient()
	return s, nil
}

func (s *Session) check() error {
	if s.native != nil && s.native.Lifetime().Err() != nil {
		return ErrStaleAccount
	}
	if s.ctx.Err() != nil {
		return ErrClosed
	}
	return nil
}

// Ready reports whether a session is open and still bound to the same
// native login. A successful replacement login can have the same Scope.
// This check is local and does not verify subscription or token expiry.
func (s *Session) Ready() bool { return s.check() == nil }

// Done closes on explicit close or revocation of the bound native login.
// Consumers with buffered audio should stop even without another request.
func (s *Session) Done() <-chan struct{} { return s.ctx.Done() }

// Scope is the identity bound to the session.
func (s *Session) Scope() playback.Scope { return s.scope }

// BaseURL returns the private local helper URL. Do not log it.
func (s *Session) BaseURL() string { return s.host.Base() }

// HTTPClient opens session streams. Callers must not mutate the shared client.
func (s *Session) HTTPClient() *http.Client { return s.http }

func (s *Session) operation(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// Resolve selects and prepares a playable stream.
func (s *Session) Resolve(ctx context.Context, req playback.Request) (*playback.Stream, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	ctx, done := s.operation(ctx)
	defer done()
	return s.resolver.Resolve(ctx, req)
}

// Warm prepares a stream without opening the audio body.
func (s *Session) Warm(ctx context.Context, req playback.Request) error {
	if err := s.check(); err != nil {
		return err
	}
	ctx, done := s.operation(ctx)
	defer done()
	return s.resolver.Warm(ctx, req)
}

// PreparedOrPreparing reports whether this identity already has a plan.
func (s *Session) PreparedOrPreparing(req playback.Request) bool {
	return s.check() == nil && s.resolver.PreparedOrPreparing(req)
}

// NoteHints merges catalog observations into this session's resolver.
func (s *Session) NoteHints(id string, hints playback.AudioHints) {
	if s.check() == nil {
		s.resolver.NoteHints(id, hints)
	}
}

// NoteAudio records traits learned while browsing the same storefront.
func (s *Session) NoteAudio(id string, traits []string) {
	if s.check() == nil {
		s.resolver.NoteAudio(id, traits)
	}
}

// NoteAudioMaster records traits and the catalog enhancedHls URL learned while
// browsing the same storefront.
func (s *Session) NoteAudioMaster(id string, traits []string, masterURL string) {
	if s.check() == nil {
		s.resolver.NoteAudioMaster(id, traits, masterURL)
	}
}

// Invalidate drops a plan before re-resolving an expired stream.
func (s *Session) Invalidate(req playback.Request) { s.resolver.Invalidate(req) }

// Close cancels active operations and closes the local host exactly once.
func (s *Session) Close() error {
	s.once.Do(func() {
		s.cancel()
		if s.resolver != nil {
			s.resolver.Close()
		}
		s.closeErr = s.host.Close()
	})
	return s.closeErr
}

type sessionTransport struct {
	s  *Session
	rt http.RoundTripper
}

func (t *sessionTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.s.check(); err != nil {
		return nil, err
	}
	ctx, done := t.s.operation(r.Context())
	res, err := t.rt.RoundTrip(r.Clone(ctx))
	if err != nil {
		done()
		return nil, err
	}
	res.Body = &sessionBody{ReadCloser: res.Body, done: done}
	return res, nil
}

type sessionBody struct {
	io.ReadCloser
	done func()
}

func (b *sessionBody) PlaybackIndex() *stream.Index {
	if indexed, ok := b.ReadCloser.(interface{ PlaybackIndex() *stream.Index }); ok {
		return indexed.PlaybackIndex()
	}
	return nil
}

func (b *sessionBody) Close() error { defer b.done(); return b.ReadCloser.Close() }

// RouteTransport dispatches only the virtual helper hostname to local.
// Real requests retain their original transport, credentials and timeouts.
func RouteTransport(base http.RoundTripper, local func(*http.Request) (http.RoundTripper, error)) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return routeTransport{base, local}
}

type routeTransport struct {
	base  http.RoundTripper
	local func(*http.Request) (http.RoundTripper, error)
}

func (t routeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.EqualFold(r.URL.Hostname(), amhelper.InProcessHost) {
		return t.base.RoundTrip(r)
	}
	rt, err := t.local(r)
	if err != nil {
		return nil, err
	}
	return rt.RoundTrip(r)
}
