package headtrack

import (
	"math"
	"sync"
	"testing"
	"time"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func quatFromCoreMotionEuler(yawDeg, pitchDeg, rollDeg float64) Quaternion {
	const deg = math.Pi / 180
	// Intrinsic Rz(yaw) * Rx(pitch) * Ry(roll)
	qz := Quaternion{Z: math.Sin(yawDeg * deg / 2), W: math.Cos(yawDeg * deg / 2)}
	qx := Quaternion{X: math.Sin(pitchDeg * deg / 2), W: math.Cos(pitchDeg * deg / 2)}
	qy := Quaternion{Y: math.Sin(rollDeg * deg / 2), W: math.Cos(rollDeg * deg / 2)}
	return qz.Mul(qx).Mul(qy).Normalize()
}

func TestQuaternionToOrientationMatchesRealAirPodsSamples(t *testing.T) {
	// Ground-truth CMQuaternion / CMAttitude samples captured on macOS arm64
	// with AirPods Pro #3 (CMHeadphoneMotionManager).
	// CoreMotion positive yaw turns left; spatial.Orientation positive Yaw turns right.
	cases := []struct {
		name      string
		q         Quaternion
		wantYaw   float64
		wantPitch float64
		wantRoll  float64
	}{
		{
			name:      "sample_0",
			q:         Quaternion{X: -0.127314, Y: 0.365636, Z: -0.171359, W: 0.905946},
			wantYaw:   13.451,
			wantPitch: -20.854,
			wantRoll:  41.471,
		},
		{
			name:      "sample_40",
			q:         Quaternion{X: -0.128272, Y: -0.167105, Z: -0.414250, W: 0.885449},
			wantYaw:   51.218,
			wantPitch: -5.089,
			wantRoll:  -23.815,
		},
		{
			name:      "sample_79",
			q:         Quaternion{X: -0.154305, Y: -0.188381, Z: -0.444331, W: 0.862133},
			wantYaw:   55.927,
			wantPitch: -5.662,
			wantRoll:  -27.659,
		},
		{
			name:      "identity",
			q:         Identity(),
			wantYaw:   0,
			wantPitch: 0,
			wantRoll:  0,
		},
		{
			name:      "turn_right_30",
			q:         quatFromCoreMotionEuler(-30, 0, 0),
			wantYaw:   30,
			wantPitch: 0,
			wantRoll:  0,
		},
		{
			name:      "look_up_25_tilt_right_15",
			q:         quatFromCoreMotionEuler(0, 25, 15),
			wantYaw:   0,
			wantPitch: 25,
			wantRoll:  15,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.q.ToOrientation()
			if !almostEqual(got.Yaw, tc.wantYaw, 0.01) ||
				!almostEqual(got.Pitch, tc.wantPitch, 0.01) ||
				!almostEqual(got.Roll, tc.wantRoll, 0.01) {
				t.Fatalf("got %+v, want {Yaw:%.3f Pitch:%.3f Roll:%.3f}", got, tc.wantYaw, tc.wantPitch, tc.wantRoll)
			}
		})
	}
}

func TestFilterRecenterPreservesGravityHorizon(t *testing.T) {
	f := NewFilter(0)
	t0 := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC)

	// User starts facing 40 deg left, looking slightly down (-12 deg), slight roll (+5 deg).
	q0 := quatFromCoreMotionEuler(40, -12, 5)
	pose0 := f.Update(q0, t0)
	if !almostEqual(pose0.Yaw, 0, 0.01) {
		t.Fatalf("initial yaw after heading calibration = %.3f, want 0", pose0.Yaw)
	}
	if !almostEqual(pose0.Pitch, -12, 0.05) || !almostEqual(pose0.Roll, 5, 0.05) {
		t.Fatalf("heading recenter should preserve gravity pitch/roll, got %+v", pose0)
	}

	// User turns 30 deg right (cmYaw: 40 -> 10), keeping head level.
	q1 := quatFromCoreMotionEuler(10, 0, 0)
	pose1 := f.Update(q1, t0.Add(20*time.Millisecond))
	if !almostEqual(pose1.Yaw, 30, 0.05) || !almostEqual(pose1.Pitch, 0, 0.05) {
		t.Fatalf("after 30 deg right turn got %+v, want Yaw=30 Pitch=0", pose1)
	}

	// Recenter aligns new heading to 0 deg.
	f.Recenter()
	if got := f.Orientation(); !almostEqual(got.Yaw, 0, 0.01) {
		t.Fatalf("after Recenter got %+v, want Yaw=0", got)
	}

	// RecenterFull zeroes pitch and roll too.
	f.Update(quatFromCoreMotionEuler(10, 18, -9), t0.Add(40*time.Millisecond))
	f.RecenterFull()
	if got := f.Orientation(); !almostEqual(got.Yaw, 0, 0.01) || !almostEqual(got.Pitch, 0, 0.01) || !almostEqual(got.Roll, 0, 0.01) {
		t.Fatalf("after RecenterFull got %+v, want all zero", got)
	}
}

func TestFilterAutoRecenterConvergesAndTracksRate(t *testing.T) {
	f := NewFilter(2 * time.Second)
	t0 := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC)

	f.Update(quatFromCoreMotionEuler(0, 0, 0), t0)
	// Hold head turned 60 deg right for 6 seconds at 50 Hz.
	turned := quatFromCoreMotionEuler(-60, 0, 0)
	var last float64
	for i := 1; i <= 300; i++ {
		pose := f.Update(turned, t0.Add(time.Duration(i)*20*time.Millisecond))
		last = pose.Yaw
	}
	// After 3 time constants, remaining yaw should decay to ~60*e^-3 ≈ 3 deg.
	if last < 1.5 || last > 5.0 {
		t.Fatalf("after 3 tau auto-recenter yaw = %.2f deg, want ~3 deg", last)
	}
	_, _, samples, hz := f.Snapshot()
	if samples != 301 {
		t.Fatalf("samples = %d, want 301", samples)
	}
	if !almostEqual(hz, 50, 1.0) {
		t.Fatalf("measured hz = %.2f, want ~50", hz)
	}
}

func TestFilterIgnoresDegenerateAndIsRaceSafe(t *testing.T) {
	f := NewFilter(0)
	t0 := time.Now()
	f.Update(quatFromCoreMotionEuler(-20, 5, 0), t0)
	want := f.Orientation()

	f.Update(Quaternion{}, t0.Add(20*time.Millisecond))
	f.Update(Quaternion{X: math.NaN(), W: 1}, t0.Add(40*time.Millisecond))
	if got := f.Orientation(); got != want {
		t.Fatalf("degenerate input mutated pose: got %+v want %+v", got, want)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			f.Update(quatFromCoreMotionEuler(float64(i%90)-45, 0, 0), t0.Add(time.Duration(i+3)*20*time.Millisecond))
			if i%25 == 0 {
				f.Recenter()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_ = f.Orientation()
			_, _, _, _ = f.Snapshot()
		}
	}()
	wg.Wait()
}
