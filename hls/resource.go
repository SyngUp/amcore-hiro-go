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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	applyHeaders(req.Header, opts.Headers)
	if isRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Length-1))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body := io.Reader(resp.Body)
	if opts.MaxBytes > 0 {
		if resp.ContentLength > opts.MaxBytes {
			return fmt.Errorf("hls: response exceeds %d bytes: %w", opts.MaxBytes, ErrVideoTooLarge)
		}
		body = io.LimitReader(body, opts.MaxBytes+1)
	}

	if isRange {
		if resp.StatusCode != http.StatusPartialContent {
			return fmt.Errorf("hls: HTTP %d for Range request %s (want 206 Partial Content)", resp.StatusCode, rawURL)
		}
		// Cross-origin browser Fetch can hide Content-Range even for valid 206s;
		// still require HTTP 206 and the exact requested payload length.
		cr := resp.Header.Get("Content-Range")
		hidden := runtime.GOOS == "js" && cr == ""
		if !hidden {
			if err := httprange.Validate(cr, br.Offset, br.Length); err != nil {
				return fmt.Errorf("hls: GET %s: %w", rawURL, err)
			}
		}
		if resp.ContentLength >= 0 && resp.ContentLength != br.Length {
			return fmt.Errorf("hls: Content-Length mismatch fetching %s: got %d, want %d", rawURL, resp.ContentLength, br.Length)
		}
		n, err := io.Copy(dst, io.LimitReader(body, br.Length+1))
		if err != nil {
			return err
		}
		if n != br.Length {
			return fmt.Errorf("hls: incomplete Range read fetching %s: got %d of %d bytes", rawURL, n, br.Length)
		}
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hls: HTTP %d fetching %s", resp.StatusCode, rawURL)
	}
	n, err := io.Copy(dst, body)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w (0 bytes) fetching %s", ErrEmptyResponse, rawURL)
	}
	if opts.MaxBytes > 0 && n > opts.MaxBytes {
		return fmt.Errorf("hls: response exceeds %d bytes: %w", opts.MaxBytes, ErrVideoTooLarge)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return fmt.Errorf("hls: incomplete read fetching %s: got %d of %d bytes", rawURL, n, resp.ContentLength)
	}
	return nil
}
