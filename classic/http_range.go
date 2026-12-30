package classic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/httprange"
)

const httpRangeErrorDrainLimit int64 = 64 << 10

var (
	_ RangeSource = HTTPRangeSource{}
	_ RangeSource = (*HTTPRangeSource)(nil)
)

// HTTPRangeSource fetches byte ranges from an HTTP(S) Classic MP4 asset
// using strict HTTP 206 Partial Content validation and URL-redacted errors.
type HTTPRangeSource struct {
	Client *http.Client
	URL    string
}

// ReadRange fetches [offset, offset+length) from s.URL.
func (s HTTPRangeSource) ReadRange(ctx context.Context, offset, length int64) ([]byte, error) {
	return s.readRange(ctx, offset, length, runtime.GOOS == "js")
}

func (s HTTPRangeSource) readRange(ctx context.Context, offset, length int64, allowHiddenCR bool) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 || offset > math.MaxInt64-length {
		return nil, fmt.Errorf("classic: invalid range [%d, +%d)", offset, length)
	}
	if length == 0 {
		return nil, nil
	}
	rawURL := strings.TrimSpace(s.URL)
	if rawURL == "" {
		return nil, errors.New("classic: empty range URL")
	}

	hc := s.Client
	if hc == nil {
		hc = http.DefaultClient
	}

	end := offset + length - 1
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errtext.Media(err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))

	resp, err := hc.Do(req)
	if err != nil {
		return nil, errtext.Media(err)
	}
	defer resp.Body.Close()

	host := errtext.RedactURLHost(rawURL)
	if host == "" && resp.Request != nil && resp.Request.URL != nil {
		host = errtext.RedactURLHost(resp.Request.URL.String())
	}
	if host == "" {
		host = "<unknown>"
	}

	if resp.StatusCode != http.StatusPartialContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, httpRangeErrorDrainLimit))
		var retryAfter time.Duration
		if ra := resp.Header.Get("Retry-After"); resp.StatusCode == http.StatusTooManyRequests || ra != "" {
			retryAfter = errtext.ParseRetryAfter(ra)
		}
		return nil, &httpRangeStatusError{
			host:       host,
			statusCode: resp.StatusCode,
			retryAfter: retryAfter,
			rangeStart: offset,
			rangeEnd:   end,
		}
	}

	// Cross-origin browser Fetch can hide Content-Range even for valid 206s;
	// still require HTTP 206 and the exact requested payload length.
	cr := resp.Header.Get("Content-Range")
	hidden := allowHiddenCR && cr == ""
	if !hidden {
		if err := httprange.Validate(cr, offset, length); err != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, httpRangeErrorDrainLimit))
			return nil, fmt.Errorf("classic: GET %s: %w", host, err)
		}
	}

	if resp.ContentLength >= 0 && resp.ContentLength != length {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, httpRangeErrorDrainLimit))
		return nil, fmt.Errorf("classic: Content-Length mismatch from %s: got %d, want %d", host, resp.ContentLength, length)
	}

	readLimit := int64(math.MaxInt64)
	if length < math.MaxInt64 {
		readLimit = length + 1
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, readLimit))
	if err != nil {
		return nil, errtext.Media(err)
	}
	if int64(len(data)) < length {
		return nil, fmt.Errorf("classic: incomplete range read from %s: got %d of %d bytes: %w", host, len(data), length, io.ErrUnexpectedEOF)
	}
	if int64(len(data)) > length {
		return nil, fmt.Errorf("classic: range read from %s exceeded %d bytes", host, length)
	}
	return data, nil
}

// httpRangeStatusError represents a redacted non-206 HTTP response from a
// Classic MP4 media origin. It intentionally does not implement
// UserTokenRejected() so a stale signed CDN 403 never trips AMP auth handling.
type httpRangeStatusError struct {
	host       string
	statusCode int
	retryAfter time.Duration
	rangeStart int64
	rangeEnd   int64
}

func (e *httpRangeStatusError) Error() string {
	if e == nil {
		return "<nil>"
	}
	host := e.host
	if host == "" {
		host = "<unknown>"
	}
	return fmt.Sprintf("classic: range %d-%d from %s: HTTP %d", e.rangeStart, e.rangeEnd, host, e.statusCode)
}

func (e *httpRangeStatusError) HTTPStatus() int {
	if e == nil {
		return 0
	}
	return e.statusCode
}

func (e *httpRangeStatusError) RetryDelay() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryAfter
}

func (e *httpRangeStatusError) Cooldown() bool {
	if e == nil {
		return false
	}
	return e.statusCode == http.StatusTooManyRequests || e.retryAfter > 0
}

func (e *httpRangeStatusError) Retryable() bool {
	if e == nil {
		return false
	}
	return e.statusCode == http.StatusRequestTimeout ||
		e.statusCode == http.StatusTooManyRequests ||
		(e.statusCode >= 500 && e.statusCode < 600)
}
