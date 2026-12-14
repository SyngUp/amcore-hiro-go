package amhelper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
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
	size      int64 // expected exclusive end offset, or -1 when unknown
	end       int64 // inclusive Range end when bounded, or -1 for open-ended
	body      io.ReadCloser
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
		end:       -1,
		body:      wrapOnceClose(res.Body),
		cancelReq: cancelReq,
	}
}

func newResumingRangeBody(ctx context.Context, client *http.Client, mediaURL, id string, res *http.Response, endInclusive int64) *resumingBody {
	return newResumingRangeBodyWithCancel(ctx, nil, client, mediaURL, id, res, endInclusive)
}

func newResumingRangeBodyWithCancel(ctx context.Context, cancelReq context.CancelCauseFunc, client *http.Client, mediaURL, id string, res *http.Response, endInclusive int64) *resumingBody {
	return &resumingBody{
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
	timeout := prefetchReadStallTimeout
	if timeout <= 0 {
		return b.body.Read(p)
	}
	body := b.body
	cancelReq := b.cancelReq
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
	_ = b.body.Close()
	if b.cancelReq != nil {
		b.cancelReq(nil)
		b.cancelReq = nil
	}
	b.body = io.NopCloser(strings.NewReader(""))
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
			b.body = body
			b.cancelReq = cancelReq
			return nil
		}
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		var changed errFileChanged
		if _, blocked := mediahttp.Cooldown(err); blocked || errors.As(err, &changed) {
			return err
		}
		cause = err
	}
	return fmt.Errorf("stream broke at %d/%d bytes and recovery failed: %w", b.offset, b.size, cause)
}

type errFileChanged struct{ status int }

func (e errFileChanged) Error() string {
	return fmt.Sprintf("range recovery returned HTTP %d (resource changed)", e.status)
}

func (b *resumingBody) rest() (io.ReadCloser, context.CancelCauseFunc, error) {
	reqCtx, cancelReq := context.WithCancelCause(b.ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, b.url, nil)
	if err != nil {
		cancelReq(nil)
		return nil, nil, err
	}
	rangeHdr := "bytes=" + strconv.FormatInt(b.offset, 10) + "-"
	if b.end >= 0 {
		rangeHdr += strconv.FormatInt(b.end, 10)
	}
	req.Header.Set("Range", rangeHdr)
	if b.etag != "" {
		req.Header.Set("If-Range", b.etag)
	}
	res, err := b.client.Do(req)
	if err != nil {
		cancelReq(nil)
		return nil, nil, err
	}
	if res.StatusCode != http.StatusPartialContent {
		_ = res.Body.Close()
		cancelReq(nil)
		if res.StatusCode == http.StatusOK {
			return nil, nil, errFileChanged{res.StatusCode}
		}
		return nil, nil, mediahttp.Failure(res)
	}
	if !strings.HasPrefix(res.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(b.offset, 10)+"-") {
		_ = res.Body.Close()
		cancelReq(nil)
		return nil, nil, errFileChanged{res.StatusCode}
	}
	return wrapOnceClose(res.Body), cancelReq, nil
}

func (b *resumingBody) Close() error {
	err := b.body.Close()
	if b.cancelReq != nil {
		b.cancelReq(nil)
		b.cancelReq = nil
	}
	return err
}
