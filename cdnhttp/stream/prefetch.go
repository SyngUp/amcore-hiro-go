// Package stream provides ordered, resumable HTTP ranges for interactive
// playback. Bulk transfers use cdnhttp.SegmentedDownloader instead.
package stream

import (
	"bytes"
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
	"github.com/SyngUp/amcore-hiro-go/internal/bufferpool"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

const pooledChunkSize = 1 << 20

var chunkPool = bufferpool.New[[]byte](16 << 20)

func acquireChunk(want int) []byte {
	if want == pooledChunkSize {
		if b := chunkPool.Get(want); b != nil {
			return b
		}
	}
	return make([]byte, want)
}

func releaseChunk(b []byte) {
	if cap(b) == pooledChunkSize {
		chunkPool.Put(cap(b), b[:cap(b)])
	}
}

// Parallel HTTP Range prefetch settings for Apple CDN media files.
// Apple's CDN (aod.itunes.apple.com) can throttle or experience single-flow
// drops below Hi-Res 96/24 bitrates (~3.5 Mbps); fetching bounded 1 MiB
// chunks concurrently over separate HTTP/1.1 connections keeps throughput well
// above real-time while bounding per-stream RAM to prefetchWindow * chunkSize.
var (
	prefetchChunkSize        int64 = pooledChunkSize // 1 MiB per Range chunk
	prefetchWorkers                = 4               // concurrent chunk fetchers
	prefetchWindow                 = 6               // max in-flight + buffered chunks ahead of Read
	prefetchReadStallTimeout       = 15 * time.Second
)

// Prefix holds a validated byte-0 range from a prior metadata request.
type Prefix struct {
	Data  []byte
	Total int64
	ETag  string
}

// Open reuses an already-fetched byte-0 prefix (e.g. from
// prepare's loudness probe) so streaming starts immediately from RAM while
// background Range workers fetch the remainder in parallel.
func Open(ctx context.Context, client *http.Client, mediaURL, id string, prefix *Prefix) (io.ReadCloser, int, error) {
	if prefix == nil || len(prefix.Data) == 0 || prefix.Total <= 0 {
		return openSongMedia(ctx, client, mediaURL, id)
	}
	if int64(len(prefix.Data)) >= prefix.Total {
		return io.NopCloser(bytes.NewReader(prefix.Data)), http.StatusOK, nil
	}
	chunkSize := prefetchChunkSize
	if chunkSize <= 0 {
		chunkSize = pooledChunkSize
	}
	p := newParallelRangeBodyWithFirst(
		ctx, client, mediaURL, id, prefix.ETag,
		io.NopCloser(bytes.NewReader(prefix.Data)),
		int64(len(prefix.Data)), prefix.Total, chunkSize, prefetchWorkers, prefetchWindow,
	)
	return p, http.StatusPartialContent, nil
}

// openSongMedia opens mediaURL for sequential streaming. It requests the first
// chunk with HTTP Range so that servers supporting 206 Partial Content stream
// byte 0 immediately while background workers prefetch subsequent chunks in
// parallel. Servers that ignore Range (200 OK) or serve small files fall back
// to single-stream resumingBody with no background workers.
func openSongMedia(ctx context.Context, client *http.Client, mediaURL, id string) (io.ReadCloser, int, error) {
	chunkSize := prefetchChunkSize
	if chunkSize <= 0 {
		chunkSize = pooledChunkSize
	}

	reqCtx, cancelReq := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, mediaURL, nil)
	if err != nil {
		cancelReq(nil)
		return nil, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", chunkSize-1))
	res, err := doRequest(client, req, cancelReq)
	if err != nil {
		cancelReq(nil)
		return nil, 0, err
	}

	switch res.StatusCode {
	case http.StatusOK:
		return newResumingBodyWithCancel(ctx, cancelReq, client, mediaURL, id, res), res.StatusCode, nil

	case http.StatusPartialContent:
		start, end, total, ok := parseContentRange(res.Header.Get("Content-Range"))
		if !ok || start != 0 {
			_ = res.Body.Close()
			cancelReq(nil)
			return openPlainMedia(ctx, client, mediaURL, id)
		}
		if end+1 >= total {
			return newResumingRangeBodyWithCancel(ctx, cancelReq, client, mediaURL, id, res, total-1), res.StatusCode, nil
		}
		return newParallelRangeBody(ctx, cancelReq, client, mediaURL, id, res, end, total, chunkSize, prefetchWorkers, prefetchWindow), res.StatusCode, nil

	case http.StatusRequestedRangeNotSatisfiable:
		_ = res.Body.Close()
		cancelReq(nil)
		return openPlainMedia(ctx, client, mediaURL, id)

	default:
		status := res.StatusCode
		_ = res.Body.Close()
		cancelReq(nil)
		return nil, status, mediahttp.Failure(res)
	}
}

func openPlainMedia(ctx context.Context, client *http.Client, mediaURL, id string) (io.ReadCloser, int, error) {
	reqCtx, cancelReq := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, mediaURL, nil)
	if err != nil {
		cancelReq(nil)
		return nil, 0, err
	}
	res, err := doRequest(client, req, cancelReq)
	if err != nil {
		cancelReq(nil)
		return nil, 0, err
	}
	if res.StatusCode != http.StatusOK {
		status := res.StatusCode
		_ = res.Body.Close()
		cancelReq(nil)
		return nil, status, mediahttp.Failure(res)
	}
	return newResumingBodyWithCancel(ctx, cancelReq, client, mediaURL, id, res), res.StatusCode, nil
}

// parseContentRange parses an HTTP Content-Range header of the form
// "bytes <start>-<end>/<total>" with a known total size.
func parseContentRange(h string) (start, end, total int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(h), "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	span, totalStr, found := strings.Cut(rest, "/")
	if !found || totalStr == "*" {
		return 0, 0, 0, false
	}
	startStr, endStr, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(startStr, 10, 64)
	e, err2 := strconv.ParseInt(endStr, 10, 64)
	t, err3 := strconv.ParseInt(totalStr, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || s < 0 || e < s || t <= 0 || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

// parallelRangeBody streams chunk 0 straight from the initial 206 response
// while a bounded pool of workers fetches chunks 1..N-1 concurrently and feeds
// them in strict sequential order to Read.
type parallelRangeBody struct {
	ctx       context.Context
	cancel    context.CancelFunc
	stopWatch func() bool
	client    *http.Client
	url       string
	id        string
	etag      string
	firstEnd  int64 // exclusive end of chunk 0
	total     int64
	chunkSize int64
	window    int

	// Chunk 0 streams directly from first without extra buffering.
	first     io.ReadCloser
	firstDone bool

	// Keep the original slice until fully consumed. mu protects both
	// copying and recycling against a concurrent Close.
	cur    []byte
	curOff int

	mu           sync.Mutex
	ahead        context.Context
	cancelAhead  context.CancelFunc
	pauses       int
	cond         *sync.Cond
	nextChunk    int
	consumeChunk int
	totalChunks  int
	done         map[int][]byte
	err          error
	closed       bool
	extraWorkers int

	wg sync.WaitGroup
}

func newParallelRangeBody(
	parent context.Context,
	firstCancel context.CancelCauseFunc,
	client *http.Client,
	mediaURL, id string,
	firstRes *http.Response,
	firstEndInclusive, total, chunkSize int64,
	workers, window int,
) *parallelRangeBody {
	ctx, cancel := context.WithCancel(parent)
	first := newResumingRangeBodyWithCancel(ctx, firstCancel, client, mediaURL, id, firstRes, firstEndInclusive)
	return newParallelRangeBodyLocked(ctx, cancel, client, mediaURL, id, firstRes.Header.Get("ETag"), first, firstEndInclusive+1, total, chunkSize, workers, window, true)
}

func newParallelRangeBodyWithFirst(
	parent context.Context,
	client *http.Client,
	mediaURL, id, etag string,
	first io.ReadCloser,
	firstEnd, total, chunkSize int64,
	workers, window int,
) *parallelRangeBody {
	ctx, cancel := context.WithCancel(parent)
	return newParallelRangeBodyLocked(ctx, cancel, client, mediaURL, id, etag, first, firstEnd, total, chunkSize, workers, window, false)
}

func newParallelRangeBodyLocked(
	ctx context.Context,
	cancel context.CancelFunc,
	client *http.Client,
	mediaURL, id, etag string,
	first io.ReadCloser,
	firstEnd, total, chunkSize int64,
	workers, window int,
	rampAfterFirst bool,
) *parallelRangeBody {
	if workers < 1 {
		workers = 1
	}
	if window < workers {
		window = workers
	}
	rem := total - firstEnd
	remChunks := int((rem + chunkSize - 1) / chunkSize)

	p := &parallelRangeBody{
		ctx:          ctx,
		cancel:       cancel,
		client:       client,
		url:          mediaURL,
		id:           id,
		etag:         etag,
		firstEnd:     firstEnd,
		total:        total,
		chunkSize:    chunkSize,
		window:       window,
		first:        first,
		nextChunk:    1,
		consumeChunk: 1,
		totalChunks:  1 + remChunks,
		done:         make(map[int][]byte, window),
	}
	p.cond = sync.NewCond(&p.mu)
	p.ahead, p.cancelAhead = context.WithCancel(ctx)
	p.stopWatch = context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	})

	nWorkers := min(workers, remChunks)
	initial := nWorkers
	if rampAfterFirst && nWorkers > 1 {
		// While chunk 0 is still streaming over the network, run at most 1
		// ahead Range worker so narrow 4-8 Mbps links are not split 5 ways
		// before initial playback frames arrive.
		initial = 1
		p.extraWorkers = nWorkers - 1
	}
	p.wg.Add(initial)
	for range initial {
		go p.worker()
	}
	return p
}

func (p *parallelRangeBody) startExtraWorkers() {
	p.mu.Lock()
	n := p.extraWorkers
	p.extraWorkers = 0
	if p.closed || p.err != nil || p.ctx.Err() != nil || p.nextChunk >= p.totalChunks || n <= 0 {
		p.mu.Unlock()
		return
	}
	if rem := p.totalChunks - p.nextChunk; n > rem {
		n = rem
	}
	p.wg.Add(n)
	p.mu.Unlock()
	for range n {
		go p.worker()
	}
}

func (p *parallelRangeBody) worker() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		for !p.closed && p.err == nil && p.ctx.Err() == nil &&
			p.nextChunk < p.totalChunks && p.nextChunk >= p.consumeChunk+p.window {
			p.cond.Wait()
		}
		if p.closed || p.err != nil || p.ctx.Err() != nil || p.nextChunk >= p.totalChunks {
			p.mu.Unlock()
			return
		}
		idx := p.nextChunk
		p.nextChunk++
		p.mu.Unlock()

		start := p.firstEnd + int64(idx-1)*p.chunkSize
		end := min(start+p.chunkSize-1, p.total-1)
		data, err := p.fetchChunk(start, end)

		p.mu.Lock()
		if err != nil {
			if p.err == nil && !p.closed {
				p.err = err
				p.cancel()
			}
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
		// Close or a failed Read may already have discarded the done map.
		// Recycle late arrivals instead of publishing them.
		if p.closed || p.err != nil || p.ctx.Err() != nil {
			p.mu.Unlock()
			releaseChunk(data)
			return
		}
		p.done[idx] = data
		p.cond.Broadcast()
		p.mu.Unlock()
	}
}

func (p *parallelRangeBody) fetchChunk(start, end int64) (data []byte, err error) {
	want := int(end - start + 1)
	buf := acquireChunk(want)
	defer func() {
		if err != nil {
			releaseChunk(buf)
		}
	}()
	got := 0
	failed := 0

	for got < want {
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		reqStart := start + int64(got)
		p.mu.Lock()
		for p.pauses > 0 && p.ctx.Err() == nil && !p.closed {
			p.cond.Wait()
		}
		ahead := p.ahead
		if ahead == nil {
			ahead = p.ctx
		}
		p.mu.Unlock()
		n, err := p.fetchRangeOnce(ahead, reqStart, end, buf[got:])
		got += n
		if got == want {
			return buf, nil
		}
		if n > 0 {
			failed = 0
		}
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}
		if ahead.Err() != nil {
			// Foreground seeks do not spend a recovery attempt.
			continue
		}
		var changed errFileChanged
		if _, blocked := mediahttp.Cooldown(err); blocked || errors.As(err, &changed) || errors.Is(err, errRangeUnavailable) {
			return nil, err
		}
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if failed >= len(resumeWaits) {
			return nil, fmt.Errorf("chunk %d-%d broke at %d/%d bytes: %w", start, end, reqStart+int64(n), p.total, err)
		}
		wait := resumeWaits[failed]
		failed++
		log.Printf("amhelper: song %s: range %d-%d broke at %d/%d bytes (%v); retrying (%d)",
			p.id, start, end, start+int64(got), p.total, errtext.Media(err), failed)
		select {
		case <-time.After(wait):
		case <-p.ctx.Done():
			return nil, p.ctx.Err()
		}
	}
	return buf, nil
}

func (p *parallelRangeBody) fetchRangeOnce(ctx context.Context, start, end int64, dst []byte) (int, error) {
	res, cancelReq, err := getRange(ctx, p.client, p.url, start, end, p.total, p.etag)
	if err != nil {
		return 0, err
	}
	defer cancelReq(nil)
	var closeOnce sync.Once
	closeBody := func() {
		closeOnce.Do(func() { _ = res.Body.Close() })
	}
	defer closeBody()

	return readFullWithStallTimeout(res.Body, dst, prefetchReadStallTimeout, func() {
		cancelReq(cdnhttp.ErrTransferStalled)
		closeBody()
	})
}

func readFullWithStallTimeout(r io.Reader, dst []byte, timeout time.Duration, onStall func()) (int, error) {
	if timeout <= 0 {
		return io.ReadFull(r, dst)
	}
	var stalled atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		stalled.Store(true)
		if onStall != nil {
			onStall()
		}
	})
	defer timer.Stop()

	var total int
	for total < len(dst) {
		timer.Reset(timeout)
		n, err := r.Read(dst[total:])
		timer.Stop()
		total += n
		if err != nil {
			if stalled.Load() {
				return total, cdnhttp.ErrTransferStalled
			}
			if err == io.EOF {
				if total == len(dst) {
					return total, nil
				}
				return total, io.ErrUnexpectedEOF
			}
			return total, err
		}
	}
	return total, nil
}

func (p *parallelRangeBody) Read(dst []byte) (int, error) {
	if !p.firstDone {
		n, err := p.first.Read(dst)
		if err == io.EOF {
			p.firstDone = true
			_ = p.first.Close()
			p.startExtraWorkers()
			if n > 0 {
				return n, nil
			}
		} else {
			if err != nil {
				p.cancel()
				p.mu.Lock()
				p.discardLocked()
				p.mu.Unlock()
			}
			return n, err
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for p.cur == nil {
		if p.closed {
			return 0, io.ErrClosedPipe
		}
		if data, ok := p.done[p.consumeChunk]; ok {
			delete(p.done, p.consumeChunk)
			p.consumeChunk++
			p.cond.Broadcast()
			p.cur = data
			break
		}
		if p.consumeChunk >= p.totalChunks {
			return 0, io.EOF
		}
		if p.err != nil {
			p.discardLocked()
			return 0, p.err
		}
		if err := p.ctx.Err(); err != nil {
			p.discardLocked()
			return 0, err
		}
		p.cond.Wait()
	}

	n := copy(dst, p.cur[p.curOff:])
	p.curOff += n
	if p.curOff == len(p.cur) {
		releaseChunk(p.cur)
		p.cur, p.curOff = nil, 0
	}
	return n, nil
}

// Buffered contiguous bytes remain readable until the first missing chunk.
func (p *parallelRangeBody) discardLocked() {
	releaseChunk(p.cur)
	p.cur, p.curOff = nil, 0
	for _, data := range p.done {
		releaseChunk(data)
	}
	p.done = nil
}

func (p *parallelRangeBody) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.discardLocked()
	p.cond.Broadcast()
	p.mu.Unlock()

	p.cancel()
	if p.stopWatch != nil {
		p.stopWatch()
	}
	err := p.first.Close()
	p.wg.Wait()
	return err
}
