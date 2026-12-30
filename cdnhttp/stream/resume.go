package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

// resumeWaits controls backoff between HTTP Range recovery attempts when an
// upstream Apple CDN media stream disconnects mid-track.
var resumeWaits = []time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// resumingBody wraps an HTTP media response body and transparently reconnects
// with HTTP Range + If-Range (ETag) when a connection breaks mid-stream.
// When end >= 0, reads stop cleanly at inclusive byte offset end.
type resumingBody struct {
	ctx       context.Context
	client    *http.Client
	url       string
	id        string
	etag      string
	size      int64         // expected exclusive end offset, or -1 when unknown
	total     int64         // whole representation, even when size bounds one chunk
	end       int64         // inclusive Range end when bounded, or -1 for open-ended
	mu        sync.Mutex    // Close can interrupt the first range during a read or resume
	body      io.ReadCloser // nil after Close
	cancelReq context.CancelCauseFunc
	offset    int64
	failed    int
}

func newResumingBody(ctx context.Context, client *http.Client, mediaURL, id string, res *http.Response) *resumingBody {
	return newResumingBodyWithCancel(ctx, nil, client, mediaURL, id, res)
}

// onceReadCloser ensures Close is invoked at most once on an underlying HTTP
// response body when a read stall watchdog races with normal cleanup or resume.
type onceReadCloser struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func wrapOnceClose(rc io.ReadCloser) io.ReadCloser {
	if rc == nil {
		return nil
	}
	if _, ok := rc.(*onceReadCloser); ok {
		return rc
	}
	return &onceReadCloser{ReadCloser: rc}
}

func (o *onceReadCloser) Close() error {
	o.once.Do(func() {
		o.err = o.ReadCloser.Close()
	})
	return o.err
}

func newResumingBodyWithCancel(ctx context.Context, cancelReq context.CancelCauseFunc, client *http.Client, mediaURL, id string, res *http.Response) *resumingBody {
	return &resumingBody{
		ctx:       ctx,
		client:    client,
		url:       mediaURL,
		id:        id,
		etag:      res.Header.Get("ETag"),
		size:      res.ContentLength,
		total:     res.ContentLength,
		end:       -1,
		body:      wrapOnceClose(res.Body),
		cancelReq: cancelReq,
	}
}

func newResumingRangeBody(ctx context.Context, client *http.Client, mediaURL, id string, res *http.Response, endInclusive int64) *resumingBody {
	return newResumingRangeBodyWithCancel(ctx, nil, client, mediaURL, id, res, endInclusive)
}

func newResumingRangeBodyWithCancel(ctx context.Context, cancelReq context.CancelCauseFunc, client *http.Client, mediaURL, id string, res *http.Response, endInclusive int64) *resumingBody {
	start, _, total, _ := parseContentRange(res.Header.Get("Content-Range"))
	return &resumingBody{
		offset:    start,
		total:     total,
		ctx:       ctx,
		client:    client,
		url:       mediaURL,
		id:        id,
		etag:      res.Header.Get("ETag"),
		size:      endInclusive + 1,
		end:       endInclusive,
		body:      wrapOnceClose(res.Body),
		cancelReq: cancelReq,
	}
}

func (b *resumingBody) Read(p []byte) (int, error) {
	for {
		if b.end >= 0 {
			rem := b.size - b.offset
			if rem <= 0 {
				return 0, io.EOF
			}
			if int64(len(p)) > rem {
				p = p[:rem]
			}
		}
		n, err := b.readOnce(p)
		b.offset += int64(n)
		if n > 0 {
			b.failed = 0
		}
		switch {
		case err == nil:
			if b.end >= 0 && b.offset >= b.size {
				return n, nil
			}
			return n, nil
		case err == io.EOF && (b.size < 0 || b.offset >= b.size):
			return n, io.EOF
		case b.ctx.Err() != nil:
			return n, b.ctx.Err()
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if rerr := b.resume(err); rerr != nil {
			return n, rerr
		}
		if n > 0 {
			return n, nil
		}
	}
}

func (b *resumingBody) readOnce(p []byte) (int, error) {
	b.mu.Lock()
	body, cancelReq := b.body, b.cancelReq
	b.mu.Unlock()
	if body == nil {
		return 0, io.ErrClosedPipe
	}
	timeout := prefetchReadStallTimeout
	if timeout <= 0 {
		return body.Read(p)
	}
	var stalled atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		stalled.Store(true)
		if cancelReq != nil {
			cancelReq(cdnhttp.ErrTransferStalled)
		}
		_ = body.Close()
	})
	n, err := body.Read(p)
	timer.Stop()
	if err != nil && stalled.Load() {
		return n, cdnhttp.ErrTransferStalled
	}
	return n, err
}

func (b *resumingBody) resume(cause error) error {
	b.mu.Lock()
	body, cancel := b.body, b.cancelReq
	if body == nil {
		b.mu.Unlock()
		return io.ErrClosedPipe
	}
	b.body, b.cancelReq = http.NoBody, nil
	b.mu.Unlock()
	_ = body.Close()
	if cancel != nil {
		cancel(nil)
	}
	for b.failed < len(resumeWaits) {
		wait := resumeWaits[b.failed]
		b.failed++
		log.Printf("amhelper: song %s: stream broke at %d/%d bytes (%v); retrying range (%d)", b.id, b.offset, b.size, errtext.Media(cause), b.failed)
		select {
		case <-time.After(wait):
		case <-b.ctx.Done():
			return b.ctx.Err()
		}
		body, cancelReq, err := b.rest()
		if err == nil {
			b.mu.Lock()
			if b.body == nil {
				b.mu.Unlock()
				cancelReq(nil)
				_ = body.Close()
				return io.ErrClosedPipe
			}
			b.body, b.cancelReq = body, cancelReq
			b.mu.Unlock()
			return nil
		}
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		b.mu.Lock()
		closed := b.body == nil
		b.mu.Unlock()
		if closed {
			return io.ErrClosedPipe
		}
		var changed errFileChanged
		if _, blocked := mediahttp.Cooldown(err); blocked || errors.As(err, &changed) || errors.Is(err, errRangeUnavailable) {
			return err
		}
		cause = err
	}
	return fmt.Errorf("stream broke at %d/%d bytes and recovery failed: %w", b.offset, b.size, cause)
}

type errFileChanged struct{ status int }

func (e errFileChanged) Is(target error) bool {
	return target == errRangeUnavailable && (e.status == http.StatusOK || e.status == http.StatusRequestedRangeNotSatisfiable)
}

func (e errFileChanged) Error() string {
	return fmt.Sprintf("range recovery returned HTTP %d (resource changed)", e.status)
}

func (b *resumingBody) rest() (io.ReadCloser, context.CancelCauseFunc, error) {
	res, cancelReq, err := getRange(b.ctx, b.client, b.url, b.offset, b.end, b.total, b.etag)
	if err != nil {
		return nil, nil, err
	}
	return wrapOnceClose(res.Body), cancelReq, nil
}

func (b *resumingBody) Close() error {
	b.mu.Lock()
	body, cancel := b.body, b.cancelReq
	b.body, b.cancelReq = nil, nil
	b.mu.Unlock()
	if body == nil {
		return nil
	}
	if cancel != nil {
		cancel(nil)
	}
	return body.Close()
}
