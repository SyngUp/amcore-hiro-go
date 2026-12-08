package amhelper

import (
	"context"
	"errors"
	"io"
	"net/http"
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
