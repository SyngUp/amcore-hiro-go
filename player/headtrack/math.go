// Package headtrack provides pure-Go (CGO_ENABLED=0) headphone head-tracking
// pose filtering and platform sensor integration for spatial binaural audio.
//
// On macOS 14+ (Sonoma and later), it binds CoreMotion's CMHeadphoneMotionManager
// via purego/objc to stream 50 Hz unit quaternions from supported AirPods and
// Beats headphones. On other platforms, sensor access degrades cleanly to
// ErrUnsupported while the quaternion math and pose Filter remain available
// for external or custom sensors.
package headtrack

import (
	"math"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// Quaternion is a unit quaternion (X, Y, Z, W) representing a 3D head
// orientation in CoreMotion's right-handed headphone frame: +X right,
// +Y forward, +Z up (gravity vertical).
type Quaternion struct {
	X, Y, Z, W float64
}

// Identity returns the neutral forward-facing quaternion.
func Identity() Quaternion { return Quaternion{W: 1} }

// IsFinite reports whether all four components are finite numbers.
func (q Quaternion) IsFinite() bool {
	return !math.IsNaN(q.X) && !math.IsInf(q.X, 0) &&
		!math.IsNaN(q.Y) && !math.IsInf(q.Y, 0) &&
		!math.IsNaN(q.Z) && !math.IsInf(q.Z, 0) &&
		!math.IsNaN(q.W) && !math.IsInf(q.W, 0)
}

// Normalize returns a unit-length quaternion, or Identity when q is degenerate
// or non-finite.
func (q Quaternion) Normalize() Quaternion {
	if !q.IsFinite() {
		return Identity()
	}
	n := math.Sqrt(q.X*q.X + q.Y*q.Y + q.Z*q.Z + q.W*q.W)
	if n < 1e-12 {
		return Identity()
	}
	inv := 1 / n
	return Quaternion{X: q.X * inv, Y: q.Y * inv, Z: q.Z * inv, W: q.W * inv}
}

// Conjugate returns the inverse of a unit quaternion.
func (q Quaternion) Conjugate() Quaternion {
	return Quaternion{X: -q.X, Y: -q.Y, Z: -q.Z, W: q.W}
}

// Mul returns the Hamilton product q * b.
func (q Quaternion) Mul(b Quaternion) Quaternion {
	return Quaternion{
		X: q.W*b.X + q.X*b.W + q.Y*b.Z - q.Z*b.Y,
		Y: q.W*b.Y - q.X*b.Z + q.Y*b.W + q.Z*b.X,
		Z: q.W*b.Z + q.X*b.Y - q.Y*b.X + q.Z*b.W,
		W: q.W*b.W - q.X*b.X - q.Y*b.Y - q.Z*b.Z,
	}
}

// Slerp performs shortest-arc spherical linear interpolation between unit
// quaternions a and b at fraction t in [0, 1].
func Slerp(a, b Quaternion, t float64) Quaternion {
	a = a.Normalize()
	b = b.Normalize()
	if t <= 0 {
		return a
	}
	if t >= 1 {
		return b
	}
	dot := a.X*b.X + a.Y*b.Y + a.Z*b.Z + a.W*b.W
	if dot < 0 {
		dot = -dot
		b = Quaternion{X: -b.X, Y: -b.Y, Z: -b.Z, W: -b.W}
	}
	if dot > 0.9995 {
		return Quaternion{
			X: a.X + t*(b.X-a.X),
			Y: a.Y + t*(b.Y-a.Y),
			Z: a.Z + t*(b.Z-a.Z),
			W: a.W + t*(b.W-a.W),
		}.Normalize()
	}
	theta0 := math.Acos(min(max(dot, -1), 1))
	theta := theta0 * t
	sinTheta0 := math.Sin(theta0)
	s0 := math.Sin(theta0-theta) / sinTheta0
	s1 := math.Sin(theta) / sinTheta0
	return Quaternion{
		X: s0*a.X + s1*b.X,
		Y: s0*a.Y + s1*b.Y,
		Z: s0*a.Z + s1*b.Z,
		W: s0*a.W + s1*b.W,
	}.Normalize()
}

// Heading extracts the pure horizontal yaw rotation Rz(cmYaw) around the
// vertical +Z axis. Using Heading as the recenter reference aligns forward yaw
// to exactly zero while preserving true gravity-referenced pitch and roll.
func (q Quaternion) Heading() Quaternion {
	q = q.Normalize()
	x, y, z, w := q.X, q.Y, q.Z, q.W
	r21 := 2 * (y*z + x*w)
	var cmYaw float64
	if math.Abs(r21) >= 0.999999 {
		r00 := 1 - 2*(y*y+z*z)
		r10 := 2 * (x*y + z*w)
		cmYaw = math.Atan2(r10, r00)
	} else {
		r01 := 2 * (x*y - z*w)
		r11 := 1 - 2*(x*x+z*z)
		cmYaw = math.Atan2(-r01, r11)
	}
	return Quaternion{Z: math.Sin(cmYaw / 2), W: math.Cos(cmYaw / 2)}
}

// ToOrientation converts a CoreMotion headphone attitude quaternion
// (intrinsic Rz(cmYaw) * Rx(cmPitch) * Ry(cmRoll), where +cmYaw turns left,
// +cmPitch looks up, +cmRoll tilts the right ear down) to spatial.Orientation
// in degrees (positive Yaw turns right, positive Pitch looks up, positive Roll
// tilts the right ear down).
func (q Quaternion) ToOrientation() spatial.Orientation {
	q = q.Normalize()
	x, y, z, w := q.X, q.Y, q.Z, q.W

	r00 := 1 - 2*(y*y+z*z)
	r01 := 2 * (x*y - z*w)
	r10 := 2 * (x*y + z*w)
	r11 := 1 - 2*(x*x+z*z)
	r20 := 2 * (x*z - y*w)
	r21 := 2 * (y*z + x*w)
	r22 := 1 - 2*(x*x+y*y)

	const radToDeg = 180 / math.Pi
	cmPitch := math.Asin(min(max(r21, -1), 1))
	var cmYaw, cmRoll float64
	if math.Abs(r21) >= 0.999999 {
		cmYaw = math.Atan2(r10, r00)
		cmRoll = 0
	} else {
		cmYaw = math.Atan2(-r01, r11)
		cmRoll = math.Atan2(-r20, r22)
	}
	yaw := -cmYaw * radToDeg
	pitch := cmPitch * radToDeg
	roll := cmRoll * radToDeg
	if yaw == 0 {
		yaw = 0 // normalize -0
	}
	if pitch == 0 {
		pitch = 0
	}
	if roll == 0 {
		roll = 0
	}
	return spatial.Orientation{Yaw: yaw, Pitch: pitch, Roll: roll}
}

// Filter converts raw headphone quaternions into calibrated, drift-managed
// spatial.Orientation values. It is safe for concurrent use.
type Filter struct {
	mu           sync.RWMutex
	calibrated   bool
	fullRef      bool
	ref          Quaternion
	lastRaw      Quaternion
	lastRel      Quaternion
	lastPose     spatial.Orientation
	lastTime     time.Time
	autoRecenter time.Duration
	samples      uint64
	hz           float64
}

// NewFilter returns a pose filter with optional slow horizontal auto-recentering
// (0 disables auto-recentering).
func NewFilter(autoRecenter time.Duration) *Filter {
	return &Filter{
		ref:          Identity(),
		lastRaw:      Identity(),
		lastRel:      Identity(),
		autoRecenter: max(0, autoRecenter),
	}
}

// SetAutoRecenter configures the slow yaw auto-recentering time constant.
// Zero or negative disables auto-recentering.
func (f *Filter) SetAutoRecenter(tau time.Duration) {
	f.mu.Lock()
	f.autoRecenter = max(0, tau)
	f.mu.Unlock()
}

// AutoRecenter returns the current slow auto-recentering time constant.
func (f *Filter) AutoRecenter() time.Duration {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.autoRecenter
}

// Update ingests a raw sensor quaternion measured at timestamp at and returns
// the resulting relative spatial.Orientation. Degenerate or non-finite inputs
// are ignored and return the last valid orientation.
func (f *Filter) Update(raw Quaternion, at time.Time) spatial.Orientation {
	if !raw.IsFinite() || raw.X*raw.X+raw.Y*raw.Y+raw.Z*raw.Z+raw.W*raw.W < 1e-12 {
		return f.Orientation()
	}
	q := raw.Normalize()

	f.mu.Lock()
	defer f.mu.Unlock()

	var dt float64
	if !f.lastTime.IsZero() && at.After(f.lastTime) {
		dt = at.Sub(f.lastTime).Seconds()
		if dt > 0 && dt < 2.0 {
			instHz := 1 / dt
			if f.hz == 0 {
				f.hz = instHz
			} else {
				f.hz += 0.15 * (instHz - f.hz)
			}
		}
	}
	f.lastTime = at
	f.lastRaw = q
	f.samples++

	if !f.calibrated {
		if f.fullRef {
			f.ref = q
		} else {
			f.ref = q.Heading()
		}
		f.calibrated = true
	} else if f.autoRecenter > 0 && dt > 0 && dt < 2.0 {
		alpha := 1 - math.Exp(-dt/f.autoRecenter.Seconds())
		target := q.Heading()
		if f.fullRef {
			target = q
		}
		f.ref = Slerp(f.ref, target, alpha)
	}

	f.lastRel = f.ref.Conjugate().Mul(q).Normalize()
	f.lastPose = f.lastRel.ToOrientation()
	return f.lastPose
}

// Recenter aligns forward yaw (0 deg) to the latest head heading while keeping
// pitch and roll anchored to the gravity horizon.
func (f *Filter) Recenter() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fullRef = false
	if f.samples > 0 {
		f.ref = f.lastRaw.Heading()
		f.calibrated = true
		f.lastRel = f.ref.Conjugate().Mul(f.lastRaw).Normalize()
		f.lastPose = f.lastRel.ToOrientation()
	} else {
		f.calibrated = false
		f.ref = Identity()
	}
}

// RecenterFull aligns yaw, pitch, and roll to zero at the latest head pose.
func (f *Filter) RecenterFull() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fullRef = true
	if f.samples > 0 {
		f.ref = f.lastRaw
		f.calibrated = true
		f.lastRel = Identity()
		f.lastPose = spatial.Orientation{}
	} else {
		f.calibrated = false
		f.ref = Identity()
	}
}

// Reset clears calibration and pose state back to neutral forward.
func (f *Filter) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calibrated = false
	f.ref = Identity()
	f.lastRaw = Identity()
	f.lastRel = Identity()
	f.lastPose = spatial.Orientation{}
	f.lastTime = time.Time{}
	f.samples = 0
	f.hz = 0
}

// Orientation returns the latest filtered listener orientation in degrees.
func (f *Filter) Orientation() spatial.Orientation {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.lastPose
}

// Snapshot returns the latest raw quaternion, relative orientation, sample
// count, and smoothed sample rate in Hz.
func (f *Filter) Snapshot() (raw Quaternion, pose spatial.Orientation, samples uint64, hz float64) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.lastRaw, f.lastPose, f.samples, f.hz
}
