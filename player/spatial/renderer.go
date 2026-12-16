package spatial

import (
	"errors"
	"io"
	"math"
)

// Renderer converts time-aligned objects to interleaved float PCM. Each
// instance owns its ramps and convolution history. Calls must be serialized.
type Renderer struct {
	layout, speakers Layout
	labels           []string
	rotation         rotation
	ears             *binaural
	current, target  [MaxObjects]gains
	remaining        int
	started          bool
	reached          bool // an authored target was reached in the last Render
	// A start time can include up to 2047 samples of EMDF offset and 2047
	// of OAMD offset. At most three generations of updates can be pending.
	events [3 * MaxUpdates]event
	count  int
}

type event struct {
	at, ramp int
	target   [MaxObjects]gains
}

// NewRenderer creates a speaker renderer or a 48 kHz virtual 7.1.4 headphone
// renderer. The latter uses measured SADIE II KEMAR impulse responses.
func NewRenderer(layout Layout, sampleRate int) (*Renderer, error) {
	if layout.Channels() == 0 || sampleRate <= 0 {
		return nil, unsupported("layout %q at %d Hz", layout, sampleRate)
	}
	r := &Renderer{layout: layout, speakers: layout}
	if layout == Binaural {
		if sampleRate != 48000 {
			return nil, unsupported("headphone IRs require 48000 Hz, got %d", sampleRate)
		}
		r.ears = newBinaural()
		r.speakers = Surround714
	}
	r.labels = r.speakers.labels()
	return r, nil
}

// Reset clears queued updates, ramps and filter history, preserving the pose.
func (r *Renderer) Reset() {
	r.current, r.target = [MaxObjects]gains{}, [MaxObjects]gains{}
	r.remaining, r.count = 0, 0
	r.started = false
	r.reached = false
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
		return earDelay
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
	var tail [2 * (taps - 1)]float32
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
		*e = event{at: u.Start, ramp: u.Ramp}
		for j := range m.Objects {
			e.target[j] = r.pan(m, j, u.Object[j])
		}
		r.count++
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
		if e.ramp == 0 {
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
