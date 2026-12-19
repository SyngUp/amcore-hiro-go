package amhelper

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
)

// InProcessHost is the virtual hostname used by [StartInProcess] servers.
// Requests targeting this host are dispatched directly to the in-process
// http.Handler via [Server.RoundTripper] with no TCP loopback socket.
const InProcessHost = "amhelper.internal"

// StartInProcess initializes an amhelper server without binding a 127.0.0.1
// TCP listener. Callers reach its routes by sending HTTP requests with
// [Server.RoundTripper] (or an http.Client using it) against [Server.BaseURL].
func StartInProcess(cfg Config) (*Server, error) {
	return startServer(cfg, false)
}

// Handler returns the server's underlying http.Handler.
func (s *Server) Handler() http.Handler { return s.handler }

// RoundTripper returns an http.RoundTripper that invokes this server directly
// in-process when created with [StartInProcess] (and also works for TCP servers).
func (s *Server) RoundTripper() http.RoundTripper { return s.rt }

// WrapTransport returns an http.RoundTripper that dispatches requests whose
// host equals [InProcessHost] directly to this server's in-process handler via
// [Server.RoundTripper], and forwards all other requests to base (defaulting to
// [http.DefaultTransport] when base is nil).
func (s *Server) WrapTransport(base http.RoundTripper) http.RoundTripper {
	if s == nil {
		if base == nil {
			return http.DefaultTransport
		}
		return base
	}
	return &hostDispatchTransport{
		host: InProcessHost,
		rt:   s.rt,
		base: base,
	}
}

type hostDispatchTransport struct {
	host string
	rt   http.RoundTripper
	base http.RoundTripper
}

func (t *hostDispatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil && strings.EqualFold(req.URL.Hostname(), t.host) && t.rt != nil {
		return t.rt.RoundTrip(req)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// inProcessRoundTripper streams http.Handler responses directly over an io.Pipe
// without opening a loopback TCP connection. Closing resp.Body cancels the
// handler's request context so long-lived streams (e.g. live radio) stop cleanly.
type inProcessRoundTripper struct {
	handler http.Handler
}

// NewInProcessRoundTripper wraps h as an http.RoundTripper that invokes h
// directly in-process over an io.Pipe without opening a loopback TCP socket.
// Closing the returned response's Body cancels the handler's request context so
// long-lived streams stop cleanly.
func NewInProcessRoundTripper(h http.Handler) http.RoundTripper {
	return &inProcessRoundTripper{handler: h}
}

func newInProcessRoundTripper(h http.Handler) http.RoundTripper {
	return NewInProcessRoundTripper(h)
}

func (rt *inProcessRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("amhelper: nil request")
	}
	if rt.handler == nil {
		return nil, fmt.Errorf("amhelper: nil handler")
	}
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(req.Context())
	hreq := req.Clone(ctx)
	if hreq.URL != nil && hreq.RequestURI == "" {
		hreq.RequestURI = hreq.URL.RequestURI()
	}

	rw := &pipeResponseWriter{
		header: make(http.Header),
		pw:     pw,
		ready:  make(chan struct{}),
		isHead: hreq.Method == http.MethodHead,
	}

	stopCancel := context.AfterFunc(ctx, func() {
		err := ctx.Err()
		if err == nil {
			err = context.Canceled
		}
		_ = pw.CloseWithError(err)
	})

	go func() {
		defer func() {
			stopCancel()
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					rw.finish(io.ErrUnexpectedEOF)
				} else {
					rw.finish(fmt.Errorf("amhelper in-process panic: %v", rec))
				}
				return
			}
			if err := ctx.Err(); err != nil {
				rw.finish(err)
				return
			}
			rw.finish(nil)
		}()
		rt.handler.ServeHTTP(rw, hreq)
	}()

	select {
	case <-rw.ready:
	case <-ctx.Done():
		cancel()
		_ = pr.Close()
		return nil, ctx.Err()
	}

	statusCode := rw.statusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	hdr := rw.committedHeader
	contentLength := int64(-1)
	if cl := hdr.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n >= 0 {
			contentLength = n
		}
	}
	if rw.isHead {
		contentLength = 0
		_ = pr.Close()
	}

	body := &cancelOnCloseReader{
		ReadCloser: pr,
		cancel:     cancel,
		index:      rw.index,
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		StatusCode:    statusCode,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        hdr,
		Body:          body,
		ContentLength: contentLength,
		Request:       req,
	}, nil
}

type pipeResponseWriter struct {
	index           *stream.Index // set before WriteHeader, never serialized on the wire
	mu              sync.Mutex
	header          http.Header
	committedHeader http.Header
	statusCode      int
	wroteHeader     bool
	isHead          bool
	pw              *io.PipeWriter
	ready           chan struct{}
	readyOnce       sync.Once
}

func (w *pipeResponseWriter) Header() http.Header {
	return w.header
}

func (w *pipeResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.wroteHeader {
		w.mu.Unlock()
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	w.committedHeader = w.header.Clone()
	w.mu.Unlock()
	w.readyOnce.Do(func() { close(w.ready) })
}

func (w *pipeResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if !w.wroteHeader {
		if w.header.Get("Content-Type") == "" && len(p) > 0 {
			w.header.Set("Content-Type", http.DetectContentType(p))
		}
		w.wroteHeader = true
		w.statusCode = http.StatusOK
		w.committedHeader = w.header.Clone()
		w.mu.Unlock()
		w.readyOnce.Do(func() { close(w.ready) })
	} else {
		w.mu.Unlock()
	}
	if w.isHead {
		return len(p), nil
	}
	return w.pw.Write(p)
}

func (w *pipeResponseWriter) Flush() {
	w.WriteHeader(http.StatusOK)
}

func (w *pipeResponseWriter) finish(err error) {
	w.WriteHeader(http.StatusOK)
	if err != nil {
		_ = w.pw.CloseWithError(err)
		return
	}
	_ = w.pw.Close()
}

type cancelOnCloseReader struct {
	io.ReadCloser
	index  *stream.Index
	cancel context.CancelFunc
	once   sync.Once
}

func (r *cancelOnCloseReader) PlaybackIndex() *stream.Index { return r.index }

func (r *cancelOnCloseReader) Close() error {
	r.once.Do(r.cancel)
	return r.ReadCloser.Close()
}
