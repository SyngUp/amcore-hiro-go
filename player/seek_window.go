package player

import (
	"context"
	"errors"
	"io"
	"math"
	"sync/atomic"

	mygomp4 "github.com/egoist/mygo/audio/mp4"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

var errNotBuffered = errors.New("player: packet not yet buffered")

// A seek window is a temporary decoder, never a second complete download.
// The ordinary transfer remains authoritative for the cache, previous seeks
// and the exact end of the track. Its completion also unblocks a stalled jump.
type seekWindow struct {
	audio.Decoder
	main   *stream.Index
	offset int64
	ctx    context.Context
	cancel context.CancelFunc
	source *windowReader

	// Only hints open asynchronously. ready publishes all decoder state.
	startNow chan struct{}
	start    func()
	target   atomic.Int64
	ready    chan struct{}
	err      error
	primed   []float32
	at       int64
}

func (w *seekWindow) reusable() bool {
	// Once lookbehind has rolled, a backward seek could succeed on packet
	// metadata but fail reading its samples.
	return w.ctx.Err() == nil && w.source.end <= windowBytes &&
		(w.source.err == nil || w.source.err == io.EOF)
}

func (s *DecodedStream) dropWindow() {
	if w := s.jump; w != nil {
		w.cancel()
		c := &s.dl.seeks
		c.mu.Lock()
		if c.active == w {
			c.active = nil
		}
		c.mu.Unlock()
		s.jump = nil
	}
}

func (s *DecodedStream) seekIndexed(frame int64) error {
	c := &s.dl.seeks
	c.mu.Lock()
	main, f := c.main, c.seekFormat
	c.mu.Unlock()
	if main == nil {
		s.dropWindow()
		return s.Decoder.SetPosition(frame)
	}
	select {
	case <-main.Done():
		s.dropWindow()
		return s.Decoder.SetPosition(frame)
	default:
	}
	// Ask the actual packet index, not a bitrate estimate. MyGo retains its
	// parser position on a non-EOF ReadAt failure.
	s.file.tryCached = true
	err := s.Decoder.SetPosition(frame)
	s.file.tryCached = false
	if !errors.Is(err, errNotBuffered) {
		s.jump = c.switchWindow(main, 0, s.jump)
		return err
	}

	ctx := s.file.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	offset, base := main.Locate(frame, f.preroll, f.rate)
	if base == 0 {
		s.jump = c.switchWindow(main, 0, s.jump)
		return s.Decoder.SetPosition(frame)
	}
	for range 2 {
		w := c.switchWindow(main, offset, s.jump)
		s.jump = w
		if w == nil {
			break
		}
		reused := w.ready != nil || w.Decoder != nil
		err = w.position(ctx, f, frame-base+f.trim)
		if err == nil {
			return nil
		}
		s.dropWindow()
		if err := ctx.Err(); err != nil {
			return err
		}
		// A failed prediction never spends the real seek's attempt.
		if !reused {
			break
		}
	}
	return s.Decoder.SetPosition(frame)
}

func (w *seekWindow) position(ctx context.Context, f seekFormat, local int64) error {
	defer interruptWindow(ctx, w.cancel)()
	if w.ready != nil {
		w.target.Store(local)
		select {
		case <-w.ready:
		default:
			// Only a confirmed, still-pending hint may preempt read-ahead.
			defer w.main.PrioritizeWindow()()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.main.Done():
				return errNotBuffered
			case <-w.ready:
			}
		}
		w.ready = nil
		if w.err != nil {
			return w.err
		}
	}
	if w.Decoder == nil {
		return w.open(f, local, false)
	}
	w.source.generation = nil
	w.source.speculative = false
	if w.at == local && len(w.primed) > 0 {
		return nil
	}
	w.primed = nil
	return w.SetPosition(local)
}

// Don't leave a queued cancellation racing the next generation's claim.
// CancelFunc is idempotent, so no need to wait for an AfterFunc goroutine.
func interruptWindow(ctx context.Context, cancel context.CancelFunc) func() {
	stop := context.AfterFunc(ctx, cancel)
	return func() {
		if !stop() {
			cancel()
		}
	}
}

func (w *seekWindow) open(f seekFormat, local int64, prime bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if !prime {
		defer w.main.PrioritizeWindow()()
	}
	body, err := w.main.OpenPreview(w.ctx, w.offset)
	if err != nil {
		return err
	}
	context.AfterFunc(w.ctx, func() { _ = body.Close() })
	w.source = &windowReader{src: body, cancel: w.cancel, speculative: prime}
	r := io.NewSectionReader(w.source, 0, math.MaxInt64)
	w.Decoder, err = mygomp4.NewDecoder(r)
	if err != nil {
		return err
	}
	if w.SampleRate() != f.rate || w.Channels() != f.channels {
		return ErrStreamChanged
	}
	if prime {
		local = w.target.Load()
	}
	if err := w.SetPosition(local); err != nil || !prime {
		return err
	}
	// SetPosition can stop at the fragment header. Decode one packet now
	// so an exact hit needs neither a network read nor another codec reset.
	buf := make([]float32, 2048*f.channels)
	n, err := w.Read(buf)
	if err != nil {
		return err
	}
	w.at, w.primed = local, buf[:n]
	return nil
}

func (s *DecodedStream) readAudio(dst []float32) (int, error) {
	if w := s.jump; w != nil {
		if ctx := s.file.ctx; ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		select {
		case <-w.main.Done():
		default:
			if trim, ok := s.Decoder.(*pcmWindow); ok {
				left := trim.Len() - s.pos
				if left <= 0 {
					s.dropWindow()
					return 0, io.EOF
				}
				dst = dst[:min(int64(len(dst)), left*int64(s.ch))]
			}
			if len(w.primed) > 0 {
				n := copy(dst[:len(dst)/s.ch*s.ch], w.primed)
				w.primed = w.primed[n:]
				w.at += int64(n / s.ch)
				return n, nil
			}
			w.source.generation = s.file.ctx
			n, err := w.Read(dst)
			if n > 0 {
				return n, nil
			}
			if ctx := s.file.ctx; ctx != nil && ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err == nil {
				return 0, io.ErrNoProgress
			}
			// The MP4 decoder may turn a truncated header into EOF. Only a
			// clean suffix end can finish without the original transfer.
			if err == io.EOF && w.source.err == io.EOF {
				s.dropWindow()
				return 0, io.EOF
			}
		}
		s.dropWindow()
		s.file.seeking = true
		err := s.Decoder.SetPosition(s.pos)
		s.file.seeking = false
		if err != nil {
			return 0, err
		}
	}
	return s.Decoder.Read(dst)
}

// A Hi-Res 192 kHz / 24-bit ALAC HLS segment can reach ~10 MiB. Allocate
// 256 KiB pages lazily on demand and recycle them in place so smaller AAC and
// 44.1/48 kHz lossless streams pay no extra memory while Hi-Res seeks stay
// reusable within the landing segment.
const windowBytes = 12 << 20

// MyGo reads the next fragment header before the last packet of the
// previous fragment. Retain a bounded lookbehind and pull only on demand.
type windowReader struct {
	src         io.Reader
	pages       [windowBytes / memoryPage][]byte
	end         int64
	err         error
	generation  context.Context
	cancel      context.CancelFunc
	speculative bool
}

func (r *windowReader) ReadAt(p []byte, off int64) (int, error) {
	want := off + int64(len(p))
	if off < 0 || want < off || off < r.end-windowBytes || len(p) > windowBytes || (r.speculative && want > windowBytes) {
		return 0, errNotBuffered
	}
	// A new generation interrupts blocked I/O, but an idle decoder can
	// safely be parked and rebound on the next seek.
	if r.generation != nil && want > r.end {
		defer interruptWindow(r.generation, r.cancel)()
	}
	for r.end < want {
		idx := r.end % windowBytes / memoryPage
		if r.pages[idx] == nil {
			r.pages[idx] = make([]byte, memoryPage)
		}
		dst := r.pages[idx][r.end%memoryPage:]
		// Preserve a clean suffix EOF even on a short read (ReadFull
		// would turn it into an indistinguishable transport truncation).
		n, err := r.src.Read(dst[:min(int64(len(dst)), want-r.end)])
		r.end += int64(n)
		if n == 0 && err == nil {
			err = io.ErrNoProgress
		}
		if err != nil {
			r.err = err
			if r.end < want {
				return 0, err
			}
		}
	}
	for copied := 0; copied < len(p); {
		page := r.pages[off%windowBytes/memoryPage]
		n := copy(p[copied:], page[off%memoryPage:])
		copied += n
		off += int64(n)
	}
	return len(p), nil
}
