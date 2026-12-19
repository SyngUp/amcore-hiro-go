package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

// ResponsePrefix accepts only an exact byte-zero range or a complete file.
// A browser may see a 206 without access to Content-Range; never guess it.
func ResponsePrefix(res *http.Response, data []byte) *Prefix {
	n := int64(len(data))
	if n == 0 {
		return nil
	}
	total := res.ContentLength
	switch res.StatusCode {
	case http.StatusPartialContent:
		start, end, size, ok := parseContentRange(res.Header.Get("Content-Range"))
		if !ok || start != 0 || end+1 != n {
			return nil
		}
		total = size
	case http.StatusOK:
		if n != total {
			return nil
		}
	default:
		return nil
	}
	return &Prefix{Data: data, Total: total, ETag: res.Header.Get("ETag")}
}

// Reader is a finite range stream. PauseAhead yields the network to an
// interactive seek until the returned function is called. Already received
// bytes remain available, and interrupted workers resume at the missing byte.
type Reader interface {
	io.ReadCloser
	PauseAhead() func()
}

// errRangeUnavailable means the CDN ignored a suffix request. A caller may
// restart sequentially but must not append the response at a nonzero offset.
var errRangeUnavailable = errors.New("stream: byte ranges unavailable")

// openAt streams from an exact source offset after the init range. An
// auxiliary seek stream needs only a small window until the main catches up.
func openAt(ctx context.Context, client *http.Client, url string, prefix Prefix, offset, first int64) (Reader, error) {
	if offset < int64(len(prefix.Data)) || offset >= prefix.Total || offset <= 0 {
		return nil, errRangeUnavailable
	}
	chunk := prefetchChunkSize
	end := offset + min(max(chunk, first), prefix.Total-offset) - 1
	res, cancel, err := getRange(ctx, client, url, offset, end, prefix.Total, prefix.ETag)
	if err != nil {
		return nil, err
	}
	workers, window := prefetchWorkers, prefetchWindow
	if offset > int64(len(prefix.Data)) {
		workers, window = 1, 1
	}
	return newParallelRangeBody(ctx, cancel, client, url, "", res, end, prefix.Total, chunk, workers, window), nil
}

// Keep the header deadline separate from the body inactivity watchdog:
// a browser Fetch transport has no ResponseHeaderTimeout.
func doRequest(client *http.Client, req *http.Request, cancel context.CancelCauseFunc) (*http.Response, error) {
	if prefetchReadStallTimeout <= 0 {
		return client.Do(req)
	}
	timer := time.AfterFunc(prefetchReadStallTimeout, func() { cancel(cdnhttp.ErrTransferStalled) })
	defer timer.Stop()
	return client.Do(req)
}

func getRange(ctx context.Context, client *http.Client, url string, start, end, total int64, etag string) (*http.Response, context.CancelCauseFunc, error) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		cancel(nil)
		return nil, nil, err
	}
	rng := fmt.Sprintf("bytes=%d-", start)
	if end >= 0 {
		rng += fmt.Sprint(end)
	}
	req.Header.Set("Range", rng)
	// Fetch can send a single Range without a CORS preflight. If-Range
	// cannot be relied on there; check the visible validator on every 206.
	if runtime.GOOS != "js" && etag != "" && !strings.HasPrefix(etag, "W/") {
		req.Header.Set("If-Range", etag)
	}
	res, err := doRequest(client, req, cancel)
	if err != nil {
		cancel(nil)
		return nil, nil, err
	}
	a, b, size, ok := parseContentRange(res.Header.Get("Content-Range"))
	switch {
	case res.StatusCode == http.StatusOK || res.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		err = errFileChanged{res.StatusCode}
	case res.StatusCode != http.StatusPartialContent:
		err = mediahttp.Failure(res)
	case res.Header.Get("Content-Range") == "":
		err = errRangeUnavailable
	case !ok || a != start || (end >= 0 && b != end) || (total > 0 && size != total) ||
		(res.ContentLength >= 0 && res.ContentLength != b-a+1) || (etag != "" && res.Header.Get("ETag") != etag):
		err = errFileChanged{res.StatusCode}
	default:
		return res, cancel, nil
	}
	_ = res.Body.Close()
	cancel(nil)
	return nil, nil, err
}

func (p *parallelRangeBody) PauseAhead() func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pauses++
	if p.cancelAhead != nil {
		p.cancelAhead()
	}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.pauses--
		if p.pauses == 0 {
			p.ahead, p.cancelAhead = context.WithCancel(p.ctx)
			p.cond.Broadcast()
		}
	})
}
