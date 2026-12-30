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
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/schedule"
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
	Policy  QualityPolicy
	Ahead   bool
	Hints   AudioHints // optional catalog facts, ignored in Strict mode
}

// OpenStream opens one finite transfer without publishing a URL. Each call
// gets fresh request headers (including any Range) and must honor cancellation.
// The caller closes the response body. A source without range support returns
// a full 200 response; the player verifies any previously consumed prefix.
type OpenStream func(context.Context, http.Header) (*http.Response, error)

// Stream describes a resolved track. For finite streams Open, if set, takes
// precedence over URL. It is local to the session and never serialized.
type Stream struct {
	Open OpenStream `json:"-"`
	// CacheScope is opaque. Prefix shared audio cache keys with ScopedID.
	CacheScope       string
	RequestedQuality string
	FallbackReason   FallbackReason
	URL              string
	Headers          http.Header
	Type             string
	Duration         time.Duration
	Codec            string
	SampleRate       int
	BitDepth         int
	BitRate          int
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
	Scope      Scope
	Hints      *HintStore // optional public catalog facts shared with browsing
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
			copy := *pe
			copy.Op = op
			return &copy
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
	if d := Diagnose(err); d.Code == "signIn" || d.Code == "setup" || d.Region {
		return &Error{Op: op, Code: d.Code, Region: d.Region, Err: err}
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
	TraitsKnown bool   `json:"traitsKnown,omitempty"`
	MasterKnown bool   `json:"masterKnown,omitempty"`
	MasterAt    int64  `json:"masterAt,omitempty"`
	Lossless    bool   `json:"lossless"`
	HiRes       bool   `json:"hiRes"`
	Atmos       bool   `json:"atmos"`
	Master      string `json:"master,omitempty"`
	At          int64  `json:"at"`
}

type prepareCall struct {
	ahead    bool
	canceled bool
	cancel   context.CancelFunc
	done     chan struct{}
	plan     *streamPlan
	err      error
}

// Include the effective facts so a new explicit hint cannot reuse a plan
// prepared with a different candidate set or master.
type planKey struct {
	kind        Kind
	id, quality string
	policy      QualityPolicy
	audio       audioInfo
}

type cachedPlanEntry struct {
	key     planKey
	plan    *streamPlan
	expires time.Time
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
	scope          Scope
	hints          *HintStore
	hintRegion     atomic.Pointer[string]

	mu        sync.Mutex
	state     state
	calls     map[planKey]*prepareCall
	plans     map[planKey]*list.Element
	planOrder *list.List
	cacheErr  error
	closed    bool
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
	if sf := strings.ToLower(strings.TrimSpace(cfg.Scope.Storefront)); sf != "" {
		cfg.Storefront = func(context.Context) (string, error) { return sf, nil }
	}
	r := &Resolver{
		http:           hc,
		api:            api,
		mediaUserToken: cfg.MediaUserToken,
		storefront:     cfg.Storefront,
		helperBase:     cfg.HelperBase,
		cacheDir:       cfg.Scope.Dir(cfg.CacheDir),
		scope:          cfg.Scope,
		hints:          cfg.Hints,
		state: state{
			Audio:   map[string]audioEntry{},
			NoAudio: map[string]int64{},
		},
		calls:     map[planKey]*prepareCall{},
		plans:     map[planKey]*list.Element{},
		planOrder: list.New(),
	}
	r.loadState()
	return r, nil
}

// AMPClient returns the shared API client, including the resolver's request gate.
func (r *Resolver) AMPClient() *ampapi.Client { return r.api }

func (r *Resolver) hintStorefront() string {
	sf := r.scope.Storefront
	if region := r.hintRegion.Load(); region != nil {
		sf = *region
	}
	return sf
}

func (r *Resolver) requestKey(req Request) planKey {
	key := planKey{kind: req.Kind, id: req.ID, quality: req.Quality, policy: req.Policy}
	if req.Policy.Mode == Strict || req.Kind == KindUpload || req.Kind == KindRadio ||
		strings.HasPrefix(req.ID, "ra.") || strings.HasPrefix(req.ID, "i.") {
		return key
	}
	audio, traitsAt, masterAt := r.cachedAudioTimed(req.ID)
	if r.hints != nil {
		if h, hTraitsAt, hMasterAt, ok := r.hints.lookupTimed(r.hintStorefront(), req.ID); ok {
			h.TraitsKnown = h.TraitsKnown && (!audio.traitsKnown || hTraitsAt >= traitsAt)
			h.MasterKnown = h.MasterKnown && (!audio.masterKnown || hMasterAt >= masterAt)
			audio.apply(h)
		}
	}
	audio.apply(req.Hints)
	key.audio = audio
	return key
}

// PreparedOrPreparing reports whether a request was resolved successfully in
// this process or is being resolved now. Apps use it only to pace speculative
// warming.
func (r *Resolver) PreparedOrPreparing(req Request) bool {
	normalizeRequest(&req)
	key := r.requestKey(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cachedPlanLocked(key) != nil || r.calls[key] != nil
}

func (req Request) context(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Ahead {
		return schedule.WithPrefetch(ctx)
	}
	return ctx
}

// Warm resolves and prepares a song's native FairPlay playlist and keys ahead
// of playback. It is the right primitive for browse-ahead warming.
func (r *Resolver) Warm(ctx context.Context, req Request) error {
	_, err := r.prepare(req.context(ctx), req)
	return errtext.Media(err)
}

// Resolve resolves req and returns the local amhelper stream a player opens.
func (r *Resolver) Resolve(ctx context.Context, req Request) (*Stream, error) {
	ctx = req.context(ctx)
	plan, err := r.prepare(ctx, req)
	if err != nil {
		return nil, errtext.Media(err)
	}
	st, err := r.materialize(ctx, plan)
	if err == nil {
		st.CacheScope = r.scope.AudioKey(req.Policy, req.Quality)
		st.RequestedQuality = plan.requested
		st.FallbackReason = plan.reason
	}
	return st, errtext.Media(err)
}

// Invalidate forgets a prepared request, including any in-flight result. It
// does not cancel a stream another caller is already playing.
func (r *Resolver) Invalidate(req Request) {
	normalizeRequest(&req)
	key := r.requestKey(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.calls, key)
	if el := r.plans[key]; el != nil {
		r.planOrder.Remove(el)
		delete(r.plans, key)
	}
}

func (r *Resolver) cachedPlanLocked(key planKey) *streamPlan {
	el := r.plans[key]
	if el == nil {
		return nil
	}
	entry := el.Value.(*cachedPlanEntry)
	if !time.Now().Before(entry.expires) {
		r.planOrder.Remove(el)
		delete(r.plans, key)
		return nil
	}
	r.planOrder.MoveToFront(el)
	return entry.plan
}

func (r *Resolver) prepare(ctx context.Context, req Request) (*streamPlan, error) {
	normalizeRequest(&req)
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	// A callback may already know this immutable identity's storefront.
	// Never ask AMP or the token provider to populate optional hints.
	if r.hints != nil && req.Policy.Mode != Strict && ampapi.IsCatalogID(req.ID) &&
		(req.Kind == KindCatalog || req.Kind == KindLibrary) {
		if r.scope.Storefront == "" && r.hintRegion.Load() == nil && r.storefront != nil {
			if sf, err := r.storefront(ctx); err == nil && strings.TrimSpace(sf) != "" {
				r.hintRegion.CompareAndSwap(nil, &sf)
			}
		}
		if h, hTraitsAt, hMasterAt, ok := r.hints.lookupTimed(r.hintStorefront(), req.ID); ok {
			r.syncSharedAudio(req.ID, h, hTraitsAt, hMasterAt)
		}
	}
	key := r.requestKey(req)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, context.Canceled
		}
		if plan := r.cachedPlanLocked(key); plan != nil {
			r.mu.Unlock()
			return plan, nil
		}
		if call := r.calls[key]; call != nil {
			if req.Ahead || !call.ahead {
				r.mu.Unlock()
				select {
				case <-call.done:
					// Canceling a speculative warm-up must not cancel a foreground
					// listener who happened to join the same request.
					if call.canceled {
						continue
					}
					return call.plan, call.err
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			// A foreground play must never block behind a slow or low-priority
			// speculative warm-up; cancel it and supersede it immediately.
			call.cancel()
		}
		callCtx, cancel := context.WithCancel(ctx)
		call := &prepareCall{
			ahead:  req.Ahead,
			cancel: cancel,
			done:   make(chan struct{}),
		}
		r.calls[key] = call
		r.mu.Unlock()

		plan, err := r.executePrepare(callCtx, req, key.audio)
		canceled := callCtx.Err() != nil
		cancel()
		if canceled {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else {
				err = context.Canceled
			}
			plan = nil
		}
		call.plan, call.err, call.canceled = plan, err, canceled
		r.mu.Lock()
		if r.calls[key] == call {
			delete(r.calls, key)
			if call.err == nil {
				ttl := 15 * time.Minute
				if call.plan.kind == planUpload {
					ttl = time.Minute
				}
				entry := &cachedPlanEntry{key: key, plan: call.plan, expires: time.Now().Add(ttl)}
				r.plans[key] = r.planOrder.PushFront(entry)
				if r.planOrder.Len() > maxCachedPlans {
					evicted := r.planOrder.Remove(r.planOrder.Back()).(*cachedPlanEntry)
					delete(r.plans, evicted.key)
				}
			}
		}
		r.mu.Unlock()
		close(call.done)
		return call.plan, call.err
	}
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
	if err := req.Policy.validate(req.Quality); err != nil {
		return err
	}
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
