// Package audio plays sound: effects decoded into memory, music streamed
// as it plays, and sound an app makes itself, mixed in Go and sent to the
// system's audio output:
//
//	click, err := audio.DecodeSound(clickWAV) // decoded once
//	...
//	click.Play() // as often as it sounds, over itself
//
//	music, err := audio.OpenStream(f) // decoded as it plays
//	music.SetLoop(true).SetVolume(0.6).Play()
//
// WAV decodes out of the box; import audio/vorbis for Ogg Vorbis and
// audio/mp3 for MP3, which register themselves as image's formats do.
//
// The output opens when something first plays and closes a few seconds
// after everything stopped. Where no output can open, players still play
// on time, unheard, and Err says why. Every function and method is safe
// to call from any goroutine.
//
// It is MyGo's package audio (github.com/egoist/mygo/audio, MIT), kept here
// so that the output can follow the music's own sample rate. The MIT license
// is beside this package in LICENSE.
package audio

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// The default output is stereo. The mixer follows the newest voice's
// sample rate and speaker positions, up to a discrete 7.1.4 output.
const (
	channels    = 2
	MaxChannels = 12
)

// defaultRate is the output's rate before anything played.
const defaultRate = 48000

// The output's format and ramp length (5 ms), under mu: the device open runs at it.
var (
	sampleRate     = defaultRate
	outChannels    = channels
	outLayout      = stereoLayout
	outWriteFrames = 0
	rampFrames     = defaultRate / 200
)

// The rates the output opens at. A player's beyond them plays resampled.
const (
	lowestRate  = 8000
	highestRate = 384000
)

// mu guards the voices playing and the state of every player.
var mu sync.Mutex

// A Decoder decodes audio as interleaved float32 samples in [-1, 1], one
// per channel for each frame. Formats registered with RegisterFormat
// return one; implement one to play sound an app generates itself.
// Forward-only decoders can additionally implement Seekable() bool and
// return false to disable seeks, rewinds and looping, even on a device flush.
type Decoder interface {
	// SampleRate returns the frames per second.
	SampleRate() int
	// Channels returns the samples per frame: 1 for mono, 2 for stereo
	// (left, right), or up to MaxChannels (e.g. 6 for SMPTE 5.1, 8 for 7.1,
	// 12 for 7.1.4). See ChannelMask for 5.1.2.
	Channels() int
	// Read decodes the next samples into buf, a whole number of frames,
	// and returns how many it wrote, with io.EOF at the end.
	Read(buf []float32) (int, error)
	// SetPosition moves to frame, counted from the start.
	SetPosition(frame int64) error
	// Len returns the frames from the start to the end, or -1 if unknown.
	Len() int64
}

type format struct {
	name, magic string
	open        func(io.ReadSeeker) (Decoder, error)
}

var (
	formatsMu sync.Mutex
	formats   []format
)

// RegisterFormat registers a format for DecodeSound, OpenStream and
// NewDecoder: magic is the start of its files, where '?' matches any
// byte, and open returns a decoder reading r from its start. A file that
// starts with an ID3 tag is of the format its bytes after the tag match,
// and its decoder reads it from the tag. A package for a format calls it
// in its init function.
func RegisterFormat(name, magic string, open func(r io.ReadSeeker) (Decoder, error)) {
	formatsMu.Lock()
	defer formatsMu.Unlock()
	formats = append(formats, format{name, magic, open})
}

// ErrFormat reports data of no format registered.
var ErrFormat = errors.New("audio: unknown format")

func match(magic string, b []byte) bool {
	if len(magic) > len(b) {
		return false
	}
	for i := 0; i < len(magic); i++ {
		if magic[i] != '?' && magic[i] != b[i] {
			return false
		}
	}
	return true
}

// NewDecoder returns a decoder of r's format, and the format's name.
func NewDecoder(r io.ReadSeeker) (Decoder, string, error) {
	start, err := r.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, "", err
	}
	var head, after [16]byte
	n, err := io.ReadFull(r, head[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, "", err
	}
	// An ID3 tag first, as MP3s have and some FLAC and AAC files too: the
	// format is what follows it.
	m := 0
	if n >= 10 && string(head[:3]) == "ID3" {
		size := int64(head[6]&0x7f)<<21 | int64(head[7]&0x7f)<<14 | int64(head[8]&0x7f)<<7 | int64(head[9]&0x7f)
		if _, err := r.Seek(start+10+size, io.SeekStart); err == nil {
			m, _ = io.ReadFull(r, after[:])
		}
	}
	if _, err := r.Seek(start, io.SeekStart); err != nil {
		return nil, "", err
	}
	formatsMu.Lock()
	fs := formats
	formatsMu.Unlock()
	for _, b := range [][]byte{after[:m], head[:n]} {
		for _, f := range fs {
			if len(b) > 0 && match(f.magic, b) {
				d, err := f.open(r)
				if err != nil {
					return nil, f.name, err
				}
				return d, f.name, nil
			}
		}
	}
	return nil, "", ErrFormat
}

// A Sound is audio decoded into memory, for effects that play often and
// over themselves: each Play is a new Player.
type Sound struct {
	mask     uint32
	samples  []float32
	channels int
	rate     int
}

// DecodeSound decodes data of a registered format into memory.
func DecodeSound(data []byte) (*Sound, error) {
	d, _, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return ReadSound(d)
}

// ReadSound decodes everything d has into memory.
func ReadSound(d Decoder) (*Sound, error) {
	ch := d.Channels()
	if ch < 1 || d.SampleRate() <= 0 {
		return nil, errors.New("audio: decoder of no channels or sample rate")
	}
	keep := min(ch, MaxChannels)
	var samples []float32
	if n := d.Len(); n > 0 {
		samples = make([]float32, 0, n*int64(keep))
	}
	buf := make([]float32, 4096/ch*ch)
	for {
		n, err := d.Read(buf)
		n -= n % ch
		for i := 0; i < n; i += ch {
			samples = append(samples, buf[i:i+keep]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
	return &Sound{samples: samples, channels: keep, rate: d.SampleRate(), mask: ChannelMask(d)}, nil
}

// NewSound returns a sound of samples, interleaved frames of 1 to MaxChannels
// channels at sampleRate frames per second, as an app generates them.
// The sound keeps samples: don't change them afterwards.
func NewSound(sampleRate, channels int, samples []float32) *Sound {
	if channels < 1 || channels > MaxChannels {
		panic("audio: NewSound takes 1 to MaxChannels channels")
	}
	if sampleRate <= 0 {
		panic("audio: NewSound takes a positive sample rate")
	}
	return &Sound{samples: samples[:len(samples)/channels*channels], channels: channels, rate: sampleRate}
}

// Duration returns how long the sound plays.
func (s *Sound) Duration() time.Duration {
	return frames(int64(len(s.samples)/s.channels), s.rate)
}

// NewPlayer returns a paused player of the sound.
func (s *Sound) NewPlayer() *Player {
	src := &memSource{samples: s.samples, channels: s.channels}
	p := newPlayer(src, s.rate, s.channels, int64(len(s.samples)/s.channels))
	p.v.layout = layoutFor(s.channels, s.mask)
	return p
}

// Play plays the sound from its start, over any other of its players, and
// returns the player playing it.
func (s *Sound) Play() *Player {
	p := s.NewPlayer()
	p.Play()
	return p
}

// OpenStream returns a paused player decoding r as it plays, for music and
// other long audio: it decodes about a second ahead. Closing the player
// closes r if r is an io.Closer.
func OpenStream(r io.ReadSeeker) (*Player, error) {
	d, _, err := NewDecoder(r)
	if err != nil {
		return nil, err
	}
	if c, ok := r.(io.Closer); ok {
		d = closingDecoder{d, c}
	}
	return NewPlayer(d), nil
}

type closingDecoder struct {
	Decoder
	io.Closer
}

func (d closingDecoder) ChannelMask() uint32 { return ChannelMask(d.Decoder) }

// NewPlayer returns a paused player decoding d as it plays, about a second
// ahead. d is used by one goroutine at a time. Closing the player closes d
// if d is an io.Closer.
func NewPlayer(d Decoder) *Player {
	return NewPlayerWithPrebuffer(d, 0)
}

// NewPlayerWithPrebuffer is like NewPlayer, but holds the first samples after
// opening or seeking until the decoder queues the requested number of source
// frames or reaches its end. The mixer never blocks on the decoder.
// The target is capped to fit the ring. Nonpositive values disable the hold.
func NewPlayerWithPrebuffer(d Decoder, frames int) *Player {
	return NewPlayerWithBuffer(d, frames, 0)
}

// NewPlayerWithBuffer is like NewPlayerWithPrebuffer, and additionally caps
// decoded read-ahead to maxAhead source frames when positive (useful for
// low-latency head-tracked binaural rendering). Nonpositive maxAhead uses the
// full 1-second ring buffer.
func NewPlayerWithBuffer(d Decoder, prebuffer, maxAhead int) *Player {
	// A fragmented decoder can revise Len while reading the final fragment.
	// Snapshot all metadata before the decode goroutine owns the decoder.
	rate, ch, length := d.SampleRate(), min(max(d.Channels(), 1), MaxChannels), d.Len()
	layout := layoutFor(ch, ChannelMask(d))
	mu.Lock()
	minWrite := writeFloorFor(float64(rate), 1)
	mu.Unlock()
	s := newStreamWithFloor(d, prebuffer, maxAhead, minWrite)
	p := newPlayer(s, rate, ch, length)
	p.v.layout = layout
	// A player dropped while paused would leave its decoder waiting; one
	// dropped while playing plays to its end, as a sound's do.
	runtime.AddCleanup(p, func(v *voice) {
		mu.Lock()
		defer mu.Unlock()
		if v.active {
			v.orphan = true
		} else {
			v.close()
		}
	}, p.v)
	return p
}

// SetMaxAhead adjusts the decoded read-ahead cap in source frames on a live
// streaming player. Nonpositive values restore the full 1-second ring buffer.
func (p *Player) SetMaxAhead(frames int) {
	mu.Lock()
	defer mu.Unlock()
	if s, ok := p.v.src.(*stream); ok {
		s.setMaxAhead(frames, p.v.writeFloorLocked())
	}
}

// readerOf buffers r when it reads small amounts at a time, as a file.
func readerOf(r io.Reader) io.Reader {
	if _, ok := r.(*bytes.Reader); ok {
		return r
	}
	return bufio.NewReader(r)
}

// frames returns the duration of n frames at rate.
func frames(n int64, rate int) time.Duration {
	return time.Duration(float64(n) * float64(time.Second) / float64(rate))
}

// A Player plays a sound or a stream: its position, volume, pan, speed and
// looping are its own.
type Player struct {
	v *voice
}

func newPlayer(src source, rate, ch int, length int64) *Player {
	v := &voice{src: src, rate: float64(rate), layout: layoutFor(ch, 0), ch: max(ch, 1), length: length, volume: 1, speed: 1}
	v.reset(0)
	return &Player{v}
}

// Play plays from where the player is, or from the start if it ended.
func (p *Player) Play() { _ = p.Start(0) }

// PlayFadeIn plays from where the player is, or from the start if it ended,
// fading its volume in from silence over d of audio rather than wall-clock
// time, so output open or prefill bursts cannot distort the ramp.
func (p *Player) PlayFadeIn(d time.Duration) { _ = p.Start(max(d, 0)) }

// Start is PlayFadeIn with a synchronous error for an incompatible or
// occupied exclusive output. A zero duration starts without a fade.
func (p *Player) Start(fadeIn time.Duration) error {
	return p.StartSynced(fadeIn, time.Time{})
}

// StartSynced is Start for a freshly positioned live follow-along track.
// at is when the current source frame should be heard. On outputs with
// a presentation clock, the first write skips already decoded frames
// elapsed during device startup. A zero at disables this correction.
func (p *Player) StartSynced(fadeIn time.Duration, at time.Time) error {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	if v.closed || v.queued != nil {
		return errors.New("audio: player closed or queued")
	}
	if v.playing {
		return nil
	}
	if r := exclusiveRoute(); r.owner != nil {
		if !v.exact(r) || fadeIn > 0 {
			return ErrExclusive
		}
		for _, other := range voices {
			if other != v && other.playing && !other.closed {
				return ErrExclusive
			}
		}
	}
	if v.ended() {
		if !v.seekable() {
			return errors.New("audio: cannot restart a forward-only stream")
		}
		v.pinnedRate = 0
		v.pinnedLayout = 0
		v.src.seek(0)
		v.reset(0)
	}
	v.playing = true
	v.syncAt = at
	if !at.IsZero() {
		// A previous track may still be flushing. None of this freshly
		// positioned stream was in that queue, so do not rewind its decoder.
		v.cut = true
	}
	if fadeIn > 0 {
		v.snap = false
		v.fadeIn = true
		v.fadeInDur = fadeIn
		v.fadePos, v.fadeFrames = 0, 0
	} else {
		v.fadeInDur = 0
	}
	if !v.active {
		if fadeIn <= 0 {
			// A sound starting at its start starts at once; one resuming in
			// the middle fades in, as one pausing fades out, without a click.
			// One still fading out ramps back from where it is.
			v.snap = v.idx+3 <= 0
			v.fadeIn = !v.snap
		}
		v.active = true
		voices = append(voices, v)
	}
	v.syncMinWriteLocked()
	// Also for one still among the voices: the output may be waiting,
	// holding nothing, for a player to play (PauseAtOnce).
	wakeOutput()
	return nil
}

// Pause pauses the player where it is.
func (p *Player) Pause() {
	mu.Lock()
	defer mu.Unlock()
	p.v.playing = false
	p.v.syncAt = time.Time{}
	if t := p.v.link; t != nil {
		t.next.v.playing = false
	}
	p.v.fadeInDur = 0
}

// PauseAtOnce pauses the player where it is heard, within a few tens of
// milliseconds, where Pause pauses it where it is mixed, which is heard
// only after what the output holds ahead (SetLatency): the output fades
// out and drops what it holds, and every player goes back to where it was
// heard, so that playing again goes on from there, at once. It reports
// whether the output can, and pauses nothing if it can't: with no device
// open, or one that can't drop what it holds.
func (p *Player) PauseAtOnce() bool {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	if v.closed || !v.playing || !v.active || !flushes || testMode {
		return false
	}
	v.playing = false
	v.syncAt = time.Time{}
	v.fadeInDur = 0
	if t := v.link; t != nil {
		t.next.v.playing = false
	}
	requestFlush()
	return true
}

// Stop pauses the player and moves it to the start.
func (p *Player) Stop() {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	if v.closed {
		return
	}
	v.playing = false
	v.fadeInDur = 0
	v.fadePos, v.fadeFrames = 0, 0
	if v.link != nil {
		v.link.cancel()
	}
	v.pinnedRate = 0
	v.pinnedLayout = 0
	if v.seekable() {
		v.src.seek(0)
		v.reset(0)
	}
}

// Playing reports whether the player plays: false once paused, stopped,
// closed, or at its end.
func (p *Player) Playing() bool {
	mu.Lock()
	defer mu.Unlock()
	return p.v.playing
}

// Err reports a terminal decoder error, including a failed seek. Samples
// decoded before an error are still played. OnEnd runs once they drain.
func (p *Player) Err() error {
	mu.Lock()
	defer mu.Unlock()
	return p.v.decodeError()
}

func (v *voice) decodeError() error {
	if s, ok := v.src.(*stream); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.err
	}
	return nil
}

// endListener is a function OnEnd registered.
type endListener struct {
	id uint64
	fn func()
}

// OnEnd calls fn on a goroutine of its own each time the player plays to
// its end, which a looping player never does, as a playlist plays the
// next track then. off removes it.
func (p *Player) OnEnd(fn func()) (off func()) {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	v.nextEnd++
	id := v.nextEnd
	v.onEnd = append(v.onEnd, endListener{id, fn})
	return func() {
		mu.Lock()
		defer mu.Unlock()
		v.onEnd = slices.DeleteFunc(slices.Clone(v.onEnd), func(l endListener) bool { return l.id == id })
	}
}

func (v *voice) seekable() bool {
	s, ok := v.src.(*stream)
	return !ok || !s.linear
}

// Seek moves the player to t from the start. Forward-only streams ignore it.
func (p *Player) Seek(t time.Duration) {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	if v.closed || !v.seekable() {
		return
	}
	v.seek(t)
}

// WaitReady blocks until any pending Seek finishes and the stream holds enough
// decoded PCM frames to start without an initial stall, or until ctx ends.
// In-memory players return nil immediately.
func (p *Player) WaitReady(ctx context.Context) error {
	mu.Lock()
	v := p.v
	if v.closed {
		mu.Unlock()
		return context.Canceled
	}
	s, ok := v.src.(*stream)
	mu.Unlock()
	if !ok {
		return nil
	}
	return s.waitReady(ctx)
}

// SeekAtOnce starts decoding the new position while the output retires the
// old queue. It leaves playback untouched if that would cut another voice
// or the device cannot flush. The caller can then use a normal faded seek.
func (p *Player) SeekAtOnce(t time.Duration) bool {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	if v.closed || !v.playing || !v.active || !v.seekable() || v.direct() ||
		!flushes || testMode || len(voices) != 1 || voices[0] != v {
		return false
	}
	v.seek(t)
	v.cut = true
	requestFlush()
	return true
}

func (v *voice) seek(t time.Duration) {
	f := max(int64(math.Round(t.Seconds()*v.rate)), 0)
	if v.length >= 0 {
		f = min(f, v.length)
	}
	if v.link != nil {
		v.link.rewind()
	}
	v.src.seek(f)
	v.reset(f)
}

// Position returns how far the player is from the start, in what is heard:
// the output mixes ahead of it (SetLatency), and the player goes on for
// as long after a pause, but it is where Seek moved it at once.
func (p *Player) Position() time.Duration {
	mu.Lock()
	defer mu.Unlock()
	return time.Duration(p.v.position(p.v.heardAt()) / p.v.rate * float64(time.Second))
}

// Duration returns how long the player's audio is, or 0 if unknown.
func (p *Player) Duration() time.Duration {
	if p.v.length < 0 {
		return 0
	}
	return frames(p.v.length, int(p.v.rate))
}

// SetVolume sets the player's volume, a gain: 1 (the default) as decoded,
// 0 silent. Changes ramp over a few milliseconds, without a click.
func (p *Player) SetVolume(v float64) *Player {
	mu.Lock()
	defer mu.Unlock()
	if p.v.direct() {
		return p
	}
	p.v.volume = max(v, 0)
	return p
}

// Volume returns the player's volume.
func (p *Player) Volume() float64 {
	mu.Lock()
	defer mu.Unlock()
	return p.v.volume
}

// SetPan places the player between the left speaker (-1) and the right
// (1); 0, the default, is the middle. A mono sound pans keeping its
// power; a stereo one keeps both channels, as Web Audio's StereoPannerNode
// does.
func (p *Player) SetPan(pan float64) *Player {
	mu.Lock()
	defer mu.Unlock()
	if p.v.direct() {
		return p
	}
	p.v.pan = min(max(pan, -1), 1)
	return p
}

// Pan returns the player's pan.
func (p *Player) Pan() float64 {
	mu.Lock()
	defer mu.Unlock()
	return p.v.pan
}

// SetSpeed sets how fast the player plays, which changes its pitch with
// it, as a record's speed does: 1 (the default) as decoded, 2 twice as
// fast and an octave higher. Games vary it a little for effects that
// play often. SetPreservesPitch keeps the pitch instead.
func (p *Player) SetSpeed(s float64) *Player {
	mu.Lock()
	defer mu.Unlock()
	if p.v.direct() {
		return p
	}
	if s > 0 && !math.IsInf(s, 0) {
		p.v.speed = min(s, 16)
		p.v.syncMinWriteLocked()
	}
	return p
}

// Speed returns the player's speed.
func (p *Player) Speed() float64 {
	mu.Lock()
	defer mu.Unlock()
	return p.v.speed
}

// SetPreservesPitch sets whether the player keeps its pitch at a speed
// other than 1, as HTML media's preservesPitch does: true time-stretches
// it, as a podcast or a lecture plays at 1.5× in the voice it was
// recorded in, while false, the default, changes the pitch with the
// speed (SetSpeed). Time-stretching suits speech and other sound with a
// pitch at speeds from about 0.5 to 4, and costs a little more to mix;
// sharp attacks, as drums', come out a little smeared. A change applies
// after what the player stretched ahead, about 16 ms, without a gap.
func (p *Player) SetPreservesPitch(on bool) *Player {
	mu.Lock()
	defer mu.Unlock()
	if p.v.direct() {
		return p
	}
	v := p.v
	if v.closed {
		return p
	}
	v.pitch = on
	if on && v.st == nil {
		v.stretch()
	}
	return p
}

// PreservesPitch reports whether the player keeps its pitch at its speed.
func (p *Player) PreservesPitch() bool {
	mu.Lock()
	defer mu.Unlock()
	return p.v.pitch
}

// SetLoop sets whether the player starts again from the start when it
// ends, without a gap, or from its loop's start (SetLoopRange). A change
// is heard after what the player decoded ahead: a few milliseconds of a
// sound, up to a second of a stream.
func (p *Player) SetLoop(loop bool) *Player {
	mu.Lock()
	defer mu.Unlock()
	if !p.v.closed && p.v.seekable() {
		p.v.loop = loop
		p.v.src.setLoop(loop, p.v.loopStart, p.v.loopEnd)
	}
	return p
}

// SetLoopRange loops the player between start and end, without a gap,
// end 0 being the end of its audio: what is before start, as a tune's
// intro, plays once, and playing past end goes on from start. It sets the
// player looping; SetLoop(false) plays on past end, as far as the end.
func (p *Player) SetLoopRange(start, end time.Duration) *Player {
	mu.Lock()
	defer mu.Unlock()
	v := p.v
	if v.closed || !v.seekable() {
		return p
	}
	s := max(int64(math.Round(start.Seconds()*v.rate)), 0)
	e := max(int64(math.Round(end.Seconds()*v.rate)), 0)
	if v.length >= 0 {
		s, e = min(s, v.length), min(e, v.length)
	}
	if e != 0 && e <= s {
		s, e = 0, 0 // nothing to loop: all of it
	}
	v.loopStart, v.loopEnd, v.loop = s, e, true
	v.src.setLoop(true, s, e)
	return p
}

// Loop reports whether the player loops.
func (p *Player) Loop() bool {
	mu.Lock()
	defer mu.Unlock()
	return p.v.loop
}

// Close stops the player for good and frees what it decodes with. A
// sound's players need no closing.
func (p *Player) Close() {
	mu.Lock()
	defer mu.Unlock()
	p.v.playing = false
	p.v.fadeInDur = 0
	p.v.close()
}

var (
	volume         = 1.0
	latency        = LatencyInteractive
	outErr         error
	outErrStatus   OutputStatus
	errMu          sync.Mutex
	errListeners   []errListener
	nextErrListen  uint64
	errQueue       []errDelivery
	errDispatching bool
)

// OutputErrorSnapshot captures an audio output error transition together with
// the OutputStatus recorded at the exact moment the transition occurred.
type OutputErrorSnapshot struct {
	Err    error
	Status OutputStatus
}

type errListener struct {
	id      uint64
	fn      func(OutputErrorSnapshot)
	removed *atomic.Bool
}

type errDelivery struct {
	snap      OutputErrorSnapshot
	listeners []errListener
}

// SetVolume sets the volume of everything played, a gain: 1 (the default)
// as decoded, 0 silent.
func SetVolume(v float64) {
	mu.Lock()
	defer mu.Unlock()
	if exclusiveRoute().owner == nil {
		volume = max(v, 0)
	}
}

// Volume returns the volume of everything played.
func Volume() float64 {
	mu.Lock()
	defer mu.Unlock()
	return volume
}

// Latency is how far ahead of what is heard the output mixes, as Web
// Audio's latencyHint.
type Latency int

const (
	// LatencyInteractive mixes about 40 ms ahead, so that sounds start,
	// stop and change as soon as they are asked to, as games and
	// interfaces want. It is the default.
	LatencyInteractive Latency = iota
	// LatencyPlayback mixes about 250 ms ahead (400 ms on Web Audio), for music
	// and other long audio: it plays on through the moments the system
	// keeps an app waiting, as macOS does while its appearance changes,
	// where the interactive latency runs dry and is heard to stop. Plays,
	// pauses, seeks and volume changes are heard that much later.
	LatencyPlayback
)

// ahead returns how much the output holds before it is heard.
func (l Latency) ahead() time.Duration {
	if l == LatencyPlayback {
		return 250 * time.Millisecond
	}
	return 40 * time.Millisecond
}

// SetLatency sets how far ahead the output mixes. Platforms that do not support
// live latency adjustments reopen the output device, which drops what it held.
func SetLatency(l Latency) {
	mu.Lock()
	defer mu.Unlock()
	if l != LatencyPlayback {
		l = LatencyInteractive
	}
	if latency != l {
		latency = l
		signalOutput()
	}
}

// CurrentLatency returns the currently configured output latency mode.
func CurrentLatency() Latency { return outputLatency() }

// SupportsLiveLatency reports whether the active platform's audio output can
// transition between LatencyPlayback and LatencyInteractive without reopening
// the device or dropping buffered audio.
func SupportsLiveLatency() bool { return runtime.GOOS == "js" }

// outputLatency returns the latency set.
func outputLatency() Latency {
	mu.Lock()
	defer mu.Unlock()
	return latency
}

// Err returns why the last output to open is not the system's audio
// output, as on a machine with none, or nil.
func Err() error {
	errMu.Lock()
	defer errMu.Unlock()
	return outErr
}

// OnOutputError registers fn to be called in order whenever the audio output
// transitions into an error state, changes error, or recovers (err == nil).
// Callbacks run asynchronously off the audio output thread. off unregisters fn.
func OnOutputError(fn func(err error)) (off func()) {
	if fn == nil {
		return func() {}
	}
	return OnOutputErrorStatus(func(ev OutputErrorSnapshot) {
		fn(ev.Err)
	})
}

// OnOutputErrorStatus registers fn to be called in order whenever the audio
// output transitions into an error state, changes error/device/fallback state,
// or recovers (ev.Err == nil). ev.Status is captured atomically when the
// transition occurs rather than at asynchronous delivery time.
func OnOutputErrorStatus(fn func(OutputErrorSnapshot)) (off func()) {
	if fn == nil {
		return func() {}
	}
	errMu.Lock()
	nextErrListen++
	id := nextErrListen
	l := errListener{id: id, fn: fn, removed: new(atomic.Bool)}
	errListeners = append(errListeners, l)
	errMu.Unlock()
	return func() {
		l.removed.Store(true)
		errMu.Lock()
		errListeners = slices.DeleteFunc(slices.Clone(errListeners), func(item errListener) bool {
			return item.id == id
		})
		errMu.Unlock()
	}
}

func errChanged(prev, next error) bool {
	if prev == nil && next == nil {
		return false
	}
	if prev == nil || next == nil {
		return true
	}
	return prev.Error() != next.Error()
}

func errTransitioned(prevErr error, prevStatus OutputStatus, nextErr error, nextStatus OutputStatus) bool {
	if errChanged(prevErr, nextErr) {
		return true
	}
	if nextErr == nil {
		return false
	}
	return prevStatus.DeviceID != nextStatus.DeviceID || prevStatus.Fallback != nextStatus.Fallback
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// recordErrLocked updates outErr and enqueues an occurrence-time snapshot for
// listeners. Callers hold mu (or supply a consistent OutputStatus snapshot).
// If it returns true, the caller must invoke go dispatchErrNotifications()
// after releasing mu.
func recordErrLocked(err error, snap OutputStatus) bool {
	errMu.Lock()
	changed := errTransitioned(outErr, outErrStatus, err, snap)
	outErr = err
	outErrStatus = snap
	if !changed || len(errListeners) == 0 {
		errMu.Unlock()
		return false
	}
	listeners := slices.Clone(errListeners)
	errQueue = append(errQueue, errDelivery{
		snap:      OutputErrorSnapshot{Err: err, Status: snap},
		listeners: listeners,
	})
	startDispatcher := !errDispatching
	errDispatching = true
	errMu.Unlock()
	return startDispatcher
}

func setErr(err error) {
	mu.Lock()
	snap := status
	start := recordErrLocked(err, snap)
	mu.Unlock()
	if start {
		go dispatchErrNotifications()
	}
}

func dispatchErrNotifications() {
	for {
		errMu.Lock()
		if len(errQueue) == 0 {
			errDispatching = false
			errMu.Unlock()
			return
		}
		batch := errQueue[0]
		errQueue[0] = errDelivery{}
		errQueue = errQueue[1:]
		errMu.Unlock()
		for _, l := range batch.listeners {
			if !l.removed.Load() {
				l.fn(batch.snap)
			}
		}
	}
}
