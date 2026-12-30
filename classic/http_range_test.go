package classic

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type httpRangeRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn httpRangeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

type statusClassification interface {
	HTTPStatus() int
	RetryDelay() time.Duration
	Cooldown() bool
	Retryable() bool
}

func TestHTTPRangeSourceValidAndValidation(t *testing.T) {
	t.Parallel()

	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	var gotRange atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		gotRange.Store(rng)
		spec := strings.TrimPrefix(rng, "bytes=")
		sStr, eStr, _ := strings.Cut(spec, "-")
		s, _ := strconv.Atoi(sStr)
		e, _ := strconv.Atoi(eStr)
		chunk := payload[s : e+1]
		w.Header().Set("Content-Range", "bytes "+sStr+"-"+eStr+"/"+strconv.Itoa(len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
	}))
	defer srv.Close()

	src := HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/track.m4p?accessKey=secret-valid"}
	got, err := src.ReadRange(t.Context(), 4, 8)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if string(got) != "456789ab" {
		t.Fatalf("ReadRange = %q, want %q", got, "456789ab")
	}
	if hdr, _ := gotRange.Load().(string); hdr != "bytes=4-11" {
		t.Fatalf("Range header = %q, want %q", hdr, "bytes=4-11")
	}

	// Nil ctx defaults to context.Background(), and nil Client defaults to http.DefaultClient.
	// On js/wasm, http.DefaultClient uses browser/Node Fetch rather than Go's fake net listener.
	if runtime.GOOS != "js" {
		defaultSrc := HTTPRangeSource{URL: srv.URL + "/track.m4p"}
		got, err = defaultSrc.ReadRange(nil, 0, 4) //nolint:staticcheck // explicitly testing nil context handling
		if err != nil || string(got) != "0123" {
			t.Fatalf("ReadRange(nil ctx, nil Client) = (%q, %v), want (%q, nil)", got, err, "0123")
		}
	} else {
		got, err = src.ReadRange(nil, 0, 4) //nolint:staticcheck // explicitly testing nil context handling
		if err != nil || string(got) != "0123" {
			t.Fatalf("ReadRange(nil ctx) = (%q, %v), want (%q, nil)", got, err, "0123")
		}
	}

	// Length 0 returns nil, nil without error.
	if b, err := src.ReadRange(t.Context(), 10, 0); err != nil || b != nil {
		t.Fatalf("ReadRange(len=0) = (%v, %v), want (nil, nil)", b, err)
	}

	// Canceled context returns immediately.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := src.ReadRange(canceledCtx, 0, 4); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", err)
	}

	// Invalid offset/length/overflow rejected.
	for _, tc := range []struct {
		name           string
		offset, length int64
	}{
		{name: "negative offset", offset: -1, length: 4},
		{name: "negative length", offset: 0, length: -1},
		{name: "overflow", offset: math.MaxInt64 - 3, length: 4},
	} {
		if _, err := src.ReadRange(t.Context(), tc.offset, tc.length); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	// Empty/whitespace URL rejected.
	if _, err := (HTTPRangeSource{Client: srv.Client(), URL: "   "}).ReadRange(t.Context(), 0, 4); err == nil {
		t.Fatal("expected error for blank URL")
	}

	// Malformed URL error redacts signed query.
	const secret = "SECRET_BAD_URL_TOKEN"
	_, err = (HTTPRangeSource{Client: srv.Client(), URL: "https://cdn.example.invalid/a.m4p?accessKey=" + secret + "\x7f"}).ReadRange(t.Context(), 0, 4)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("malformed URL err = %v, want redacted error", err)
	}
}

func TestHTTPRangeSourceNativeAndJSContentRangeModes(t *testing.T) {
	t.Parallel()

	const secret = "SECRET_CLASSIC_CR_TOKEN"
	var mismatchDrained atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing-cr-exact":
			w.Header().Set("Content-Length", "8")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("456789ab"))
		case "/mismatch-cr":
			w.Header().Set("Content-Range", "bytes 0-7/36")
			w.Header().Set("Content-Length", "8")
			w.WriteHeader(http.StatusPartialContent)
			n, _ := w.Write([]byte("01234567"))
			mismatchDrained.Add(int64(n))
		case "/cl-mismatch":
			w.Header().Set("Content-Range", "bytes 4-11/36")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("4567"))
		case "/missing-cr-short":
			// Chunked response (ContentLength == -1) with no Content-Range and fewer bytes than requested.
			w.WriteHeader(http.StatusPartialContent)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte("4567"))
		case "/missing-cr-oversized":
			// Chunked response (ContentLength == -1) with no Content-Range and more bytes than requested.
			w.WriteHeader(http.StatusPartialContent)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte("456789abcdef"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Native mode (allowHiddenCR=false) rejects missing Content-Range.
	sMissing := HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/missing-cr-exact?accessKey=" + secret}
	if _, err := sMissing.readRange(t.Context(), 4, 8, false); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("native missing Content-Range err = %v, want redacted error", err)
	}

	// Native mode rejects mismatched Content-Range and drains body.
	sMismatch := HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/mismatch-cr?accessKey=" + secret}
	if _, err := sMismatch.readRange(t.Context(), 4, 8, false); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("native mismatched Content-Range err = %v, want redacted error", err)
	}
	if mismatchDrained.Load() != 8 {
		t.Fatalf("mismatch body drained = %d, want 8", mismatchDrained.Load())
	}

	// Native mode rejects Content-Length mismatch.
	sCL := HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/cl-mismatch?accessKey=" + secret}
	if _, err := sCL.readRange(t.Context(), 4, 8, false); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("native Content-Length mismatch err = %v, want redacted error", err)
	}

	// JS mode (allowHiddenCR=true) allows missing Content-Range on 206 with exact length.
	got, err := sMissing.readRange(t.Context(), 4, 8, true)
	if err != nil || string(got) != "456789ab" {
		t.Fatalf("js missing Content-Range = (%q, %v), want (%q, nil)", got, err, "456789ab")
	}

	// JS mode STILL rejects mismatched Content-Range when present.
	if _, err := sMismatch.readRange(t.Context(), 4, 8, true); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("js mismatched Content-Range err = %v, want redacted error", err)
	}

	// JS mode STILL rejects short body with io.ErrUnexpectedEOF.
	sShort := HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/missing-cr-short?accessKey=" + secret}
	if _, err := sShort.readRange(t.Context(), 4, 8, true); !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) {
		t.Fatalf("js short body err = %v, want io.ErrUnexpectedEOF without secret", err)
	}

	// JS mode STILL rejects oversized body.
	sOver := HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/missing-cr-oversized?accessKey=" + secret}
	if _, err := sOver.readRange(t.Context(), 4, 8, true); err == nil || !strings.Contains(err.Error(), "exceeded") || strings.Contains(err.Error(), secret) {
		t.Fatalf("js oversized body err = %v, want redacted exceeded error", err)
	}
}

func TestHTTPRangeSourceNon206StatusErrorsDrainAndClassification(t *testing.T) {
	t.Parallel()

	const secret = "SECRET_CLASSIC_STATUS_KEY"
	var body200Drained atomic.Int64
	var body429Drained atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/200":
			w.WriteHeader(http.StatusOK)
			n, _ := w.Write(bytes.Repeat([]byte("a"), 4096))
			body200Drained.Add(int64(n))
		case "/403":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("expired signed url"))
		case "/403-ra":
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusForbidden)
		case "/408":
			w.WriteHeader(http.StatusRequestTimeout)
		case "/429":
			w.Header().Set("Retry-After", "14")
			w.WriteHeader(http.StatusTooManyRequests)
			n, _ := w.Write(bytes.Repeat([]byte("x"), 4096))
			body429Drained.Add(int64(n))
		case "/429-no-ra":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/503":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cases := []struct {
		name      string
		path      string
		offset    int64
		length    int64
		status    int
		retry     time.Duration
		cooldown  bool
		retryable bool
	}{
		{name: "200 at offset 0 rejected", path: "/200", offset: 0, length: 16, status: http.StatusOK, retry: 0, cooldown: false, retryable: false},
		{name: "403 forbidden", path: "/403", offset: 8, length: 16, status: http.StatusForbidden, retry: 0, cooldown: false, retryable: false},
		{name: "403 with Retry-After", path: "/403-ra", offset: 8, length: 16, status: http.StatusForbidden, retry: 5 * time.Second, cooldown: true, retryable: false},
		{name: "408 timeout", path: "/408", offset: 8, length: 16, status: http.StatusRequestTimeout, retry: 0, cooldown: false, retryable: true},
		{name: "429 with Retry-After", path: "/429", offset: 0, length: 16, status: http.StatusTooManyRequests, retry: 14 * time.Second, cooldown: true, retryable: true},
		{name: "429 without Retry-After", path: "/429-no-ra", offset: 0, length: 16, status: http.StatusTooManyRequests, retry: 0, cooldown: true, retryable: true},
		{name: "503 unavailable", path: "/503", offset: 16, length: 32, status: http.StatusServiceUnavailable, retry: 0, cooldown: false, retryable: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := HTTPRangeSource{
				Client: srv.Client(),
				URL:    srv.URL + tc.path + "?accessKey=" + secret,
			}
			_, err := src.ReadRange(t.Context(), tc.offset, tc.length)
			if err == nil {
				t.Fatalf("expected error for %s", tc.path)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "accessKey") {
				t.Fatalf("error leaked signed URL: %v", err)
			}
			var sc statusClassification
			if !errors.As(err, &sc) {
				t.Fatalf("error %T (%v) does not implement statusClassification", err, err)
			}
			if sc.HTTPStatus() != tc.status || sc.RetryDelay() != tc.retry || sc.Cooldown() != tc.cooldown || sc.Retryable() != tc.retryable {
				t.Fatalf("status=%d retry=%v cooldown=%v retryable=%v, want status=%d retry=%v cooldown=%v retryable=%v",
					sc.HTTPStatus(), sc.RetryDelay(), sc.Cooldown(), sc.Retryable(),
					tc.status, tc.retry, tc.cooldown, tc.retryable)
			}
		})
	}

	if body200Drained.Load() != 4096 {
		t.Fatalf("expected 4096-byte 200 body drained, got %d", body200Drained.Load())
	}
	if body429Drained.Load() != 4096 {
		t.Fatalf("expected 4096-byte 429 body drained, got %d", body429Drained.Load())
	}
}

func TestHTTPRangeSourceBodySizeAndTransportRedaction(t *testing.T) {
	t.Parallel()

	const secret = "SECRET_CLASSIC_BODY_KEY"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short-chunked":
			w.Header().Set("Content-Range", "bytes 0-9/20")
			w.WriteHeader(http.StatusPartialContent)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte("1234"))
		case "/short-cl":
			w.Header().Set("Content-Range", "bytes 0-9/20")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("1234"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		case "/oversized-chunked":
			w.Header().Set("Content-Range", "bytes 0-9/20")
			w.WriteHeader(http.StatusPartialContent)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte("0123456789EXTRA"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Short chunked body wraps io.ErrUnexpectedEOF and redacts URL.
	_, err := (HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/short-chunked?accessKey=" + secret}).ReadRange(t.Context(), 0, 10)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) {
		t.Fatalf("short-chunked err = %v, want io.ErrUnexpectedEOF without secret", err)
	}

	// Abruptly truncated body with declared Content-Length wraps io.ErrUnexpectedEOF and redacts URL.
	_, err = (HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/short-cl?accessKey=" + secret}).ReadRange(t.Context(), 0, 10)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) {
		t.Fatalf("short-cl err = %v, want io.ErrUnexpectedEOF without secret", err)
	}

	// Oversized body fails and redacts URL.
	_, err = (HTTPRangeSource{Client: srv.Client(), URL: srv.URL + "/oversized-chunked?accessKey=" + secret}).ReadRange(t.Context(), 0, 10)
	if err == nil || !strings.Contains(err.Error(), "exceeded") || strings.Contains(err.Error(), secret) {
		t.Fatalf("oversized-chunked err = %v, want redacted exceeded error", err)
	}

	// Client.Do transport error redacts signed URL while preserving *url.Error and underlying cause.
	sentinel := errors.New("connection reset by peer")
	transportClient := &http.Client{
		Transport: httpRangeRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, sentinel
		}),
	}
	_, err = (HTTPRangeSource{
		Client: transportClient,
		URL:    "https://aod-ssl.itunes.apple.com/track.m4p?accessKey=" + secret,
	}).ReadRange(t.Context(), 0, 16)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "accessKey") {
		t.Fatalf("transport error leaked signed URL: %v", err)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("transport error lost underlying cause: %v", err)
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("transport error lost *url.Error unwrap chain: %v", err)
	}
}
