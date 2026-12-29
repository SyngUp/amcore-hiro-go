package amsdk

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// ErrStaleAccount identifies a removed login or a URL from a closed session.
var ErrStaleAccount = errors.New("amsdk: inactive playback account")

// Config selects an existing Manager or a persistent native state directory.
type Config struct {
	StateDir       string
	ManagerOptions amcore.ManagerOptions
	// Manager is borrowed. When supplied, StateDir must be empty.
	Manager *amcore.Manager
	// CacheDir is dedicated to SDK data. Empty disables disk caches for the
	// resolver, covers, uploads and manifests. Manager key settings are separate.
	CacheDir string
	// Account defaults to the manager's active account. An amcore.WithAccount
	// selector on a request takes precedence.
	Account string
}

// Client supports concurrent accounts without mutating the manager's default.
type Client struct {
	mu        sync.Mutex
	manager   *amcore.Manager
	owned     bool
	account   string
	cache     string
	http      *http.Client
	sessions  map[string]*Session
	hints     *playback.HintStore
	closed    bool
	closeDone chan struct{}
	closeErr  error
}

// Open loads existing accounts. It never provisions a device or starts a login.
func Open(cfg Config) (*Client, error) {
	if cfg.Manager != nil && cfg.StateDir != "" {
		return nil, errors.New("amsdk: supply either Manager or StateDir")
	}
	c := &Client{manager: cfg.Manager, cache: cfg.CacheDir, account: cfg.Account, sessions: make(map[string]*Session), hints: playback.NewHintStore()}
	if c.manager == nil {
		m, err := amcore.Open(cfg.StateDir, cfg.ManagerOptions)
		if err != nil {
			return nil, err
		}
		c.manager, c.owned = m, true
	}
	c.http = &http.Client{Transport: RouteTransport(nil, c.route)}
	return c, nil
}

// Manager gives access to native login, account and subscription operations.
func (c *Client) Manager() *amcore.Manager { return c.manager }

// HTTPClient opens streams for any active session on the client. Dispatch
// follows the URL's private prefix, never the current default account.
func (c *Client) HTTPClient() *http.Client { return c.http }

func (c *Client) route(req *http.Request) (http.RoundTripper, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	for _, s := range c.sessions {
		if !s.Ready() {
			continue
		}
		if strings.HasPrefix(req.URL.Scheme+"://"+req.URL.Host+req.URL.EscapedPath(), s.BaseURL()+"/") {
			return s.http.Transport, nil
		}
	}
	return nil, ErrStaleAccount
}

func subdir(dir, kind string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, kind)
}

func (c *Client) selectedScope(ctx context.Context) (playback.Scope, error) {
	var (
		info amcore.AccountInfo
		err  error
	)
	if selector := amcore.AccountFromContext(ctx); selector != "" {
		_, info, err = c.manager.Account(selector)
	} else if region := amcore.RegionFromContext(ctx); region != "" {
		_, info, err = c.manager.AccountForRegion(region)
	} else {
		_, info, err = c.manager.Account(c.account)
	}
	if err != nil {
		return playback.Scope{}, err
	}
	return playback.Scope{AccountID: info.ID, Storefront: info.Region}, nil
}

// Data binds discovery to the selected login without starting a media host.
// Sessions on this client reuse its public catalog hints by storefront.
func (c *Client) Data(ctx context.Context) (*Data, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	scope, err := c.selectedScope(ctx)
	if err != nil {
		return nil, err
	}
	bound, err := c.bind(scope)
	if err != nil {
		return nil, err
	}
	return NewData(DataConfig{
		Scope: scope, API: c.manager.AMPClient(), Hints: c.hints,
		Current: func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return !c.closed && bound.Lifetime().Err() == nil
		},
		MediaUserToken: func(ctx context.Context, refresh bool) (string, error) {
			t, err := bound.MediaUserToken(ctx, scope.AccountID, refresh)
			return t.MusicToken, err
		},
	}), nil
}

// Session returns the lazily opened playback session for the selected login.
// Closing one session does not affect others. A later call reopens it.
func (c *Client) Session(ctx context.Context) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var stale []*Session
	defer func() {
		for _, old := range stale {
			_ = old.Close()
		}
	}()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	scope, err := c.selectedScope(ctx)
	if err != nil {
		return nil, err
	}
	key := scope.Key()
	if s := c.sessions[key]; s != nil {
		if s.check() == nil {
			return s, nil
		}
		delete(c.sessions, key)
		if err := s.Close(); err != nil {
			return nil, err
		}
	}
	s, err := c.openNativeSession(scope)
	if err != nil {
		return nil, err
	}
	if scope.AccountID != "" {
		for k, old := range c.sessions {
			if k != key && old.scope.AccountID == scope.AccountID {
				delete(c.sessions, k)
				stale = append(stale, old)
			}
		}
	}
	c.sessions[key] = s
	return s, nil
}

// Account selection and binding may straddle a replacement login. Never
// apply an old storefront's scope to a newly selected account.
func (c *Client) bind(scope playback.Scope) (*amcore.PlaybackAccount, error) {
	bound, err := c.manager.BindPlayback(scope.AccountID)
	if err != nil {
		return nil, err
	}
	info, err := bound.Info()
	if err != nil || scope.AccountID != info.ID || scope.Storefront != info.Region {
		return nil, errors.Join(ErrStaleAccount, err)
	}
	return bound, nil
}

func (c *Client) openNativeSession(scope playback.Scope) (*Session, error) {
	bound, err := c.bind(scope)
	if err != nil {
		return nil, err
	}
	return NewSession(SessionConfig{
		Playback: playback.Config{Scope: scope, Hints: c.hints, API: c.manager.AMPClient(), CacheDir: subdir(c.cache, "playback")},
		Helper:   amhelper.Config{Engine: bound, Cache: subdir(c.cache, "tracks"), Covers: subdir(c.cache, "covers"), Uploads: subdir(c.cache, "uploads")},
	})
}

// Resolve returns a stream for HTTPClient. Use amcore.WithAccount on ctx to
// override the default without affecting other operations.
func (c *Client) Resolve(ctx context.Context, req playback.Request) (*playback.Stream, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	return s.Resolve(ctx, req)
}

// Warm prepares playback ahead of time.
func (c *Client) Warm(ctx context.Context, req playback.Request) error {
	s, err := c.Session(ctx)
	if err != nil {
		return err
	}
	return s.Warm(ctx, req)
}

// Close closes sessions and any manager created by Open.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		done := c.closeDone
		c.mu.Unlock()
		if done != nil {
			<-done
		}
		return c.closeErr
	}
	c.closed = true
	done := make(chan struct{})
	c.closeDone = done
	sessions := make([]*Session, 0, len(c.sessions))
	for _, s := range c.sessions {
		sessions = append(sessions, s)
	}
	c.sessions = nil
	owned := c.owned
	mgr := c.manager
	hints := c.hints
	c.mu.Unlock()

	var errs []error
	for _, s := range sessions {
		errs = append(errs, s.Close())
	}
	if hints != nil {
		hints.Clear()
	}
	if owned && mgr != nil {
		errs = append(errs, mgr.Close())
	}
	c.closeErr = errors.Join(errs...)
	close(done)
	return c.closeErr
}
