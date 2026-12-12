package amhelper

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// In-process clients can retain Retry-After even after receiving media bytes.
func TestCooldownAfterStreamingHeaders(t *testing.T) {
	c := &http.Client{Transport: NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "prefix")
		abortStream(w, ampapi.RequestError{StatusCode: 429, RetryAfter: time.Minute})
	}))}
	res, err := c.Get("http://" + InProcessHost + "/song")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	var e ampapi.RequestError
	if string(b) != "prefix" || !errors.As(err, &e) || e.StatusCode != 429 || e.RetryAfter != time.Minute {
		t.Fatalf("body %q: %v", b, err)
	}
}

func TestRangeRetriesRespectCooldown(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	p := &parallelRangeBody{url: srv.URL, client: srv.Client(), ctx: ctx}
	_, err := p.fetchChunk(0, 42)
	var e ampapi.RequestError
	if !errors.As(err, &e) || e.RetryAfter != time.Minute || calls.Load() != 1 {
		t.Fatalf("parallel: calls=%d, %v", calls.Load(), err)
	}
	b := &resumingBody{url: srv.URL, client: srv.Client(), ctx: ctx, body: http.NoBody, end: -1}
	err = b.resume(io.ErrUnexpectedEOF)
	if !errors.As(err, &e) || e.RetryAfter != time.Minute || calls.Load() != 2 {
		t.Fatalf("resume: calls=%d, %v", calls.Load(), err)
	}
}
