package cdnhttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchCoverHedgeWinsOverSlowPrimary(t *testing.T) {
	t.Parallel()

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			// Slow primary stalls until canceled.
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("FAST-HEDGE-JPG"))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var events []CoverEvent
	ctx := WithCoverProgressHook(context.Background(), func(ev CoverEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	edge := NewEdgeTransport(EdgeTransportOptions{})
	data, ct, err := FetchCover(ctx, edge, []string{srv.URL + "/5000x5000.jpg"}, CoverFetchOptions{
		TotalBudget:    2 * time.Second,
		AttemptTimeout: 1 * time.Second,
		StallTimeout:   500 * time.Millisecond,
		HedgeDelay:     40 * time.Millisecond,
		Size:           "5000x5000",
	})
	if err != nil {
		t.Fatalf("FetchCover: %v", err)
	}
	if string(data) != "FAST-HEDGE-JPG" || ct != "image/jpeg" {
		t.Fatalf("got (%q, %q), want (FAST-HEDGE-JPG, image/jpeg)", data, ct)
	}
	mu.Lock()
	defer mu.Unlock()
	sawHedge := false
	for _, ev := range events {
		if ev.Kind == CoverEventHedge {
			sawHedge = true
		}
	}
	if !sawHedge {
		t.Fatalf("expected CoverEventHedge, got %+v", events)
	}
}

func TestFetchCoverStallTriggersRetryAndDoesNotDowngrade(t *testing.T) {
	t.Parallel()

	var smallHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/600x600.jpg" {
			smallHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("DOWNGRADED"))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	var mu sync.Mutex
	var kinds []CoverEventKind
	ctx := WithCoverProgressHook(context.Background(), func(ev CoverEvent) {
		mu.Lock()
		kinds = append(kinds, ev.Kind)
		mu.Unlock()
	})

	edge := NewEdgeTransport(EdgeTransportOptions{})
	_, _, err := FetchCover(ctx, edge, []string{
		srv.URL + "/5000x5000.jpg",
		srv.URL + "/600x600.jpg",
	}, CoverFetchOptions{
		TotalBudget:    400 * time.Millisecond,
		AttemptTimeout: 250 * time.Millisecond,
		StallTimeout:   80 * time.Millisecond,
		HedgeDelay:     50 * time.Millisecond,
		Size:           "5000x5000",
	})
	if !errors.Is(err, ErrCoverTimeout) {
		t.Fatalf("expected ErrCoverTimeout, got %v", err)
	}
	var nonRetryable interface{ NonRetryable() bool }
	if !errors.As(err, &nonRetryable) || !nonRetryable.NonRetryable() {
		t.Fatalf("expected ErrCoverTimeout to be NonRetryable")
	}
	if smallHits.Load() != 0 {
		t.Fatalf("FetchCover silently downgraded to smaller candidate (%d hits)", smallHits.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	hasTimeout := false
	for _, k := range kinds {
		if k == CoverEventTimeout {
			hasTimeout = true
		}
	}
	if !hasTimeout {
		t.Fatalf("expected CoverEventTimeout in %v", kinds)
	}
}

func TestFetchCover5xxNeverDowngradesResolution(t *testing.T) {
	t.Parallel()

	var bigHits, smallHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/5000x5000.jpg" {
			bigHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		smallHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("SMALL"))
	}))
	defer srv.Close()

	edge := NewEdgeTransport(EdgeTransportOptions{})
	_, _, err := FetchCover(context.Background(), edge, []string{
		srv.URL + "/5000x5000.jpg",
		srv.URL + "/600x600.jpg",
	}, CoverFetchOptions{
		TotalBudget:    2 * time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		StallTimeout:   200 * time.Millisecond,
		HedgeDelay:     200 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected 503 failure, got nil")
	}
	if smallHits.Load() != 0 {
		t.Fatalf("5xx must never downgrade to smaller candidate URL (got %d hits)", smallHits.Load())
	}
	if bigHits.Load() < 2 {
		t.Fatalf("expected primary + 1 fresh-edge retry on 5xx, got %d hits", bigHits.Load())
	}
}

func TestFetchCover4xxFallbackRequiresBothHedgeEdges(t *testing.T) {
	t.Parallel()

	// Case 1: Confirmed 404 before hedge -> falls back to candidate 2.
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/5000x5000.jpg" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("PNG-3000"))
	}))
	defer srv1.Close()

	edge := NewEdgeTransport(EdgeTransportOptions{})
	data, ct, err := FetchCover(context.Background(), edge, []string{
		srv1.URL + "/5000x5000.jpg",
		srv1.URL + "/3000x3000.jpg",
	}, CoverFetchOptions{
		TotalBudget:    2 * time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		HedgeDelay:     200 * time.Millisecond,
	})
	if err != nil || !bytes.Equal(data, []byte("PNG-3000")) || ct != "image/png" {
		t.Fatalf("404 fallback = (%q, %q, %v), want (PNG-3000, image/png, nil)", data, ct, err)
	}

	// Case 2: Primary delayed then 503, hedge returns 404 -> NOT both 4xx -> must NOT downgrade!
	var hits5k, hits3k atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3000x3000.jpg" {
			hits3k.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("DOWNGRADED"))
			return
		}
		n := hits5k.Add(1)
		switch n {
		case 1:
			time.Sleep(80 * time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv2.Close()

	_, _, err = FetchCover(context.Background(), edge, []string{
		srv2.URL + "/5000x5000.jpg",
		srv2.URL + "/3000x3000.jpg",
	}, CoverFetchOptions{
		TotalBudget:    2 * time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		HedgeDelay:     30 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected error when hedge edges disagreed (503 + 404)")
	}
	if hits3k.Load() != 0 {
		t.Fatalf("single-edge 404 + peer 503 must not downgrade to 3000x3000 (hits=%d)", hits3k.Load())
	}

	// Case 3: Both hedged edges return 404 -> falls back to 3000x3000.
	var bothHits atomic.Int32
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3000x3000.jpg" {
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("FALLBACK-OK"))
			return
		}
		if bothHits.Add(1) == 1 {
			time.Sleep(60 * time.Millisecond)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv3.Close()

	data, _, err = FetchCover(context.Background(), edge, []string{
		srv3.URL + "/5000x5000.jpg",
		srv3.URL + "/3000x3000.jpg",
	}, CoverFetchOptions{
		TotalBudget:    2 * time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		HedgeDelay:     25 * time.Millisecond,
	})
	if err != nil || string(data) != "FALLBACK-OK" {
		t.Fatalf("both-404 fallback = (%q, %v), want (FALLBACK-OK, nil)", data, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type countingReadCloser struct {
	r     io.Reader
	reads atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.reads.Add(int64(n))
	return n, err
}

func (c *countingReadCloser) Close() error { return nil }

func TestFetchCoverTooLargeFastFailsAndFallsBack(t *testing.T) {
	t.Parallel()

	t.Run("content-length fast-fail skips body read, avoids retry, falls back", func(t *testing.T) {
		t.Parallel()
		var origHits, fallbackHits atomic.Int32
		origBody := &countingReadCloser{r: bytes.NewReader(make([]byte, 4096))}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/0x0ss.png":
					origHits.Add(1)
					hdr := make(http.Header)
					hdr.Set("Content-Type", "image/png")
					hdr.Set("Content-Length", strconv.Itoa(100*1024*1024))
					return &http.Response{
						StatusCode:    http.StatusOK,
						Status:        "200 OK",
						Header:        hdr,
						ContentLength: 100 * 1024 * 1024,
						Body:          origBody,
						Request:       r,
					}, nil
				case "/5000x5000bb.png":
					fallbackHits.Add(1)
					return &http.Response{
						StatusCode:    http.StatusOK,
						Status:        "200 OK",
						Header:        http.Header{"Content-Type": []string{"image/png"}},
						ContentLength: int64(len("PNG-5000")),
						Body:          io.NopCloser(strings.NewReader("PNG-5000")),
						Request:       r,
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Status:     "404 Not Found",
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    r,
					}, nil
				}
			}),
		}

		data, ct, err := FetchCover(context.Background(), nil, []string{
			"https://example.invalid/0x0ss.png",
			"https://example.invalid/5000x5000bb.png",
		}, CoverFetchOptions{
			MaxBytes:       1024,
			HTTPClient:     client,
			TotalBudget:    2 * time.Second,
			AttemptTimeout: 500 * time.Millisecond,
		})
		if err != nil || string(data) != "PNG-5000" || ct != "image/png" {
			t.Fatalf("FetchCover() = (%q, %q, %v), want (PNG-5000, image/png, nil)", data, ct, err)
		}
		if origHits.Load() != 1 {
			t.Fatalf("oversized original URL hit %d times, want 1 (no retries)", origHits.Load())
		}
		if origBody.reads.Load() != 0 {
			t.Fatalf("read %d body bytes after oversized Content-Length, want 0", origBody.reads.Load())
		}
		if fallbackHits.Load() != 1 {
			t.Fatalf("fallback URL hit %d times, want 1", fallbackHits.Load())
		}
	})

	t.Run("chunked oversized body avoids retry and falls back", func(t *testing.T) {
		t.Parallel()
		var origHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/0x0ss.png" {
				origHits.Add(1)
				w.Header().Set("Content-Type", "image/png")
				fl, _ := w.(http.Flusher)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte("A"), 2048))
				if fl != nil {
					fl.Flush()
				}
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("SMALL-OK"))
		}))
		defer srv.Close()

		data, _, err := FetchCover(context.Background(), nil, []string{
			srv.URL + "/0x0ss.png",
			srv.URL + "/5000x5000bb.png",
		}, CoverFetchOptions{
			MaxBytes:       512,
			HTTPClient:     srv.Client(),
			TotalBudget:    2 * time.Second,
			AttemptTimeout: 500 * time.Millisecond,
		})
		if err != nil || string(data) != "SMALL-OK" {
			t.Fatalf("chunked fallback = (%q, %v), want (SMALL-OK, nil)", data, err)
		}
		if origHits.Load() != 1 {
			t.Fatalf("chunked oversized URL hit %d times, want 1 (no retries)", origHits.Load())
		}
	})

	t.Run("all oversized returns non-retryable ErrCoverTooLarge without retries", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hits.Add(1)
				return &http.Response{
					StatusCode:    http.StatusOK,
					Status:        "200 OK",
					Header:        http.Header{"Content-Type": []string{"image/png"}},
					ContentLength: 4096,
					Body:          io.NopCloser(bytes.NewReader(make([]byte, 4096))),
					Request:       r,
				}, nil
			}),
		}

		_, _, err := FetchCover(context.Background(), nil, []string{
			"https://example.invalid/0x0ss.png",
		}, CoverFetchOptions{
			MaxBytes:       1024,
			HTTPClient:     client,
			TotalBudget:    2 * time.Second,
			AttemptTimeout: 500 * time.Millisecond,
		})
		if !errors.Is(err, ErrCoverTooLarge) {
			t.Fatalf("err = %v, want errors.Is(_, ErrCoverTooLarge)", err)
		}
		var nonRetry interface{ NonRetryable() bool }
		if !errors.As(err, &nonRetry) || !nonRetry.NonRetryable() {
			t.Fatalf("err %T (%v) must implement NonRetryable() == true", err, err)
		}
		if hits.Load() != 1 {
			t.Fatalf("single oversized URL hit %d times, want 1", hits.Load())
		}
	})
}
