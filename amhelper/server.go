package amhelper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/hlssource"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// FairPlayEngine is the in-process native Apple Music engine interface
// satisfied directly by [*amcore.Manager].
type FairPlayEngine interface {
	Ready() bool
	Regions() []string
	Accounts() []amcore.AccountInfo
	MediaUserToken(ctx context.Context, selector string, forceRefresh bool) (amcore.Token, error)
	M3U8(ctx context.Context, adamID string) (string, error)
	Key(ctx context.Context, adamID, keyURI string) (*fairplay.Key, error)
	InvalidateKey(keyURI string)
}

var _ FairPlayEngine = (*amcore.Manager)(nil)

// Config configures a running [Server].
type Config struct {
	// Engine is an in-process native FairPlay engine (typically *amcore.Manager).
	// When nil and StateDir is non-empty, Start opens an *amcore.Manager on StateDir.
	Engine            FairPlayEngine         `json:"-"`
	StateDir          string                 `json:"stateDir,omitempty"`          // Native amcore state directory (for out-of-process cmd/amhelper)
	Cache             string                 `json:"cache,omitempty"`             // Directory for tracks.json; empty disables disk cache
	Covers            string                 `json:"covers,omitempty"`            // Directory for playlist covers; empty disables /cover
	Uploads           string                 `json:"uploads,omitempty"`           // Directory for uploaded songs; empty keeps only temp files
	Apple             string                 `json:"apple,omitempty"`             // Optional test stand-in base URL for Apple CDN / blobstore requests
	CDNTransport      *cdnhttp.EdgeTransport `json:"-"`                           // Optional shared Apple CDN edge transport (defaults to HTTP/1.1 + Bad-IP deprioritization)
	DisableALACRepair bool                   `json:"disableAlacRepair,omitempty"` // Disable inline ALAC damaged escape-frame concealment/repair (enabled by default)
}

// Server is a running local amhelper HTTP server (either bound to 127.0.0.1
// via [Start] or purely in-process via [StartInProcess]).
type Server struct {
	srv         *http.Server
	handler     http.Handler
	rt          http.RoundTripper
	inner       *server
	ownedEngine *amcore.Manager
	base        string
	secret      string
	port        int
	cancel      context.CancelFunc
}

// Start starts an amhelper HTTP server on 127.0.0.1:0 under a random 128-bit
// secret path prefix. Call [Server.Close] to shut it down cleanly.
func Start(cfg Config) (*Server, error) {
	return startServer(cfg, true)
}

func startServer(cfg Config, listenTCP bool) (*Server, error) {
	ctx, cancel := context.WithCancel(context.Background())

	engine := cfg.Engine
	var owned *amcore.Manager
	if engine == nil && strings.TrimSpace(cfg.StateDir) != "" {
		mgr, err := amcore.Open(cfg.StateDir, amcore.ManagerOptions{})
		if err != nil {
			cancel()
			return nil, err
		}
		engine = mgr
		owned = mgr
	}

	cdn, err := cdnClientWithEdge(cfg.Apple, cfg.CDNTransport)
	if err != nil {
		if owned != nil {
			_ = owned.Close()
		}
		cancel()
		return nil, err
	}

	var ln net.Listener
	if listenTCP {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			if owned != nil {
				_ = owned.Close()
			}
			cancel()
			return nil, err
		}
	}

	var secretBytes [16]byte
	if _, err := rand.Read(secretBytes[:]); err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		if owned != nil {
			_ = owned.Close()
		}
		cancel()
		return nil, err
	}
	secretHex := hex.EncodeToString(secretBytes[:])
	prefix := "/" + secretHex

	coverClient := &http.Client{Timeout: coverTime, Transport: cdn.Transport}
	classicCDN := *cdn
	classicCDN.CheckRedirect = checkAppleClassicCDNRedirect
	ts := &trackStore{dir: cfg.Cache}
	s := &server{
		ctx:               ctx,
		engine:            engine,
		trackStore:        ts,
		cdn:               cdn,
		classicCDN:        &classicCDN,
		covers:            newCovers(ctx, cfg.Covers, coverClient),
		uploads:           newUploads(ctx, cfg.Uploads, cdn),
		disableALACRepair: cfg.DisableALACRepair,
		tracks:            newLRU[cachedTrack](tracksKept),
		prefixes:          newLRU[mediaPrefix](prefixesKept),
		resolving:         map[string]*resolveCall{},
		fullKeysUntil:     map[string]time.Time{},
		keyCooldowns:      map[string]keyCooldown{},
	}

	for k, t := range ts.load() {
		s.tracks.put(k, t)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"/health", s.health)
	mux.HandleFunc("GET "+prefix+"/cover/{name}", s.covers.handleGet)
	mux.HandleFunc("POST "+prefix+"/cover/{name}", s.covers.handlePost)
	mux.HandleFunc("POST "+prefix+"/upload/{id}", s.uploadRegister)
	mux.HandleFunc("GET "+prefix+"/upload/{file}", s.uploadFile)

	needsEngine := func(h func(FairPlayEngine, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			eng := s.getEngine()
			if eng == nil {
				reply(rw, http.StatusBadGateway, errorBody{"engine", "no native FairPlay engine configured"})
				return
			}
			h(eng, rw, r)
		}
	}
	mux.HandleFunc("GET "+prefix+"/status", needsEngine(s.status))
	mux.HandleFunc("GET "+prefix+"/accounts", needsEngine(s.accountList))
	mux.HandleFunc("GET "+prefix+"/token", needsEngine(s.token))
	mux.HandleFunc("GET "+prefix+"/find/{id}", needsEngine(s.findOnly))
	mux.HandleFunc("GET "+prefix+"/prepare/{id}", needsEngine(s.prepare))
	mux.HandleFunc("GET "+prefix+"/song/{file}", needsEngine(s.song))
	mux.HandleFunc("GET "+prefix+"/radio/{file}", needsEngine(s.radio))

	rt := NewInProcessRoundTripper(mux)
	if !listenTCP {
		return &Server{
			handler:     mux,
			rt:          rt,
			inner:       s,
			ownedEngine: owned,
			base:        "http://" + InProcessHost + prefix,
			secret:      secretHex,
			cancel:      cancel,
		}, nil
	}

	httpSrv := &http.Server{Handler: mux}
	go func() {
		if err := httpSrv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("amhelper: serve: %v", err)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return &Server{
		srv:         httpSrv,
		handler:     mux,
		rt:          rt,
		inner:       s,
		ownedEngine: owned,
		base:        "http://" + ln.Addr().String() + prefix,
		secret:      secretHex,
		port:        tcpAddr.Port,
		cancel:      cancel,
	}, nil
}

// BaseURL returns the secret-prefixed base URL: http://127.0.0.1:<port>/<secret>.
func (s *Server) BaseURL() string { return s.base }

// Base is an alias for [Server.BaseURL].
func (s *Server) Base() string { return s.base }

// Secret returns the hex-encoded random URL secret.
func (s *Server) Secret() string { return s.secret }

// Port returns the ephemeral localhost TCP port.
func (s *Server) Port() int { return s.port }

// SetEngine hot-swaps the active in-process [FairPlayEngine] at runtime.
// Passing nil disables FairPlay routes.
func (s *Server) SetEngine(engine FairPlayEngine) {
	s.inner.engineMu.Lock()
	s.inner.engine = engine
	s.inner.engineMu.Unlock()
}

// Close shuts down the HTTP server, cancels all background goroutines, closes
// open upload streams, and stops pending cache timers.
func (s *Server) Close() error {
	s.cancel()
	var err error
	if s.srv != nil {
		err = s.srv.Close()
	}
	s.inner.trackStore.close()
	s.inner.uploads.closeAll()
	if s.ownedEngine != nil {
		_ = s.ownedEngine.Close()
	}
	return err
}

type server struct {
	ctx               context.Context
	engineMu          sync.RWMutex
	engine            FairPlayEngine
	trackStore        *trackStore
	cdn               *http.Client
	classicCDN        *http.Client
	covers            *covers
	uploads           *uploads
	disableALACRepair bool

	mu            sync.Mutex
	tracks        *lru[cachedTrack]
	prefixes      *lru[mediaPrefix]
	resolving     map[string]*resolveCall
	fullKeysUntil map[string]time.Time
	keyCooldowns  map[string]keyCooldown
}

type keyCooldown struct {
	until      time.Time
	statusCode int
}

type resolveCall struct {
	done      chan struct{}
	promoter  *ampapi.PriorityPromoter
	cancel    context.CancelFunc
	waiters   int
	t         Track
	tm        Timings
	aheadKeys *keyWarm
	err       error
}

type cachedTrack struct {
	t        Track
	at       time.Time
	verified bool
}

func (s *server) getEngine() FairPlayEngine {
	s.engineMu.RLock()
	eng := s.engine
	s.engineMu.RUnlock()
	return eng
}

func (s *server) base() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) status(eng FairPlayEngine, w http.ResponseWriter, _ *http.Request) {
	regions := eng.Regions()
	if regions == nil {
		regions = []string{}
	}
	reply(w, http.StatusOK, struct {
		Ready   bool     `json:"ready"`
		Regions []string `json:"regions"`
	}{Ready: eng.Ready(), Regions: regions})
}

func (s *server) accountList(eng FairPlayEngine, w http.ResponseWriter, _ *http.Request) {
	type account struct {
		ID     string `json:"id,omitempty"`
		Region string `json:"region"`
		Name   string `json:"name,omitempty"`
	}
	accts := eng.Accounts()
	out := make([]account, 0, len(accts))
	for _, a := range accts {
		out = append(out, account{ID: a.ID, Region: strings.ToLower(a.Region), Name: a.Name})
	}
	reply(w, http.StatusOK, map[string]any{"accounts": out})
}

var errAccount = errors.New("account")

type tokenResponse struct {
	Token    string `json:"token"`
	Region   string `json:"region"`
	Next     int64  `json:"next"`
	Account  string `json:"account"`
	Instance string `json:"instance,omitempty"`
}

func (s *server) token(eng FairPlayEngine, w http.ResponseWriter, r *http.Request) {
	named := strings.TrimSpace(r.URL.Query().Get("account"))
	force := r.URL.Query().Get("refresh") == "1"
	tok, err := eng.MediaUserToken(r.Context(), named, force)
	if err != nil {
		if errors.Is(err, amcore.ErrAccountNotFound) || errors.Is(err, amcore.ErrNoAccount) {
			fail(w, fmt.Errorf("%w: %v", errAccount, err))
			return
		}
		fail(w, err)
		return
	}
	label := tok.AccountName
	if label == "" {
		label = strings.ToUpper(tok.Region)
	}
	reply(w, http.StatusOK, tokenResponse{
		Token:    tok.MusicToken,
		Region:   tok.Region,
		Next:     tok.NextRefreshAt.Unix(),
		Account:  label,
		Instance: tok.AccountID,
	})
}

type trackRequest struct {
	id                           string
	ahead                        bool
	master                       string
	device                       bool
	hlsCodec                     string
	maxRate, maxBits, maxBitRate int
}

func parseTrackRequest(r *http.Request, id string) (trackRequest, error) {
	q := r.URL.Query()
	hlsCodec, ok := normalizeKind(q.Get("kind"))
	master := strings.TrimSpace(q.Get("master"))
	if master != "" && (!appleURL(master) || hlssource.LegacyAsset(master)) {
		master = ""
	}
	req := trackRequest{
		id:       id,
		ahead:    q.Get("ahead") == "1",
		master:   master,
		device:   q.Get("device") == "1",
		hlsCodec: hlsCodec,
	}
	req.maxRate, _ = strconv.Atoi(q.Get("maxRate"))
	req.maxBits, _ = strconv.Atoi(q.Get("maxBits"))
	req.maxBitRate, _ = strconv.Atoi(q.Get("maxBitRate"))
	if !catalogID(id) {
		return req, errors.New("not a catalog ID")
	}
	if !ok {
		return req, errors.New("not a kind of audio")
	}
	return req, nil
}

func requestContext(r *http.Request, req trackRequest) context.Context {
	ctx := r.Context()
	if req.ahead {
		return schedule.WithMaxRetries(ampapi.WithPriority(ctx, ampapi.BackgroundPriority), 0)
	}
	return ctx
}

const (
	fullKeysCooldown = 2 * time.Minute
	warmKeysTimeout  = 30 * time.Second
)

func (s *server) needsFullKeys(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.fullKeysUntil[id]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(s.fullKeysUntil, id)
		return false
	}
	return true
}

func (s *server) markNeedsFullKeys(id string) {
	if id == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.fullKeysUntil == nil {
		s.fullKeysUntil = map[string]time.Time{}
	}
	if len(s.fullKeysUntil) >= 256 {
		for k, until := range s.fullKeysUntil {
			if now.After(until) {
				delete(s.fullKeysUntil, k)
			}
		}
	}
	s.fullKeysUntil[id] = now.Add(fullKeysCooldown)
	s.mu.Unlock()
}

func (s *server) clearNeedsFullKeys(id string) {
	s.mu.Lock()
	delete(s.fullKeysUntil, id)
	s.mu.Unlock()
}

func (s *server) canDeferTrackKeys(req trackRequest, t Track) bool {
	return !req.ahead && t.PrefetchFirst && len(t.Keys) > 1 && t.Keys[0] == hls.PrefetchKey && !s.needsFullKeys(req.id)
}

const defaultKeyCooldown = 5 * time.Second

func (s *server) recordKeyCooldown(id string, err error) bool {
	if id == "" || err == nil {
		return false
	}
	e, blocked := mediahttp.Cooldown(err)
	if !blocked {
		return false
	}
	dur := e.RetryAfter
	if dur <= 0 {
		dur = defaultKeyCooldown
	}
	status := e.StatusCode
	if status == 0 {
		status = http.StatusTooManyRequests
	}
	now := time.Now()
	until := now.Add(dur)
	s.mu.Lock()
	if s.keyCooldowns == nil {
		s.keyCooldowns = map[string]keyCooldown{}
	}
	if len(s.keyCooldowns) >= 256 {
		for k, cd := range s.keyCooldowns {
			if !now.Before(cd.until) {
				delete(s.keyCooldowns, k)
			}
		}
	}
	if prev, ok := s.keyCooldowns[id]; !ok || until.After(prev.until) {
		s.keyCooldowns[id] = keyCooldown{until: until, statusCode: status}
	}
	s.mu.Unlock()
	s.markNeedsFullKeys(id)
	return true
}

func (s *server) activeKeyCooldown(id string) error {
	if id == "" {
		return nil
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	cd, ok := s.keyCooldowns[id]
	if !ok {
		return nil
	}
	rem := cd.until.Sub(now)
	if rem <= 0 {
		delete(s.keyCooldowns, id)
		return nil
	}
	return ampapi.RequestError{StatusCode: cd.statusCode, RetryAfter: rem}
}

// A speculative prepare can finish its key request while probing the
// header. Share that result with ahead waiters, never with the track cache.
type keyWarm struct {
	done chan struct{}
	keys []*fairplay.Key
	err  error
}

func (w *keyWarm) get(ctx context.Context, eng FairPlayEngine, id string, uris []string) ([]*fairplay.Key, error) {
	if w == nil {
		return fetchKeys(ctx, eng, id, uris)
	}
	select {
	case <-w.done:
		return append([]*fairplay.Key(nil), w.keys...), w.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *server) warmKeysAsync(parent context.Context, eng FairPlayEngine, req trackRequest, uris []string, deferred bool) *keyWarm {
	if len(uris) == 0 || s.activeKeyCooldown(req.id) != nil {
		return nil
	}
	copied := append([]string(nil), uris...)
	var base context.Context
	switch {
	case req.ahead:
		base = schedule.WithMaxRetries(ampapi.InheritPriority(s.base(), parent), 0)
		if _, ok := ampapi.PriorityFromContext(base); !ok {
			base = ampapi.WithPriority(base, ampapi.BackgroundPriority)
		}
	case deferred:
		// Warm per-song keys ahead of moof #1 while staying below untagged
		// interactive plays (e.g. rapid skips) and above ahead prefetch.
		base = ampapi.WithPriority(s.base(), 0)
	default:
		base = ampapi.InheritPriority(s.base(), parent)
	}
	w := &keyWarm{done: make(chan struct{})}
	go func() {
		defer close(w.done)
		c, cancel := context.WithTimeout(base, warmKeysTimeout)
		defer cancel()
		w.keys, w.err = fetchKeys(c, eng, req.id, copied)
		if w.err != nil && c.Err() == nil && s.base().Err() == nil {
			s.recordKeyCooldown(req.id, w.err)
			if deferred {
				s.markNeedsFullKeys(req.id)
			}
		}
	}()
	return w
}

func (r trackRequest) cacheKey() string {
	key := fmt.Sprintf("%s/%d/%d", r.id, r.maxRate, r.maxBits)
	if r.maxBitRate > 0 {
		key += "/bps" + strconv.Itoa(r.maxBitRate)
	}
	if r.hlsCodec != hls.CodecALAC {
		key += "/" + r.hlsCodec
	}
	return key
}

func (r trackRequest) requiresVerified() bool {
	return r.master == "" || r.device
}

func (s *server) resolve(ctx context.Context, eng FairPlayEngine, req trackRequest, tm *Timings, warm bool) (Track, *keyWarm, error) {
	if err := ctx.Err(); err != nil {
		return Track{}, nil, err
	}
	cacheKey := req.cacheKey()
	needsVerified := req.requiresVerified()
	flightKey := cacheKey
	if !needsVerified {
		flightKey = cacheKey + "|cat"
	}
	s.mu.Lock()
	if c, ok := s.tracks.get(cacheKey); ok && time.Since(c.at) < trackTTL && (!needsVerified || c.verified) {
		s.mu.Unlock()
		tm.Source = "cache"
		return c.t, nil, nil
	}
	var call *resolveCall
	var ok bool
	if needsVerified {
		call, ok = s.resolving[cacheKey]
	} else {
		// A catalog-hinted caller can coalesce onto either an in-flight verified
		// resolve or an in-flight catalog resolve, never the reverse.
		if call, ok = s.resolving[cacheKey]; ok {
			flightKey = cacheKey
		} else {
			call, ok = s.resolving[flightKey]
		}
	}
	if ok {
		call.waiters++
		s.mu.Unlock()
		call.promoter.PromoteFromContext(ctx)
	} else {
		workBase := ampapi.InheritPriority(s.base(), ctx)
		if req.ahead {
			workBase = schedule.WithMaxRetries(workBase, 0)
		}
		workCtx, timeoutCancel := context.WithTimeout(workBase, time.Minute)
		workCtx, callCancel := context.WithCancel(workCtx)
		promoter, workCtx := ampapi.NewPriorityPromoter(workCtx)
		call = &resolveCall{
			done:     make(chan struct{}),
			promoter: promoter,
			cancel:   callCancel,
			waiters:  1,
		}
		s.resolving[flightKey] = call
		s.mu.Unlock()
		go func() {
			defer timeoutCancel()
			defer callCancel()
			t, err := s.find(workCtx, eng, req, call, warm)
			s.mu.Lock()
			call.t, call.err = t, err
			if s.resolving[flightKey] == call {
				delete(s.resolving, flightKey)
				if err == nil {
					verified := needsVerified || call.tm.Source == "native" || call.tm.Source == "classic"
					prev, hadPrev := s.tracks.get(cacheKey)
					if !hadPrev || time.Since(prev.at) >= trackTTL || verified || !prev.verified {
						s.tracks.put(cacheKey, cachedTrack{t: t, at: time.Now(), verified: verified})
						s.trackStore.save(s.allTracks)
					}
				}
			}
			s.mu.Unlock()
			close(call.done)
		}()
	}
	select {
	case <-call.done:
		*tm = call.tm
		if req.ahead {
			return call.t, call.aheadKeys, call.err
		}
		return call.t, nil, call.err
	case <-ctx.Done():
		s.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if s.resolving[flightKey] == call {
				delete(s.resolving, flightKey)
			}
			call.cancel()
		}
		s.mu.Unlock()
		return Track{}, nil, ctx.Err()
	}
}

func (s *server) allTracks() map[string]cachedTrack {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tracks.all()
}

func (s *server) forgetTrack(req trackRequest) {
	s.mu.Lock()
	if c, ok := s.tracks.get(req.cacheKey()); ok && c.t.MediaURL != "" {
		s.prefixes.remove(c.t.MediaURL)
	}
	s.tracks.remove(req.cacheKey())
	s.mu.Unlock()
	s.trackStore.save(s.allTracks)
}

type classicDispatcher interface {
	ClassicDispatch(context.Context, string) (*amcore.ClassicDispatch, error)
}

func (s *server) findClassic(ctx context.Context, eng FairPlayEngine, req trackRequest, call *resolveCall, warm bool) (Track, error) {
	cd, ok := eng.(classicDispatcher)
	if !ok {
		return Track{}, hlssource.ErrMissing
	}
	tm := &call.tm
	start := time.Now()
	disp, err := cd.ClassicDispatch(ctx, req.id)
	tm.M3U8 += time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(err, amcore.ErrNoClassicAssets) || ampapi.IsNotFound(err) {
			return Track{}, hlssource.ErrMissing
		}
		return Track{}, err
	}
	if disp == nil || len(disp.Assets) == 0 {
		return Track{}, hlssource.ErrMissing
	}
	ordered, err := classic.OrderClassicAudioAssets(disp.Assets, req.maxBitRate)
	if err != nil {
		if errors.Is(err, classic.ErrBitRateLimit) {
			return Track{}, hlssource.ErrLimit
		}
		if errors.Is(err, classic.ErrNoAudioAssets) {
			return Track{}, hlssource.ErrMissing
		}
		return Track{}, err
	}
	var lastKeyErr error
	for _, asset := range ordered {
		if ctx.Err() != nil {
			return Track{}, ctx.Err()
		}
		keys, kerr := disp.DeriveKeys(asset, false)
		if kerr != nil {
			lastKeyErr = kerr
			continue
		}
		audioKey, hasAudio := keys["audio"]
		if !hasAudio {
			lastKeyErr = errors.New("amhelper: classic asset missing audio track key")
			continue
		}
		headStart := time.Now()
		loudness, prefix, lerr := fetchClassicLoudness(ctx, s.classicCDN, asset.URL, warm)
		tm.Head += time.Since(headStart).Milliseconds()
		if _, blocked := mediahttp.Cooldown(lerr); blocked {
			return Track{}, lerr
		}
		if lerr != nil && ctx.Err() == nil {
			log.Printf("amhelper: classic loudness probe for %s (%s): %v", req.id, asset.Flavor, errtext.Media(lerr))
		}
		if prefix != nil && warm {
			s.mu.Lock()
			s.prefixes.put(asset.URL, *prefix)
			s.mu.Unlock()
		}
		tm.Source = "classic"
		br := asset.BitRate()
		return Track{
			MediaURL:   asset.URL,
			Classic:    true,
			ClassicKey: audioKey,
			Codec:      "aac",
			SampleRate: asset.SampleRate(),
			Bandwidth:  br,
			BitRate:    br,
			Seconds:    float64(asset.DurationMS()) / 1000.0,
			Loudness:   loudness,
		}, ctx.Err()
	}
	if lastKeyErr != nil {
		return Track{}, lastKeyErr
	}
	return Track{}, hlssource.ErrMissing
}

func classicFallbackAllowed(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, blocked := mediahttp.Cooldown(err); blocked {
		return false
	}
	if amcore.ErrorCategory(err) != "" || errors.Is(err, amcore.ErrRegionalUnavailable) {
		return false
	}
	return true
}

func (s *server) find(ctx context.Context, eng FairPlayEngine, req trackRequest, call *resolveCall, warm bool) (Track, error) {
	if req.hlsCodec == classicKind {
		return s.findClassic(ctx, eng, req, call, warm)
	}
	tm := &call.tm
	selectOpts := hls.SelectOptions{
		MaxSampleRate: req.maxRate,
		MaxBitDepth:   req.maxBits,
		MaxBitRate:    req.maxBitRate,
	}
	var onKeys func([]string, bool)
	var onPrefix func(string, mediaPrefix)
	if warm {
		onKeys = func(uris []string, prefetchFirst bool) {
			if s.canDeferTrackKeys(req, Track{Keys: uris, PrefetchFirst: prefetchFirst}) {
				s.warmKeysAsync(ctx, eng, req, uris[:1], false)
				s.warmKeysAsync(ctx, eng, req, uris[1:], true)
				return
			}
			call.aheadKeys = s.warmKeysAsync(ctx, eng, req, uris, false)
		}
		onPrefix = func(mediaURL string, p mediaPrefix) {
			s.mu.Lock()
			s.prefixes.put(mediaURL, p)
			s.mu.Unlock()
		}
	}

	fetch := func(elapsed *int64) func(context.Context, string) (string, error) {
		return func(ctx context.Context, uri string) (string, error) {
			start := time.Now()
			body, err := mediahttp.Playlist(ctx, s.cdn, uri, nil, 1<<20)
			*elapsed += time.Since(start).Milliseconds()
			return body, err
		}
	}
	var track Track
	opts := hlssource.Options{
		Catalog: req.master, Codec: req.hlsCodec, HiRes: req.device, Limits: selectOpts,
		FetchMaster: fetch(&tm.Master), FetchMedia: fetch(&tm.Media), ConfirmMissing: true,
		Device: func(ctx context.Context) (string, error) {
			start := time.Now()
			uri, err := eng.M3U8(ctx, req.id)
			tm.M3U8 += time.Since(start).Milliseconds()
			return uri, err
		},
		Consume: func(ctx context.Context, stream hlssource.Stream) error {
			stream.Media.Keys = stream.Keys
			var err error
			track, err = resolveTrack(ctx, s.cdn, stream.Variant, stream.Media, req.hlsCodec, tm, onKeys, onPrefix)
			return err
		},
	}
	if inv, ok := eng.(interface{ InvalidateM3U8(context.Context, string) }); ok {
		opts.Invalidate = func(ctx context.Context) { inv.InvalidateM3U8(ctx, req.id) }
	}
	set, err := hlssource.Resolve(ctx, opts)
	if err != nil {
		if req.hlsCodec == hls.CodecAAC && classicFallbackAllowed(ctx, err) {
			if _, ok := eng.(classicDispatcher); ok {
				if ctr, cerr := s.findClassic(ctx, eng, req, call, warm); cerr == nil {
					return ctr, nil
				} else if cerr == hlssource.ErrLimit {
					return Track{}, hlssource.ErrLimit
				}
			}
		}
		return Track{}, err
	}
	tm.Source = set.Source
	if tm.Source == "device" {
		tm.Source = "native"
	}
	return track, nil
}

func (s *server) findOnly(eng FairPlayEngine, w http.ResponseWriter, r *http.Request) {
	req, err := parseTrackRequest(r, r.PathValue("id"))
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	var tm Timings
	t, _, err := s.resolve(requestContext(r, req), eng, req, &tm, false)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, struct {
		Track
		Timings Timings `json:"timings"`
	}{t, tm})
}

func (s *server) prepare(eng FairPlayEngine, w http.ResponseWriter, r *http.Request) {
	req, err := parseTrackRequest(r, r.PathValue("id"))
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	ctx := requestContext(r, req)
	var tm Timings
	t, aheadKeys, err := s.resolve(ctx, eng, req, &tm, true)
	if err != nil {
		fail(w, err)
		return
	}
	start := time.Now()
	if !t.Classic {
		if cdErr := s.activeKeyCooldown(req.id); cdErr != nil {
			fail(w, cdErr)
			return
		}
		if s.canDeferTrackKeys(req, t) {
			s.warmKeysAsync(ctx, eng, req, t.Keys[1:], true)
			if _, err := fetchKeys(ctx, eng, req.id, t.Keys[:1]); err != nil {
				s.recordKeyCooldown(req.id, err)
				fail(w, err)
				return
			}
		} else {
			if _, err := aheadKeys.get(ctx, eng, req.id, t.Keys); err != nil {
				s.recordKeyCooldown(req.id, err)
				fail(w, err)
				return
			}
			s.clearNeedsFullKeys(req.id)
		}
	}
	tm.Keys = time.Since(start).Milliseconds()
	log.Printf("amhelper: prepare %s%s: %s (%s); m3u8 %dms, master %dms, media %dms, head %dms, keys %dms",
		req.id, map[bool]string{true: " (ahead)"}[req.ahead], t.describe(), tm.Source, tm.M3U8, tm.Master, tm.Media, tm.Head, tm.Keys)
	reply(w, http.StatusOK, struct {
		Track
		Timings Timings `json:"timings"`
	}{t, tm})
}

func fetchKey(ctx context.Context, eng FairPlayEngine, adamID, keyURI string) (*fairplay.Key, error) {
	reqAdam := adamID
	if keyURI == hls.PrefetchKey {
		reqAdam = amcore.PrefetchAdamID
	}
	k, err := eng.Key(ctx, reqAdam, keyURI)
	if err == nil || reqAdam != amcore.PrefetchAdamID || ctx.Err() != nil {
		return k, err
	}
	if _, cooldown := mediahttp.Cooldown(err); !cooldown && schedule.EffectiveMaxRetries(ctx, 1) > 0 {
		k, err = eng.Key(ctx, adamID, keyURI)
	}
	return k, err
}

func fetchKeys(ctx context.Context, eng FairPlayEngine, adamID string, uris []string) ([]*fairplay.Key, error) {
	keys := make([]*fairplay.Key, len(uris))
	errs := make([]error, len(uris))
	var wg sync.WaitGroup
	for i, uri := range uris {
		wg.Add(1)
		go func(idx int, keyURI string) {
			defer wg.Done()
			keys[idx], errs[idx] = fetchKey(ctx, eng, adamID, keyURI)
		}(i, uri)
	}
	wg.Wait()
	return keys, errors.Join(errs...)
}

func (s *server) song(eng FairPlayEngine, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, ok := strings.CutSuffix(r.PathValue("file"), ".m4a")
	req, err := parseTrackRequest(r, id)
	if err != nil || !ok {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a song"})
		return
	}
	ctx := requestContext(r, req)
	var t Track
	var keys []*fairplay.Key
	var ready time.Duration
	var body io.ReadCloser
	var prefix *stream.Prefix

	var origCodec string
	var origRate, origBits int
	for attempt := 0; ; attempt++ {
		var tm Timings
		var aheadKeys *keyWarm
		t, aheadKeys, err = s.resolve(ctx, eng, req, &tm, true)
		if err != nil {
			fail(w, err)
			return
		}
		if attempt == 0 {
			origCodec, origRate, origBits = t.Codec, t.SampleRate, t.BitDepth
		} else if t.Codec != origCodec || t.SampleRate != origRate || t.BitDepth != origBits {
			// Do not silently stream a different rendition under the caller's old
			// stream metadata; fail so RefreshStream re-prepares and verifies format.
			fail(w, fmt.Errorf("rendition changed on re-resolve (%s %d/%d -> %s %d/%d)",
				origCodec, origRate, origBits, t.Codec, t.SampleRate, t.BitDepth))
			return
		}
		if !t.Classic {
			if cdErr := s.activeKeyCooldown(id); cdErr != nil {
				fail(w, cdErr)
				return
			}
			if s.canDeferTrackKeys(req, t) {
				s.warmKeysAsync(ctx, eng, req, t.Keys[1:], true)
				prefKeys, kerr := fetchKeys(ctx, eng, id, t.Keys[:1])
				if kerr != nil {
					s.recordKeyCooldown(id, kerr)
					fail(w, kerr)
					return
				}
				keys = make([]*fairplay.Key, len(t.Keys))
				keys[0] = prefKeys[0]
			} else {
				keys, err = aheadKeys.get(ctx, eng, id, t.Keys)
				if err != nil {
					s.recordKeyCooldown(id, err)
					fail(w, err)
					return
				}
				s.clearNeedsFullKeys(id)
			}
		}
		ready = time.Since(start)
		prefix = nil
		if attempt == 0 {
			s.mu.Lock()
			if p, ok := s.prefixes.get(t.MediaURL); ok && time.Since(p.at) < mediaPrefixTTL {
				prefix = &p.Prefix
			}
			s.mu.Unlock()
		}
		mediaClient := s.cdn
		if t.Classic {
			mediaClient = s.classicCDN
		}
		var status int
		body, status, err = stream.Open(ctx, mediaClient, t.MediaURL, id, prefix)
		if err == nil {
			break
		}
		if _, blocked := mediahttp.Cooldown(err); blocked || status == 0 || tm.Source != "cache" || attempt > 0 {
			fail(w, err)
			return
		}
		log.Printf("amhelper: song %s: cached media URL expired (HTTP %d); re-resolving", id, status)
		s.forgetTrack(req)
		req.master = ""
		if inv, ok := eng.(interface{ InvalidateM3U8(context.Context, string) }); ok {
			inv.InvalidateM3U8(ctx, id)
		}
	}
	defer body.Close()

	// Each independent decoder owns its own lazy resolution state. Only
	// in-process callers receive a seek capability, never HTTP clients.
	transform := func(ctx context.Context, out io.Writer, src io.Reader, flush func(), report func(ammp4.ALACRepairReport)) error {
		keys := slices.Clone(keys)
		alacRepairMode := ammp4.ALACRepairConceal
		if s.disableALACRepair {
			alacRepairMode = ammp4.ALACRepairNone
		}
		return ammp4.DecryptStream(ctx, src, out,
			func(desc int, fresh bool) (ammp4.SampleDecrypter, error) {
				i := desc - 1
				if i < 0 || i >= len(keys) {
					i = 0
				}
				if fresh || keys[i] == nil {
					if fresh {
						eng.InvalidateKey(t.Keys[i])
					}
					k, kerr := fetchKey(ctx, eng, id, t.Keys[i])
					if kerr != nil {
						if ctx.Err() == nil {
							s.recordKeyCooldown(id, kerr)
							if !fresh {
								s.markNeedsFullKeys(id)
								s.forgetTrack(req)
							}
						}
						return nil, kerr
					}
					keys[i] = k
				}
				return ammp4.NewFairPlayDecrypter(keys[i])
			},
			ammp4.StreamOptions{
				Mode:            ammp4.OutputRefragment,
				DurationSeconds: t.Seconds,
				Check:           ammp4.PlausibilityChecker(t.Codec),
				ALACRepair:      alacRepairMode,
				OnALACRepair:    report,
				OnFlush:         flush,
			})
	}
	var input io.Reader = body
	if pipe, ok := w.(*pipeResponseWriter); ok && !t.Classic && len(t.segments) > 1 {
		initLen := t.segments[0].Offset
		if initLen > 0 {
			media := stream.IndexedMedia{
				Client:   s.cdn,
				URL:      t.MediaURL,
				Segments: t.segments,
				Transform: func(ctx context.Context, w io.Writer, r io.Reader) error {
					return transform(ctx, w, r, func() {}, nil)
				},
			}
			if prefix != nil && initLen <= int64(len(prefix.Data)) {
				init := *prefix
				init.Data = init.Data[:initLen]
				media.Init = init
				input, pipe.index = media.Bind(ctx, body)
			} else {
				var bindErr error
				input, pipe.index, bindErr = media.BindPrefixed(ctx, body)
				if bindErr != nil {
					fail(w, bindErr)
					return
				}
			}
		}
	}
	w.Header().Set("Content-Type", "audio/mp4")
	w.Header().Set("X-Sample-Rate", strconv.Itoa(t.SampleRate))
	w.Header().Set("X-Bit-Depth", strconv.Itoa(t.BitDepth))
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	headers := time.Since(start)
	var firstAudio time.Duration
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
		if firstAudio == 0 && time.Since(start) > headers {
			firstAudio = time.Since(start)
		}
	}

	var alacReport ammp4.ALACRepairReport
	if t.Classic {
		_, err = classic.DecryptMP4Stream(
			ctx,
			body,
			w,
			map[string]classic.TrackKey{"audio": t.ClassicKey},
			classic.DecryptStreamOptions{OnFlush: flush},
		)
	} else {
		err = transform(ctx, w, input, flush, func(r ammp4.ALACRepairReport) { alacReport = r })
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("amhelper: song %s: %v", id, errtext.Media(err))
		}
		abortStream(w, err)
	}
	if err == nil {
		ms := func(d time.Duration) int64 { return d.Milliseconds() }
		if alacReport.DamagedEscapeFrames > 0 || alacReport.PatchedPackets > 0 {
			log.Printf("amhelper: song %s: %s; alac repair: concealed %d, patched %d, damaged %d/%d; keys %dms, headers %dms, first audio %dms, total %dms",
				id, t.describe(), alacReport.ConcealedEscapeFrames, alacReport.PatchedPackets, alacReport.DamagedEscapeFrames, alacReport.TotalPackets,
				ms(ready), ms(headers), ms(firstAudio), ms(time.Since(start)))
		} else {
			log.Printf("amhelper: song %s: %s; keys %dms, headers %dms, first audio %dms, total %dms",
				id, t.describe(), ms(ready), ms(headers), ms(firstAudio), ms(time.Since(start)))
		}
	}
}

func appleURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "apple.com" || strings.HasSuffix(host, ".apple.com")
}

func checkAppleCDNRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("amhelper: empty redirect target")
	}
	raw := req.URL.String()
	if hlssource.LegacyAsset(raw) {
		return errors.New("amhelper: redirect to legacy .m4p asset rejected")
	}
	if len(via) > 0 && via[0].URL != nil && appleURL(via[0].URL.String()) && !appleURL(raw) {
		return errors.New("amhelper: redirect left Apple CDN domain")
	}
	return nil
}

func checkAppleClassicCDNRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("amhelper: empty redirect target")
	}
	raw := req.URL.String()
	if len(via) > 0 && via[0].URL != nil && appleURL(via[0].URL.String()) && !appleURL(raw) {
		return errors.New("amhelper: redirect left Apple CDN domain")
	}
	return nil
}

func cdnClient(stand string) (*http.Client, error) {
	return cdnClientWithEdge(stand, nil)
}

func cdnClientWithEdge(stand string, edge *cdnhttp.EdgeTransport) (*http.Client, error) {
	if edge == nil {
		edge = cdnhttp.NewEdgeTransport(cdnhttp.EdgeTransportOptions{
			DialTimeout:           10 * time.Second,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
		})
	}
	if stand == "" {
		c := edge.Client()
		c.CheckRedirect = checkAppleCDNRedirect
		return c, nil
	}
	base, err := url.Parse(stand)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("amhelper: invalid Config.Apple URL %q", stand)
	}
	return &http.Client{
		Transport:     standInTransport{base: base, next: edge},
		CheckRedirect: checkAppleCDNRedirect,
	}, nil
}

type standInTransport struct {
	base *url.URL
	next http.RoundTripper
}

func (t standInTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if appleURL(r.URL.String()) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = t.base.Scheme, t.base.Host, ""
	}
	return t.next.RoundTrip(r)
}

func catalogID(id string) bool {
	if id == "" || len(id) > 20 {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Never turn a cooldown into a generic gateway error. The resolver could
// otherwise try the next rendition immediately against the same origin.
func replyCooldown(w http.ResponseWriter, err error) bool {
	e, ok := mediahttp.Cooldown(err)
	if !ok {
		return false
	}
	if e.RetryAfter > 0 {
		seconds := e.RetryAfter / time.Second
		if e.RetryAfter%time.Second != 0 {
			seconds++
		}
		w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
	}
	status := e.StatusCode
	if status != http.StatusTooManyRequests && (status < 500 || status > 599) {
		status = http.StatusBadGateway
	}
	reply(w, status, errorBody{"cooldown", "upstream requested a retry delay"})
	return true
}

// The in-process pipe can carry a typed error even after headers were sent.
// A TCP response must still be interrupted to prevent a truncated success.
func abortStream(w http.ResponseWriter, err error) {
	if e, blocked := mediahttp.Cooldown(err); blocked {
		if pipe, ok := w.(*pipeResponseWriter); ok {
			pipe.finish(e)
		}
	}
	panic(http.ErrAbortHandler)
}

func fail(w http.ResponseWriter, err error) {
	if replyCooldown(w, err) {
		return
	}
	switch {
	case errors.Is(err, errAccount), errors.Is(err, amcore.ErrAccountNotFound), errors.Is(err, amcore.ErrNoAccount):
		reply(w, http.StatusNotFound, errorBody{"account", strings.TrimPrefix(err.Error(), errAccount.Error()+": ")})
	case amcore.ErrorCategory(err) == amcore.ErrorCategorySignIn:
		reply(w, http.StatusUnauthorized, errorBody{"signIn", "account sign-in required"})
	case amcore.ErrorCategory(err) == amcore.ErrorCategorySetup:
		reply(w, http.StatusForbidden, errorBody{"setup", "account setup required"})
	case errors.Is(err, amcore.ErrRegionalUnavailable):
		reply(w, http.StatusNotFound, errorBody{"region", "unavailable in this storefront"})
	case err == hlssource.ErrLimit:
		reply(w, http.StatusNotFound, errorBody{"audioLimit", err.Error()})
	case err == hlssource.ErrMissing:
		reply(w, http.StatusNotFound, errorBody{"noAudio", err.Error()})
	default:
		reply(w, http.StatusBadGateway, errorBody{"failed", err.Error()})
	}
}

func reply(w http.ResponseWriter, status int, body any) {
	if failure, ok := body.(errorBody); ok {
		failure.Message = errtext.Message(failure.Message)
		body = failure
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
