package spatial

import (
	"errors"
	"io"
	"math"
	"sync/atomic"
)

// Renderer converts time-aligned objects to interleaved float PCM. Each
// instance owns its ramps and convolution history. Calls to Render, Reset,
// and Drain must be serialized. SetHeadModel, SetBinauralOptions,
// BinauralOptions, SetObjectMix, and SetTuning may be called concurrently.
type Renderer struct {
	layout, speakers Layout
	labels           []string
	rotation         rotation
	lastPose         rotation
	mixAtomic        atomic.Uint32
	mixState         ObjectMix
	lastMix          ObjectMix
	tuningAtomic     atomic.Pointer[Tuning]
	tuningState      Tuning
	lastTuning       Tuning
	ears             *binaural
	current, target  [MaxObjects]gains
	remaining        int
	started          bool
	reached          bool // an authored target was reached in the last Render
	hasLast          bool
	lastObjects      int
	lastLFE          int
	lastBed          [MaxObjects]string
	lastDistribute   bool
	lastObj          [MaxObjects]Object
	// A start time can include up to 2047 samples of EMDF offset and 2047
	// of OAMD offset. At most three generations of updates can be pending.
	events          [3 * MaxUpdates]event
	count           int
	measureSpeakers bool
	lastSpeakerRMS  [maxSpeakers]float32
}

type event struct {
	at, ramp   int
	target     [MaxObjects]gains
	objects    int
	lfe        int
	bed        [MaxObjects]string
	distribute bool
	raw        [MaxObjects]Object
}

const poseRampSamples = 256 // ~5.3 ms @ 48 kHz for smooth continuous head turns

// NewRenderer creates a speaker renderer or a 48 kHz virtual 7.1.4 headphone
// renderer using the default SADIE II KEMAR (D2) dry HRIRs.
func NewRenderer(layout Layout, sampleRate int) (*Renderer, error) {
	return NewRendererWithOptions(layout, sampleRate, BinauralOptions{})
}

// NewRendererWithOptions creates a speaker or configured binaural renderer.
// For non-binaural layouts opts is ignored.
func NewRendererWithOptions(layout Layout, sampleRate int, opts BinauralOptions) (*Renderer, error) {
	if layout.Channels() == 0 || sampleRate <= 0 {
		return nil, unsupported("layout %q at %d Hz", layout, sampleRate)
	}
	defTuning := Tuning{HeightScale: 1}
	r := &Renderer{
		layout:      layout,
		speakers:    layout,
		tuningState: defTuning,
		lastTuning:  defTuning,
	}
	if layout == Binaural {
		if sampleRate != 48000 {
			return nil, unsupported("headphone IRs require 48000 Hz, got %d", sampleRate)
		}
		ears, err := newBinaural(opts)
		if err != nil {
			return nil, err
		}
		r.ears = ears
		r.speakers = Surround714
	}
	r.labels = r.speakers.labels()
	return r, nil
}

// SetHeadModel hot-swaps the active SADIE II head model on a binaural renderer
// without resetting audio history. It is safe to call concurrently with Render.
func (r *Renderer) SetHeadModel(head string) error {
	if r.ears == nil {
		return unsupported("head model requires binaural output")
	}
	return r.ears.setHeadModel(head)
}

// SetBinauralOptions live hot-swaps the head model / CustomIR, room
// externalization (with a 256-sample wet crossfade and lazy initialization),
// and dynamics stage (with a 256-sample dry/wet crossfade keeping delay
// constant once enabled). Safe to call concurrently with Render.
func (r *Renderer) SetBinauralOptions(opts BinauralOptions) error {
	if r.ears == nil {
		return unsupported("binaural options require binaural output")
	}
	return r.ears.setOptions(opts)
}

// BinauralOptions returns the current normalized Head, Room, and Dynamics
// settings (excluding CustomIR). Safe to call concurrently with Render.
func (r *Renderer) BinauralOptions() BinauralOptions {
	if r.ears == nil {
		return BinauralOptions{}
	}
	return r.ears.options()
}

// SetObjectMix updates per-object solo and mute masks for future renders with
// smooth click-free ramping. Safe to call concurrently with Render.
func (r *Renderer) SetObjectMix(mix ObjectMix) {
	r.mixAtomic.Store(packObjectMix(mix))
}

// ObjectMix returns the latest configured per-object solo and mute masks.
func (r *Renderer) ObjectMix() ObjectMix {
	return unpackObjectMix(r.mixAtomic.Load())
}

// SetTuning validates and updates the listener 6DoF offset, height scale, and
// directional focus for future renders with smooth click-free ramping.
// Safe to call concurrently with Render.
func (r *Renderer) SetTuning(t Tuning) error {
	norm, err := t.Validate()
	if err != nil {
		return err
	}
	r.tuningAtomic.Store(&norm)
	return nil
}

// Tuning returns the latest normalized spatial tuning.
func (r *Renderer) Tuning() Tuning {
	if p := r.tuningAtomic.Load(); p != nil {
		return *p
	}
	return Tuning{HeightScale: 1}
}

// Reset clears queued updates, ramps and filter history, preserving the pose,
// object mix, and tuning.
func (r *Renderer) Reset() {
	r.current, r.target = [MaxObjects]gains{}, [MaxObjects]gains{}
	r.remaining, r.count = 0, 0
	r.started = false
	r.reached = false
	r.hasLast = false
	r.lastPose = r.rotation
	r.mixState = r.ObjectMix()
	r.lastMix = r.mixState
	r.tuningState = r.Tuning()
	r.lastTuning = r.tuningState
	if r.ears != nil {
		r.ears.reset()
	}
}

// SetOrientation changes the headphone listener's pose at the next metadata
// update. The OAMD ramps smooth motion. No device or sensor is opened.
func (r *Renderer) SetOrientation(o Orientation) error {
	if r.ears == nil {
		return unsupported("head orientation requires binaural output")
	}
	return r.rotation.set(o)
}

func (r *rotation) set(o Orientation) error {
	for _, v := range [...]float64{o.Yaw, o.Pitch, o.Roll} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("spatial: non-finite orientation")
		}
	}
	if o == (Orientation{}) {
		*r = rotation{}
		return nil
	}
	const deg = math.Pi / 180
	*r = rotation{phasor(o.Yaw * deg), phasor(-o.Pitch * deg), phasor(o.Roll * deg)}
	return nil
}

// Latency is the nominal delay, in PCM frames, after object reconstruction.
// Stream compensates this delay and trims MP4 priming separately.
func (r *Renderer) Latency() int {
	if r.ears != nil {
		return r.ears.latency()
	}
	return 0
}

// Render writes Samples interleaved frames. It honors all within-frame update
// times, including ramps that continue into the next access unit. A marked
// discontinuity resets the scene and filters while preserving delayed
// headphone samples from before the splice. Use Reset for a hard seek.
func (r *Renderer) Render(f *Frame, dst []float32) error {
	n := r.layout.Channels() * Samples
	if len(dst) < n {
		return io.ErrShortBuffer
	}
	if f == nil {
		return errors.New("spatial: nil frame")
	}
	m := &f.Metadata
	if m.ISF != 0 {
		return unsupported("ISF rendering")
	}
	if m.Objects < 1 || m.Objects > MaxObjects || m.Updates < 1 || m.Updates > MaxUpdates {
		return invalid("object frame dimensions")
	}
	for i := range m.Updates {
		u := &m.Update[i]
		if u.Start < 0 || u.Start > 4094 || u.Ramp < 0 || u.Ramp > 2048 {
			return invalid("object update timing")
		}
	}
	var tail [2 * (taps - 1 + dynLookahead)]float32
	var carry int
	if f.Discontinuity {
		if r.ears != nil && (r.started || r.count > 0) {
			// Drain resets the old scene. Its final Latency frames belong
			// before the cut, where the new sequence has only preroll.
			if _, err := r.Drain(tail[:]); err != nil {
				return err
			}
			carry = 2 * r.Latency()
		} else {
			r.Reset()
		}
	}
	if r.count+m.Updates > len(r.events) {
		return invalid("too many pending updates")
	}
	r.reached = f.Discontinuity
	r.mixState = r.ObjectMix()
	r.tuningState = r.Tuning()
	poseChanged := r.ears != nil && r.rotation != r.lastPose
	mixChanged := r.mixState != r.lastMix
	tuningChanged := r.tuningState != r.lastTuning
	stateChanged := poseChanged || mixChanged || tuningChanged
	if stateChanged {
		// Re-pan any previously deferred OAMD updates under the new state
		// so queued future transitions never snap back to an older setting.
		for i := range r.count {
			r.repanEvent(&r.events[i])
		}
	}
	for i := range m.Updates {
		u := &m.Update[i]
		// Insertion sort the short queue. A later packet may schedule updates
		// before a deferred event from an earlier one.
		k := r.count
		for k > 0 && r.events[k-1].at > u.Start {
			r.events[k] = r.events[k-1]
			k--
		}
		e := &r.events[k]
		*e = event{
			at:         u.Start,
			ramp:       u.Ramp,
			objects:    m.Objects,
			lfe:        m.LFE,
			bed:        m.Bed,
			distribute: m.Distribute,
			raw:        u.Object,
		}
		for j := range m.Objects {
			e.target[j] = r.pan(m, j, u.Object[j])
		}
		r.count++
	}
	if stateChanged {
		r.lastPose = r.rotation
		r.lastMix = r.mixState
		r.lastTuning = r.tuningState
		if r.started && r.hasLast && (r.count == 0 || r.events[0].at > 0) {
			r.repanLastTarget()
			if r.remaining == 0 {
				nextAt := Samples
				if r.count > 0 && r.events[0].at < nextAt {
					nextAt = r.events[0].at
				}
				r.remaining = min(poseRampSamples, nextAt)
			}
		}
	}
	speakers := dst[:n]
	if r.ears != nil {
		speakers = r.ears.virtual[:]
	}
	clear(speakers)
	at := 0
	used := 0
	for used < r.count && r.events[used].at < Samples {
		e := &r.events[used]
		r.mix(f, speakers, at, e.at)
		r.target = e.target
		r.remaining = e.ramp
		smoothChange := stateChanged && r.started && used == 0 && e.at == 0 && e.ramp == 0
		if smoothChange {
			nextAt := Samples
			if used+1 < r.count && r.events[used+1].at < nextAt {
				nextAt = r.events[used+1].at
			}
			r.remaining = min(poseRampSamples, nextAt)
		}
		r.hasLast = true
		r.lastObjects = e.objects
		r.lastLFE = e.lfe
		r.lastBed = e.bed
		r.lastDistribute = e.distribute
		r.lastObj = e.raw
		if e.ramp == 0 && !smoothChange {
			r.reached = true
		}
		if !r.started || r.remaining == 0 {
			r.current = r.target
			r.remaining = 0
		}
		r.started = true
		at = e.at
		used++
	}
	r.mix(f, speakers, at, Samples)
	if r.measureSpeakers {
		r.lastSpeakerRMS = captureSpeakerRMS(speakers, len(r.labels))
	}
	r.count = copy(r.events[:], r.events[used:r.count])
	for i := range r.count {
		r.events[i].at -= Samples
	}
	if r.ears != nil {
		r.ears.process(speakers, dst[:n])
		copy(dst, tail[:carry])
	}
	return nil
}

func (r *Renderer) repanEvent(e *event) {
	meta := Metadata{
		Objects:    e.objects,
		LFE:        e.lfe,
		Bed:        e.bed,
		Distribute: e.distribute,
	}
	for j := range e.objects {
		e.target[j] = r.pan(&meta, j, e.raw[j])
	}
}

func (r *Renderer) repanLastTarget() {
	meta := Metadata{
		Objects:    r.lastObjects,
		LFE:        r.lastLFE,
		Bed:        r.lastBed,
		Distribute: r.lastDistribute,
	}
	for j := range r.lastObjects {
		r.target[j] = r.pan(&meta, j, r.lastObj[j])
	}
}

// Interpolate from the instantaneous gain when a new update interrupts a
// ramp, not from its old destination. Channels silent at both ends cost no
// per-sample work.
func (r *Renderer) mix(f *Frame, out []float32, start, end int) {
	if start == end {
		return
	}
	ch := len(r.labels)
	ramp := min(r.remaining, end-start)
	for obj := range f.Metadata.Objects {
		src := f.PCM[obj][start:end]
		for i := range ch {
			a, b := r.current[obj][i], r.target[obj][i]
			if a == 0 && b == 0 {
				continue
			}
			off := start*ch + i
			if a == b {
				for j, x := range src {
					out[off+j*ch] += x * b
				}
				continue
			}
			step := (b - a) / float32(r.remaining)
			for j, x := range src[:ramp] {
				out[off+j*ch] += x * (a + step*float32(j+1))
			}
			if ramp == r.remaining {
				r.current[obj][i] = b
				if b != 0 {
					for j, x := range src[ramp:] {
						out[off+(j+ramp)*ch] += x * b
					}
				}
			} else {
				r.current[obj][i] = a + step*float32(ramp)
			}
		}
	}
	if ramp > 0 && ramp == r.remaining {
		r.reached = true
	}
	r.remaining -= ramp
}
