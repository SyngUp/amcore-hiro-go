package hls

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

func TestResourceURL(t *testing.T) {
	t.Parallel()
	const pl = "https://mvod.itunes.apple.com/path/video.m3u8?accessKey=secret-token&v=1"

	// Same-origin URL without query inherits signed query.
	got := ResourceURL(pl, "https://mvod.itunes.apple.com/path/seg0.m4s")
	if got != "https://mvod.itunes.apple.com/path/seg0.m4s?accessKey=secret-token&v=1" {
		t.Fatalf("same-origin got %q", got)
	}
	// Same-origin URL with its own query keeps its own query.
	withQuery := "https://mvod.itunes.apple.com/path/seg0.m4s?custom=1"
	if got := ResourceURL(pl, withQuery); got != withQuery {
		t.Fatalf("existing query modified: %q", got)
	}
	// Same-origin URL with explicit empty query ("?") preserves ForceQuery and does NOT inherit playlist query.
	emptyQuery := "https://mvod.itunes.apple.com/path/seg0.m4s?"
	if got := ResourceURL(pl, emptyQuery); got != emptyQuery {
		t.Fatalf("explicit empty query modified: got %q, want %q", got, emptyQuery)
	}
	// Cross-origin URL NEVER receives the playlist's signed query.
	cross := "https://other.example.com/path/seg0.m4s"
	if got := ResourceURL(pl, cross); got != cross {
		t.Fatalf("cross-origin leaked query: %q", got)
	}
	// Scheme mismatch does not leak query.
	downgrade := "http://mvod.itunes.apple.com/path/seg0.m4s"
	if got := ResourceURL(pl, downgrade); got != downgrade {
		t.Fatalf("scheme downgrade leaked query: %q", got)
	}
}

func TestFetchAndStreamResourceRangeValidation(t *testing.T) {
	t.Parallel()
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	var lastHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHeader = r.Header.Get("X-Custom")
		switch r.URL.Path {
		case "/ok":
			if rng := r.Header.Get("Range"); rng != "" {
				spec := strings.TrimPrefix(rng, "bytes=")
				sStr, eStr, _ := strings.Cut(spec, "-")
				s, _ := strconv.Atoi(sStr)
				e, _ := strconv.Atoi(eStr)
				chunk := payload[s : e+1]
				w.Header().Set("Content-Range", "bytes "+sStr+"-"+eStr+"/"+strconv.Itoa(len(payload)))
				w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(chunk)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		case "/ignore-range-200":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/bad-content-range":
			w.Header().Set("Content-Range", "bytes 0-5/36")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:6])
		case "/short-range":
			w.Header().Set("Content-Range", "bytes 2-11/36")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[2:6]) // only 4 of 10 bytes
		case "/empty":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Full fetch with custom header.
	hdr := http.Header{"X-Custom": {"hello"}, "Range": {"bytes=0-1"}} // Range header must be stripped on full fetch
	got, err := FetchResourceWithOptions(t.Context(), srv.URL+"/ok", nil, ResourceOptions{
		HTTPClient: srv.Client(),
		Headers:    hdr,
	})
	if err != nil || !bytes.Equal(got, payload) || lastHeader != "hello" {
		t.Fatalf("full fetch got=%q err=%v header=%q", got, err, lastHeader)
	}

	// Strict Range fetch succeeds.
	part, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/ok", &ByteRange{Offset: 4, Length: 8, HasOffset: true})
	if err != nil || string(part) != "456789ab" {
		t.Fatalf("range fetch = %q, err=%v", part, err)
	}

	// Range request receiving HTTP 200 must fail (never silently accept 200).
	if _, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/ignore-range-200", &ByteRange{Offset: 0, Length: 6, HasOffset: true}); err == nil {
		t.Fatal("expected error when Range request received 200 OK")
	}

	// Mismatched Content-Range must fail.
	if _, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/bad-content-range", &ByteRange{Offset: 2, Length: 6, HasOffset: true}); err == nil {
		t.Fatal("expected error for mismatched Content-Range")
	}

	// Truncated Range body must fail.
	if _, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/short-range", &ByteRange{Offset: 2, Length: 10, HasOffset: true}); err == nil {
		t.Fatal("expected error for truncated Range read")
	}

	// Empty 200 response must fail.
	if _, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/empty", nil); err == nil {
		t.Fatal("expected error for empty 200 response")
	}

	// Non-nil zero-length ByteRange (e.g. ParseByteRange("0@4")) must fail without falling back to full GET.
	zeroBR, err := ParseByteRange("0@4")
	if err != nil {
		t.Fatalf("ParseByteRange(0@4): %v", err)
	}
	if _, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/ok", &zeroBR); err == nil {
		t.Fatal("expected error for non-nil zero-length ByteRange")
	}

	// MaxBytes cap enforced for both Range and full responses.
	if _, err := FetchResourceWithOptions(t.Context(), srv.URL+"/ok", nil, ResourceOptions{HTTPClient: srv.Client(), MaxBytes: 10}); !errors.Is(err, ErrVideoTooLarge) {
		t.Fatalf("full MaxBytes err = %v, want ErrVideoTooLarge", err)
	}
	if _, err := FetchResourceWithOptions(t.Context(), srv.URL+"/ok", &ByteRange{Offset: 0, Length: 12, HasOffset: true}, ResourceOptions{HTTPClient: srv.Client(), MaxBytes: 10}); !errors.Is(err, ErrVideoTooLarge) {
		t.Fatalf("range MaxBytes err = %v, want ErrVideoTooLarge", err)
	}
}

func TestFetchResourceRedactedHTTPErrorsDrainAndEOF(t *testing.T) {
	t.Parallel()

	const secret = "SECRET_HLS_ACCESS_KEY_888"
	var smallErrBytesServed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/429":
			w.Header().Set("Retry-After", "14")
			w.WriteHeader(http.StatusTooManyRequests)
			n, _ := w.Write(bytes.Repeat([]byte("x"), 4096))
			smallErrBytesServed.Add(int64(n))
		case "/403":
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("stale signature"))
		case "/range-200":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		case "/bad-cr":
			w.Header().Set("Content-Range", "bytes 0-5/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("012345"))
		case "/short-full":
			w.Header().Set("Content-Length", "20")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("short"))
		case "/short-range":
			w.Header().Set("Content-Range", "bytes 0-9/20")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("1234"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		case "/cl-mismatch-range":
			w.Header().Set("Content-Range", "bytes 0-9/20")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("1234"))
		case "/empty":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) Non-200 full fetch returns *HTTPStatusError, drains error body, redacts URL, and integrates with mediahttp.Cooldown.
	_, err := FetchResource(t.Context(), srv.Client(), srv.URL+"/429?accessKey="+secret, nil)
	var he *HTTPStatusError
	if !errors.As(err, &he) || he.StatusCode != http.StatusTooManyRequests || he.RetryAfter != 14*time.Second || he.RangeStart != -1 {
		t.Fatalf("429 err = %v (%+v)", err, he)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "accessKey") {
		t.Fatalf("429 error leaked signed URL: %v", err)
	}
	if st, ok := mediahttp.Cooldown(err); !ok || st.StatusCode != http.StatusTooManyRequests || st.RetryAfter != 14*time.Second {
		t.Fatalf("mediahttp.Cooldown = (%+v, %v), want 429 14s", st, ok)
	}
	if smallErrBytesServed.Load() != 4096 {
		t.Fatalf("expected 4096-byte error body drained, served=%d", smallErrBytesServed.Load())
	}

	// 2) Stale CDN 403 returns *HTTPStatusError without tripping AMP user-token rejection.
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/403?accessKey="+secret, nil)
	he = nil
	if !errors.As(err, &he) || he.StatusCode != http.StatusForbidden || he.RetryAfter != 5*time.Second {
		t.Fatalf("403 err = %v (%+v)", err, he)
	}
	if ampapi.IsUserTokenRejected(err) {
		t.Fatal("HLS CDN 403 must not trip ampapi.IsUserTokenRejected")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("403 error leaked signed URL: %v", err)
	}

	// 3) Range request receiving 200 returns *HTTPStatusError with byte range and redacts URL.
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/range-200?accessKey="+secret, &ByteRange{Offset: 10, Length: 20, HasOffset: true})
	he = nil
	if !errors.As(err, &he) || he.StatusCode != http.StatusOK || he.RangeStart != 10 || he.RangeEnd != 29 {
		t.Fatalf("range 200 err = %v (%+v)", err, he)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("range 200 error leaked signed URL: %v", err)
	}

	// 4) Incomplete full and Range reads wrap io.ErrUnexpectedEOF and redact URLs.
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/short-full?accessKey="+secret, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) {
		t.Fatalf("short-full err = %v, want io.ErrUnexpectedEOF without secret", err)
	}
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/short-range?accessKey="+secret, &ByteRange{Offset: 0, Length: 10, HasOffset: true})
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) {
		t.Fatalf("short-range err = %v, want io.ErrUnexpectedEOF without secret", err)
	}

	// 5) Bad Content-Range, Content-Length mismatch, and empty 200 errors also redact URLs.
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/bad-cr?accessKey="+secret, &ByteRange{Offset: 2, Length: 6, HasOffset: true})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("bad-cr err = %v", err)
	}
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/cl-mismatch-range?accessKey="+secret, &ByteRange{Offset: 0, Length: 10, HasOffset: true})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("cl-mismatch-range err = %v", err)
	}
	_, err = FetchResource(t.Context(), srv.Client(), srv.URL+"/empty?accessKey="+secret, nil)
	if !errors.Is(err, ErrEmptyResponse) || strings.Contains(err.Error(), secret) {
		t.Fatalf("empty err = %v", err)
	}
}

func TestFetchResourceStallTimeout(t *testing.T) {
	t.Parallel()

	const secret = "SECRET_STALL_TOKEN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall-body":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("head"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		case "/stall-headers":
			<-r.Context().Done()
		case "/trickle-ok":
			w.WriteHeader(http.StatusOK)
			f, _ := w.(http.Flusher)
			for range 6 {
				_, _ = w.Write([]byte("ok"))
				if f != nil {
					f.Flush()
				}
				time.Sleep(25 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()

	// Stalled body aborts with ErrVideoStalled and redacted URL.
	_, err := FetchResourceWithOptions(t.Context(), srv.URL+"/stall-body?accessKey="+secret, nil, ResourceOptions{
		HTTPClient:   srv.Client(),
		StallTimeout: 70 * time.Millisecond,
	})
	if !errors.Is(err, ErrVideoStalled) || strings.Contains(err.Error(), secret) {
		t.Fatalf("stall-body err = %v, want ErrVideoStalled without secret", err)
	}

	// Stalled headers also abort with ErrVideoStalled and redacted URL.
	_, err = FetchResourceWithOptions(t.Context(), srv.URL+"/stall-headers?accessKey="+secret, nil, ResourceOptions{
		HTTPClient:   srv.Client(),
		StallTimeout: 70 * time.Millisecond,
	})
	if !errors.Is(err, ErrVideoStalled) || strings.Contains(err.Error(), secret) {
		t.Fatalf("stall-headers err = %v, want ErrVideoStalled without secret", err)
	}

	// Active trickle slower overall than StallTimeout (150ms > 80ms) succeeds because reads reset the timer.
	got, err := FetchResourceWithOptions(t.Context(), srv.URL+"/trickle-ok?accessKey="+secret, nil, ResourceOptions{
		HTTPClient:   srv.Client(),
		StallTimeout: 80 * time.Millisecond,
	})
	if err != nil || string(got) != strings.Repeat("ok", 6) {
		t.Fatalf("trickle-ok = (%q, %v), want 12 bytes", got, err)
	}

	// Transport errors from hc.Do must redact signed query strings while preserving io.ErrUnexpectedEOF.
	eofClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}),
	}
	_, err = FetchResource(t.Context(), eofClient, "https://cdn.example.invalid/seg.m4s?accessKey="+secret, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) {
		t.Fatalf("transport error = %v, want io.ErrUnexpectedEOF without secret", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}
