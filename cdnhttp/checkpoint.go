package cdnhttp

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrCheckpointReadShort is returned if the OS reports EOF on the reader
	// handle before reaching the writer's published offset (for example on a
	// non-coherent remote filesystem).
	ErrCheckpointReadShort = errors.New("cdnhttp: checkpoint tail reader hit short EOF before published offset")
	// ErrStreamReset signals that the underlying checkpoint file was truncated
	// or discarded (e.g. after an upstream Range/If-Range restart).
	ErrStreamReset = errors.New("cdnhttp: checkpoint stream reset")
)

// CheckpointStream coordinates one sequential writer and one or more live tail
// readers ([CheckpointTailReader]) sharing the same on-disk checkpoint file.
//
// The writer never blocks on readers; readers only read bytes already written
// to the OS file descriptor (published) and yield their CPU/decrypt permit
// whenever they catch up to the writer before EOF.
type CheckpointStream struct {
	mu        sync.Mutex
	cond      *sync.Cond
	path      string
	published int64
	total     int64
	eof       bool
	aborted   bool
	abortErr  error
}

// NewCheckpointStream creates a [CheckpointStream] for path starting at
// initialPublished bytes (with optional expected total size, or 0 if unknown).
func NewCheckpointStream(path string, initialPublished, total int64) *CheckpointStream {
	s := &CheckpointStream{
		path:      path,
		published: initialPublished,
		total:     total,
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// Path returns the checkpoint file path associated with s.
func (s *CheckpointStream) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Publish advances the published byte offset by n and wakes waiting readers.
// It never blocks on readers.
func (s *CheckpointStream) Publish(n int64) {
	if s == nil || n <= 0 {
		return
	}
	s.mu.Lock()
	s.published += n
	s.cond.Broadcast()
	s.mu.Unlock()
}

// MarkEOF marks the stream cleanly finished and wakes waiting readers.
func (s *CheckpointStream) MarkEOF() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.eof = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

// Abort terminates the stream with err and wakes waiting readers. Subsequent
// calls to Abort are no-ops.
func (s *CheckpointStream) Abort(err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.aborted {
		s.aborted = true
		s.abortErr = err
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

// Published returns the number of leading bytes currently published to disk.
func (s *CheckpointStream) Published() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := s.published
	s.mu.Unlock()
	return n
}

// TotalBytes returns the announced total size, or the published size once EOF
// has been reached if total was initially unknown.
func (s *CheckpointStream) TotalBytes() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	total := s.total
	if total <= 0 && s.eof {
		total = s.published
	}
	s.mu.Unlock()
	return total
}

// CheckpointTailReader reads a growing checkpoint file sequentially from byte 0
// up to [CheckpointStream.Published]. Whenever it catches up to the writer
// before EOF, it releases its permit (acquired via acquirePermit) before
// sleeping and re-acquires it once more bytes arrive, preventing slow network
// transfers from starving low-core CPU/decrypt slots.
type CheckpointTailReader struct {
	ctx           context.Context
	stream        *CheckpointStream
	f             *os.File
	pos           int64
	acquirePermit func(context.Context) (func(), error)
	releasePermit func()
	onWaitPermit  func(waiting bool)
	stopCtx       func() bool
	waitNS        atomic.Int64
	closed        bool
}

// OpenReader opens an independent [CheckpointTailReader] positioned at byte 0
// of s's checkpoint file. acquirePermit and onWaitPermit are optional.
func (s *CheckpointStream) OpenReader(
	ctx context.Context,
	acquirePermit func(context.Context) (func(), error),
	onWaitPermit func(waiting bool),
) (*CheckpointTailReader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	r := &CheckpointTailReader{
		ctx:           ctx,
		stream:        s,
		f:             f,
		acquirePermit: acquirePermit,
		onWaitPermit:  onWaitPermit,
	}
	r.stopCtx = context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	return r, nil
}

func (r *CheckpointTailReader) ensurePermit() error {
	if r.releasePermit != nil || r.acquirePermit == nil {
		return nil
	}
	if r.onWaitPermit != nil {
		r.onWaitPermit(true)
	}
	waitStart := time.Now()
	rel, err := r.acquirePermit(r.ctx)
	r.waitNS.Add(int64(time.Since(waitStart)))
	if r.onWaitPermit != nil {
		r.onWaitPermit(false)
	}
	if err != nil {
		return err
	}
	r.releasePermit = rel
	return nil
}

func (r *CheckpointTailReader) dropPermit() {
	if r.releasePermit != nil {
		rel := r.releasePermit
		r.releasePermit = nil
		rel()
	}
}

// WaitDuration returns the cumulative time r spent waiting for either a permit
// or new bytes from the writer.
func (r *CheckpointTailReader) WaitDuration() time.Duration {
	if r == nil {
		return 0
	}
	return time.Duration(r.waitNS.Load())
}

// Offset returns the current byte offset read by r.
func (r *CheckpointTailReader) Offset() int64 {
	if r == nil {
		return 0
	}
	return r.pos
}

// Read reads up to len(p) published bytes from the checkpoint file. When caught
// up to the writer before EOF, it drops its permit before sleeping and
// re-acquires it once new bytes are published.
func (r *CheckpointTailReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if err := r.ctx.Err(); err != nil {
			r.dropPermit()
			return 0, err
		}

		r.stream.mu.Lock()
		avail := r.stream.published - r.pos
		eof := r.stream.eof
		aborted := r.stream.aborted
		abortErr := r.stream.abortErr
		r.stream.mu.Unlock()

		if aborted {
			r.dropPermit()
			if abortErr != nil {
				return 0, abortErr
			}
			return 0, context.Canceled
		}
		if avail > 0 {
			if err := r.ensurePermit(); err != nil {
				return 0, err
			}
			want := int64(len(p))
			if avail < want {
				want = avail
			}
			n, err := r.f.Read(p[:want])
			r.pos += int64(n)
			if n > 0 {
				if err == io.EOF {
					err = nil
				}
				return n, err
			}
			if err == io.EOF {
				return 0, ErrCheckpointReadShort
			}
			return 0, err
		}
		if eof {
			// Hold the permit through trailer finalization after EOF.
			if err := r.ensurePermit(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}

		// Caught up to the writer while transfer is still running: yield permit
		// so other ready consumers can use the CPU/decrypt slot.
		r.dropPermit()

		waitStart := time.Now()
		r.stream.mu.Lock()
		for r.stream.published <= r.pos && !r.stream.eof && !r.stream.aborted && r.ctx.Err() == nil {
			r.stream.cond.Wait()
		}
		r.stream.mu.Unlock()
		r.waitNS.Add(int64(time.Since(waitStart)))
	}
}

// Close stops context watching, releases any held permit, and closes the file.
// Safe to call multiple times.
func (r *CheckpointTailReader) Close() error {
	if r == nil || r.closed {
		return nil
	}
	r.closed = true
	if r.stopCtx != nil {
		r.stopCtx()
	}
	r.dropPermit()
	if r.f != nil {
		return r.f.Close()
	}
	return nil
}
