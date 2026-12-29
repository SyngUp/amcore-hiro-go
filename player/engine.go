package player

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// EndedEvent is a track's natural end, with where it ended as the engine has
// it rather than by the clock.
type EndedEvent struct {
	TrackID  string
	Position time.Duration
	Duration time.Duration
	// Token identifies the activation that ended. It lets an app drop an end
	// posted after that track was already replaced, even when the same song
	// became current again.
	Token uint64
}

// StartedEvent is a track starting to play, after the position it was asked
// for has landed.
type StartedEvent struct {
	TrackID  string
	Position time.Duration
	Duration time.Duration
	Format   Format
}

// BufferingEvent reports the playing stream starting or stopping waiting for
// bytes that haven't come in.
type BufferingEvent struct {
	TrackID   string
	Buffering bool
}

// ErrorEvent with a nonzero Token terminates that activation in place of
// Ended or Transitioned. Open a fresh handle to retry at Position. A zero
// Token reports a speculative prefetch error and does not stop playback.
type ErrorEvent struct {
	TrackID            string
	Err                error
	Token              uint64
	Position, Duration time.Duration
}

// FormatEvent is the decoded format of a track as it becomes active.
type FormatEvent struct {
	TrackID string
	Format  Format
}

// OutputErrorEvent reports a transition in OS audio output health. Err is nil
// when audible output recovers; Fallback is true when playback has degraded to
// the silent timing stand-in.
type OutputErrorEvent struct {
	Err      error
	Device   string
	Fallback bool
}

// Events are how the engine reports playback. They run on the goroutine that
// produces them; a UI embedding the engine posts them to its own main thread.
type Events struct {
	Started      func(StartedEvent)
	Buffering    func(BufferingEvent)
	Ended        func(EndedEvent)
	Transitioned func(TransitionEvent)
	Error        func(ErrorEvent)
	Format       func(FormatEvent)
	OutputError  func(OutputErrorEvent)
}

// Snapshot is the current playback state without mutating it. Volume is the
// linear control value, 0 to 1, before its perceptual curve.
type Snapshot struct {
	Token          uint64        `json:"token,omitempty"`
	Playing        bool          `json:"playing"`
	TrackID        string        `json:"trackId,omitempty"`
	Position       time.Duration `json:"position"`
	Duration       time.Duration `json:"duration"`
	Volume         float64       `json:"volume"`
	Device         string        `json:"device"`
	Ended          bool          `json:"ended"`
	Failed         bool          `json:"failed,omitempty"`
	Starved        bool          `json:"starved,omitempty"`
	OutputError    string        `json:"outputError,omitempty"`
	OutputDegraded bool          `json:"outputDegraded,omitempty"`
}

// TrackState is what a pause, resume or seek leaves playing. From is the
// position a seek started at; WasPlaying is whether a pause stopped playback.
type TrackState struct {
	TrackID    string
	Position   time.Duration
	From       time.Duration
	Duration   time.Duration
	Playing    bool
	WasPlaying bool
}

// TrackHandle is an opened, ready-to-play decoded stream, used for both the
// active track and a prefetch-ahead slot.
type TrackHandle struct {
	source, decoded Format
	verified        bool
	cached          bool
	spatial         *spatial.Stream
	Key             string
	TrackID         string
	Player          *audio.Player
	Download        *Download
	Stream          Stream
	Duration        time.Duration
	Info            *StreamInfo
	Format          Format
	// AlbumLoudness plays the track at its album's loudness rather than its
	// own for Sound Check, as an album played in order does.
	AlbumLoudness bool

	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

// Close stops the track and lets its download go.
func (h *TrackHandle) Close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		if h.Player != nil {
			h.Player.Close()
		}
		if h.Download != nil {
			h.Download.Close()
		}
		if h.cancel != nil {
			h.cancel()
		}
		if h.done != nil {
			close(h.done)
		}
	})
}

// TrackRequest is the resolution of one track into what the engine needs to
// play it. Key identifies the exact resolution for claiming a prefetch; a
// signed URL or a codec choice that changes it makes another key. CacheID is
// the stable identity of the song at the source, TrackID where empty, and
// Quality the cache's Ask: unlike Key it doesn't change when a signed URL
// does. Info is the stream's metadata; URL, request headers and the expected
// duration stay out of what the cache keeps.
type TrackRequest struct {
	Store            AudioStore // optional per-request override, including cache probes
	Key              string
	TrackID          string
	CacheID          string
	Quality          string
	URL              string
	Open             playback.OpenStream
	Headers          http.Header
	Recovery         Recovery
	ExpectedDuration time.Duration
	Info             *StreamInfo
	Format           Format
}

// ErrCacheMiss says a cache-only open found nothing kept. A URL-less request
// is cache-only: its caller resolves the stream and asks again with one.
var ErrCacheMiss = errors.New("player: song is not in the cache")

// ActivationRequest is how a prepared track becomes the active one. Paused
// loads it without starting playback, as a restored session does.
type ActivationRequest struct {
	Position   time.Duration
	Generation int64
	Paused     bool
	// Preseeked reports that the handle's audio.Player was already positioned
	// and buffered at Position before Activate, avoiding a redundant Seek.
	Preseeked bool
	// SyncAnchor keeps a preseeked live start aligned through device startup.
	SyncAnchor SyncAnchor
}

// Activation is what changing the active track did, including where the track
// it replaced stopped, for exact playback telemetry.
type Activation struct {
	PreviousTrackID  string
	PreviousPosition time.Duration
	WasPlaying       bool
	Position         time.Duration
	Duration         time.Duration
	// Token identifies this activation; a natural end reports the same one.
	Token uint64
}

// EngineOption turns on part of the engine an app wants.
type EngineOption func(*Engine)

// WithCache makes the engine keep songs it downloads in cache, and serve them
// from it before using their URLs.
func WithCache(cache *Cache) EngineOption {
	return func(e *Engine) { e.SetCache(cache) }
}

// AudioStore owns finite audio storage, not queue or decoder state.
// Keys are already scoped by login and rendition. Each hit must return
// independently owned download and metadata handles.
type AudioStore interface {
	Lookup(id, ask string) (*Download, *StreamInfo, bool)
	Download(context.Context, string, string, *StreamInfo, DownloadOptions) *Download
}

// WithAudioStore replaces just the cache. Use StartDownload for transfers
// so cancellation, recovery and representation checks still apply.
func WithAudioStore(store AudioStore) EngineOption {
	return func(e *Engine) { e.cache = store }
}

// WithFades makes pauses, resumes, seeks and track changes move between
// silence and sound rather than cutting it.
func WithFades() EngineOption {
	return func(e *Engine) { e.fades = true }
}

// HeadPoseSource supplies live listener head orientations in degrees.
// Both *headtrack.Tracker and *headtrack.Filter satisfy this interface.
type HeadPoseSource interface {
	Orientation() spatial.Orientation
}

// WithSpatialOutput renders EC-3 JOC to the selected layout for local
// files, downloads, cached tracks and prefetches. With no option the engine
// keeps discrete core playback. AAC, ALAC and live sources are unaffected.
// This option does not change track resolution or the compressed cache key.
func WithSpatialOutput(layout spatial.Layout) EngineOption {
	return func(e *Engine) { e.spatialLayout = layout }
}

// WithHeadTracker binds a live head-pose source for binaural playback. When
// active with spatial.Binaural, the engine switches to low-latency interactive
// output buffering and polls src right before each rendered frame.
func WithHeadTracker(src HeadPoseSource) EngineOption {
	return func(e *Engine) { e.headTracker = src }
}

// WithBinauralOptions configures the SADIE II head model, room externalization,
// and optional true-peak loudness dynamics for spatial.Binaural playback.
func WithBinauralOptions(opts spatial.BinauralOptions) EngineOption {
	return func(e *Engine) {
		if norm, err := opts.Validate(); err == nil {
			e.binauralOpts = norm
		}
	}
}

// WithSpatialInteractive enables interactive spatial telemetry and short
// decode-ahead buffering for binaural playback without reopening the output
// device (avoiding audio dropouts when toggling the spatial UI).
func WithSpatialInteractive(enabled bool) EngineOption {
	return func(e *Engine) { e.spatialInteractive = enabled }
}

// SetSpatialInteractive enables or disables interactive spatial telemetry and
// short decode-ahead buffering without reopening the audio output device.
func (e *Engine) SetSpatialInteractive(enabled bool) {
	e.mu.Lock()
	if e.spatialInteractive == enabled {
		e.mu.Unlock()
		return
	}
	e.spatialInteractive = enabled
	e.applySpatialModeLocked()
	e.mu.Unlock()
}

// SpatialInteractive reports whether interactive spatial mode is enabled.
func (e *Engine) SpatialInteractive() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spatialInteractive
}

// BinauralOptions returns the currently configured binaural rendering options.
func (e *Engine) BinauralOptions() spatial.BinauralOptions {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.binauralOpts
	if len(out.CustomIR) > 0 {
		out.CustomIR = slices.Clone(out.CustomIR)
	}
	return out
}

// SetBinauralOptions updates binaural head model, room externalization, and
// dynamics settings at runtime and live hot-swaps all options on the active
// binaural stream without restarting playback.
func (e *Engine) SetBinauralOptions(opts spatial.BinauralOptions) error {
	norm, err := opts.Validate()
	if err != nil {
		return err
	}
	e.mu.Lock()
	prev := e.binauralOpts
	changed := prev.Head != norm.Head || prev.Room != norm.Room || prev.Dynamics != norm.Dynamics || !slices.Equal(prev.CustomIR, norm.CustomIR)
	if e.cur != nil && e.cur.spatial != nil && e.cur.decoded.Spatial == spatial.Binaural {
		if err := e.cur.spatial.SetBinauralOptions(norm); err != nil {
			e.mu.Unlock()
			return err
		}
	}
	e.binauralOpts = norm
	e.mu.Unlock()
	if changed {
		e.ClearAhead()
	}
	return nil
}

// SetSpatialObjectMix updates per-object solo and mute masks for active and
// future spatial streams (including prefetches and rendition switches).
func (e *Engine) SetSpatialObjectMix(mix spatial.ObjectMix) {
	e.mu.Lock()
	e.spatialMix = mix
	if e.cur != nil && e.cur.spatial != nil {
		e.cur.spatial.SetObjectMix(mix)
	}
	if e.ahead != nil && e.ahead.handle != nil && e.ahead.handle.spatial != nil {
		e.ahead.handle.spatial.SetObjectMix(mix)
	}
	e.mu.Unlock()
}

// SpatialObjectMix returns the current per-object solo and mute masks.
func (e *Engine) SpatialObjectMix() spatial.ObjectMix {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spatialMix
}

// SetSpatialTuning validates and updates the listener 6DoF offset, height
// scale, and directional focus for active and future spatial streams.
func (e *Engine) SetSpatialTuning(t spatial.Tuning) error {
	norm, err := t.Validate()
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.spatialTuning = norm
	if e.cur != nil && e.cur.spatial != nil {
		_ = e.cur.spatial.SetTuning(norm)
	}
	if e.ahead != nil && e.ahead.handle != nil && e.ahead.handle.spatial != nil {
		_ = e.ahead.handle.spatial.SetTuning(norm)
	}
	e.mu.Unlock()
	return nil
}

// SpatialTuning returns the current normalized spatial tuning.
func (e *Engine) SpatialTuning() spatial.Tuning {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spatialTuning
}

// SpatialScene returns the timestamped spatial scene snapshot aligned with the
// active track's current heard position, or false when unavailable.
func (e *Engine) SpatialScene() (spatial.SceneSnapshot, bool) {
	e.mu.Lock()
	cur := e.cur
	seeking, seekTo := e.seeking, e.seekTo
	e.mu.Unlock()
	if cur == nil || cur.spatial == nil || cur.Player == nil {
		return spatial.SceneSnapshot{}, false
	}
	pos := cur.Player.Position()
	if seeking {
		pos = seekTo
	}
	sr := cur.spatial.SampleRate()
	if sr <= 0 {
		sr = cur.decoded.SampleRate
	}
	frame := int64(pos.Seconds() * float64(sr))
	return cur.spatial.SceneAt(frame)
}

// SpatialOutput returns the currently configured local EC-3 JOC render layout.
func (e *Engine) SpatialOutput() spatial.Layout {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spatialLayout
}

// SetSpatialOutput updates the local EC-3 JOC render layout at runtime for
// subsequent opens and prefetches without recreating the engine. Pass "" to
// revert to discrete core playback. Switching away from spatial.Binaural
// detaches any active head tracker and restores normal playback buffering.
func (e *Engine) SetSpatialOutput(layout spatial.Layout) error {
	if layout != "" && layout.Channels() == 0 {
		return spatial.ErrUnsupported
	}
	e.mu.Lock()
	changed := e.spatialLayout != layout
	e.spatialLayout = layout
	if layout != spatial.Binaural && e.headTracker != nil {
		e.headTracker = nil
	}
	if changed {
		e.applySpatialModeLocked()
	}
	e.mu.Unlock()
	if changed {
		e.ClearAhead()
	}
	return nil
}

// SetHeadOrientation supplies a fixed pose in degrees for binaural playback,
// including prefetches and crossfades. Calling it detaches any active head
// tracker; low-latency buffering stays active if SpatialInteractive is true.
func (e *Engine) SetHeadOrientation(o spatial.Orientation) error {
	e.mu.Lock()
	if e.spatialLayout != spatial.Binaural {
		e.mu.Unlock()
		return spatial.ErrUnsupported
	}
	wasTracking := e.headTracker != nil
	e.headTracker = nil
	err := e.listener.SetOrientation(o)
	if err == nil && wasTracking {
		e.applySpatialModeLocked()
	}
	e.mu.Unlock()
	return err
}

// HeadOrientation returns the current listener orientation in degrees.
func (e *Engine) HeadOrientation() spatial.Orientation {
	return e.listener.Orientation()
}

// SetHeadTracker binds or clears a live head-pose source for binaural playback.
// Passing a non-nil source requires spatial.Binaural and switches the output
// and stream buffer into low-latency mode (~75-105 ms glass-to-ear); passing
// nil restores standard playback buffering unless SpatialInteractive is true.
func (e *Engine) SetHeadTracker(src HeadPoseSource) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if src != nil && e.spatialLayout != spatial.Binaural {
		return spatial.ErrUnsupported
	}
	e.headTracker = src
	e.applySpatialModeLocked()
	return nil
}

// HeadTracking reports whether live head tracking is currently active.
func (e *Engine) HeadTracking() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spatialLayout == spatial.Binaural && e.headTracker != nil
}

func (e *Engine) lowLatencySpatialLocked() bool {
	return e.spatialLayout == spatial.Binaural && (e.headTracker != nil || e.spatialInteractive)
}

func (e *Engine) telemetryActiveLocked() bool {
	return e.spatialInteractive
}

func headtrackMaxAheadFrames(sampleRate int) int {
	return max(spatial.Samples+512, sampleRate/24)
}

func spatialMaxAheadFrames(sampleRate int) int {
	low := headtrackMaxAheadFrames(sampleRate)
	if audio.CurrentLatency() != audio.LatencyPlayback {
		return low
	}
	// Under LatencyPlayback (250 ms), output backends such as macOS AudioQueue
	// mix in ~64 ms chunks (3072 frames @ 48 kHz). Keep at least ~83 ms of
	// decoded headroom so interactive spatial mode stays responsive without
	// starving a single playback buffer write before or after device open.
	return max(low, sampleRate/12)
}

func (e *Engine) applySpatialModeLocked() {
	headTrack := e.spatialLayout == spatial.Binaural && e.headTracker != nil
	if headTrack {
		e.listener.SetSource(e.headTracker.Orientation)
	} else {
		e.listener.SetSource(nil)
	}
	telemetry := e.telemetryActiveLocked()
	if e.cur != nil && e.cur.spatial != nil {
		e.cur.spatial.SetTelemetry(telemetry)
	}
	if e.ahead != nil && e.ahead.handle != nil && e.ahead.handle.spatial != nil {
		e.ahead.handle.spatial.SetTelemetry(telemetry)
	}
	// Switch global output latency when hardware head tracking is active, or
	// whenever the platform supports gapless live latency adjustments (e.g.
	// Web Audio's dynamic credit depth) so interactive head turns respond in
	// ~100 ms without reopening the device or dropping audio on pane switches.
	wantLowOutputLatency := headTrack || (e.lowLatencySpatialLocked() && audio.SupportsLiveLatency())
	if wantLowOutputLatency {
		if !e.spatialLowLatency {
			e.prevLatency = audio.CurrentLatency()
			e.spatialLowLatency = true
			audio.SetLatency(audio.LatencyInteractive)
		}
	} else if e.spatialLowLatency {
		e.spatialLowLatency = false
		audio.SetLatency(e.prevLatency)
	}
	if e.lowLatencySpatialLocked() {
		if e.cur != nil && e.cur.decoded.Spatial == spatial.Binaural {
			e.cur.Player.SetMaxAhead(spatialMaxAheadFrames(e.cur.decoded.SampleRate))
		}
		if e.ahead != nil && e.ahead.handle != nil && e.ahead.handle.decoded.Spatial == spatial.Binaural {
			e.ahead.handle.Player.SetMaxAhead(spatialMaxAheadFrames(e.ahead.handle.decoded.SampleRate))
		}
		return
	}
	if e.cur != nil {
		e.cur.Player.SetMaxAhead(0)
	}
	if e.ahead != nil && e.ahead.handle != nil {
		e.ahead.handle.Player.SetMaxAhead(0)
	}
}

func (e *Engine) spatialMode() (spatial.Layout, spatial.BinauralOptions, bool, spatial.ObjectMix, spatial.Tuning, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spatialLayout, e.binauralOpts, e.lowLatencySpatialLocked(), e.spatialMix, e.spatialTuning, e.telemetryActiveLocked()
}

// WithSpectrum makes the engine measure the frequency spectrum of what it
// decodes, for visualizers. Without it that work isn't done.
func WithSpectrum() EngineOption {
	return func(e *Engine) {
		e.spectrum = true
		e.spectrumActive.Store(true)
	}
}

type aheadSlot struct {
	key        string
	done       chan struct{}
	urgent     chan struct{}
	urgentOnce sync.Once
	cancel     context.CancelFunc
	handle     *TrackHandle
	complete   bool
	next       *queuedTransition
}

func (s *aheadSlot) urge() {
	if s != nil && s.urgent != nil {
		s.urgentOnce.Do(func() { close(s.urgent) })
	}
}

// Engine owns active playback, one track of prefetch-ahead, the disk cache,
// fades, the spectrum tap, buffering state, Sound Check gain, the perceptual
// volume curve, sample-rate matching and natural-end reporting. It is
// UI-agnostic: its methods are safe to call from any goroutine, and events
// are callbacks the embedding app threads as it needs.
type Engine struct {
	output     engineOutput
	directID   string
	dsp        DSPConfig
	mu         sync.Mutex
	httpClient *http.Client
	userAgent  string

	spatialLayout      spatial.Layout          // guarded by mu
	binauralOpts       spatial.BinauralOptions // guarded by mu
	spatialInteractive bool                    // guarded by mu
	spatialLowLatency  bool                    // guarded by mu
	prevLatency        audio.Latency           // guarded by mu
	spatialMix         spatial.ObjectMix       // guarded by mu
	spatialTuning      spatial.Tuning          // guarded by mu
	headTracker        HeadPoseSource          // guarded by mu
	listener           spatial.Listener
	cache              AudioStore
	fades              bool
	spectrum           bool
	spectrumActive     atomic.Bool
	events             Events
	soundCheck         bool
	volume             float64 // the control value, 0..1; applied squared

	cur       *TrackHandle
	curOffEnd func()
	curToken  uint64
	playing   bool
	ended     bool
	failed    error

	generation int64
	ahead      *aheadSlot

	pauseGen uint64
	seekGen  uint64
	seeking  bool
	seekTo   time.Duration
	atOnce   bool
	fade     Fader

	offOutputErr func()
	closed       bool
}

// NewEngine returns an engine reporting events, with the options the app
// wants. Music is mixed far enough ahead to play on while the system keeps
// the app waiting.
func NewEngine(events Events, opts ...EngineOption) *Engine {
	audio.SetLatency(audio.LatencyPlayback)
	e := &Engine{
		output:        &audio.Output{},
		httpClient:    http.DefaultClient,
		volume:        1,
		events:        events,
		spatialTuning: spatial.Tuning{HeightScale: 1},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if e.spatialLayout != spatial.Binaural {
		e.headTracker = nil
	}
	if e.lowLatencySpatialLocked() {
		e.applySpatialModeLocked()
	}
	if e.events.OutputError != nil {
		cb := e.events.OutputError
		e.offOutputErr = audio.OnOutputErrorStatus(func(ev audio.OutputErrorSnapshot) {
			e.mu.Lock()
			closed := e.closed
			e.mu.Unlock()
			if closed {
				return
			}
			dev := ev.Status.DeviceID
			if dev == "" {
				dev = "default"
			}
			cb(OutputErrorEvent{
				Err:      ev.Err,
				Device:   dev,
				Fallback: ev.Err != nil && ev.Status.Fallback,
			})
		})
	}
	return e
}

// SetHTTPClient changes the client later streams download through.
func (e *Engine) SetHTTPClient(client *http.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if client == nil {
		client = http.DefaultClient
	}
	e.httpClient = client
}

// SetUserAgent changes the agent later streams download with.
func (e *Engine) SetUserAgent(agent string) {
	e.mu.Lock()
	e.userAgent = agent
	e.mu.Unlock()
}

// SetCache changes the cache later streams use.
func (e *Engine) SetCache(cache *Cache) {
	e.mu.Lock()
	e.cache = nil
	if cache != nil {
		e.cache = cache
	}
	e.mu.Unlock()
}

// Configure sets Sound Check and whether the output device's sample rate
// follows the music's.
func (e *Engine) Configure(soundCheck, matchSampleRate bool) {
	e.SetSoundCheck(soundCheck)
	audio.SetMatchesDevice(matchSampleRate)
}

// SetSoundCheck sets whether tracks play at their measured loudness.
func (e *Engine) SetSoundCheck(on bool) {
	e.mu.Lock()
	if on && e.directID != "" {
		e.mu.Unlock()
		return
	}
	e.soundCheck = on
	e.updateNextGainLocked()
	cur := e.cur
	e.mu.Unlock()
	e.applyGain(cur)
}

// gain is the player gain of h: the perceptual volume curve, and Sound Check
// where enabled.
func (e *Engine) gainLocked(h *TrackHandle) float64 {
	volume, soundCheck := e.volume, e.soundCheck
	g := volume * volume
	if soundCheck && h != nil {
		g *= StreamGain(h.Info, h.AlbumLoudness)
	}
	return g
}

func (e *Engine) updateNextGainLocked() {
	if s := e.ahead; s != nil && s.next != nil {
		s.handle.Player.SetVolume(e.gainLocked(s.handle))
	}
}

func (e *Engine) applyGain(h *TrackHandle) {
	if h == nil || h.Player == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if h != e.cur || e.directID != "" {
		return
	}
	if e.fades {
		e.fade.SetGain(e.gainLocked(h))
		return
	}
	h.Player.SetVolume(e.gainLocked(h))
}

// SetVolume sets the volume control, 0 to 1, applied with a perceptual v²
// curve, and returns the clamped value.
func (e *Engine) SetVolume(v float64) float64 {
	v = min(max(v, 0), 1)
	e.mu.Lock()
	if e.directID != "" {
		e.mu.Unlock()
		return 1
	}
	e.volume = v
	e.updateNextGainLocked()
	cur := e.cur
	e.mu.Unlock()
	e.applyGain(cur)
	return v
}

// Volume returns the volume control, 0 to 1.
func (e *Engine) Volume() float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.volume
}

func positionOf(h *TrackHandle) time.Duration {
	if h == nil || h.Player == nil {
		return 0
	}
	return h.Player.Position()
}

func durationOf(h *TrackHandle) time.Duration {
	if h == nil {
		return 0
	}
	if h.Player != nil {
		if d := h.Player.Duration(); d > 0 {
			return d
		}
	}
	return h.Duration
}

func starved(h *TrackHandle) bool {
	if h == nil || h.Stream == nil {
		return false
	}
	w, ok := h.Stream.(*Watched)
	return ok && w.Starved()
}

// State returns the current playback state without mutating it.
func (e *Engine) State() Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	snap := Snapshot{
		Token:   e.curToken,
		Playing: e.playing,
		Volume:  e.volume,
		Device:  "default",
		Ended:   e.ended,
		Failed:  e.failed != nil,
	}
	outStatus := audio.Status()
	if outStatus.DeviceID != "" {
		snap.Device = outStatus.DeviceID
	}
	if !outStatus.Active {
		if outStatus.Fallback {
			snap.OutputDegraded = true
			snap.OutputError = outStatus.Error
		}
		if outErr := audio.Err(); outErr != nil {
			snap.OutputDegraded = true
			if snap.OutputError == "" {
				snap.OutputError = outErr.Error()
			}
		}
	}
	if e.cur != nil {
		snap.TrackID = e.cur.TrackID
		snap.Duration = durationOf(e.cur)
		switch {
		case e.ended:
			snap.Position = snap.Duration
			snap.Playing = false
		case e.seeking:
			snap.Position = e.seekTo
		default:
			snap.Position = positionOf(e.cur)
		}
		snap.Starved = starved(e.cur)
	}
	return snap
}

// BeginGeneration records a new play generation; it returns false if the
// generation was superseded by a newer one.
func (e *Engine) BeginGeneration(gen int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if gen > 0 && gen < e.generation {
		return false
	}
	if gen > 0 {
		e.generation = gen
	}
	return true
}

// IsGenerationCurrent reports whether gen is still the newest generation.
func (e *Engine) IsGenerationCurrent(gen int64) bool {
	if gen <= 0 {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return gen >= e.generation
}

func finishAheadLocked(slot *aheadSlot) {
	if slot != nil && !slot.complete {
		slot.complete = true
		close(slot.done)
	}
}

// replaceAhead makes slot the prefetch in progress or ready, returning what
// was there. Its caller closes and cancels it outside the lock.
func (e *Engine) replaceAhead(slot *aheadSlot) *aheadSlot {
	e.mu.Lock()
	if e.closed && slot != nil {
		finishAheadLocked(slot)
		e.mu.Unlock()
		return slot
	}
	old := e.ahead
	old.unqueue()
	e.ahead = slot
	if old != nil {
		finishAheadLocked(old)
	}
	e.mu.Unlock()
	return old
}

func dropAheadSlot(slot *aheadSlot) {
	if slot == nil {
		return
	}
	if slot.cancel != nil {
		slot.cancel()
	}
	if slot.handle != nil {
		slot.handle.Close()
	}
}

// ClearAhead stops and forgets the track prepared ahead, if any.
func (e *Engine) ClearAhead() {
	dropAheadSlot(e.replaceAhead(nil))
}

// AheadKey returns the key of the prefetch in progress or ready, or "".
func (e *Engine) AheadKey() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ahead == nil {
		return ""
	}
	return e.ahead.key
}

// Prefetch prepares one track ahead under key and stores it when ready. The
// returned channel receives its error, or nil; it is buffered, so the caller
// may ignore it. A later prefetch, or ClearAhead, cancels the one before.
func (e *Engine) Prefetch(parent context.Context, key string, prepare func(context.Context) (*TrackHandle, error)) <-chan error {
	done := make(chan error, 1)
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	slot := &aheadSlot{key: key, done: make(chan struct{}), urgent: make(chan struct{}), cancel: cancel}
	e.mu.Lock()
	var curDL *Download
	if e.cur != nil {
		curDL = e.cur.Download
	}
	e.mu.Unlock()
	dropAheadSlot(e.replaceAhead(slot))
	go func() {
		curDL.waitForWatermark(ctx, slot.urgent)
		if err := ctx.Err(); err != nil {
			e.mu.Lock()
			if e.ahead == slot && !slot.complete {
				e.ahead = nil
				finishAheadLocked(slot)
			}
			e.mu.Unlock()
			cancel()
			done <- err
			return
		}
		h, err := prepare(ctx)
		if err == nil && h == nil {
			err = errors.New("player: prefetch prepared no track")
		}
		if err == nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		e.mu.Lock()
		current := e.ahead == slot && !slot.complete
		if current && err == nil {
			h.Key = key
			if cleanup := h.cancel; cleanup != nil {
				h.cancel = func() { cancel(); cleanup() }
			} else {
				h.cancel = cancel
			}
			slot.handle = h
		}
		if current && err != nil {
			// A failed prefetch doesn't occupy the slot: the track is asked
			// for again when it plays or becomes next again.
			e.ahead = nil
		}
		if current {
			finishAheadLocked(slot)
		}
		e.mu.Unlock()
		if !current || err != nil {
			cancel()
			if h != nil {
				h.Close()
			}
		}
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				ev := ErrorEvent{Err: err}
				if h != nil {
					ev.TrackID = h.TrackID
				}
				e.emitError(ev)
			}
			done <- err
			return
		}
		done <- nil
	}()
	return done
}

// ClaimAhead returns a prepared track matching key, removing it from the
// ahead slot. One still being prepared is waited for until it is ready, is
// replaced, or ctx ends; a failed or missing prefetch returns nil, so the
// caller resolves the track itself.
func (e *Engine) ClaimAhead(ctx context.Context, key string) *TrackHandle {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		e.mu.Lock()
		slot := e.ahead
		if slot == nil || slot.key != key {
			e.mu.Unlock()
			return nil
		}
		if slot.complete {
			h := slot.handle
			if h != nil {
				slot.unqueue()
				e.ahead = nil
			}
			e.mu.Unlock()
			return h
		}
		done := slot.done
		e.mu.Unlock()
		slot.urge()
		select {
		case <-done:
		case <-ctx.Done():
			return nil
		}
	}
}

// PrepareTrack bounds startup by ctx but keeps an accepted download attached
// to lifetime. A short RPC deadline must not interrupt a song minutes later.
// For one context spanning both phases, use OpenTrack.
func (e *Engine) PrepareTrack(ctx, lifetime context.Context, req TrackRequest) (*TrackHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, cancel := context.WithCancel(lifetime)
	stop := context.AfterFunc(ctx, cancel)
	h, err := e.OpenTrack(stream, req)
	stop()
	if err != nil || ctx.Err() != nil || stream.Err() != nil {
		if h != nil {
			h.Close()
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if stream.Err() != nil {
			err = stream.Err()
		}
		cancel()
		return nil, err
	}
	h.cancel = cancel
	return h, nil
}

// OpenTrack starts decoding once the stream headers arrive. With a cache
// and a quality, a cached song plays without using its URL. A URL-less
// request probes the cache and returns ErrCacheMiss on a miss.
func (e *Engine) OpenTrack(ctx context.Context, req TrackRequest) (*TrackHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	client, agent, cache, measure, closed := e.httpClient, e.userAgent, e.cache, e.spectrum, e.closed
	e.mu.Unlock()
	if req.Store != nil {
		cache = req.Store
	}
	if closed {
		return nil, context.Canceled
	}

	st := &StreamInfo{}
	if req.Info != nil {
		copy := *req.Info
		st = &copy
	}
	if st.URL == "" {
		st.URL = req.URL
	}
	st.Type = normalizeStreamType(st.Type)
	cacheID := req.CacheID
	if cacheID == "" {
		cacheID = req.TrackID
	}
	opts := DownloadOptions{Open: req.Open, Client: client, Header: req.Headers, UserAgent: agent, Recovery: req.Recovery}
	hasStream := st.URL != "" || req.Open != nil

	var dl *Download
	cached := false
	if st.Quality == "live" || req.Quality == "live" {
		if st.URL == "" {
			return nil, ErrCacheMiss
		}
		opts.Open = nil
		dl = startLiveDownload(ctx, st.URL, opts)
	} else if cache != nil && req.Quality != "" {
		kept, keptInfo, ok := cache.Lookup(cacheID, req.Quality)
		if !ok && hasStream && st.Quality != "" && st.Quality != req.Quality && !IsAtmos(st.Quality) {
			if alt, altInfo, altOK := cache.Lookup(cacheID, st.Quality); altOK {
				wantRank := slices.Index(Qualities, st.Quality)
				gotRank := -1
				if altInfo != nil {
					gotRank = slices.Index(Qualities, altInfo.Quality)
				}
				if alt != nil && altInfo != nil && (altInfo.Quality == st.Quality || (wantRank >= 0 && gotRank >= wantRank)) {
					kept, keptInfo, ok = alt, altInfo, true
					if disk, isDisk := cache.(*Cache); isDisk {
						disk.noteResolved(cacheID, req.Quality, keptInfo, st)
					}
				} else if alt != nil {
					alt.Close()
				}
			}
		}
		if ok {
			if kept == nil || keptInfo == nil {
				if kept != nil {
					kept.Close()
				}
				return nil, errors.New("player: incomplete audio store hit")
			}
			if st.RequestedQuality != "" {
				keptInfo.RequestedQuality = st.RequestedQuality
				if st.Quality == keptInfo.Quality {
					keptInfo.FallbackReason = st.FallbackReason
				}
			} else if keptInfo.RequestedQuality != req.Quality {
				keptInfo.RequestedQuality = req.Quality
				if st.Quality == keptInfo.Quality && st.FallbackReason != "" {
					keptInfo.FallbackReason = st.FallbackReason
				}
			}
			dl, st, cached = kept, keptInfo, true
		} else if !hasStream {
			return nil, ErrCacheMiss
		}
	}
	if dl == nil {
		if !hasStream {
			return nil, ErrCacheMiss
		}
		if cache != nil && req.Quality != "" {
			dl = cache.Download(ctx, cacheID, req.Quality, st, opts)
			if dl == nil {
				return nil, errors.New("player: audio store returned no transfer")
			}
		} else {
			dl = StartDownload(ctx, st.URL, st.Size, nil, nil, opts)
		}
	}

	h, err := e.decodeTrack(ctx, req, dl, st, measure)
	if h != nil {
		h.cached = cached
	}
	return h, err
}

func (e *Engine) decodeTrack(ctx context.Context, req TrackRequest, dl *Download, st *StreamInfo, measure bool) (*TrackHandle, error) {
	if err := ctx.Err(); err != nil {
		dl.Close()
		return nil, err
	}
	layout, binauralOpts, lowLatency, mix, tuning, telemetry := e.spatialMode()
	dec, err := openAudioStream(dl, st, measure, &e.spectrumActive, layout, binauralOpts)
	if err != nil {
		// The decoder sees an empty/truncated file when the transfer fails
		// before the movie header. Preserve the HTTP status and Retry-After.
		if cause := dl.Err(); cause != nil {
			err = cause
		}
		dl.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		dec.Close()
		return nil, err
	}
	dec.setRebufferBitRate(st.BitRate)
	stream := Watch(dec, nil, nil)
	dec.setStarved(stream.Starved)
	source := Format{Codec: st.Codec, SampleRate: st.SampleRate, BitDepth: st.BitDepth, BitRate: st.BitRate}
	if source.Codec == "" {
		source.Codec = req.Format.Codec
	}
	if source.SampleRate == 0 {
		source.SampleRate = req.Format.SampleRate
	}
	if source.BitDepth == 0 {
		source.BitDepth = req.Format.BitDepth
	}
	if source.BitRate == 0 {
		source.BitRate = req.Format.BitRate
	}
	format := Format{Codec: source.Codec, SampleRate: dec.SampleRate(), Channels: dec.Channels()}
	var spatialStream *spatial.Stream
	if objects, ok := dec.Decoder.(*spatial.Stream); ok {
		if layout == spatial.Binaural {
			if err := objects.UseListener(&e.listener); err != nil {
				dec.Close()
				return nil, err
			}
		}
		objects.SetObjectMix(mix)
		_ = objects.SetTuning(tuning)
		objects.SetTelemetry(telemetry)
		spatialStream = objects
		format.Spatial = layout
		format.ChannelMask = dec.ChannelMask()
		format.Codec = "ec3"
	}
	verified := dec.headerErr == nil && dec.header.Codec != ""
	if verified {
		switch dec.header.Codec {
		case "alac", "flac":
			format.Codec, format.BitDepth = dec.header.Codec, dec.header.BitDepth
			verified = dec.header.SampleRate == format.SampleRate && dec.header.Channels == format.Channels
		default:
			format.Codec = mp4CodecName(dec.header.Codec)
			if format.Codec == "" {
				format.Codec = dec.header.Codec
			}
		}
		if source.Codec == "" {
			source.Codec = format.Codec
		}
		if source.SampleRate == 0 {
			source.SampleRate = dec.header.SampleRate
		}
		if source.BitDepth == 0 {
			source.BitDepth = format.BitDepth
		}
		source.Channels = dec.header.Channels
	}
	prebuffer, maxAhead := 0, 0
	if format.Spatial == spatial.Binaural && lowLatency {
		prebuffer = spatial.Samples
		maxAhead = spatialMaxAheadFrames(format.SampleRate)
	} else if format.Spatial != "" {
		// A fresh playback device can consume its entire 250 ms queue
		// immediately. Keep two more 40 ms writes ready so the first
		// few spatial packets never play in isolation during startup.
		prebuffer = format.SampleRate / 3
	}
	p := audio.NewPlayerWithBuffer(stream, prebuffer, maxAhead)
	dur := req.ExpectedDuration
	if d := p.Duration(); d > 0 {
		dur = d
	}
	return &TrackHandle{
		source: source, decoded: format, verified: verified,
		spatial:  spatialStream,
		Key:      req.Key,
		TrackID:  req.TrackID,
		Player:   p,
		Download: dl,
		Stream:   stream,
		Duration: dur,
		Info:     st,
		Format:   format,
		done:     make(chan struct{}),
	}, nil
}

// Activate swaps h in as the active track, seeks to its position if positive,
// applies Sound Check and the volume curve, and starts playback unless the
// request is paused.
func (e *Engine) Activate(h *TrackHandle, req ActivationRequest) (Activation, error) {
	var out Activation
	if h == nil || h.Player == nil {
		return out, errors.New("player: no prepared track")
	}
	if h.liveStream() && req.Position > 0 {
		h.Close()
		return out, ErrLiveStream
	}
	if h.done == nil {
		h.done = make(chan struct{})
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		h.Close()
		return out, context.Canceled
	}
	if req.Generation > 0 && req.Generation < e.generation {
		e.mu.Unlock()
		h.Close()
		return out, context.Canceled
	}
	if err := e.prepareOutputLocked(h); err != nil {
		e.mu.Unlock()
		h.Close()
		return out, err
	}
	fades := e.fades && e.directID == ""
	queued := e.releaseQueuedLocked()
	old := e.cur
	oldOff := e.curOffEnd
	if old != nil {
		out.PreviousTrackID = old.TrackID
		out.WasPlaying = e.playing && !e.ended
		out.PreviousPosition = positionOf(old)
	}
	e.curToken++
	token := e.curToken
	out.Token = token
	e.pauseGen++
	e.seekGen++
	e.seeking = false
	e.atOnce = false
	e.cur = h
	if h.spatial != nil {
		h.spatial.SetObjectMix(e.spatialMix)
		_ = h.spatial.SetTuning(e.spatialTuning)
		h.spatial.SetTelemetry(e.telemetryActiveLocked())
		if h.decoded.Spatial == spatial.Binaural {
			if e.lowLatencySpatialLocked() {
				h.Player.SetMaxAhead(spatialMaxAheadFrames(h.decoded.SampleRate))
			} else {
				h.Player.SetMaxAhead(0)
			}
		}
	}
	e.dsp.attach(h.Player)
	e.ended = false
	e.failed = nil
	e.playing = !req.Paused
	if fades {
		level := 1.0
		if req.Position > 0 && req.Paused {
			level = 0
		}
		e.fade.Attach(h.Player, level)
	}
	e.curOffEnd = h.Player.OnEnd(func() {
		e.handleEnd(token)
	})
	e.mu.Unlock()

	dropAheadSlot(queued)
	if oldOff != nil {
		oldOff()
	}
	stopHandle(old)

	e.applyGain(h)
	if req.Position > 0 && !req.Preseeked {
		h.Player.Seek(req.Position)
	}
	if !req.Paused {
		var fadeIn time.Duration
		if fades && req.Position > 0 {
			fadeIn = FadeIn
		}
		var at time.Time
		if req.Preseeked && req.Position > 0 && req.SyncAnchor.IsLive() {
			at = req.SyncAnchor.At.Add(req.Position - req.SyncAnchor.Offset)
		}
		if err := h.Player.StartSynced(fadeIn, at); err != nil {
			e.mu.Lock()
			if e.cur == h && e.curToken == token {
				e.playing = false
			}
			e.mu.Unlock()
			return out, err
		}
	}
	out.Duration = durationOf(h)
	out.Position = positionOf(h)
	e.emitFormat(FormatEvent{TrackID: h.TrackID, Format: h.Format})
	if !req.Paused {
		e.emitStarted(StartedEvent{TrackID: h.TrackID, Position: out.Position, Duration: out.Duration, Format: h.Format})
	}
	e.monitorStarvation(h, token)
	return out, nil
}

// stopHandle stops a track that is no longer active. Closing it after the
// output's short pause ramp keeps the end of its sound from clicking.
func stopHandle(h *TrackHandle) {
	if h == nil {
		return
	}
	if h.Player != nil {
		h.Player.Pause()
		time.AfterFunc(100*time.Millisecond, h.Close)
		return
	}
	h.Close()
}

func (e *Engine) handleEnd(token uint64) {
	e.mu.Lock()
	if e.curToken != token || e.cur == nil || e.failed != nil {
		e.mu.Unlock()
		return
	}
	ev := EndedEvent{TrackID: e.cur.TrackID, Token: token, Duration: durationOf(e.cur), Position: positionOf(e.cur)}
	var cause error
	if d := e.cur.Download; d != nil {
		cause = d.Err()
	}
	if cause == nil && e.cur.Player != nil {
		cause = e.cur.Player.Err()
	}
	if cause != nil {
		e.failed, e.playing, e.ended = cause, false, false
		e.seekGen++
		e.seeking = false
		queued := e.releaseQueuedLocked()
		e.mu.Unlock()
		dropAheadSlot(queued)
		e.emitError(ErrorEvent{TrackID: ev.TrackID, Token: token, Position: ev.Position, Duration: ev.Duration, Err: cause})
		return
	}
	if ev.Position <= 0 {
		ev.Position = ev.Duration
	}
	if after := e.adoptLocked(ev); after != nil {
		e.mu.Unlock()
		after()
		return
	}
	// A failed successor was not promoted. Let the application open it
	// afresh from the outgoing track's ordinary natural end.
	queued := e.releaseQueuedLocked()
	e.playing = false
	e.ended = true
	cb := e.events.Ended
	e.mu.Unlock()
	dropAheadSlot(queued)
	if cb != nil {
		cb(ev)
	}
}

// Stop deactivates the current track, reporting where it stopped. The track
// prepared ahead is left alone: it may still be what plays next.
func (e *Engine) Stop() TrackState {
	e.mu.Lock()
	// A manual next can still claim a scheduled prefetch after Stop.
	if e.ahead != nil && e.ahead.cancel != nil {
		e.ahead.unqueue()
	}
	queued := e.releaseQueuedLocked()
	cur := e.cur
	if e.directID != "" {
		if cur != nil {
			cur.Player.Pause()
		}
		e.output.Release()
	}
	off := e.curOffEnd
	var out TrackState
	out.WasPlaying = e.playing && !e.ended
	if cur != nil {
		out.TrackID = cur.TrackID
		out.Duration = durationOf(cur)
		if e.seeking {
			out.Position = e.seekTo
		} else {
			out.Position = positionOf(cur)
		}
	}
	e.cur = nil
	e.curOffEnd = nil
	e.curToken++
	e.pauseGen++
	e.seekGen++
	e.seeking = false
	e.playing = false
	e.ended = false
	e.failed = nil
	e.atOnce = false
	if e.fades {
		e.fade.Attach(nil, 1)
	}
	e.mu.Unlock()

	dropAheadSlot(queued)
	if off != nil {
		off()
	}
	stopHandle(cur)
	return out
}

// pauseAtOnce pauses where a pause is heard, if the output can. Tests replace
// it: whether it can is the machine's they run on.
var pauseAtOnce = (*audio.Player).PauseAtOnce

// Pause pauses the current track where it is, immediately where the output
// can, fading out first where it can't, and reports where it stopped.
func (e *Engine) Pause() TrackState {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.cur
	var out TrackState
	out.WasPlaying = e.playing && !e.ended
	e.playing = false
	e.pauseGen++
	gen := e.pauseGen
	fades := e.fades && e.directID == ""
	canAtOnce := !e.seeking
	if cur != nil {
		out.TrackID = cur.TrackID
		out.Duration = durationOf(cur)
		out.Position = positionOf(cur)
	}

	if cur == nil || cur.Player == nil {
		return out
	}
	if fades {
		if canAtOnce && pauseAtOnce(cur.Player) {
			e.atOnce = true
			e.fade.Attach(cur.Player, 0)
			return out
		}
		e.fade.Fade(0, FadeOut, func() {
			e.mu.Lock()
			pause := e.cur == cur && !e.playing && e.pauseGen == gen
			if pause {
				cur.Player.Pause()
			}
			e.mu.Unlock()
		})
		return out
	}
	if !pauseAtOnce(cur.Player) {
		cur.Player.Pause()
	}
	return out
}

// Resume plays the current track again, from its start if it had ended.
func (e *Engine) Resume() (TrackState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.cur
	var out TrackState
	if cur == nil || cur.Player == nil {
		return out, errors.New("nothing loaded to resume")
	}
	if e.failed != nil {
		return out, e.failed
	}
	if !e.output.Available() {
		return out, audio.ErrExclusive
	}
	out.TrackID = cur.TrackID
	out.Duration = durationOf(cur)
	if e.ended {
		if cur.liveStream() {
			return out, ErrLiveStream
		}
		cur.Player.Seek(0)
	}
	var fadeIn time.Duration
	if e.fades && e.directID == "" {
		in := FadeIn
		if e.atOnce {
			in = FadeInAtOnce
		}
		if cur.Player.Playing() {
			e.fade.Fade(1, in, nil)
		} else if e.fade.Silent() {
			e.fade.Attach(cur.Player, 1)
			fadeIn = in
		}
	}
	if err := cur.Player.Start(fadeIn); err != nil {
		e.playing = false
		return out, err
	}
	e.playing = true
	e.ended = false
	e.pauseGen++
	e.atOnce = false
	out.Position = cur.Player.Position()
	out.Playing = true
	return out, nil
}

// seekGap is how long a seek waits for what plays to pause, which the audio
// player does over 5 ms: within the next buffer or two it sends the system.
const seekGap = 30 * time.Millisecond

// Seek moves the current track to position, clamped to its duration.
func (e *Engine) Seek(position time.Duration) (TrackState, error) {
	return e.SeekFor(0, position)
}

// SeekFor is Seek guarded by the activation that received the gesture.
// A nonzero token that has since been superseded returns context.Canceled.
func (e *Engine) SeekFor(token uint64, position time.Duration) (TrackState, error) {
	e.mu.Lock()
	cur := e.cur
	var out TrackState
	if token != 0 && token != e.curToken {
		e.mu.Unlock()
		return out, context.Canceled
	}
	if cur == nil || cur.Player == nil {
		e.mu.Unlock()
		return out, errors.New("nothing loaded to seek")
	}
	if e.failed != nil {
		err := e.failed
		e.mu.Unlock()
		return out, err
	}
	if cur.liveStream() {
		e.mu.Unlock()
		return out, ErrLiveStream
	}
	out.TrackID = cur.TrackID
	out.Duration = durationOf(cur)
	out.Playing = e.playing && !e.ended
	if e.seeking {
		out.From = e.seekTo
	} else {
		out.From = positionOf(cur)
	}
	target := max(position, 0)
	if out.Duration > 0 && target > out.Duration {
		target = out.Duration
	}
	e.ended = false
	out.Position = target
	cur.commitSeek(target)
	if cur.Player.Playing() || e.seeking {
		if !e.fades || e.directID != "" {
			cur.Player.Seek(target)
			e.mu.Unlock()
			return out, nil
		}
		if !e.seeking && cur.Player.SeekAtOnce(target) {
			e.mu.Unlock()
			return out, nil
		}
		e.seeking = true
		e.seekTo = target
		e.seekGen++
		gen := e.seekGen
		e.mu.Unlock()

		cur.Player.Pause()
		time.AfterFunc(seekGap, func() {
			e.mu.Lock()
			if e.cur != cur || e.seekGen != gen {
				e.mu.Unlock()
				return
			}
			e.seeking = false
			play := e.playing || !e.fade.Silent()
			// Publish the new cursor before an in-flight rendition can
			// take ownership of the next mixer frame.
			cur.Player.Seek(target)
			e.mu.Unlock()
			if play {
				cur.Player.Play()
			}
		})
		return out, nil
	}
	cur.Player.Seek(target)
	e.mu.Unlock()
	return out, nil
}

// Downloaded returns the share of the current track downloaded so far, or
// false before it has started to.
func (e *Engine) Downloaded() (float64, bool) {
	e.mu.Lock()
	cur := e.cur
	e.mu.Unlock()
	if cur == nil || cur.Stream == nil {
		return 0, false
	}
	dl, _ := cur.Stream.Source()
	if dl == nil {
		return 0, false
	}
	return dl.Progress(), true
}

// SetSpectrumActive toggles whether an engine configured with WithSpectrum
// captures audio chunks and computes spectrum bands. Turning it off while all
// visualizers are hidden eliminates spectrum capture work and buffer memory.
func (e *Engine) SetSpectrumActive(active bool) {
	e.spectrumActive.Store(active)
}

// Levels returns the spectrum of what plays now, or false where the engine
// doesn't measure it, spectrum is paused via SetSpectrumActive(false), or the
// chunk playing isn't captured yet.
func (e *Engine) Levels() ([Bands]float32, bool) {
	if !e.spectrumActive.Load() {
		return [Bands]float32{}, false
	}
	e.mu.Lock()
	cur := e.cur
	playing := e.playing
	seeking, seekTo := e.seeking, e.seekTo
	e.mu.Unlock()
	if cur == nil || cur.Stream == nil || cur.Player == nil || !playing {
		return [Bands]float32{}, false
	}
	_, spec := cur.Stream.Source()
	if spec == nil {
		return [Bands]float32{}, false
	}
	pos := cur.Player.Position()
	if seeking {
		pos = seekTo
	}
	frame := int64(pos.Seconds() * float64(cur.Stream.SampleRate()))
	return spec.At(frame)
}

// monitorStarvation reports the track starting and stopping waiting for its
// download. It polls only while the download is still in flight; once the
// download finishes (or for cached tracks), the stream cannot starve on network
// I/O so the monitor exits immediately.
func (e *Engine) monitorStarvation(h *TrackHandle, token uint64) {
	if e.events.Buffering == nil || h.done == nil {
		return
	}
	if h.Download != nil && h.Download.Done() {
		return
	}
	go func() {
		tick := time.NewTicker(40 * time.Millisecond)
		defer tick.Stop()
		starving := false
		for {
			select {
			case <-h.done:
				return
			case <-tick.C:
				e.mu.Lock()
				current := e.cur == h && e.curToken == token
				finished := e.ended || e.failed != nil
				e.mu.Unlock()
				if !current || finished {
					return
				}
				if h.Download != nil && h.Download.Done() {
					if starving {
						e.emitBuffering(BufferingEvent{TrackID: h.TrackID, Buffering: false})
					}
					return
				}
				now := starved(h)
				if now != starving {
					starving = now
					e.emitBuffering(BufferingEvent{TrackID: h.TrackID, Buffering: now})
				}
			}
		}
	}()
}

func (e *Engine) emitStarted(ev StartedEvent) {
	if e.events.Started != nil {
		e.events.Started(ev)
	}
}

func (e *Engine) emitBuffering(ev BufferingEvent) {
	if e.events.Buffering != nil {
		e.events.Buffering(ev)
	}
}

func (e *Engine) emitError(ev ErrorEvent) {
	if e.events.Error != nil {
		e.events.Error(ev)
	}
}

func (e *Engine) emitFormat(ev FormatEvent) {
	if e.events.Format != nil {
		e.events.Format(ev)
	}
}

// Close stops playback and the prefetch in progress for good.
func (e *Engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	e.curToken++
	cur := e.cur
	if e.directID != "" {
		if cur != nil {
			cur.Player.Pause()
		}
		e.output.Release()
	}
	off := e.curOffEnd
	offOut := e.offOutputErr
	ahead := e.ahead
	ahead.unqueue()
	e.cur = nil
	e.curOffEnd = nil
	e.offOutputErr = nil
	e.ahead = nil
	if ahead != nil {
		finishAheadLocked(ahead)
	}
	e.playing = false
	e.ended = false
	e.failed = nil
	e.mu.Unlock()

	if ahead != nil {
		dropAheadSlot(ahead)
	}
	if off != nil {
		off()
	}
	if offOut != nil {
		offOut()
	}
	stopHandle(cur)
}
