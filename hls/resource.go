package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/httprange"
)

// ErrEmptyResponse reports an HTTP 200 resource fetch whose body contained 0 bytes.
var ErrEmptyResponse = errors.New("hls: empty response")

// ResourceURL copies the signed query string (such as Apple's CDN accessKey)
// from a variant or rendition playlist URL onto a same-origin init or media
// segment URL when RFC 3986 relative resolution left it without a query.
// Cross-origin URLs are never modified so auth tokens are never leaked.
func ResourceURL(playlistURL, resourceURL string) string {
	bu, err := url.Parse(playlistURL)
	if err != nil || bu.RawQuery == "" {
		return resourceURL
	}
	tu, err := url.Parse(resourceURL)
	if err != nil || tu.RawQuery != "" || tu.ForceQuery {
		return resourceURL
	}
	if strings.EqualFold(bu.Scheme, tu.Scheme) && strings.EqualFold(bu.Host, tu.Host) {
		tu.RawQuery = bu.RawQuery
		return tu.String()
	}
	return resourceURL
}

// ResourceOptions configures [FetchResourceWithOptions] and [StreamResourceWithOptions].
type ResourceOptions struct {
	// HTTPClient performs the request. Defaults to http.DefaultClient when nil.
	HTTPClient *http.Client
	// Headers are copied onto the outbound request (except Range, which is
	// controlled by the ByteRange parameter).
	Headers http.Header
	// MaxBytes caps response payload size when > 0.
	MaxBytes int64
	// StallTimeout aborts a transfer with [ErrVideoStalled] if no data arrives
	// for this duration. Non-positive values disable the stall watchdog.
	StallTimeout time.Duration
}

// FetchResource fetches rawURL (optionally a strict byte range) into memory,
// validating HTTP status, 206 Content-Range, Content-Length, and non-empty reads.
func FetchResource(ctx context.Context, hc *http.Client, rawURL string, br *ByteRange) ([]byte, error) {
	return FetchResourceWithOptions(ctx, rawURL, br, ResourceOptions{HTTPClient: hc})
}

// FetchResourceWithOptions fetches rawURL into memory with custom headers and
// optional byte-size limit.
func FetchResourceWithOptions(ctx context.Context, rawURL string, br *ByteRange, opts ResourceOptions) ([]byte, error) {
	var buf bytes.Buffer
	if err := StreamResourceWithOptions(ctx, rawURL, br, &buf, opts); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// StreamResource streams rawURL (optionally a strict byte range) into dst,
// validating HTTP 206 Content-Range, Content-Length, and exact byte counts.
func StreamResource(ctx context.Context, hc *http.Client, rawURL string, br *ByteRange, dst io.Writer) error {
	return StreamResourceWithOptions(ctx, rawURL, br, dst, ResourceOptions{HTTPClient: hc})
}

// StreamResourceWithOptions streams rawURL into dst with strict Range and size
// verification. Ranged requests strictly require HTTP 206 Partial Content and
// an exact byte count (tolerating hidden Content-Range headers under js/wasm
// cross-origin Fetch while still rejecting HTTP 200 or length mismatches).
func StreamResourceWithOptions(ctx context.Context, rawURL string, br *ByteRange, dst io.Writer, opts ResourceOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if dst == nil {
		return errors.New("hls: nil destination writer")
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("hls: empty resource URL")
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	isRange := br != nil
	if isRange {
		if br.Length <= 0 || br.Offset < 0 || br.Offset > math.MaxInt64-br.Length {
			return fmt.Errorf("hls: invalid byte range (%d+%d)", br.Offset, br.Length)
		}
		if opts.MaxBytes > 0 && br.Length > opts.MaxBytes {
			return fmt.Errorf("hls: requested byte range (%d bytes) exceeds limit (%d bytes): %w", br.Length, opts.MaxBytes, ErrVideoTooLarge)
		}
	}

	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var stallTimer *time.Timer
	if opts.StallTimeout > 0 {
		stallTimer = time.AfterFunc(opts.StallTimeout, func() { cancel(ErrVideoStalled) })
		defer stallTimer.Stop()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	applyHeaders(req.Header, opts.Headers)
	if isRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Length-1))
	}

	host := errtext.RedactURLHost(rawURL)
	if host == "" {
		host = "<unknown>"
	}

	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(context.Cause(reqCtx), ErrVideoStalled) {
			return fmt.Errorf("hls: fetch %s: %w", host, ErrVideoStalled)
		}
		return errtext.Media(err)
	}
	defer resp.Body.Close()

	body := io.Reader(resp.Body)
	if stallTimer != nil {
		stallTimer.Reset(opts.StallTimeout)
		body = newStallReaderWithTimer(resp.Body, opts.StallTimeout, stallTimer)
	}
	stallErr := func(err error) error {
		if errors.Is(context.Cause(reqCtx), ErrVideoStalled) {
			return fmt.Errorf("hls: resource %s stalled after %s: %w", host, opts.StallTimeout, ErrVideoStalled)
		}
		return err
	}

	if isRange {
		if resp.StatusCode != http.StatusPartialContent {
			_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
			return newHTTPStatusError("hls: range", rawURL, resp, br.Offset, br.Offset+br.Length-1)
		}
		// Cross-origin browser Fetch can hide Content-Range even for valid 206s;
		// still require HTTP 206 and the exact requested payload length.
		cr := resp.Header.Get("Content-Range")
		hidden := runtime.GOOS == "js" && cr == ""
		if !hidden {
			if err := httprange.Validate(cr, br.Offset, br.Length); err != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
				return fmt.Errorf("hls: GET %s: %w", host, err)
			}
		}
		if opts.MaxBytes > 0 && resp.ContentLength > opts.MaxBytes {
			return fmt.Errorf("hls: response exceeds %d bytes: %w", opts.MaxBytes, ErrVideoTooLarge)
		}
		if resp.ContentLength >= 0 && resp.ContentLength != br.Length {
			_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
			return fmt.Errorf("hls: Content-Length mismatch fetching %s: got %d, want %d", host, resp.ContentLength, br.Length)
		}
		if opts.MaxBytes > 0 {
			body = io.LimitReader(body, opts.MaxBytes+1)
		}
		n, err := io.Copy(dst, io.LimitReader(body, br.Length+1))
		if err != nil {
			return stallErr(err)
		}
		if n < br.Length {
			return fmt.Errorf("hls: incomplete Range read fetching %s: got %d of %d bytes: %w", host, n, br.Length, io.ErrUnexpectedEOF)
		}
		if n > br.Length {
			return fmt.Errorf("hls: Range read fetching %s exceeded %d bytes", host, br.Length)
		}
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
		return newHTTPStatusError("hls: fetch", rawURL, resp, -1, -1)
	}
	if opts.MaxBytes > 0 {
		if resp.ContentLength > opts.MaxBytes {
			return fmt.Errorf("hls: response exceeds %d bytes: %w", opts.MaxBytes, ErrVideoTooLarge)
		}
		body = io.LimitReader(body, opts.MaxBytes+1)
	}
	n, err := io.Copy(dst, body)
	if err != nil {
		return stallErr(err)
	}
	if n == 0 {
		return fmt.Errorf("%w (0 bytes) fetching %s", ErrEmptyResponse, host)
	}
	if opts.MaxBytes > 0 && n > opts.MaxBytes {
		return fmt.Errorf("hls: response exceeds %d bytes: %w", opts.MaxBytes, ErrVideoTooLarge)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		if n < resp.ContentLength {
			return fmt.Errorf("hls: incomplete read fetching %s: got %d of %d bytes: %w", host, n, resp.ContentLength, io.ErrUnexpectedEOF)
		}
		return fmt.Errorf("hls: read fetching %s exceeded Content-Length: got %d of %d bytes", host, n, resp.ContentLength)
	}
	return nil
}
