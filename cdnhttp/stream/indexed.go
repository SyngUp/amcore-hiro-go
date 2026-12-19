package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"sync/atomic"
	"time"
)

// MediaSegment is one contiguous fMP4 range. Duration is EXTINF in seconds.
type MediaSegment struct {
	Offset, Length int64
	Duration       float64
}

// IndexedMedia describes a single-file VOD with a previously fetched init
// range. Transform must accept init followed by any suffix of the fragments
// and emit streaming fMP4 with the same sample rate and presentation origin.
// Calls may overlap. The slices must remain immutable after OpenStream.
type IndexedMedia struct {
	Client    *http.Client
	URL       string
	Init      Prefix
	Segments  []MediaSegment
	Transform func(context.Context, io.Writer, io.Reader) error
}

func (m IndexedMedia) valid() bool {
	end := int64(len(m.Init.Data))
	if end == 0 || m.Client == nil || m.URL == "" || m.Transform == nil || len(m.Segments) == 0 {
		return false
	}
	for _, s := range m.Segments {
		if s.Offset != end || s.Length <= 0 || s.Length > m.Init.Total-end || !(s.Duration > 0) || math.IsInf(s.Duration, 1) {
			return false
		}
		end += s.Length
	}
	return end == m.Init.Total
}

// OpenStream returns nil for incomplete or non-contiguous indexes; the host
// should keep its sequential opener in that case.
func (m IndexedMedia) OpenStream() func(context.Context, http.Header) (*http.Response, error) {
	if !m.valid() {
		return nil
	}
	return func(ctx context.Context, _ http.Header) (*http.Response, error) {
		body, err := m.open(ctx, context.Background(), int64(len(m.Init.Data)), true)
		if err != nil {
			return nil, err
		}
		// Refragmentation changes the byte count and invalidates the source
		// validator. Track source progress separately from cache integrity.
		return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: body}, nil
	}
}

// Index is a playback-only capability carried on an in-process body.
// Source offsets and validators never describe the transformed file.
type Index struct {
	ctx      context.Context
	index    *IndexedMedia
	ranges   Reader
	consumed atomic.Int64
}

// Bind associates an existing native transfer with its index. Read the
// returned source instead of ranges so progress counts original bytes.
func (m IndexedMedia) Bind(ctx context.Context, ranges io.Reader) (io.Reader, *Index) {
	r, ok := ranges.(Reader)
	if !ok || !m.valid() {
		return ranges, nil
	}
	idx := &Index{ctx: ctx, index: &m, ranges: r}
	return progressReader{r, &idx.consumed}, idx
}

// Progress returns the share of the primary source consumed, not seek traffic.
func (i *Index) Progress() float64 { return float64(i.consumed.Load()) / float64(i.index.Init.Total) }

// Done closes when the primary transfer finishes or is cancelled.
func (i *Index) Done() <-chan struct{} { return i.ctx.Done() }

// Locate finds the last segment allowing the requested decoder preroll.
func (i *Index) Locate(frame, preroll int64, rate int) (offset, base int64) {
	var elapsed float64
	for _, seg := range i.index.Segments {
		at := int64(math.Round(elapsed * float64(rate)))
		if at > frame-preroll {
			break
		}
		offset, base = seg.Offset, at
		elapsed += seg.Duration
	}
	return offset, base
}

// OpenWindow temporarily yields speculative traffic to a seek. The caller
// resumes it once positioned. Even if this request hangs, let the primary
// catch up and unblock it. Closing the window never closes the primary.
func (i *Index) OpenWindow(ctx context.Context, offset int64) (io.ReadCloser, func(), error) {
	release := i.PrioritizeWindow()
	body, err := i.OpenPreview(ctx, offset)
	if err != nil {
		release()
		return nil, nil, err
	}
	return body, release, nil
}

// OpenPreview streams a potential landing point without tearing down active
// range requests as the pointer moves. A confirmed seek can prioritize the
// same pending read instead of reopening it.
func (i *Index) OpenPreview(ctx context.Context, offset int64) (io.ReadCloser, error) {
	body, err := i.index.open(i.ctx, ctx, offset, false)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// PrioritizeWindow temporarily yields ahead traffic to a confirmed jump.
// Call the returned release when the decoder has positioned.
func (i *Index) PrioritizeWindow() func() {
	resume := i.ranges.PauseAhead()
	timer := time.AfterFunc(time.Second, resume)
	return func() { timer.Stop(); resume() }
}

type indexedBody struct {
	*io.PipeReader
	cancel context.CancelFunc
	index  *Index
}

func (b *indexedBody) PlaybackIndex() *Index { return b.index }

func (b *indexedBody) Close() error {
	b.cancel()
	return b.PipeReader.Close()
}

func (m *IndexedMedia) open(parent, generation context.Context, offset int64, primary bool) (*indexedBody, error) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(generation, cancel)
	var first int64
	if !primary {
		// Only the first range streams without waiting for a whole chunk.
		// Cover the landing segment with it, but bound large Hi-Res jumps.
		for _, seg := range m.Segments {
			if seg.Offset == offset {
				first = min(seg.Length, 4<<20)
				break
			}
		}
	}
	ranges, err := openAt(ctx, m.Client, m.URL, m.Init, offset, first)
	var src io.ReadCloser = ranges
	init := m.Init.Data
	if errors.Is(err, errRangeUnavailable) && primary {
		// The origin ignored Range after the probe. Restart from zero;
		// never append a full response to an init or a partial cache file.
		src, _, err = openPlainMedia(ctx, m.Client, m.URL, "")
		init, offset = nil, 0
	}
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	dst, output := io.Pipe()
	b := &indexedBody{PipeReader: dst, cancel: cancel}
	var input io.Reader = src
	if primary && ranges != nil {
		b.index = &Index{ctx: ctx, index: m, ranges: ranges}
		b.index.consumed.Store(offset)
		input = progressReader{src, &b.index.consumed}
	}
	go func() {
		defer stop()
		defer cancel()
		defer src.Close()
		unblock := context.AfterFunc(ctx, func() { _ = output.CloseWithError(ctx.Err()) })
		defer unblock()
		r := io.MultiReader(bytes.NewReader(init), input)
		_ = output.CloseWithError(m.Transform(ctx, output, r))
	}()
	return b, nil
}

type progressReader struct {
	io.Reader
	n *atomic.Int64
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n.Add(int64(n))
	return n, err
}
