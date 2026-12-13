package amhelper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // Apple blobstore covers are often JPEG labelled PNG or vice versa
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

const (
	coverWidth = 600
	coverTime  = 3 * time.Minute
	coverMost  = 40 << 20
)

var (
	coverNamePattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f-]{27}$`)
	coverObjectPattern = regexp.MustCompile(`(?i)/([0-9a-f]{8}-[0-9a-f-]{27})/image\b`)
	safeCoverName      = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// BlobstoreCoverName extracts the stable lowercase UUID object name from an
// Apple blobstore cover URL (https://*.blobstore.apple.com/.../<uuid>/image).
// Returns ("", false) when rawURL is not a valid Apple blobstore cover link.
func BlobstoreCoverName(rawURL string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !isBlobstoreParsedURL(u) {
		return "", false
	}
	m := coverObjectPattern.FindStringSubmatch(u.Path)
	if len(m) != 2 {
		return "", false
	}
	name := strings.ToLower(m[1])
	if !coverNamePattern.MatchString(name) {
		return "", false
	}
	return name, true
}

func blobstoreURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && isBlobstoreParsedURL(u)
}

func isBlobstoreParsedURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	const suffix = ".blobstore.apple.com"
	return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
}

func validCoverName(name string) bool {
	return name != "" && safeCoverName.MatchString(name) && !strings.Contains(name, "..")
}

func coverFilePath(dir, name string) string {
	if coverNamePattern.MatchString(name) {
		return filepath.Join(dir, "cover-"+name+".jpg")
	}
	return filepath.Join(dir, name)
}

// serveCover uses the same handle for validation and HTTP range reads.
// Only a missing or empty file is repairable by a lazy download.
func serveCover(w http.ResponseWriter, r *http.Request, path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|coverOpenFlags, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, errors.New("cover: not a regular file")
	}
	if st.Size() == 0 {
		return false, nil
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
	return true, nil
}

type coverFlight struct {
	done chan struct{}
	err  error
}

type covers struct {
	dir     string
	http    *http.Client
	baseCtx context.Context

	mu       sync.Mutex
	sources  map[string]string
	inflight map[string]*coverFlight
}

func newCovers(baseCtx context.Context, dir string, hc *http.Client) *covers {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if hc == nil {
		hc = &http.Client{Timeout: coverTime}
	}
	return &covers{
		dir:      dir,
		http:     hc,
		baseCtx:  baseCtx,
		sources:  make(map[string]string),
		inflight: make(map[string]*coverFlight),
	}
}

func (c *covers) register(name, rawURL string) bool {
	name = strings.TrimSpace(name)
	rawURL = strings.TrimSpace(rawURL)
	if !validCoverName(name) || !blobstoreURL(rawURL) {
		return false
	}
	c.mu.Lock()
	c.sources[name] = rawURL
	c.mu.Unlock()
	return true
}

func (c *covers) registerMany(entries map[string]string) int {
	if len(entries) == 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	added := 0
	for name, rawURL := range entries {
		name = strings.TrimSpace(name)
		rawURL = strings.TrimSpace(rawURL)
		if !validCoverName(name) || !blobstoreURL(rawURL) {
			continue
		}
		c.sources[name] = rawURL
		added++
	}
	return added
}

func (c *covers) lookup(name string) (string, bool) {
	c.mu.Lock()
	rawURL, ok := c.sources[name]
	c.mu.Unlock()
	return rawURL, ok
}

func (c *covers) handlePost(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	switch {
	case c.dir == "":
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "no folder for covers"})
		return
	case !coverNamePattern.MatchString(name):
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a cover's name"})
		return
	case !blobstoreURL(body.URL):
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not one of Apple's blobstore links"})
		return
	}
	if err := c.keepOnce(r.Context(), name, body.URL, true); err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (c *covers) handleGet(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	switch {
	case c.dir == "":
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "no folder for covers"})
		return
	case !validCoverName(name):
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a cover's name"})
		return
	}
	dst := coverFilePath(c.dir, name)
	if ok, err := serveCover(w, r, dst); err != nil {
		fail(w, err)
		return
	} else if ok {
		return
	}

	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		rawURL, _ = c.lookup(name)
	}
	if rawURL == "" {
		http.NotFound(w, r)
		return
	}
	if !blobstoreURL(rawURL) {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not one of Apple's blobstore links"})
		return
	}
	if err := c.keepOnce(r.Context(), name, rawURL, false); err != nil {
		if r.Context().Err() != nil {
			return
		}
		fail(w, err)
		return
	}
	if ok, err := serveCover(w, r, dst); err != nil {
		fail(w, err)
	} else if !ok {
		http.NotFound(w, r)
	}
}

func (c *covers) keepOnce(ctx context.Context, name, link string, overwrite bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.dir == "" {
		return errors.New("no folder for covers")
	}
	dst := coverFilePath(c.dir, name)
	c.mu.Lock()
	if !overwrite {
		st, err := os.Stat(dst)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			c.mu.Unlock()
			return err
		}
		if err == nil {
			if !st.Mode().IsRegular() {
				c.mu.Unlock()
				return errors.New("cover: not a regular file")
			}
			if st.Size() > 0 {
				c.mu.Unlock()
				return nil
			}
		}
	}
	fl, exists := c.inflight[name]
	if !exists {
		fl = &coverFlight{done: make(chan struct{})}
		c.inflight[name] = fl
		go func() {
			// Detached from a single caller's cancellation so sibling waiters
			// still finish, while bounded by server shutdown and coverTime.
			dlCtx, cancel := context.WithTimeout(c.baseCtx, coverTime)
			fl.err = c.keep(dlCtx, dst, link)
			cancel()
			close(fl.done)
			c.mu.Lock()
			delete(c.inflight, name)
			c.mu.Unlock()
		}()
	}
	c.mu.Unlock()

	select {
	case <-fl.done:
		return fl.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *covers) keep(ctx context.Context, dst, link string) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return mediahttp.Failure(res)
	}
	img, _, err := image.Decode(io.LimitReader(res.Body, coverMost))
	if err != nil {
		return fmt.Errorf("cover: %w", err)
	}
	if img.Bounds().Dx() > coverWidth {
		img = shrinkImage(img, coverWidth)
	}
	f, err := os.CreateTemp(c.dir, ".cover-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 88}); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

// RegisterCover lazily registers an Apple blobstore URL under name for
// on-demand serving via GET <base>/cover/<name>. Returns false if name is
// unsafe or rawURL is not an Apple blobstore HTTPS URL.
func (s *Server) RegisterCover(name, rawURL string) bool {
	if s == nil || s.inner == nil || s.inner.covers == nil {
		return false
	}
	return s.inner.covers.register(name, rawURL)
}

// RegisterCovers lazily registers multiple name -> blobstore URL mappings for
// on-demand serving via GET <base>/cover/<name>, ignoring invalid entries and
// returning the number of valid entries registered.
func (s *Server) RegisterCovers(entries map[string]string) int {
	if s == nil || s.inner == nil || s.inner.covers == nil {
		return 0
	}
	return s.inner.covers.registerMany(entries)
}

// CoverURL returns the local cover endpoint URL for name.
func (s *Server) CoverURL(name string) string {
	if s == nil {
		return ""
	}
	return s.base + "/cover/" + name
}

// CoverHandler is a standalone lazy-fetching Apple blobstore cover proxy
// handler exposing GET /cover/{name} and POST /cover/{name}.
type CoverHandler struct {
	covers *covers
	mux    *http.ServeMux
	cancel context.CancelFunc
}

// NewCoverHandler constructs a standalone [CoverHandler] storing downscaled
// covers in cacheDir and fetching from Apple blobstore via hc (or a default
// http.Client when nil). Call [CoverHandler.Close] to cancel in-flight fetches.
func NewCoverHandler(cacheDir string, hc *http.Client) *CoverHandler {
	ctx, cancel := context.WithCancel(context.Background())
	c := newCovers(ctx, cacheDir, hc)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /cover/{name}", c.handleGet)
	mux.HandleFunc("POST /cover/{name}", c.handlePost)
	return &CoverHandler{covers: c, mux: mux, cancel: cancel}
}

// ServeHTTP dispatches cover requests to the underlying mux.
func (h *CoverHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// RegisterCover registers a validated blobstore URL for GET /cover/{name}.
func (h *CoverHandler) RegisterCover(name, rawURL string) bool {
	return h.covers.register(name, rawURL)
}

// RegisterCovers registers multiple validated blobstore URLs for GET /cover/{name}.
func (h *CoverHandler) RegisterCovers(entries map[string]string) int {
	return h.covers.registerMany(entries)
}

// Close cancels any in-flight background cover downloads.
func (h *CoverHandler) Close() error {
	h.cancel()
	return nil
}

// CoverServer is a lightweight standalone 127.0.0.1 HTTP server solely for
// lazily fetching, downscaling, and serving private Apple blobstore covers
// under a random 128-bit secret prefix. Callers that do not need a full
// [Server] (or that want a lazy cover-only listener) can start this on demand.
type CoverServer struct {
	srv     *http.Server
	handler http.Handler
	covers  *covers
	base    string
	secret  string
	port    int
	cancel  context.CancelFunc
}

// StartCoverServer binds a minimal cover-only HTTP server on 127.0.0.1:0 under
// a random secret prefix, caching downscaled covers in cacheDir.
func StartCoverServer(cacheDir string, hc *http.Client) (*CoverServer, error) {
	var secretBytes [16]byte
	if _, err := rand.Read(secretBytes[:]); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := newCovers(ctx, cacheDir, hc)
	secretHex := hex.EncodeToString(secretBytes[:])
	prefix := "/" + secretHex

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"/cover/{name}", c.handleGet)
	mux.HandleFunc("POST "+prefix+"/cover/{name}", c.handlePost)

	httpSrv := &http.Server{Handler: mux}
	go func() {
		if err := httpSrv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("amhelper: cover server: %v", err)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return &CoverServer{
		srv:     httpSrv,
		handler: mux,
		covers:  c,
		base:    "http://" + ln.Addr().String() + prefix,
		secret:  secretHex,
		port:    tcpAddr.Port,
		cancel:  cancel,
	}, nil
}

// BaseURL returns the secret-prefixed base URL: http://127.0.0.1:<port>/<secret>.
func (cs *CoverServer) BaseURL() string { return cs.base }

// CoverURL returns the full URL for fetching cover name: <base>/cover/<name>.
func (cs *CoverServer) CoverURL(name string) string { return cs.base + "/cover/" + name }

// Port returns the ephemeral localhost TCP port.
func (cs *CoverServer) Port() int { return cs.port }

// Secret returns the hex-encoded random URL secret.
func (cs *CoverServer) Secret() string { return cs.secret }

// Handler returns the underlying http.Handler.
func (cs *CoverServer) Handler() http.Handler { return cs.handler }

// RegisterCover registers a validated blobstore URL for lazy GET serving.
func (cs *CoverServer) RegisterCover(name, rawURL string) bool {
	return cs.covers.register(name, rawURL)
}

// RegisterCovers registers multiple validated blobstore URLs for lazy GET serving.
func (cs *CoverServer) RegisterCovers(entries map[string]string) int {
	return cs.covers.registerMany(entries)
}

// Close shuts down the HTTP listener and cancels any in-flight downloads.
func (cs *CoverServer) Close() error {
	cs.cancel()
	if cs.srv != nil {
		return cs.srv.Close()
	}
	return nil
}

// shrinkImage performs separable area-averaged downscaling to width pixels.
func shrinkImage(img image.Image, width int) image.Image {
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	height := max(1, (sh*width+sw/2)/sw)
	across := make([]float64, width*sh*3)
	xw := pixelSpans(sw, width)
	for y := range sh {
		for x, span := range xw {
			var r, g, bl float64
			for _, p := range span {
				cr, cg, cb, _ := img.At(b.Min.X+p.at, b.Min.Y+y).RGBA()
				r += float64(cr) * p.w
				g += float64(cg) * p.w
				bl += float64(cb) * p.w
			}
			i := (y*width + x) * 3
			across[i], across[i+1], across[i+2] = r, g, bl
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	yw := pixelSpans(sh, height)
	for y, span := range yw {
		for x := range width {
			var r, g, bl float64
			for _, p := range span {
				i := (p.at*width + x) * 3
				r += across[i] * p.w
				g += across[i+1] * p.w
				bl += across[i+2] * p.w
			}
			o := out.PixOffset(x, y)
			out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = clamp8(r), clamp8(g), clamp8(bl), 0xff
		}
	}
	return out
}

type pixelWeight struct {
	at int
	w  float64
}

func pixelSpans(from, n int) [][]pixelWeight {
	scale := float64(from) / float64(n)
	out := make([][]pixelWeight, n)
	for i := range n {
		lo, hi := float64(i)*scale, float64(i+1)*scale
		for p := int(lo); p < from && float64(p) < hi; p++ {
			w := min(hi, float64(p+1)) - max(lo, float64(p))
			if w > 0 {
				out[i] = append(out[i], pixelWeight{p, w / scale})
			}
		}
	}
	return out
}

func clamp8(v float64) uint8 {
	v = v/257 + 0.5
	if v > 255 {
		return 255
	}
	return uint8(v)
}
