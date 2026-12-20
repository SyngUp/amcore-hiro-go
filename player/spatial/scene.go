package spatial

import "math"

// ObjectMix controls per-object solo and mute masks for up to MaxObjects
// slots (bit index matches OAMD object index).
type ObjectMix struct {
	SoloMask uint16 `json:"soloMask,omitempty"`
	MuteMask uint16 `json:"muteMask,omitempty"`
}

func packObjectMix(m ObjectMix) uint32 {
	return uint32(m.SoloMask) | uint32(m.MuteMask)<<16
}

func unpackObjectMix(v uint32) ObjectMix {
	return ObjectMix{
		SoloMask: uint16(v),
		MuteMask: uint16(v >> 16),
	}
}

// Audible reports whether object index is audible under the solo and mute masks.
func (m ObjectMix) Audible(index int) bool {
	if index < 0 || index >= MaxObjects {
		return false
	}
	bit := uint16(1) << index
	if m.MuteMask&bit != 0 {
		return false
	}
	return m.SoloMask == 0 || m.SoloMask&bit != 0
}

// Soloed reports whether object index has its solo bit set.
func (m ObjectMix) Soloed(index int) bool {
	return index >= 0 && index < MaxObjects && m.SoloMask&(uint16(1)<<index) != 0
}

// Muted reports whether object index has its mute bit set.
func (m ObjectMix) Muted(index int) bool {
	return index >= 0 && index < MaxObjects && m.MuteMask&(uint16(1)<<index) != 0
}

// Tuning configures interactive spatial listener parameters.
//
// Offset is the listener 6DoF room offset [x, y, z] in normalized room units
// (+X right, +Y front, +Z up; clamped to [-2.5, 2.5] XY and [-1, 1] Z).
// HeightScale multiplies vertical Z coordinates (0 normalizes to 1.0; valid
// range [0.5, 3.0]). Focus applies directional front spotlighting in [0, 1]
// (0 = off / exact identity).
type Tuning struct {
	Offset      [3]float32 `json:"offset,omitempty"`
	HeightScale float32    `json:"heightScale,omitempty"`
	Focus       float32    `json:"focus,omitempty"`
}

func (t Tuning) isIdentity() bool {
	return t.Offset == [3]float32{} && (t.HeightScale == 0 || t.HeightScale == 1) && t.Focus == 0
}

// Validate rejects NaN/Inf, normalizes HeightScale == 0 to 1.0, and clamps
// Offset ([-2.5, 2.5] XY, [-1, 1] Z), HeightScale ([0.5, 3.0]), and Focus ([0, 1]).
func (t Tuning) Validate() (Tuning, error) {
	for _, v := range [...]float32{t.Offset[0], t.Offset[1], t.Offset[2], t.HeightScale, t.Focus} {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return Tuning{}, invalid("non-finite spatial tuning")
		}
	}
	out := t
	out.Offset[0] = min(max(out.Offset[0], -2.5), 2.5)
	out.Offset[1] = min(max(out.Offset[1], -2.5), 2.5)
	out.Offset[2] = min(max(out.Offset[2], -1), 1)
	if out.HeightScale == 0 {
		out.HeightScale = 1
	} else {
		out.HeightScale = min(max(out.HeightScale, 0.5), 3.0)
	}
	out.Focus = min(max(out.Focus, 0), 1)
	return out, nil
}

// SceneObject describes one rendered OAMD object slot for visualization and
// interactive mixing.
type SceneObject struct {
	Index    int     `json:"index"`
	Bed      string  `json:"bed,omitempty"`
	IsLFE    bool    `json:"isLfe,omitempty"`
	Active   bool    `json:"active"`
	X        float32 `json:"x"` // room-centered display coords: X [-1,1] L->R, Y [-1,1] Back->Front, Z [-1,1] Floor->Ceiling (after bed anchoring & HeightScale)
	Y        float32 `json:"y"`
	Z        float32 `json:"z"`
	Distance float32 `json:"distance,omitempty"`
	Width    float32 `json:"width,omitempty"`
	Depth    float32 `json:"depth,omitempty"`
	Height   float32 `json:"height,omitempty"`
	Gain     float32 `json:"gain"`
	RMS      float32 `json:"rms"`
	Peak     float32 `json:"peak"`
	Muted    bool    `json:"muted,omitempty"`
	Soloed   bool    `json:"soloed,omitempty"`
	Audible  bool    `json:"audible"`
}

// SceneSnapshot captures one access unit's timestamped spatial scene state.
type SceneSnapshot struct {
	Frame       int64                   `json:"frame"`
	SampleRate  int                     `json:"sampleRate"`
	Sequence    int                     `json:"sequence"`
	Layout      Layout                  `json:"layout"`
	Objects     int                     `json:"objects"`
	Beds        int                     `json:"beds"`
	Dynamic     int                     `json:"dynamic"`
	LFE         int                     `json:"lfe"`
	LFERMS      float32                 `json:"lfeRms"`
	LFEPeak     float32                 `json:"lfePeak"`
	Orientation Orientation             `json:"orientation"`
	Tuning      Tuning                  `json:"tuning"`
	Mix         ObjectMix               `json:"mix"`
	Head        string                  `json:"head,omitempty"`
	Room        BinauralRoom            `json:"room,omitempty"`
	Dynamics    bool                    `json:"dynamics,omitempty"`
	SpeakerRMS  [maxSpeakers]float32    `json:"speakerRms,omitempty"`
	Object      [MaxObjects]SceneObject `json:"objectsState"`
}

func pcmRMSAndPeak(pcm []float32) (rms, peak float32) {
	if len(pcm) == 0 {
		return 0, 0
	}
	var sum float64
	for _, x := range pcm {
		ax := abs(x)
		if ax > peak {
			peak = ax
		}
		sum += float64(x) * float64(x)
	}
	return float32(math.Sqrt(sum / float64(len(pcm)))), peak
}

func captureSpeakerRMS(speakers []float32, ch int) (out [maxSpeakers]float32) {
	if ch <= 0 || ch > maxSpeakers || len(speakers) < ch*Samples {
		return out
	}
	var sum [maxSpeakers]float64
	for i := range Samples {
		base := i * ch
		for c := range ch {
			v := float64(speakers[base+c])
			sum[c] += v * v
		}
	}
	inv := 1.0 / float64(Samples)
	for c := range ch {
		out[c] = float32(math.Sqrt(sum[c] * inv))
	}
	return out
}

func captureSceneSnapshot(f *Frame, frame int64, sampleRate int, layout Layout, orient Orientation, tuning Tuning, mix ObjectMix, opts BinauralOptions, speakerRMS [maxSpeakers]float32) SceneSnapshot {
	m := &f.Metadata
	snap := SceneSnapshot{
		Frame:       frame,
		SampleRate:  sampleRate,
		Sequence:    m.Sequence,
		Layout:      layout,
		Objects:     m.Objects,
		Beds:        m.Beds,
		Dynamic:     m.Dynamic,
		LFE:         m.LFE,
		Orientation: orient,
		Tuning:      tuning,
		Mix:         mix,
		Head:        opts.Head,
		Room:        opts.Room,
		Dynamics:    opts.Dynamics,
		SpeakerRMS:  speakerRMS,
	}
	// Select the update representative of this access unit [0, Samples):
	// pick the latest update whose Start falls within this unit (preferring
	// the earliest Start if all updates are deferred past Samples).
	u := &m.Update[0]
	bestInUnit := -1
	earliestDeferred := 0
	for ui := range m.Updates {
		st := m.Update[ui].Start
		if st < Samples {
			if bestInUnit < 0 || st >= m.Update[bestInUnit].Start {
				bestInUnit = ui
			}
		} else if st < m.Update[earliestDeferred].Start {
			earliestDeferred = ui
		}
	}
	if bestInUnit >= 0 {
		u = &m.Update[bestInUnit]
	} else {
		u = &m.Update[earliestDeferred]
	}
	hs := tuning.HeightScale
	if hs == 0 {
		hs = 1
	}
	for i := range m.Objects {
		o := u.Object[i]
		rms, peak := pcmRMSAndPeak(f.PCM[i][:])
		isLFE := i == m.LFE
		if isLFE {
			snap.LFERMS = rms
			snap.LFEPeak = peak
		}
		so := SceneObject{
			Index:    i,
			Bed:      m.Bed[i],
			IsLFE:    isLFE,
			Active:   o.Active,
			Distance: o.Distance,
			Width:    o.Width,
			Depth:    o.Depth,
			Height:   o.Height,
			Gain:     o.Gain,
			RMS:      rms,
			Peak:     peak,
			Muted:    mix.Muted(i),
			Soloed:   mix.Soloed(i),
			Audible:  mix.Audible(i),
		}
		if !isLFE {
			p := position{o.X, o.Y, o.Z}
			elev := o.Elevation
			if label := m.Bed[i]; label != "" {
				p = anchors[label]
				elev = true
			} else {
				if m.Trim.Warp == 1 {
					p.y = min(1, 2*p.y)
				}
				if o.Distance > 1 {
					if d := max(abs(2*p.x-1), abs(2*p.y-1), abs(p.z)); d > 0 {
						p = position{.5 + (p.x-.5)/d, .5 + (p.y-.5)/d, p.z / d}
					}
				}
			}
			if !elev {
				p.z = 0
			} else if hs != 1 {
				p.z = min(max(p.z*hs, -1), 1)
			}
			so.X = min(max(2*p.x-1, -1), 1)
			so.Y = min(max(1-2*p.y, -1), 1)
			so.Z = min(max(p.z, -1), 1)
		}
		snap.Object[i] = so
	}
	return snap
}
