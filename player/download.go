package player

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

// DefaultUserAgent is the agent downloads use where the caller doesn't give
// one. Apps embedding the engine should set their own.
const DefaultUserAgent = "amcore-player/1.0"

// DownloadOptions are how a download reaches its server. Header is copied;
// Client nil is http.DefaultClient, and UserAgent empty is DefaultUserAgent.
type DownloadOptions struct {
	Open      playback.OpenStream
	Client    *http.Client
	Header    http.Header
	UserAgent string
	Recovery  Recovery
}

// A Download fetches a song as it plays: readers wait for the bytes they
// need, so playback starts with the first ones. The song can come into a
// cache file, which keeps it once it has all come in, or into memory. The
// last reader or writer to close it releases its file or memory.
type Download struct {
	// mu protects transfer state and condition waits. Buffered reads take
	// only storage, so a disk read never blocks a file writer's broadcast.
	// If both are needed, lock mu before storage.
	mu      sync.Mutex
	storage sync.RWMutex
	cond    sync.Cond
	file    *os.File // where the song is, or nil: then data
	data    [][]byte
	live    *liveStream
	indexed *stream.Index // source-byte progress, never a cache-file length
	seeks   seekCache
	n       atomic.Int64 // published only after the bytes are readable
	size    int64        // expected, or 0 if unknown
	done    atomic.Bool
	err     error
	cancel  context.CancelFunc
	// part is the file's path until the cache keeps it, which keep does
	// once the song has all come in: the path it is at then.
	part   string
	finish func(*Download)
	// users counts what reads or writes the song: the stream decoding it,
	// until it closes, and the goroutine fetching it. The last to go
	// closes the file, and removes it unless the cache kept it.
	users  int
	closed bool
}

// StartDownload fetches url, of size bytes if known, into part, a file that
// keep keeps once it has all come in; or into memory, without one. Closing
// the download cancels ctx's child, not ctx itself.
func StartDownload(parent context.Context, url string, size int64, part *os.File, keep func(string, int64) (string, bool), opts DownloadOptions) *Download {
	var finish func(*Download)
	if keep != nil {
		finish = func(d *Download) { d.hand(keep) }
	}
	return startDownload(parent, url, size, part, finish, opts)
}

func startDownload(parent context.Context, url string, size int64, part *os.File, finish func(*Download), opts DownloadOptions) *Download {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	d := &Download{size: size, cancel: cancel, users: 2}
	d.cond.L = &d.mu
	if part != nil {
		d.file, d.part, d.finish = part, part.Name(), finish
	}
	opts.Header = opts.Header.Clone()
	go d.run(ctx, url, opts)
	return d
}

// Fixed pages keep random access for seeks and recovery without growing
// and copying an entire recording. In particular Wasm cannot shrink the
// linear memory needed by two overlapping copies during a slice growth.
const memoryPage = 256 << 10

// memoryTail returns space in the last page at the current write cursor.
// Called by the sole writer with storage locked. Never reserve by reported size.
func (d *Download) memoryTail(pos int64) []byte {
	if pos%memoryPage == 0 {
		d.data = append(d.data, make([]byte, memoryPage))
	}
	return d.data[len(d.data)-1][pos%memoryPage:]
}

// CachedFile transfers ownership of an open, complete file to a Download.
// Callers retain ownership on error.
func CachedFile(f *os.File) (*Download, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, os.ErrInvalid
	}
	return opened(f, info.Size()), nil
}

// opened returns a download that has all of the file f in already, of size
// bytes, as a song from the cache.
func opened(f *os.File, size int64) *Download {
	d := &Download{file: f, size: size, cancel: func() {}, users: 1}
	d.n.Store(size)
	d.done.Store(true)
	d.cond.L = &d.mu
	return d
}

func (d *Download) run(ctx context.Context, url string, opts DownloadOptions) {
	defer d.release()
	err := playback.RedactURLs(d.fetch(ctx, url, opts))
	if err == nil && d.part != "" && d.finish != nil {
		d.finish(d)
	}
	d.mu.Lock()
	if d.err == nil {
		d.err = err
	}
	d.done.Store(true)
	d.cond.Broadcast()
	d.mu.Unlock()
}

// Err reports a terminal transfer error, if any.
func (d *Download) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// Only run writes and it owns a reference until after hand. Concurrent
// ReadAt calls are bounded by n, so they cannot see an incomplete write.
func (d *Download) write(b []byte) {
	if d.file != nil {
		if _, err := d.file.Write(b); err != nil {
			d.toMemory()
		}
	}
	if d.file != nil {
		d.n.Add(int64(len(b)))
	} else {
		d.storage.Lock()
		pos := d.n.Load()
		for len(b) > 0 {
			n := copy(d.memoryTail(pos), b)
			pos += int64(n)
			b = b[n:]
		}
		d.n.Store(pos)
		d.storage.Unlock()
	}
	d.mu.Lock()
	d.cond.Broadcast()
	d.mu.Unlock()
}

// toMemory moves the song into memory from a file that takes no more, as on a
// full disk: it plays on, but is not kept. Keep the copy cursor private until
// readers can switch to the new backing store.
func (d *Download) toMemory() {
	d.storage.Lock()
	defer d.storage.Unlock()
	size := d.n.Load()
	var pos int64
	for pos < size {
		page := d.memoryTail(pos)
		got, err := d.file.ReadAt(page[:min(int64(len(page)), size-pos)], pos)
		pos += int64(got)
		if err != nil || got == 0 {
			if got == 0 {
				d.data = d.data[:len(d.data)-1]
			}
			break
		}
	}
	d.file.Close()
	os.Remove(d.part)
	d.file, d.part = nil, ""
	d.n.Store(pos)
}

// hand excludes readers only across the Windows close/rename/reopen sequence.
// Return the committed path so the cache can prune after releasing both locks.
func (d *Download) hand(keep func(string, int64) (string, bool)) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.done.Load() || d.err != nil || d.file == nil || d.part == "" {
		return ""
	}
	d.storage.Lock()
	defer d.storage.Unlock()
	d.file.Close()
	path, ok := keep(d.part, d.n.Load())
	f, err := os.Open(path)
	if err != nil {
		d.file, d.err = nil, err
		d.n.Store(0)
		d.done.Store(true)
		d.cond.Broadcast()
	} else {
		d.file = f
	}
	// A successful rename commits the cache entry even if reopen failed.
	if ok {
		d.part = ""
		return path
	}
	return ""
}

// Close stops the download and wakes its readers: the stream lets the song go.
func (d *Download) Close() {
	d.cancel()
	d.seeks.clear()
	d.mu.Lock()
	if !d.done.Load() {
		d.err = context.Canceled
		d.done.Store(true)
	}
	d.cond.Broadcast()
	closed := d.closed
	d.closed = true
	d.mu.Unlock()
	if !closed {
		d.release()
	}
}

// release lets the song go for one of its users. With none left, nothing
// reads it any more: its file closes, and goes unless the cache kept it.
func (d *Download) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.users--; d.users > 0 {
		return
	}
	d.storage.Lock()
	defer d.storage.Unlock()
	if d.file != nil {
		d.file.Close()
	}
	if d.part != "" {
		os.Remove(d.part)
	}
	d.file, d.data, d.part = nil, nil, ""
	d.n.Store(0)
}

// Done reports whether the download has finished (completely, with an error, or closed).
func (d *Download) Done() bool {
	return d == nil || d.done.Load()
}

// Progress returns the share of the song downloaded so far.
func (d *Download) Progress() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done.Load() && d.err == nil {
		return 1
	}
	if d.indexed != nil {
		return d.indexed.Progress()
	}
	if d.size <= 0 {
		return 0
	}
	return float64(d.n.Load()) / float64(d.size)
}

// waitForWatermark blocks until the prefetch threshold of a known-size download
// (or 2 MiB of an unknown-size download) has arrived, the download ends/closes,
// ctx ends, or urgent is closed.
func (d *Download) waitForWatermark(ctx context.Context, urgent <-chan struct{}) {
	if d == nil {
		return
	}
	const minUnknownBytes int64 = 2 << 20
	ready := func() bool {
		if d.done.Load() || d.closed || d.live != nil {
			return true
		}
		if d.indexed != nil {
			return schedule.PrefetchReady(d.indexed.Progress(), 1)
		}
		if d.size > 0 {
			return schedule.PrefetchReady(float64(d.n.Load()), float64(d.size))
		}
		return d.n.Load() >= minUnknownBytes
	}
	d.mu.Lock()
	if ready() {
		d.mu.Unlock()
		return
	}
	stopCtx := context.AfterFunc(ctx, func() {
		d.mu.Lock()
		d.cond.Broadcast()
		d.mu.Unlock()
	})
	defer stopCtx()
	var stopUrgent chan struct{}
	if urgent != nil {
		stopUrgent = make(chan struct{})
		defer close(stopUrgent)
		go func() {
			select {
			case <-urgent:
				d.mu.Lock()
				d.cond.Broadcast()
				d.mu.Unlock()
			case <-stopUrgent:
			}
		}()
	}
	for !ready() && ctx.Err() == nil {
		if urgent != nil {
			select {
			case <-urgent:
				d.mu.Unlock()
				return
			default:
			}
		}
		d.cond.Wait()
	}
	d.mu.Unlock()
}

func (d *Download) waitFor(n int64) {
	_ = d.waitBytes(context.Background(), n, 0)
}

// waitBytes waits for the decoder's bytes without cancelling the transfer
// shared with the next seek. Only a speculative rebuffer has a deadline.
func (d *Download) waitBytes(ctx context.Context, n int64, maxWait time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.n.Load() >= n || d.done.Load() {
		return nil
	}
	if maxWait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxWait)
		defer cancel()
	}
	stop := context.AfterFunc(ctx, func() {
		d.mu.Lock()
		d.cond.Broadcast()
		d.mu.Unlock()
	})
	defer stop()
	for d.n.Load() < n && !d.done.Load() && ctx.Err() == nil {
		d.cond.Wait()
	}
	if maxWait > 0 && ctx.Err() == context.DeadlineExceeded {
		return nil
	}
	return ctx.Err()
}

// readAt snapshots the published length under the read lock. The backing
// store may have switched or been released since the fast readiness check.
func (d *Download) readAt(b []byte, off int64) (int, error) {
	d.storage.RLock()
	defer d.storage.RUnlock()
	n := min(int64(len(b)), d.n.Load()-off)
	if n <= 0 {
		return 0, nil
	}
	if d.file == nil {
		copied := 0
		for copied < int(n) {
			k := copy(b[copied:n], d.data[off/memoryPage][off%memoryPage:])
			off += int64(k)
			copied += k
		}
		return copied, nil
	}
	return d.file.ReadAt(b[:n], off)
}

// A downloadReader reads a download from an offset, waiting for its bytes.
type downloadReader struct {
	d   *Download
	pos int64
}

func (r *downloadReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	d := r.d
	if d.n.Load() <= r.pos && !d.done.Load() {
		d.waitFor(r.pos + 1)
	}
	if d.n.Load() <= r.pos {
		return 0, cmp.Or(d.Err(), io.EOF)
	}
	n, err := d.readAt(p, r.pos)
	if n == 0 {
		return 0, cmp.Or(err, d.Err(), io.ErrUnexpectedEOF)
	}
	r.pos += int64(n)
	return n, nil
}
