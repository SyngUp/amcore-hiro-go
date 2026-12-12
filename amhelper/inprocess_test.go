package amhelper

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStartInProcessNoTCPAndStreamingCancel(t *testing.T) {
	srv, err := StartInProcess(Config{Cache: t.TempDir()})
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	defer srv.Close()

	if srv.Port() != 0 {
		t.Fatalf("Port() = %d, want 0 (no TCP listener)", srv.Port())
	}
	if !strings.HasPrefix(srv.Base(), "http://"+InProcessHost+"/") {
		t.Fatalf("Base() = %q, want http://%s/...", srv.Base(), InProcessHost)
	}

	client := &http.Client{Transport: srv.RoundTripper()}
	resp, err := client.Get(srv.Base() + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", resp.StatusCode)
	}

	// Verify streaming chunks arrive before handler exits AND closing resp.Body
	// cancels the handler's request context immediately.
	cancelled := make(chan struct{})
	streaming := newInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("chunk1"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		close(cancelled)
	}))
	sClient := &http.Client{Transport: streaming}
	sResp, err := sClient.Get("http://" + InProcessHost + "/live")
	if err != nil {
		t.Fatalf("GET /live: %v", err)
	}
	buf := make([]byte, 6)
	if _, err := io.ReadFull(sResp.Body, buf); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if string(buf) != "chunk1" {
		t.Fatalf("first chunk = %q, want chunk1", string(buf))
	}
	_ = sResp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("closing streaming response body did not cancel handler context")
	}
}

func TestInProcessCancelReturnsErrorNotEOF(t *testing.T) {
	// Simulate a streaming handler (like /song/*.m4a) that writes one chunk and
	// exits cleanly when r.Context() is canceled. The caller must observe a
	// cancellation error rather than clean io.EOF so partial streams are never
	// mistaken for complete downloads and committed to disk caches.
	started := make(chan struct{})
	streaming := newInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		_, _ = w.Write([]byte("partial-fragment"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+InProcessHost+"/song/1.m4a", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	client := &http.Client{Transport: streaming}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	first := make([]byte, len("partial-fragment"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("ReadFull first chunk: %v", err)
	}
	<-started

	cancel()

	var buf [32]byte
	_, err = resp.Body.Read(buf[:])
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after cancel returned err = %v, want context.Canceled (never io.EOF)", err)
	}
}

func TestNewInProcessRoundTripperAndWrapTransport(t *testing.T) {
	// Exported NewInProcessRoundTripper handles custom handlers and nil guards.
	rt := NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Direct", "yes")
		_, _ = w.Write([]byte("hello-inprocess"))
	}))
	client := &http.Client{Transport: rt}
	resp, err := client.Get("http://" + InProcessHost + "/ping")
	if err != nil {
		t.Fatalf("GET /ping: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Direct") != "yes" || string(body) != "hello-inprocess" {
		t.Fatalf("unexpected response: status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Direct"), string(body))
	}
	if _, err := NewInProcessRoundTripper(nil).RoundTrip(httptest.NewRequest(http.MethodGet, "http://"+InProcessHost+"/", nil)); err == nil {
		t.Fatal("expected error for nil handler")
	}

	// Server.WrapTransport routes InProcessHost in-process and forwards external hosts to base.
	srv, err := StartInProcess(Config{Cache: t.TempDir()})
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	defer srv.Close()

	extHits := 0
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extHits++
		_, _ = w.Write([]byte("external-ok"))
	}))
	defer ext.Close()

	wrappedDefault := &http.Client{Transport: srv.WrapTransport(nil)}
	// Case-insensitive InProcessHost check.
	healthURL := strings.Replace(srv.Base()+"/health", InProcessHost, strings.ToUpper(InProcessHost), 1)
	hResp, err := wrappedDefault.Get(healthURL)
	if err != nil {
		t.Fatalf("wrapped GET /health: %v", err)
	}
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK {
		t.Fatalf("wrapped GET /health status = %d, want 200", hResp.StatusCode)
	}

	// Non-InProcessHost passes through to default transport (ext server).
	eResp, err := wrappedDefault.Get(ext.URL + "/item")
	if err != nil {
		t.Fatalf("wrapped GET external: %v", err)
	}
	eBody, _ := io.ReadAll(eResp.Body)
	_ = eResp.Body.Close()
	if string(eBody) != "external-ok" || extHits != 1 {
		t.Fatalf("external response = %q (hits=%d), want external-ok (1)", string(eBody), extHits)
	}

	// Custom base RoundTripper receives non-InProcessHost requests.
	baseCalled := false
	customBase := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		baseCalled = true
		return &http.Response{
			StatusCode: http.StatusTeapot,
			Body:       io.NopCloser(strings.NewReader("custom-base")),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})
	wrappedCustom := &http.Client{Transport: srv.WrapTransport(customBase)}
	cResp, err := wrappedCustom.Get("https://example.com/other")
	if err != nil {
		t.Fatalf("wrapped custom GET: %v", err)
	}
	_ = cResp.Body.Close()
	if !baseCalled || cResp.StatusCode != http.StatusTeapot {
		t.Fatalf("custom base called=%v status=%d, want true / 418", baseCalled, cResp.StatusCode)
	}

	// Nil Server.WrapTransport falls back gracefully.
	var nilSrv *Server
	if nilSrv.WrapTransport(nil) != http.DefaultTransport {
		t.Fatal("nil Server.WrapTransport(nil) should return http.DefaultTransport")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An aborted chunked response must be distinguishable from a complete song.
func TestInProcessAbortMatchesTruncatedHTTPStream(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "prefix")
		panic(http.ErrAbortHandler)
	}))}
	res, err := client.Get("http://" + InProcessHost + "/audio")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if string(b) != "prefix" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %q, %v", b, err)
	}
}
