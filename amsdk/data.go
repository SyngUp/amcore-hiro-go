package amsdk

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"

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
	Hints          *playback.HintStore // share with SessionConfig.Playback.Hints for ID-only playback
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
	return &Data{services{api: cfg.API, hints: cfg.Hints, identity: cfg.Scope, token: cfg.MediaUserToken, region: cfg.Storefront, current: cfg.Current}}
}

// FixedToken is for hosts that already manage renewal. The SDK will not
// retry a refused request with the same token.
func FixedToken(token string) playback.MediaUserTokenFunc {
	return func(context.Context, bool) (string, error) { return token, nil }
}

type services struct {
	api        *ampapi.Client
	hints      *playback.HintStore
	discovered atomic.Pointer[string]
	owner      *Session
	identity   playback.Scope
	token      playback.MediaUserTokenFunc
	region     playback.StorefrontFunc
	current    func() bool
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
	if auth == personal && d.hints != nil {
		if sf := d.knownStorefront(); sf != "" {
			d.noteResult(sf, result)
		}
	}
	return result, nil
}

// Only use an already known storefront for personal endpoints. Never fetch
// an account token or issue another request just to collect hints.
func (d *services) knownStorefront() string {
	if sf := d.discovered.Load(); sf != nil {
		return *sf
	}
	return strings.ToLower(strings.TrimSpace(d.identity.Storefront))
}

// Called after the final identity check. Library summaries (library.Item
// and library.Song) and artist metadata carry no audio capability fields.
func (d *services) noteResult(sf string, result any) {
	note := func(s Song) {
		if !s.Uploaded && s.CatalogID != "" {
			d.hints.Note(sf, s.CatalogID, s.Hints)
		}
	}
	items := func(rows []browse.Item) {
		for _, it := range rows {
			if s, ok := BrowseSong(it); ok {
				note(s)
			}
		}
	}
	switch v := result.(type) {
	case ampapi.Song:
		note(CatalogSong(v))
	case ampapi.Collection:
		for _, track := range v.Tracks {
			note(CatalogSong(track))
		}
	case browse.SearchResult:
		for _, g := range v.Groups {
			items(g.Items)
		}
	case *browse.Page:
		if v != nil {
			for _, section := range v.Sections {
				if section.Seed != nil {
					items([]browse.Item{*section.Seed})
				}
				items(section.Items)
			}
		}
	case []Song:
		for _, s := range v {
			note(s)
		}
	case library.ContinuousResult:
		for _, track := range v.Tracks {
			note(CatalogSong(track))
		}
	case []*ampapi.Resource:
		d.noteResources(sf, v)
	case library.ReplaySummary:
		if v.TopSongs != nil {
			d.noteResources(sf, v.TopSongs.Data)
		}
	}
}

func (d *services) noteResources(sf string, tracks []*ampapi.Resource) {
	for _, r := range tracks {
		if r == nil || r.Type != "songs" && r.Type != "library-songs" {
			continue
		}
		d.noteResource(sf, r)
		if r.Type == "library-songs" {
			for _, cat := range r.Related("catalog").Data {
				if cat != nil && cat.Type == "songs" {
					d.noteResource(sf, cat)
				}
			}
		}
	}
}

func (d *services) noteResource(sf string, r *ampapi.Resource) {
	a := r.Attrs()
	var master string
	if a.ExtendedAssetURLs != nil {
		master = a.ExtendedAssetURLs.EnhancedHLS
	}
	d.hints.Note(sf, ampapi.ResolveSongID(r), catalogHints(a.AudioTraits, master, a.ExtendedAssetURLs != nil))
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
		var err error
		sf, err = d.api.AccountStorefront(ctx, token)
		if err != nil {
			return "", err
		}
	}
	if !ampapi.ValidStorefront(sf) {
		return "", errors.New("amsdk: a valid storefront is required")
	}
	if d.hints != nil && d.identity.Storefront == "" {
		d.discovered.CompareAndSwap(nil, &sf)
	}
	return sf, nil
}

// Catalog provides storefront-aware discovery and metadata.
type Catalog struct{ d *services }

func (d *services) Catalog() Catalog { return Catalog{d} }

// Keep the exact storefront used for this HTTP call, even if concurrent
// callbacks resolve different storefronts before the response arrives.
func catalogCall[T any](ctx context.Context, d *services, auth access, fetch func(context.Context, string, string) (T, error)) (T, error) {
	var sf string
	result, err := call(ctx, d, auth, func(ctx context.Context, token string) (T, error) {
		var err error
		sf, err = d.resolveStorefront(ctx, token, auth == public)
		if err != nil {
			var zero T
			return zero, err
		}
		return fetch(ctx, sf, token)
	})
	if err == nil && d.hints != nil {
		d.noteResult(sf, result)
	}
	return result, err
}

// Search returns the complete grouped result, including pagination and
// artwork. Authentication is always taken from the bound identity.
func (c Catalog) Search(ctx context.Context, term string, opts browse.SearchOptions) (browse.SearchResult, error) {
	return catalogCall(ctx, c.d, optionalUser, func(ctx context.Context, sf, token string) (browse.SearchResult, error) {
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
	return catalogCall(ctx, d, public, func(ctx context.Context, sf, _ string) (T, error) {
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
	return catalogCall(ctx, c.d, optionalUser, func(ctx context.Context, sf, token string) (ampapi.Collection, error) {
		return c.d.api.Playlist(ctx, sf, id, token)
	})
}

func (c Catalog) Charts(ctx context.Context, opts browse.ChartsOptions) (*browse.Page, error) {
	return catalogCall(ctx, c.d, optionalUser, func(ctx context.Context, sf, token string) (*browse.Page, error) {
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
