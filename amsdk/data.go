package amsdk

import (
	"context"
	"errors"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Data offers the same API as a Session without a media host or decoder.
// It borrows the API client and identity provider. Construct a new value
// when changing accounts; never retarget the provider behind an active call.
type Data struct{ services }

type DataConfig struct {
	API            *ampapi.Client
	Scope          playback.Scope
	MediaUserToken playback.MediaUserTokenFunc // optional for public catalog calls
	Storefront     playback.StorefrontFunc     // used only when Scope has no storefront
	// Current reports whether the borrowed identity is still selected.
	// A false result rejects work, renewal and stale results. Use the call
	// context to interrupt in-flight requests when the host signs out.
	Current func() bool
}

// NewData does no I/O. A signed-out caller should set Scope.Storefront.
func NewData(cfg DataConfig) *Data {
	if cfg.API == nil {
		cfg.API = ampapi.NewClient(ampapi.Config{})
	}
	return &Data{services{api: cfg.API, identity: cfg.Scope, token: cfg.MediaUserToken, region: cfg.Storefront, current: cfg.Current}}
}

// FixedToken is for hosts that already manage renewal. The SDK will not
// retry a refused request with the same token.
func FixedToken(token string) playback.MediaUserTokenFunc {
	return func(context.Context, bool) (string, error) { return token, nil }
}

type services struct {
	api      *ampapi.Client
	owner    *Session
	identity playback.Scope
	token    playback.MediaUserTokenFunc
	region   playback.StorefrontFunc
	current  func() bool
}

func (d *services) checkIdentity() error {
	if d.owner != nil {
		return d.owner.check()
	}
	if d.current != nil && !d.current() {
		return ErrStaleAccount
	}
	return nil
}

type access int

const (
	public access = iota
	optionalUser
	personal
)

// The transport retries the rejected HTTP request, not the business operation.
// Replaying an entire playlist edit or a multi-page scan is not safe.
func call[T any](ctx context.Context, d *services, auth access, fn func(context.Context, string) (T, error)) (T, error) {
	var zero T
	if err := d.checkIdentity(); err != nil {
		return zero, err
	}
	if d.owner != nil {
		var done func()
		ctx, done = d.owner.operation(ctx)
		defer done()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	var token string
	if auth != public {
		var err error
		ctx, token, err = d.userContext(ctx)
		if err != nil {
			return zero, err
		}
	}
	if token == "" && auth == personal {
		return zero, library.ErrMediaUserTokenRequired
	}
	result, err := fn(ctx, token)
	if stale := d.checkIdentity(); stale != nil {
		return zero, stale
	}
	if err != nil {
		return zero, err
	}
	return result, nil
}

func (d *services) userContext(ctx context.Context) (context.Context, string, error) {
	var token string
	if d.token != nil {
		t, err := d.token(ctx, false)
		if stale := d.checkIdentity(); stale != nil {
			return ctx, "", stale
		}
		if err != nil {
			return ctx, "", err
		}
		token = strings.TrimSpace(t)
		if token != "" {
			ctx = ampapi.WithUserTokenRefresh(ctx, token, func(ctx context.Context) (string, error) {
				if err := d.checkIdentity(); err != nil {
					return "", err
				}
				next, err := d.token(ctx, true)
				if stale := d.checkIdentity(); stale != nil {
					return "", stale
				}
				return next, err
			})
		}
	}
	return ctx, token, nil
}

func change(ctx context.Context, d *services, fn func(context.Context, string) error) error {
	_, err := call(ctx, d, personal, func(ctx context.Context, token string) (struct{}, error) {
		return struct{}{}, fn(ctx, token)
	})
	return err
}

func (d *services) storefront(ctx context.Context, token string) (string, error) {
	return d.resolveStorefront(ctx, token, false)
}

func (d *services) resolveStorefront(ctx context.Context, token string, discover bool) (string, error) {
	sf := d.identity.Storefront
	if sf == "" && d.region != nil {
		var err error
		if sf, err = d.region(ctx); err != nil {
			return "", err
		}
	}
	sf = strings.ToLower(strings.TrimSpace(sf))
	if sf == "" && discover {
		var err error
		ctx, token, err = d.userContext(ctx)
		if err != nil {
			return "", err
		}
	}
	if sf == "" && token != "" {
		return d.api.AccountStorefront(ctx, token)
	}
	if !ampapi.ValidStorefront(sf) {
		return "", errors.New("amsdk: a valid storefront is required")
	}
	return sf, nil
}

// Catalog provides storefront-aware discovery and metadata.
type Catalog struct{ d *services }

func (d *services) Catalog() Catalog { return Catalog{d} }

// Search returns the complete grouped result, including pagination and
// artwork. Authentication is always taken from the bound identity.
func (c Catalog) Search(ctx context.Context, term string, opts browse.SearchOptions) (browse.SearchResult, error) {
	return call(ctx, c.d, optionalUser, func(ctx context.Context, token string) (browse.SearchResult, error) {
		sf, err := c.d.storefront(ctx, token)
		if err != nil {
			return browse.SearchResult{}, err
		}
		opts.MediaUserToken = token
		return browse.New(c.d.api).Search(ctx, sf, term, opts)
	})
}

// SearchSongs returns the first page of songs in server order.
func (d *services) SearchSongs(ctx context.Context, term string) ([]Song, error) {
	res, err := d.Catalog().Search(ctx, term, browse.SearchOptions{Types: []string{"songs"}})
	if err != nil {
		return nil, err
	}
	var songs []Song
	for _, g := range res.Groups {
		for _, it := range g.Items {
			if s, ok := BrowseSong(it); ok {
				songs = append(songs, s)
			}
		}
	}
	return songs, nil
}

func metadata[T any](ctx context.Context, d *services, id string, fetch func(context.Context, string, string) (T, error)) (T, error) {
	return call(ctx, d, public, func(ctx context.Context, _ string) (T, error) {
		sf, err := d.resolveStorefront(ctx, "", true)
		if err != nil {
			var zero T
			return zero, err
		}
		return fetch(ctx, sf, id)
	})
}

func (c Catalog) Song(ctx context.Context, id string) (Song, error) {
	s, err := metadata(ctx, c.d, id, c.d.api.SongMetadata)
	return CatalogSong(s), err
}

func (c Catalog) Album(ctx context.Context, id string) (ampapi.Collection, error) {
	return metadata(ctx, c.d, id, c.d.api.Album)
}

func (c Catalog) Artist(ctx context.Context, id string) (ampapi.Artist, error) {
	return metadata(ctx, c.d, id, c.d.api.Artist)
}

func (c Catalog) Playlist(ctx context.Context, id string) (ampapi.Collection, error) {
	// Only shared artwork and account-based storefront discovery need a token.
	if library.ClassifyPlaylistKind(library.Item{CatalogID: id}) != library.PlaylistShared {
		return metadata(ctx, c.d, id, func(ctx context.Context, sf, id string) (ampapi.Collection, error) {
			return c.d.api.Playlist(ctx, sf, id, "")
		})
	}
	return call(ctx, c.d, optionalUser, func(ctx context.Context, token string) (ampapi.Collection, error) {
		sf, err := c.d.storefront(ctx, token)
		if err != nil {
			return ampapi.Collection{}, err
		}
		return c.d.api.Playlist(ctx, sf, id, token)
	})
}

func (c Catalog) Charts(ctx context.Context, opts browse.ChartsOptions) (*browse.Page, error) {
	return call(ctx, c.d, optionalUser, func(ctx context.Context, token string) (*browse.Page, error) {
		sf, err := c.d.storefront(ctx, token)
		if err != nil {
			return nil, err
		}
		opts.MediaUserToken = token
		return browse.New(c.d.api).Charts(ctx, sf, opts)
	})
}

func (d *services) Home(ctx context.Context, opts browse.ListenNowOptions) (*browse.Page, error) {
	return call(ctx, d, personal, func(ctx context.Context, token string) (*browse.Page, error) {
		return browse.New(d.api).ListenNow(ctx, token, opts)
	})
}

func (d *services) Lyrics(ctx context.Context, song Song, opts ampapi.LyricsOptions) (string, error) {
	if !song.valid() || song.CatalogID == "" {
		return "", ErrSongID
	}
	return call(ctx, d, personal, func(ctx context.Context, token string) (string, error) {
		sf, err := d.storefront(ctx, token)
		if err != nil {
			return "", err
		}
		return d.api.SongLyrics(ctx, token, sf, song.CatalogID, opts)
	})
}
