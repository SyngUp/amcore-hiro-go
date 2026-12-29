package stream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

func TestRangeRetriesRespectCooldown(t *testing.T) {
	t.Parallel()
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
	if e, ok := mediahttp.Cooldown(err); !ok || e.StatusCode != 429 || e.RetryAfter != time.Minute || calls.Load() != 1 {
		t.Fatalf("parallel: calls=%d, %v", calls.Load(), err)
	}
	b := &resumingBody{url: srv.URL, client: srv.Client(), ctx: ctx, body: http.NoBody, end: -1}
	err = b.resume(io.ErrUnexpectedEOF)
	if e, ok := mediahttp.Cooldown(err); !ok || e.StatusCode != 429 || e.RetryAfter != time.Minute || calls.Load() != 2 {
		t.Fatalf("resume: calls=%d, %v", calls.Load(), err)
	}
}
