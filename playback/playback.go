// Package playback resolves an Apple Music song, live radio station, or
// uploaded library track into the local amhelper stream a player opens.
package playback

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

const maxCachedPlans = 512

// Kind is how a playable item is identified to Apple Music.
type Kind string

const (
	// KindCatalog is a catalog song ID (the salable Adam ID).
	KindCatalog Kind = "catalog"
	// KindLibrary is a library song that Apple can still play as a catalog
	// song. A library ID whose catalog pairing is unknown falls back to the
	// upload path when prefixed with "i.".
	KindLibrary Kind = "library"
	// KindUpload is a library song uploaded or matched as an unencrypted M4A,
	// identified by its universalLibraryId.
	KindUpload Kind = "upload"
	// KindRadio is a live Apple Music radio station (e.g. "ra.978194965").
	KindRadio Kind = "radio"
)

// Request is one stream-resolution request. Quality is either an Apple Music
// level ("efficient", "high", "lossless", "hires"), one of the combined Dolby
// Atmos qualities ("atmos-headphones", "atmos-speakers"), or Ringo's
// level+atmos form ("hires+headphones"). Ahead marks speculative work so
// speculative preparation may yield to playback the listener started.
type Request struct {
	ID      string
	Kind    Kind
	Quality string
	Ahead   bool
}

// Stream is everything a player needs to open a resolved track. URL is
// normally amhelper's loopback URL. Headers is nil for those URLs; it is
// retained for players and tests that open a direct stream.
type Stream struct {
	URL        string
	Headers    http.Header
	Type       string
	Duration   time.Duration
	Codec      string
	SampleRate int
	BitDepth   int
	BitRate    int
	// Atmos says the stream is one of the stereo Dolby Atmos renderings.
	Atmos bool
	// Quality is the quality actually supplied: the Atmos quality, the
	// requested FairPlay level, "live" for live radio, or "high"/"efficient"
	// after native fallback.
	Quality string
	// NoAtmos says the catalog positively says the song has no Dolby Atmos
	// version while Atmos playback was requested.
	NoAtmos  bool
	Size     int64
	Loudness *amhelper.Loudness
}

// MediaUserTokenFunc returns the current media-user-token. When refresh is
// true, the app first tries to replace a refused token. Returning an empty
// token means signed out.
type MediaUserTokenFunc func(ctx context.Context, refresh bool) (string, error)

// StorefrontFunc returns the account storefront, or "" to ask Apple.
type StorefrontFunc func(ctx context.Context) (string, error)

// HelperBaseFunc returns the embedded amhelper server's secret-prefixed
// loopback base URL, starting it if necessary.
type HelperBaseFunc func(ctx context.Context) (string, error)

// Config configures a Resolver.
type Config struct {
	HTTPClient *http.Client

	// API may be a preconfigured ampapi client (useful in tests). Otherwise
	// APIConfig is used; playback fills in its HTTP client and developer-token
	// provider when those fields are empty.
	API       *ampapi.Client
	APIConfig ampapi.Config

	DeveloperTokenProvider ampapi.DeveloperTokenProvider
	MediaUserToken         MediaUserTokenFunc
	Storefront             StorefrontFunc
	HelperBase             HelperBaseFunc

	// CacheDir persists catalog audio traits and negative FairPlay results.
	// Empty keeps them for the process only.
	CacheDir string
}

// Error is a typed stream-resolution failure. Code is one of the interface
// codes the apps already understand: signIn, setup, unavailable, unsupported,
// or internal. Region distinguishes failureType 3076/3077 from other
// unavailability without making the text part of the API.
type Error struct {
	Op      string
	Code    string
	Message string
	Err     error
	Region  bool
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if msg == "" {
		msg = e.Code
	}
	if e.Op == "" {
		return msg
	}
	return e.Op + ": " + msg
}

func (e *Error) Unwrap() error { return e.Err }

func errorf(op, code string, err error, format string, args ...any) error {
	if format != "" {
		if err == nil {
			err = fmt.Errorf(format, args...)
		} else {
			err = fmt.Errorf(format+": %w", append(args, err)...)
		}
	} else if err == nil {
		err = errors.New("failed")
	}
	return &Error{Op: op, Code: code, Err: err}
}

func wrapError(op string, err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		if pe.Op == "" {
			pe.Op = op
		}
		return pe
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var apiErr ampapi.PlaybackError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.UserTokenRejected():
			return &Error{Op: op, Code: "signIn", Message: "Apple Music didn't accept the sign-in", Err: err}
		case apiErr.UnavailableInRegion():
			return &Error{Op: op, Code: "unavailable", Message: "this song isn't available in your country or region", Err: err, Region: true}
		default:
			return &Error{Op: op, Code: "unavailable", Err: err}
		}
	}
	if ampapi.IsNotFound(err) {
		return &Error{Op: op, Code: "unavailable", Err: err}
	}
	return &Error{Op: op, Code: "unavailable", Err: err}
}

// CodeOf returns the typed playback code of err, or "" for an untyped error.
func CodeOf(err error) string {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// InRegionError reports whether err is Apple's regional-unavailability answer.
func InRegionError(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Region
}

type state struct {
	Audio   map[string]audioEntry `json:"audio,omitempty"`
	NoAudio map[string]int64      `json:"noAudio,omitempty"`
}

type audioEntry struct {
	Lossless bool  `json:"lossless"`
	HiRes    bool  `json:"hiRes"`
	Atmos    bool  `json:"atmos"`
	At       int64 `json:"at"`
}

type prepareCall struct {
	done chan struct{}
	plan *streamPlan
	err  error
}

type cachedPlanEntry struct {
	key  string
	plan *streamPlan
}

// Resolver resolves songs, live radio stations, and uploads to local playable
// streams. It is safe for concurrent use; duplicate concurrent resolution of
// the same request is single-flighted.
type Resolver struct {
	http           *http.Client
	api            *ampapi.Client
	mediaUserToken MediaUserTokenFunc
	storefront     StorefrontFunc
	helperBase     HelperBaseFunc
	cacheDir       string

	mu        sync.Mutex
	state     state
	calls     map[string]*prepareCall
	prepared  map[string]bool
	plans     map[string]*list.Element
	planOrder *list.List
	statePath string
}

// New returns a resolver. MediaUserToken and HelperBase are required.
func New(cfg Config) (*Resolver, error) {
	if cfg.MediaUserToken == nil {
		return nil, errors.New("playback: MediaUserToken provider is required")
	}
	if cfg.HelperBase == nil {
		return nil, errors.New("playback: HelperBase provider is required")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	api := cfg.API
	if api == nil {
		acfg := cfg.APIConfig
		if acfg.HTTPClient == nil {
			acfg.HTTPClient = hc
		}
		if acfg.DeveloperTokenProvider == nil {
			acfg.DeveloperTokenProvider = cfg.DeveloperTokenProvider
		}
		api = ampapi.NewClient(acfg)
	}
	r := &Resolver{
		http:           hc,
		api:            api,
		mediaUserToken: cfg.MediaUserToken,
		storefront:     cfg.Storefront,
		helperBase:     cfg.HelperBase,
		cacheDir:       cfg.CacheDir,
		state: state{
			Audio:   map[string]audioEntry{},
			NoAudio: map[string]int64{},
		},
		calls:     map[string]*prepareCall{},
		prepared:  map[string]bool{},
		plans:     map[string]*list.Element{},
		planOrder: list.New(),
	}
	r.loadState()
	return r, nil
}

func requestKey(req Request) string {
	return string(req.Kind) + "|" + req.ID + "|" + strings.ToLower(strings.TrimSpace(req.Quality))
}

// PreparedOrPreparing reports whether a request was resolved successfully in
// this process or is being resolved now. Apps use it only to pace speculative
// warming.
func (r *Resolver) PreparedOrPreparing(req Request) bool {
	normalizeRequest(&req)
	key := requestKey(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.prepared[key] || r.calls[key] != nil
}

// Warm resolves and prepares a song's native FairPlay playlist and keys ahead
// of playback. It is the right primitive for browse-ahead warming.
func (r *Resolver) Warm(ctx context.Context, req Request) error {
	_, err := r.prepare(ctx, req)
	return err
}

// Resolve resolves req and returns the local amhelper stream a player opens.
func (r *Resolver) Resolve(ctx context.Context, req Request) (*Stream, error) {
	plan, err := r.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	return r.materialize(ctx, plan)
}

func (r *Resolver) prepare(ctx context.Context, req Request) (*streamPlan, error) {
	normalizeRequest(&req)
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	key := requestKey(req)
	r.mu.Lock()
	if el := r.plans[key]; el != nil {
		r.planOrder.MoveToFront(el)
		plan := el.Value.(*cachedPlanEntry).plan
		r.mu.Unlock()
		return plan, nil
	}
	if call := r.calls[key]; call != nil {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.plan, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &prepareCall{done: make(chan struct{})}
	r.calls[key] = call
	r.mu.Unlock()

	call.plan, call.err = r.executePrepare(ctx, req)

	r.mu.Lock()
	delete(r.calls, key)
	if call.err == nil {
		r.prepared[key] = true
		if el, ok := r.plans[key]; ok {
			el.Value.(*cachedPlanEntry).plan = call.plan
			r.planOrder.MoveToFront(el)
		} else {
			el := r.planOrder.PushFront(&cachedPlanEntry{key: key, plan: call.plan})
			r.plans[key] = el
			for r.planOrder.Len() > maxCachedPlans {
				back := r.planOrder.Back()
				if back == nil {
					break
				}
				evicted := back.Value.(*cachedPlanEntry)
				r.planOrder.Remove(back)
				delete(r.plans, evicted.key)
				delete(r.prepared, evicted.key)
			}
		}
	}
	r.mu.Unlock()
	close(call.done)
	return call.plan, call.err
}

func normalizeRequest(req *Request) {
	req.ID = strings.TrimSpace(req.ID)
	if req.Kind == "" {
		switch {
		case strings.HasPrefix(req.ID, "i."):
			req.Kind = KindUpload
		case strings.HasPrefix(req.ID, "ra."):
			req.Kind = KindRadio
		default:
			req.Kind = KindCatalog
		}
	}
	req.Quality = strings.ToLower(strings.TrimSpace(req.Quality))
	if req.Quality == "" {
		req.Quality = "high"
	}
}

func validateRequest(req Request) error {
	if req.ID == "" {
		return errorf("resolve", "unavailable", nil, "track id is required")
	}
	switch req.Kind {
	case KindCatalog, KindLibrary, KindUpload, KindRadio:
		return nil
	default:
		return errorf("resolve", "unsupported", nil, "unsupported track kind %q", req.Kind)
	}
}
