package player

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// ErrStreamChanged prevents splicing unrelated representations into a decoder
// or cache entry when a URL expires or the server ignores a range request.
var ErrStreamChanged = errors.New("player: stream changed during recovery")

// Recovery controls finite audio transfers. Retries defaults to two, a
// negative value disables it. Refresh runs at most once on an expired URL.
// The replacement headers replace all old credentials, even for the same URL.
// OnRetry receives no URLs or credentials and must return promptly.
type Recovery struct {
	Retries int
	Refresh func(context.Context) (*playback.Stream, error)
	OnRetry func(RetryEvent)
}

// RetryEvent describes a scheduled retry while the same decoder stays open.
type RetryEvent struct {
	Attempt int
	Offset  int64
	Cause   playback.Diagnostic
	Refresh bool
	Delay   time.Duration
}

// StreamResolver is implemented by playback.Resolver and amsdk.Session.
type StreamResolver interface {
	Resolve(context.Context, playback.Request) (*playback.Stream, error)
	Invalidate(playback.Request)
}

// RefreshStream binds URL renewal to the original session and rendition.
func RefreshStream(r StreamResolver, req playback.Request, original *playback.Stream) func(context.Context) (*playback.Stream, error) {
	if original == nil || r == nil {
		return nil
	}
	req.Ahead = false
	before := *original
	return func(ctx context.Context) (*playback.Stream, error) {
		r.Invalidate(req)
		st, err := r.Resolve(ctx, req)
		if err != nil {
			return nil, err
		}
		if st == nil || st.CacheScope != before.CacheScope || st.Quality != before.Quality ||
			st.Codec != before.Codec || st.SampleRate != before.SampleRate || st.BitDepth != before.BitDepth {
			return nil, ErrStreamChanged
		}
		return st, nil
	}
}

func (d *Download) fetch(ctx context.Context, url string, opts DownloadOptions) error {
	var retries int
	switch {
	case opts.Recovery.Retries < 0:
		retries = 0
	case opts.Recovery.Retries == 0:
		retries = 2
	default:
		retries = min(opts.Recovery.Retries, 5)
	}
	retries = schedule.EffectiveMaxRetries(ctx, retries)
	buf := make([]byte, 64<<10)
	var etag string
	for attempt := 0; ; attempt++ {
		err := d.transfer(ctx, url, opts, &etag, buf)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || attempt >= retries {
			return err
		}
		cause := playback.Diagnose(err)
		expired := cause.Status == 401 || cause.Status == 403 || cause.Status == 404 || cause.Status == 410
		// A virtual helper may expose an exhausted upstream request as 502.
		refresh := opts.Recovery.Refresh != nil && (expired || attempt > 0 && cause.Status == http.StatusBadGateway)
		if !refresh && !cause.Retryable && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, io.EOF) {
			return err
		}
		delay := max(cause.RetryAfter, (150*time.Millisecond)<<attempt)
		// Leave a long server cooldown to the caller. Never shorten Retry-After.
		if delay > 15*time.Second {
			return err
		}
		if fn := opts.Recovery.OnRetry; fn != nil {
			fn(RetryEvent{Attempt: attempt + 1, Offset: d.n.Load(), Cause: cause, Refresh: refresh, Delay: delay})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if refresh {
			st, e := opts.Recovery.Refresh(ctx)
			if e != nil {
				return e
			}
			if st == nil || (st.URL == "" && st.Open == nil) || (st.Size > 0 && d.size > 0 && st.Size != d.size) {
				return ErrStreamChanged
			}
			url, opts.Header, etag = st.URL, st.Headers.Clone(), ""
			opts.Open = st.Open
			opts.Recovery.Refresh = nil
		}
	}
}

// A strong ETag validates a byte range for the same resource. Without one
// (e.g. a newly signed in-process stream), compare the entire downloaded
// prefix in bounded chunks before exposing even one additional byte.
func (d *Download) transfer(ctx context.Context, url string, opts DownloadOptions, etag *string, buf []byte) error {
	header := opts.Header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	if header.Get("User-Agent") == "" {
		header.Set("User-Agent", cmp.Or(opts.UserAgent, DefaultUserAgent))
	}
	header.Set("Accept-Encoding", "identity")
	header.Del("Range")
	header.Del("If-Range")
	offset := d.n.Load()
	partial := offset > 0 && *etag != ""
	if partial {
		header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
		header.Set("If-Range", *etag)
	}
	var res *http.Response
	var err error
	if opts.Open != nil {
		res, err = opts.Open(ctx, header)
	} else {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if e != nil {
			return e
		}
		req.Header = header
		res, err = cmp.Or(opts.Client, http.DefaultClient).Do(req)
	}
	if err != nil {
		return err
	}
	if res == nil || res.Body == nil {
		return errors.New("player: stream opened without a body")
	}
	defer res.Body.Close()
	total := res.ContentLength
	validator := res.Header.Get("ETag")
	switch res.StatusCode {
	case http.StatusOK:
		if total > 0 && total < offset {
			return ErrStreamChanged
		}
		if offset > 0 {
			if err := d.verifyPrefix(res.Body, offset, buf); err != nil {
				return err
			}
		}
	case http.StatusPartialContent:
		if offset > 0 && (!partial || validator != *etag) {
			return ErrStreamChanged
		}
		total, err = rangeTotal(res.Header.Get("Content-Range"), offset, res.ContentLength)
		if err != nil {
			return err
		}
	default:
		return playback.HTTPFailure(res)
	}
	if d.live != nil {
		return d.live.receive(ctx, res.Body)
	}
	var index *stream.Index
	if b, ok := res.Body.(interface{ PlaybackIndex() *stream.Index }); ok {
		index = b.PlaybackIndex()
	}
	d.mu.Lock()
	d.indexed = index
	d.mu.Unlock()
	if index != nil {
		// A seek lease ends with this response, even during recovery. Keep
		// d.indexed for progress while the completed file goes to the cache.
		d.seeks.mu.Lock()
		d.seeks.main = index
		d.seeks.mu.Unlock()
		defer d.seeks.clear()
	}
	*etag = ""
	if len(validator) >= 2 && validator[0] == '"' && validator[len(validator)-1] == '"' {
		*etag = validator
	}
	if total > 0 {
		if d.size > 0 && d.size != total {
			return ErrStreamChanged
		}
		d.mu.Lock()
		d.size = total
		d.mu.Unlock()
	}
	for {
		n, err := res.Body.Read(buf)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n > 0 {
			if d.size > 0 && int64(n) > d.size-d.n.Load() {
				return ErrStreamChanged
			}
			d.write(buf[:n])
		}
		if err == io.EOF {
			if got := d.n.Load(); got == 0 || d.size > 0 && got != d.size {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func rangeTotal(value string, offset, length int64) (int64, error) {
	interval, rawTotal, ok := strings.Cut(value, "/")
	first, last, split := strings.Cut(strings.TrimPrefix(interval, "bytes "), "-")
	start, e1 := strconv.ParseInt(first, 10, 64)
	end, e2 := strconv.ParseInt(last, 10, 64)
	total, e3 := strconv.ParseInt(rawTotal, 10, 64)
	if !ok || !split || !strings.HasPrefix(value, "bytes ") || e1 != nil || e2 != nil || e3 != nil ||
		start != offset || end < start || total <= end || (length >= 0 && end-start+1 != length) {
		return 0, ErrStreamChanged
	}
	return total, nil
}

func (d *Download) verifyPrefix(body io.Reader, size int64, buf []byte) error {
	half := int64(len(buf) / 2)
	for off := int64(0); off < size; {
		n := min(half, size-off)
		if _, err := io.ReadFull(body, buf[:n]); err != nil {
			return err
		}
		got, err := d.readAt(buf[half:half+n], off)
		if err != nil {
			return err
		}
		if int64(got) != n || !bytes.Equal(buf[:n], buf[half:half+n]) {
			return ErrStreamChanged
		}
		off += n
	}
	return nil
}
