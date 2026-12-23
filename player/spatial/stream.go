package spatial

import (
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/eac3"
	"github.com/SyngUp/amcore-hiro-go/player/internal/jsyield"
)

const (
	sceneRingSize = 128 // ~4.1 s @ 48 kHz (128 * 1536 / 48000)
	sceneRingMask = sceneRingSize - 1
)

// Stream decodes an EC-3 MP4 to a fixed output layout. It implements
// player/audio.Decoder. The caller owns the input and must serialize Read
// and SetPosition. Len, SetOrientation, SetHeadModel, SetBinauralOptions,
// BinauralOptions, SetObjectMix, ObjectMix, SetTuning, Tuning, SetTelemetry,
// and SceneAt may be called concurrently.
type Stream struct {
	core     *eac3.MP4Decoder
	dec      Decoder
	out      *Renderer
	listener *Listener
	len      atomic.Int64
	pos      int64
	skip     int64
	end      bool
	err      error
	buf      [Samples * maxSpeakers]float32
	rest     []float32

	telemetry   atomic.Bool
	sceneMu     sync.Mutex
	sceneRing   [sceneRingSize]SceneSnapshot
	sceneHead   int
	sceneCount  int
	lastSnap    SceneSnapshot
	hasLastSnap bool
}

// OpenMP4 opens progressive or fragmented MP4 without decoding the entire
// track. It validates the actual first pair of JOC and OAMD payloads, even
// when the sample entry has lost its optional dec3 extension.
func OpenMP4(r io.ReadSeeker, layout Layout) (*Stream, error) {
	return OpenMP4WithOptions(r, layout, BinauralOptions{})
}

// OpenMP4WithOptions is like OpenMP4, configuring binaural head model, room
// externalization, and optional dynamics when layout is Binaural.
func OpenMP4WithOptions(r io.ReadSeeker, layout Layout, opts BinauralOptions) (*Stream, error) {
	md, err := eac3.OpenMP4(r, eac3.MP4Options{})
	if err != nil {
		return nil, err
	}
	return NewStreamWithOptions(md, layout, opts)
}

// NewStream takes over the packet cursor of an existing discrete MP4 decoder,
// resets it to the start and uses its DRC, dither and edit-list settings.
func NewStream(md *eac3.MP4Decoder, layout Layout) (*Stream, error) {
	return NewStreamWithOptions(md, layout, BinauralOptions{})
}

// NewStreamWithOptions is like NewStream with custom BinauralOptions.
func NewStreamWithOptions(md *eac3.MP4Decoder, layout Layout, opts BinauralOptions) (*Stream, error) {
	if md == nil || md.Codec() != "ec-3" {
		return nil, ErrNoJOC
	}
	out, err := NewRendererWithOptions(layout, md.SampleRate(), opts)
	if err != nil {
		return nil, err
	}
	md.Decoder().SetDecodeDependent(true)
	s := &Stream{core: md, out: out}
	if layout == Binaural {
		s.listener = new(Listener)
	}
	if err := s.SetPosition(0); err != nil {
		return nil, err
	}
	return s, nil
}

// SampleRate returns the PCM rate in Hz.
func (s *Stream) SampleRate() int { return s.core.SampleRate() }

// Channels returns the number of interleaved output channels.
func (s *Stream) Channels() int { return s.out.layout.Channels() }

// ChannelMask returns the speaker positions in WAVEFORMATEXTENSIBLE order.
func (s *Stream) ChannelMask() uint32 { return s.out.layout.ChannelMask() }

// Len returns presentation samples per channel, or -1 until the duration of
// a fragmented track becomes known.
func (s *Stream) Len() int64 { return s.len.Load() }

// Listener shares the latest head pose across concurrent headphone streams.
// Its zero value faces forward. It has no device or sensor dependencies.
type Listener struct {
	mu     sync.Mutex
	pose   rotation
	raw    Orientation
	source func() Orientation
}

// SetOrientation affects newly rendered frames and queued metadata transitions.
// Calling SetOrientation clears any dynamic pose source set by SetSource.
func (l *Listener) SetOrientation(o Orientation) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.pose.set(o); err != nil {
		return err
	}
	l.raw = o
	l.source = nil
	return nil
}

// Orientation returns the current listener orientation in degrees (polling
// the dynamic pose source if bound, otherwise returning the fixed orientation).
func (l *Listener) Orientation() Orientation {
	l.mu.Lock()
	fn := l.source
	raw := l.raw
	l.mu.Unlock()
	if fn == nil {
		return raw
	}
	return fn()
}

// SetSource binds a dynamic orientation provider (such as headtrack.Tracker.Orientation)
// polled right before each rendered binaural frame. Passing nil reverts to the
// last fixed orientation.
func (l *Listener) SetSource(fn func() Orientation) {
	l.mu.Lock()
	l.source = fn
	l.mu.Unlock()
}

func (l *Listener) current() rotation {
	rot, _ := l.currentWithOrientation()
	return rot
}

func (l *Listener) currentWithOrientation() (rotation, Orientation) {
	l.mu.Lock()
	fn := l.source
	pose := l.pose
	raw := l.raw
	l.mu.Unlock()
	if fn == nil {
		return pose, raw
	}
	o := fn()
	var live rotation
	if err := live.set(o); err != nil {
		return pose, raw
	}
	return live, o
}

// UseListener binds a shared pose to a headphone stream. Call this before
// handing the stream to a player, without concurrent calls on the stream.
func (s *Stream) UseListener(l *Listener) error {
	if s.listener == nil || l == nil {
		return unsupported("a listener requires a binaural stream")
	}
	s.listener = l
	return nil
}

// SetOrientation updates this stream's listener, shared if UseListener was called.
func (s *Stream) SetOrientation(o Orientation) error {
	if s.listener == nil {
		return unsupported("head orientation requires binaural output")
	}
	return s.listener.SetOrientation(o)
}

// SetHeadModel hot-swaps the active SADIE II head model on a live binaural
// stream without restarting playback. Safe for concurrent calls during Read.
func (s *Stream) SetHeadModel(head string) error {
	return s.out.SetHeadModel(head)
}

// SetBinauralOptions live hot-swaps head model / CustomIR, room
// externalization, and dynamics on a binaural stream without restarting audio.
// Safe for concurrent calls during Read.
func (s *Stream) SetBinauralOptions(opts BinauralOptions) error {
	return s.out.SetBinauralOptions(opts)
}

// BinauralOptions returns the stream's normalized binaural options (excluding CustomIR).
func (s *Stream) BinauralOptions() BinauralOptions {
	return s.out.BinauralOptions()
}

// SetObjectMix updates per-object solo and mute masks on the stream's renderer.
// Safe for concurrent calls during Read.
func (s *Stream) SetObjectMix(mix ObjectMix) {
	s.out.SetObjectMix(mix)
}

// ObjectMix returns the stream's latest per-object solo and mute masks.
func (s *Stream) ObjectMix() ObjectMix {
	return s.out.ObjectMix()
}

// SetTuning validates and updates the stream renderer's 6DoF offset, height
// scale, and directional focus. Safe for concurrent calls during Read.
func (s *Stream) SetTuning(t Tuning) error {
	return s.out.SetTuning(t)
}

// Tuning returns the stream's latest normalized spatial tuning.
func (s *Stream) Tuning() Tuning {
	return s.out.Tuning()
}

// SetTelemetry enables or disables SceneAt snapshot queries. The underlying
// fixed-size scene ring stays warm across toggles (zero allocations per unit)
// so re-entering an interactive spatial view sees live object positions and
// levels immediately on the first frame instead of waiting for the audio
// read-ahead buffer to drain.
func (s *Stream) SetTelemetry(enabled bool) {
	s.telemetry.Store(enabled)
}

// Telemetry reports whether SceneSnapshot capture is currently enabled.
func (s *Stream) Telemetry() bool {
	return s.telemetry.Load()
}

func (s *Stream) clearScenes() {
	s.sceneMu.Lock()
	s.sceneHead = 0
	s.sceneCount = 0
	s.hasLastSnap = false
	s.sceneMu.Unlock()
}

func (s *Stream) pushScene(snap SceneSnapshot) {
	s.sceneMu.Lock()
	s.sceneRing[s.sceneHead] = snap
	s.sceneHead = (s.sceneHead + 1) & sceneRingMask
	if s.sceneCount < sceneRingSize {
		s.sceneCount++
	}
	s.lastSnap = snap
	s.hasLastSnap = true
	s.sceneMu.Unlock()
}

// SceneAt returns the SceneSnapshot covering presentation frame (or the
// nearest unit within 2*Samples when slightly ahead or behind). During warm-up
// right after enabling telemetry or while paused, it falls back gracefully to
// the earliest buffered or initial static snapshot updated with live controls.
func (s *Stream) SceneAt(frame int64) (SceneSnapshot, bool) {
	if !s.telemetry.Load() {
		return SceneSnapshot{}, false
	}
	s.sceneMu.Lock()
	defer s.sceneMu.Unlock()
	const maxTolerance = 2 * Samples
	bestIdx := -1
	bestDist := int64(maxTolerance + 1)
	var oldestIdx = -1
	for i := range s.sceneCount {
		idx := (s.sceneHead - 1 - i) & sceneRingMask
		snap := &s.sceneRing[idx]
		if snap.Frame <= frame && frame < snap.Frame+Samples {
			return *snap, true
		}
		var dist int64
		if frame < snap.Frame {
			dist = snap.Frame - frame
		} else {
			dist = frame - (snap.Frame + Samples - 1)
		}
		if dist < bestDist {
			bestDist = dist
			bestIdx = idx
		}
		oldestIdx = idx
	}
	if bestIdx >= 0 {
		return s.sceneRing[bestIdx], true
	}
	// Right after enabling telemetry mid-stream, the audio buffer may hold up
	// to ~1.5 s of older PCM before the newly captured frames are heard.
	if oldestIdx >= 0 {
		oldest := s.sceneRing[oldestIdx]
		if frame < oldest.Frame && oldest.Frame-frame <= int64(2*max(s.SampleRate(), 48000)) {
			return oldest, true
		}
	}
	// Paused near the last captured frame (e.g. startup before ring advances):
	// return the track layout with zeroed audio meters and live settings, while
	// rejecting far out-of-range frame queries.
	maxWindow := int64(2 * max(s.SampleRate(), 48000))
	if s.hasLastSnap {
		delta := frame - s.lastSnap.Frame
		if delta >= -maxWindow && delta <= maxWindow {
			snap := s.lastSnap
			snap.Frame = frame
			snap.LFERMS, snap.LFEPeak = 0, 0
			if s.listener != nil {
				snap.Orientation = s.listener.Orientation()
			}
			snap.Tuning = s.out.Tuning()
			snap.Mix = s.out.ObjectMix()
			opts := s.out.BinauralOptions()
			snap.Head, snap.Room, snap.Dynamics = opts.Head, opts.Room, opts.Dynamics
			for i := range snap.Objects {
				snap.Object[i].RMS = 0
				snap.Object[i].Peak = 0
				snap.Object[i].Muted = snap.Mix.Muted(i)
				snap.Object[i].Soloed = snap.Mix.Soloed(i)
				snap.Object[i].Audible = snap.Mix.Audible(i)
			}
			return snap, true
		}
	}
	return SceneSnapshot{}, false
}

// SetPosition seeks in presentation samples per channel. Decode whole access
// units to warm the IMDCT, phase filter, QMF, previous matrix, deferred OAMD
// updates and convolution. Only the final interleaved output is trimmed.
func (s *Stream) SetPosition(frame int64) error {
	frame = max(0, frame)
	for preroll := 6; ; preroll *= 2 {
		if err := s.restart(frame, preroll); err != nil {
			return err
		}
		if s.err == io.EOF || s.skip-int64(s.out.Latency())-s.core.Priming() >= frame {
			return nil // at EOF or decoding from the first packet
		}
		// An interrupted ramp starts from the instantaneous previous gain.
		// A chain of those can span arbitrarily many access units. Look
		// farther back until one ramp completes, leaving at least one more
		// whole unit for the headphone FIR before the requested sample.
		for i := 0; s.skip >= 2*Samples; i++ {
			jsyield.BeforeWork()
			var fillStart time.Time
			if runtime.GOOS == "js" {
				fillStart = time.Now()
			}
			if s.err = s.fill(); s.err != nil {
				return s.err
			}
			if s.end {
				s.err = io.ErrUnexpectedEOF
				return s.err
			}
			s.skip -= Samples
			s.rest = nil
			// The last event from a skipped unit can occur at 4094-1536
			// and its ramp can last 2048 samples. By the fourth rendered
			// unit, reaching any target erases all earlier gain history.
			if i >= 3 && s.out.reached {
				return nil
			}
			if runtime.GOOS == "js" {
				// Let the browser's single main thread handle UI frames &
				// clicks during multi-packet EC-3 preroll on pause/seek.
				jsyield.AfterWork(time.Since(fillStart))
			}
		}
	}
}

func (s *Stream) restart(frame int64, preroll int) error {
	skip, err := s.core.SeekAccessUnit(frame, preroll)
	if err != nil {
		s.err = err
		return err
	}
	s.len.Store(s.core.Len())
	s.dec.Reset()
	s.out.Reset()
	s.clearScenes()
	s.rest, s.end, s.err = nil, false, nil
	s.pos = frame
	s.skip = skip + int64(s.out.Latency())
	if n := s.Len(); n >= 0 && s.pos >= n {
		s.pos = n
		s.err = io.EOF
		return nil
	}
	_, s.err = s.decode()
	return s.err
}

func (s *Stream) decode() (*Frame, error) {
	packet, n, err := s.core.NextAccessUnit()
	if err != nil {
		return nil, err
	}
	if len(packet) != s.core.Decoder().AccessUnitSize() {
		return nil, invalid("incomplete or extra substream in MP4 sample")
	}
	if n != Samples {
		return nil, unsupported("JOC access unit with %d samples", n)
	}
	f, err := s.dec.Decode(s.core.Decoder())
	if err == nil && s.dec.pending.ISF != 0 {
		return nil, unsupported("ISF rendering")
	}
	return f, err
}

// fill emits the previous access unit once the next one has supplied the
// necessary lookahead. End of input drains the two filters in signal order.
func (s *Stream) fill() error {
	if s.end {
		n, err := s.out.Drain(s.buf[:])
		if err != nil {
			return err
		}
		if n == 0 {
			if s.pos < s.Len() {
				return io.ErrUnexpectedEOF
			}
			return io.EOF
		}
		s.rest = s.buf[:n]
		return nil
	}
	f, err := s.decode()
	if errors.Is(err, io.EOF) {
		// Fragmented streams often carry an approximate mdhd duration patched
		// from HLS #EXTINF totals or rounded milliseconds; tolerate a
		// sub-access-unit overstatement (< Samples) while still flagging empty
		// or genuinely truncated streams missing one or more access units.
		actual := s.core.Len()
		if expected := s.Len(); expected > 0 && (actual <= 0 || expected-actual >= Samples) {
			return io.ErrUnexpectedEOF
		}
		s.len.Store(actual)
		s.end = true
		f = s.dec.Flush()
	} else if err != nil {
		return err
	}
	var orient Orientation
	if l := s.listener; l != nil {
		s.out.rotation, orient = l.currentWithOrientation()
	}
	s.out.measureSpeakers = true
	if err = s.out.Render(f, s.buf[:]); err != nil {
		return err
	}
	// Compute unitFrame after Render so lazy dynamics lookahead activation in
	// syncOptions is reflected immediately in the captured scene timestamp.
	unitFrame := s.pos - s.skip + int64(s.out.Latency())
	snap := captureSceneSnapshot(f, unitFrame, s.SampleRate(), s.out.layout, orient, s.out.tuningState, s.out.mixState, s.out.BinauralOptions(), s.out.lastSpeakerRMS)
	s.pushScene(snap)
	s.rest = s.buf[:Samples*s.Channels()]
	return nil
}

// Read writes whole interleaved frames and returns the number of float32
// values. Errors remain visible until the next seek. Samples are unclipped.
func (s *Stream) Read(dst []float32) (int, error) {
	ch := s.Channels()
	if len(dst) == 0 {
		return 0, nil
	}
	if len(dst) < ch {
		return 0, io.ErrShortBuffer
	}
	for len(s.rest) == 0 && s.err == nil {
		if n := s.Len(); n >= 0 && s.pos >= n {
			s.err = io.EOF
			break
		}
		var fillStart time.Time
		if runtime.GOOS == "js" && s.skip > 0 {
			jsyield.BeforeWork()
			fillStart = time.Now()
		}
		s.err = s.fill()
		drop := min(s.skip, int64(len(s.rest)/ch))
		s.skip -= drop
		s.rest = s.rest[int(drop)*ch:]
		if runtime.GOOS == "js" && len(s.rest) == 0 && s.err == nil && !fillStart.IsZero() {
			jsyield.AfterWork(time.Since(fillStart))
		}
	}
	if s.err != nil {
		return 0, s.err
	}
	frames := min(len(dst)/ch, len(s.rest)/ch)
	if n := s.Len(); n >= 0 {
		if s.pos >= n {
			s.err = io.EOF
			return 0, s.err
		}
		frames = int(min(int64(frames), n-s.pos))
	}
	n := copy(dst, s.rest[:frames*ch])
	s.rest = s.rest[n:]
	s.pos += int64(frames)
	return n, nil
}
