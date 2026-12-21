package hls

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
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
