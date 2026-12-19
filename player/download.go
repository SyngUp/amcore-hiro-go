package player

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"os"
	"sync"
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
	mu      sync.Mutex
	cond    sync.Cond
	file    *os.File // where the song is, or nil: then data
	data    [][]byte
	live    *liveStream
	indexed *stream.Index // source-byte progress, never a cache-file length
	seeks   seekCache
	n       int64 // the bytes in so far
	size    int64 // expected, or 0 if unknown
	done    bool
	err     error
	cancel  context.CancelFunc
	// part is the file's path until the cache keeps it, which keep does
	// once the song has all come in: the path it is at then.
	part string
	keep func(part string, n int64) (string, bool)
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
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	d := &Download{size: size, cancel: cancel, users: 2}
	d.cond.L = &d.mu
	if part != nil {
		d.file, d.part, d.keep = part, part.Name(), keep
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
// Called by the sole writer with d.mu held. Never reserve by reported size.
func (d *Download) memoryTail() []byte {
	if d.n%memoryPage == 0 {
		d.data = append(d.data, make([]byte, memoryPage))
	}
	return d.data[len(d.data)-1][d.n%memoryPage:]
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
	d := &Download{file: f, n: size, size: size, done: true, cancel: func() {}, users: 1}
	d.cond.L = &d.mu
	return d
}

func (d *Download) run(ctx context.Context, url string, opts DownloadOptions) {
	defer d.release()
	err := playback.RedactURLs(d.fetch(ctx, url, opts))
	if err == nil && d.part != "" && d.keep != nil {
		d.hand()
	}
	d.mu.Lock()
	d.done = true
	if d.err == nil {
		d.err = err
	}
	d.cond.Broadcast()
	d.mu.Unlock()
}

// Err reports a terminal transfer error, if any.
func (d *Download) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// write adds b to what is in. Only run writes, so it reads the file and what
// is in without the lock, which guards them from readers.
func (d *Download) write(b []byte) {
	if d.file != nil {
		if _, err := d.file.Write(b); err != nil {
			d.toMemory()
		}
	}
	d.mu.Lock()
	if d.file != nil {
		d.n += int64(len(b))
	} else {
		for len(b) > 0 {
			n := copy(d.memoryTail(), b)
			d.n += int64(n)
			b = b[n:]
		}
	}
	d.cond.Broadcast()
	d.mu.Unlock()
}

// toMemory moves the song into memory from a file that takes no more, as on a
// full disk: it plays on, but is not kept.
func (d *Download) toMemory() {
	d.mu.Lock()
	defer d.mu.Unlock()
	size := d.n
	d.n = 0
	for d.n < size {
		page := d.memoryTail()
		got, err := d.file.ReadAt(page[:min(int64(len(page)), size-d.n)], d.n)
		d.n += int64(got)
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
}

// hand gives the song, all in, to the cache, and reads it from where it is
// kept. Windows moves no file that is open: it closes the file first, and
// opens it again where it went, while no one reads it.
func (d *Download) hand() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.done || d.err != nil || d.file == nil || d.part == "" {
		return
	}
	d.file.Close()
	path, ok := d.keep(d.part, d.n)
	f, err := os.Open(path)
	if err != nil {
		d.file, d.n, d.done, d.err = nil, 0, true, err
		return
	}
	d.file = f
	if ok {
		d.part = ""
	}
}

// Close stops the download and wakes its readers: the stream lets the song go.
func (d *Download) Close() {
	d.cancel()
	d.seeks.clear()
	d.mu.Lock()
	if !d.done {
		d.done, d.err = true, context.Canceled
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
	if d.file != nil {
		d.file.Close()
	}
	if d.part != "" {
		os.Remove(d.part)
	}
	d.file, d.data, d.n, d.part = nil, nil, 0, ""
}

// Done reports whether the download has finished (completely, with an error, or closed).
func (d *Download) Done() bool {
	if d == nil {
		return true
	}
	d.mu.Lock()
	done := d.done
	d.mu.Unlock()
	return done
}

// Progress returns the share of the song downloaded so far.
func (d *Download) Progress() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done && d.err == nil {
		return 1
	}
	if d.indexed != nil {
		return d.indexed.Progress()
	}
	if d.size <= 0 {
		return 0
	}
	return float64(d.n) / float64(d.size)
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
		if d.done || d.closed || d.live != nil {
			return true
		}
		if d.indexed != nil {
			return schedule.PrefetchReady(d.indexed.Progress(), 1)
		}
		if d.size > 0 {
			return schedule.PrefetchReady(float64(d.n), float64(d.size))
		}
		return d.n >= minUnknownBytes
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
	if d.n >= n || d.done {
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
	for d.n < n && !d.done && ctx.Err() == nil {
		d.cond.Wait()
	}
	if maxWait > 0 && ctx.Err() == context.DeadlineExceeded {
		return nil
	}
	return ctx.Err()
}

// readAt reads into b what is in from off, as much as fits. Its caller holds
// the lock.
func (d *Download) readAt(b []byte, off int64) (int, error) {
	n := min(int64(len(b)), d.n-off)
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
	d := r.d
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.n <= r.pos && !d.done {
		d.cond.Wait()
	}
	if d.n <= r.pos {
		if d.err != nil {
			return 0, d.err
		}
		return 0, io.EOF
	}
	n, err := d.readAt(p, r.pos)
	if n == 0 {
		return 0, cmp.Or(err, io.ErrUnexpectedEOF)
	}
	r.pos += int64(n)
	return n, nil
}
