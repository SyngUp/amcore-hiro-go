package audio

import (
	"context"
	"io"
	"runtime"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/internal/jsyield"
)

// A memSource reads a sound's samples.
type memSource struct {
	samples    []float32
	channels   int
	pos        int // sample
	loop       bool
	start, end int64 // the frames looped, end 0 for all
}

func (s *memSource) read(dst []float32) (int, bool) {
	n := 0
	for n < len(dst) {
		limit := len(s.samples)
		if s.loop && s.end > 0 {
			limit = min(limit, int(s.end)*s.channels)
		}
		if s.pos >= limit {
			if !s.loop || limit == 0 {
				return n / s.channels, true
			}
			s.pos = int(s.start) * s.channels
			if s.pos >= limit {
				s.pos = 0
			}
		}
		c := copy(dst[n:], s.samples[s.pos:limit])
		c -= c % s.channels
		if c == 0 {
			break
		}
		n += c
		s.pos += c
	}
	return n / s.channels, false
}

func (s *memSource) seek(frame int64) {
	s.pos = int(min(frame*int64(s.channels), int64(len(s.samples))))
}

func (s *memSource) setLoop(loop bool, start, end int64) {
	s.loop, s.start, s.end = loop, start, end
}
func (s *memSource) close() {}

const (
	decodeBlockFrames     = 2048
	lowLatencyBlockFrames = 512
)

// A stream decodes ahead of a voice on a goroutine of its own, into a ring
// the voice reads without waiting.
type stream struct {
	d        Decoder
	linear   bool // a forward-only decoder must keep its ring across device flushes
	channels int  // of d
	keep     int  // channels kept: 1..MaxChannels

	mu        sync.Mutex
	cond      sync.Cond
	ring      []float32 // frames of keep channels
	target    int       // samples requested for a scheduled crossfade
	maxAhead  int       // optional decoded read-ahead cap in samples (0 = full ring)
	minWrite  int       // minimum source frames required for a single output write
	prebuffer int       // samples required before the first read
	priming   bool      // after an open or seek, never on a loop wrap
	notify    bool      // output is waiting for decoded samples
	r, n      int       // where the next sample is read, and how many there are
	loop      bool
	start     int64 // the frames looped, end 0 for all
	end       int64
	pos       int64              // the frame d decodes next
	wrap      bool               // d decoded to the loop's end: it goes on from its start
	atEOF     bool               // d reached its end
	err       error              // terminal decoder error, cleared by a seek
	seekTo    int64              // where to seek d next, or -1
	gen       int                // counts seeks, to drop what was decoded before one
	cancel    context.CancelFunc // wakes an in-flight read or seek in this generation
	readyCh   chan struct{}      // closed when ring advances, hits EOF, or closes
	closed    bool
}

func newStream(d Decoder, prebuffer, maxAhead int) *stream {
	return newStreamWithFloor(d, prebuffer, maxAhead, 0)
}

func newStreamWithFloor(d Decoder, prebuffer, maxAhead, minWrite int) *stream {
	ch := max(d.Channels(), 1)
	s := &stream{d: d, channels: ch, keep: min(ch, MaxChannels), minWrite: max(minWrite, 0), seekTo: -1}
	if capability, ok := d.(interface{ Seekable() bool }); ok {
		s.linear = !capability.Seekable()
	}
	s.cond.L = &s.mu
	// About a second ahead.
	frames := max(d.SampleRate(), 4096)
	s.ring = make([]float32, frames*s.keep)
	if maxAhead > 0 {
		capFrames := min(max(maxAhead, 2*lowLatencyBlockFrames), frames)
		s.maxAhead = capFrames * s.keep
	}
	// The decode goroutine waits for space for a full read. Leave that
	// space even when a decoder returns just one frame per call.
	limit, block := s.readLimit()
	maxPrebuffer := max(0, limit/s.keep-block)
	s.prebuffer = min(max(prebuffer, 0), maxPrebuffer) * s.keep
	s.priming = s.prebuffer > 0
	go s.decode()
	return s
}

func (s *stream) readLimit() (limit, block int) {
	limit = len(s.ring)
	block = decodeBlockFrames
	if s.maxAhead > 0 && s.maxAhead < limit && s.target <= len(s.ring) {
		capFrames := s.maxAhead / s.keep
		if s.minWrite > 0 {
			// Ensure a capped stream always holds at least one full output
			// write plus one decode block of headroom so decode() refills past
			// a full write before sleeping instead of leaving zeroed tails.
			block = lowLatencyBlockFrames
			if capFrames > 2*decodeBlockFrames || s.minWrite+lowLatencyBlockFrames > 2*decodeBlockFrames {
				block = decodeBlockFrames
			}
			capFrames = max(capFrames, s.minWrite+block)
		} else if capFrames <= 2*decodeBlockFrames {
			block = lowLatencyBlockFrames
		}
		if capFrames*s.keep < limit {
			limit = capFrames * s.keep
		} else {
			block = decodeBlockFrames
		}
	}
	return limit, block
}

func (s *stream) setMinWrite(frames int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	frames = max(frames, 0)
	if s.minWrite == frames {
		return
	}
	s.minWrite = frames
	s.cond.Signal()
}

func (s *stream) setMaxAhead(frames, minWrite int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.minWrite = max(minWrite, 0)
	if frames <= 0 {
		s.maxAhead = 0
	} else {
		ringFrames := len(s.ring) / s.keep
		capFrames := min(max(frames, 2*lowLatencyBlockFrames), ringFrames)
		s.maxAhead = capFrames * s.keep
	}
	s.cond.Signal()
}

// reserveTail asks the decoder to hold the overlap plus its usual read-ahead.
// At 192 kHz stereo the 16 MiB bound still covers a nine-second fade. Longer
// requests can use the duration estimate until the decoder reaches EOF.
func (s *stream) reserveTail(frames float64) bool {
	const maxSamples = (16 << 20) / 4
	if frames > float64(maxSamples/s.keep) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if target := int(frames) * s.keep; target > s.target {
		s.target = target
		s.cond.Signal()
	}
	return true
}

func (s *stream) decode() {
	interruptible, _ := s.d.(interface{ SetReadContext(context.Context) })
	buf := make([]float32, decodeBlockFrames*s.channels)
	var kept []float32
	if s.keep != s.channels {
		kept = make([]float32, decodeBlockFrames*s.keep)
	}
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	for {
		if s.notify {
			s.notify = false
			signalOutput()
		}
		var limit, block int
		for {
			limit, block = s.readLimit()
			if s.closed || s.target > len(s.ring) || s.seekTo >= 0 || s.wrap {
				break
			}
			if (!s.atEOF || s.loop) && limit-s.n >= block*s.keep {
				break
			}
			s.cond.Wait()
		}
		if s.closed {
			if c, ok := s.d.(io.Closer); ok {
				c.Close()
			}
			return
		}
		// Install the context on the decode goroutine, before unlocking.
		// A seek racing the very first read can then never miss its wakeup.
		if interruptible != nil && s.cancel == nil {
			ctx, cancel := context.WithCancel(context.Background())
			s.cancel = cancel
			interruptible.SetReadContext(ctx)
		}
		if s.target > len(s.ring) {
			// Allocate off the mixer thread. Reads and seeks may change the
			// ring's unread span while the lock is released.
			size := s.target
			locked = false
			s.mu.Unlock()
			ring := make([]float32, size)
			s.mu.Lock()
			locked = true
			n := copy(ring[:s.n], s.ring[s.r:])
			copy(ring[n:s.n], s.ring[:s.n-n])
			s.ring, s.r = ring, 0
			continue
		}
		if s.seekTo >= 0 || s.wrap || s.atEOF {
			// A seek, or a loop back to its start.
			to := s.seekTo
			if to < 0 {
				to = s.start
			}
			s.seekTo, s.wrap = -1, false
			gen := s.gen
			locked = false
			s.mu.Unlock()
			jsyield.BeforeWork()
			var start time.Time
			if runtime.GOOS == "js" {
				start = time.Now()
			}
			err := s.d.SetPosition(to)
			if runtime.GOOS == "js" {
				// Yield via a JS macrotask rather than time.Sleep(1ms) so
				// heavy seeks/pause-rewinds (e.g. EC-3 JOC preroll) always
				// return control to Chrome's event loop instead of waking
				// synchronously on Go's timer heap while another goroutine runs.
				jsyield.AfterWork(min(time.Since(start), jsyield.DefaultTurnBudget))
			}
			s.mu.Lock()
			locked = true
			if gen == s.gen {
				// Where it cannot go, the stream ends.
				s.atEOF = err != nil
				s.err = err
				s.loop = s.loop && err == nil
				s.pos = to
				if s.atEOF {
					s.broadcastReadyLocked()
				}
			}
			continue
		}
		gen := s.gen
		readBuf := buf[:block*s.channels]
		locked = false
		s.mu.Unlock()
		jsyield.BeforeWork()
		var readStart time.Time
		if runtime.GOOS == "js" {
			readStart = time.Now()
		}
		n, err := s.d.Read(readBuf)
		n -= n % s.channels
		samples := readBuf[:n]
		if kept != nil {
			k := 0
			for i := 0; i < n; i += s.channels {
				k += copy(kept[k:], buf[i:i+s.keep])
			}
			samples = kept[:k]
		}
		if runtime.GOOS == "js" {
			// On single-threaded WebAssembly, back-to-back in-memory decodes
			// (especially refilling cur + ahead rings together after leaving
			// low-latency Spatial mode) otherwise ping-pong Go timers inside a
			// single _resume() call and starve the browser main thread for
			// >170 ms. Coordinate a shared per-turn budget and yield via a JS
			// setTimeout macrotask.
			jsyield.AfterWork(time.Since(readStart))
		}
		s.mu.Lock()
		locked = true
		if gen != s.gen {
			// Seeked meanwhile.
			continue
		}
		frames := int64(n / s.channels)
		if s.loop && s.end > 0 && s.pos+frames >= s.end {
			// Past the loop's end: what is before it, then its start.
			samples = samples[:max(s.end-s.pos, 0)*int64(s.keep)]
			s.wrap = true
		}
		s.pos += frames
		for len(samples) > 0 {
			w := (s.r + s.n) % len(s.ring)
			c := copy(s.ring[w:min(len(s.ring), w+len(s.ring)-s.n)], samples)
			s.n += c
			samples = samples[c:]
		}
		if err != nil || n == 0 {
			// The end, or an error, which ends the stream as well.
			s.atEOF = true
			if err != io.EOF {
				if err == nil {
					err = io.ErrNoProgress
				}
				s.err = err
				// A decoder that fails or makes no progress loops no more.
				s.loop = false
			}
		}
		s.broadcastReadyLocked()
	}
}

func (s *stream) broadcastReadyLocked() {
	if s.readyCh != nil {
		close(s.readyCh)
		s.readyCh = nil
	}
}

func (s *stream) waitReady(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return context.Canceled
		}
		// Ensure at least ~333 ms of decoded PCM (1/3 of the 1-second ring) is
		// buffered before reporting ready so high-sample-rate streams (96/192 kHz)
		// do not immediately starve after Start(). Short tracks satisfy s.atEOF.
		minReady := max(lowLatencyBlockFrames, len(s.ring)/s.keep/3) * s.keep
		want := max(s.threshold(s.prebuffer), s.threshold(minReady))
		if s.seekTo < 0 && (s.n >= want || s.atEOF) {
			err := s.err
			s.mu.Unlock()
			return err
		}
		ch := s.readyCh
		if ch == nil {
			ch = make(chan struct{})
			s.readyCh = ch
		}
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Check and arm under the same lock as the decoder's publication. EOF
// (including a failed seek) must reach the mixer even with an empty ring.
func (s *stream) readyForWrite(frames int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	need := frames * s.keep
	if s.priming {
		need = max(need, s.prebuffer)
	}
	// Leave room for the next full decoder block even at a capped rate.
	s.notify = !s.atEOF && s.n < s.threshold(need)
	return !s.notify
}

func (s *stream) threshold(samples int) int {
	limit, block := s.readLimit()
	return min(samples, max(0, limit-block*s.keep))
}

func (s *stream) read(dst []float32) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit, block := s.readLimit()
	if s.priming {
		if s.n < s.threshold(s.prebuffer) && !s.atEOF {
			return 0, false
		}
		s.priming = false
	}
	want := min(len(dst), s.n)
	want -= want % s.keep
	got := 0
	for got < want {
		c := copy(dst[got:want], s.ring[s.r:])
		got += c
		s.r = (s.r + c) % len(s.ring)
		s.n -= c
	}
	if got > 0 && limit-s.n >= block*s.keep {
		s.cond.Signal()
	}
	ended := got < len(dst)/s.keep*s.keep && s.n == 0 && s.atEOF && !s.loop && s.seekTo < 0
	return got / s.keep, ended
}

// skipBuffered advances a primed stream in place. Preserve enough PCM for
// the first device write and let the decoder refill behind it.
func (s *stream) skipBuffered(frames int64, keepFrames int) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.linear || s.seekTo >= 0 || (s.priming && s.n < s.threshold(s.prebuffer) && !s.atEOF) {
		return 0
	}
	frames = min(frames, int64(s.n/s.keep-max(1, keepFrames)))
	if frames <= 0 {
		return 0
	}
	n := int(frames) * s.keep
	s.r = (s.r + n) % len(s.ring)
	s.n -= n
	s.priming = false
	s.cond.Signal()
	return frames
}

func (s *stream) seek(frame int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seekTo = frame
	s.err = nil
	s.atEOF, s.wrap = false, false
	s.priming = s.prebuffer > 0
	s.r, s.n = 0, 0
	s.gen++
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.cond.Signal()
}

func (s *stream) setLoop(loop bool, start, end int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wrap && !loop {
		// Looping no more at its end: from there, where it decoded past.
		s.wrap, s.seekTo = false, s.end
	}
	s.loop, s.start, s.end = loop, start, end
	s.cond.Signal()
}

func (s *stream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.broadcastReadyLocked()
	s.cond.Signal()
}
