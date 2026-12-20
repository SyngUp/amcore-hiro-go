package spatial

import (
	"math"
	"slices"
)

// Layout identifies the physical speaker positions, not just the PCM width.
// Order follows ascending WAVEFORMATEXTENSIBLE speaker-mask bits.
type Layout string

const (
	Binaural    Layout = "binaural"
	Surround51  Layout = "5.1"
	Surround71  Layout = "7.1"
	Surround512 Layout = "5.1.2" // side surrounds and a top-front pair
	Surround714 Layout = "7.1.4"
	maxSpeakers        = 12
)

func (l Layout) labels() []string {
	switch l {
	case Binaural:
		return []string{"L", "R"}
	case Surround51:
		return []string{"L", "R", "C", "LFE", "Ls", "Rs"}
	case Surround71:
		return []string{"L", "R", "C", "LFE", "Lb", "Rb", "Ls", "Rs"}
	case Surround512:
		return []string{"L", "R", "C", "LFE", "Ls", "Rs", "Tfl", "Tfr"}
	case Surround714:
		return []string{"L", "R", "C", "LFE", "Lb", "Rb", "Ls", "Rs", "Tfl", "Tfr", "Tbl", "Tbr"}
	}
	return nil
}

// Speakers returns output labels in interleaved order.
func (l Layout) Speakers() []string { return slices.Clone(l.labels()) }

// Channels returns the interleaved channel count or zero for an unknown layout.
func (l Layout) Channels() int { return len(l.labels()) }

// ChannelMask returns the corresponding WAVEFORMATEXTENSIBLE speaker mask.
func (l Layout) ChannelMask() uint32 {
	switch l {
	case Binaural:
		return 3
	case Surround51:
		return 0x60f
	case Surround71:
		return 0x63f
	case Surround512:
		return 0x560f
	case Surround714:
		return 0x2d63f
	}
	return 0
}

type position struct{ x, y, z float32 }

// Room-centric coordinates in the OAMD convention, from table B.10.
var anchors = map[string]position{
	"L": {0, 0, 0}, "R": {1, 0, 0}, "C": {.5, 0, 0},
	"Ls": {0, .5, 0}, "Rs": {1, .5, 0}, "Lb": {0, 1, 0}, "Rb": {1, 1, 0},
	"Tfl": {0, 0, 1}, "Tfr": {1, 0, 1}, "Tsl": {0, .5, 1}, "Tsr": {1, .5, 1},
	"Tbl": {0, 1, 1}, "Tbr": {1, 1, 1}, "Lw": {0, 10.0 / 62, 0}, "Rw": {1, 10.0 / 62, 0},
}

// Orientation gives the listener's head rotation in degrees. Positive yaw
// turns right, positive pitch looks up, positive roll tilts the right ear down.
type Orientation struct{ Yaw, Pitch, Roll float64 }

type rotation struct{ yaw, pitch, roll complex64 }

func (r rotation) apply(p position) position {
	if r.yaw == 0 {
		return p
	}
	x, y, z := 2*p.x-1, 1-2*p.y, p.z
	xy := complex(x, y) * r.yaw
	x, y = real(xy), imag(xy)
	yz := complex(y, z) * r.pitch
	y, z = real(yz), imag(yz)
	xz := complex(x, z) * r.roll
	x, z = real(xz), imag(xz)
	// Preserve distance from the listener relative to the wall of the room.
	scale := max(abs(2*p.x-1), abs(1-2*p.y), abs(p.z))
	if scale > 0 {
		f := scale / max(abs(x), abs(y), abs(z))
		x, y, z = x*f, y*f, z*f
	}
	return position{(x + 1) / 2, (1 - y) / 2, z}
}
func abs(v float32) float32 { return max(v, -v) }

type gains [maxSpeakers]float32

func pair(v float32) (float32, float32) {
	if v <= 0 {
		return 1, 0
	}
	if v >= 1 {
		return 0, 1
	}
	s, c := math.Sincos(float64(v) * math.Pi / 2)
	return float32(c), float32(s)
}

// A separable equal-power pan in a rectangular room. First blend the height
// and ear planes. Within a plane, blend adjacent rows and then the nearest
// pair in each row. The center belongs only to the front row.
func (l Layout) point(p position) gains {
	var g gains
	left, right := pair(p.x)
	ear, top := float32(1), float32(0)
	if l == Surround714 || l == Surround512 {
		ear, top = pair(p.z)
	}
	front, side := pair(2 * p.y)
	if p.x < .5 {
		g[0], g[2] = pair(2 * p.x)
	} else {
		g[2], g[1] = pair(2*p.x - 1)
	}
	for i := range 3 {
		g[i] *= front * ear
	}
	if l == Surround714 || l == Surround71 {
		var back float32
		if p.y > .5 {
			side, back = pair(2*p.y - 1)
		}
		g[4], g[5] = left*back*ear, right*back*ear
		g[6], g[7] = left*side*ear, right*side*ear
		if top != 0 {
			f, b := pair(p.y)
			g[8], g[9] = left*f*top, right*f*top
			g[10], g[11] = left*b*top, right*b*top
		}
	} else {
		g[4], g[5] = left*side*ear, right*side*ear
		g[6], g[7] = left*top, right*top
	}
	return g
}

func (l Layout) allowed(label string, o *Object) bool {
	if label == "LFE" {
		return false
	}
	if label[0] == 'T' {
		return o.Elevation
	}
	front := label == "L" || label == "R" || label == "C"
	side := (l == Surround71 || l == Surround714) && (label == "Ls" || label == "Rs")
	back := !front && !side
	switch o.Zone {
	case 1:
		return !back
	case 2:
		return !side
	case 3:
		return label == "C" || back
	case 4:
		return front
	case 5:
		return !front
	}
	return true
}

func (r *Renderer) pan(m *Metadata, index int, o Object) gains {
	var g gains
	if !o.Active || o.Gain == 0 || !r.mixState.Audible(index) {
		return g
	}
	if index == m.LFE {
		g[3] = o.Gain
		return g
	}
	tuning := r.tuningState
	identityTuning := tuning.isIdentity()
	p := position{o.X, o.Y, o.Z}
	if label := m.Bed[index]; label != "" {
		p = anchors[label]
		o.Elevation = true
		if !m.Distribute && r.rotation.yaw == 0 && identityTuning {
			if ch := slices.Index(r.labels, label); ch >= 0 {
				g[ch] = o.Gain
				return g
			}
		}
	} else {
		// Table 32 defines warp independently of the per-object level trims.
		if m.Trim.Warp == 1 {
			p.y = min(1, 2*p.y)
		}
		if o.Distance > 1 {
			// An external source projects to the intersection with the wall. Its
			// level remains the one signalled by the mixer.
			if d := max(abs(2*p.x-1), abs(2*p.y-1), abs(p.z)); d > 0 {
				p = position{.5 + (p.x-.5)/d, .5 + (p.y-.5)/d, p.z / d}
			}
		}
	}
	if hs := tuning.HeightScale; hs != 0 && hs != 1 {
		p.z = min(max(p.z*hs, -1), 1)
	}
	var distGain, focusGain float32 = 1, 1
	var rx, ry, rz float32
	if tuning.Offset != [3]float32{} {
		rx, ry, rz = 2*p.x-1, 1-2*p.y, p.z
		origDist := float32(math.Sqrt(float64(rx*rx + ry*ry + rz*rz)))
		rx -= tuning.Offset[0]
		ry -= tuning.Offset[1]
		rz -= tuning.Offset[2]
		dist := float32(math.Sqrt(float64(rx*rx + ry*ry + rz*rz)))
		if origDist > 1e-4 {
			distGain = min(max(1/max(float32(0.35), dist/origDist), 0.25), 2.0)
		}
		if r.rotation.yaw != 0 {
			xy := complex(rx, ry) * r.rotation.yaw
			rx, ry = real(xy), imag(xy)
			yz := complex(ry, rz) * r.rotation.pitch
			ry, rz = real(yz), imag(yz)
			xz := complex(rx, rz) * r.rotation.roll
			rx, rz = real(xz), imag(xz)
		}
		if wall := max(abs(rx), abs(ry), abs(rz)); wall > 0 {
			f := 1 / wall
			p = position{(rx*f + 1) / 2, (1 - ry*f) / 2, rz * f}
		} else {
			p = position{0.5, 0.5, 0}
		}
	} else {
		p = r.rotation.apply(p)
		if tuning.Focus > 0 {
			rx, ry, rz = 2*p.x-1, 1-2*p.y, p.z
		}
	}
	if tuning.Focus > 0 {
		norm := float64(rx*rx + ry*ry + rz*rz)
		if norm > 1e-8 {
			cosTheta := min(max(float64(ry)/math.Sqrt(norm), -1), 1)
			db := float64(tuning.Focus) * (-15.0 + 21.0*math.Pow((cosTheta+1.0)/2.0, 4.0))
			focusGain = float32(math.Pow(10.0, db/20.0))
		}
	}
	effGain := o.Gain * distGain * focusGain
	if !o.Elevation {
		p.z = 0
	}
	g = r.speakers.point(p)
	// Sample each occupied axis of the object's extent. Divergence moves
	// energy to a pair of virtual sources along the room X axis.
	if o.Width+o.Depth+o.Height+o.Divergence > 0 && !o.Snap {
		for axis, size := range [...]float32{max(o.Width, o.Divergence), o.Depth, o.Height} {
			if size == 0 {
				continue
			}
			a, b := p, p
			switch axis {
			case 0:
				a.x = max(0, p.x-size/2)
				b.x = min(1, p.x+size/2)
			case 1:
				a.y = max(0, p.y-size/2)
				b.y = min(1, p.y+size/2)
			case 2:
				a.z = max(0, p.z-size/2)
				b.z = min(1, p.z+size/2)
			}
			left, right := r.speakers.point(a), r.speakers.point(b)
			for i := range g {
				g[i] += left[i] + right[i]
			}
		}
	}
	// Project an excluded point onto the nearest permitted channel. Never
	// accidentally route a full-band object into the LFE.
	nearest, dist := -1, float32(math.Inf(1))
	var power float32
	for i, label := range r.labels {
		if !r.speakers.allowed(label, &o) {
			g[i] = 0
			continue
		}
		power += g[i] * g[i]
		q := anchors[label]
		dx, dy, dz := 2*(p.x-q.x), 2*(p.y-q.y), p.z-q.z
		if d := dx*dx + dy*dy + dz*dz; d < dist {
			nearest, dist = i, d
		}
	}
	if o.Snap || power == 0 {
		g = gains{}
		if nearest >= 0 {
			g[nearest] = effGain
		}
		return g
	}
	scale := effGain / float32(math.Sqrt(float64(power)))
	for i := range g {
		g[i] *= scale
	}
	return g
}
