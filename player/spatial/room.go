package spatial

// Clean-room binaural room externalization:
//  1. Pre-HRIR first-order directional early reflections routed into opposing
//     and elevated virtual 7.1.4 speaker slots, so reflections are convolved
//     through the active head model's directional HRIRs.
//  2. Post-HRIR 4-line unitary Hadamard Feedback Delay Network (FDN) late
//     diffuse tail with one-pole high-frequency air/wall damping.
//
// All delay buffers live inside the struct for zero steady-state allocations.

const (
	earlyBufMask = 1023
	earlyBufLen  = earlyBufMask + 1 // 1024 samples (~21.3 ms @ 48 kHz)

	fdnLen0 = 1093 // 22.77 ms
	fdnLen1 = 1487 // 30.98 ms
	fdnLen2 = 1933 // 40.27 ms
	fdnLen3 = 2411 // 50.23 ms
)

type earlyTap struct {
	srcIdx int     // index into virtualSpeakers (0..10)
	dstIdx int     // index into virtualSpeakers (0..10)
	delay  int     // samples @ 48 kHz
	gain   float32 // linear amplitude before global earlyScale
}

// Indices into virtualSpeakers:
// 0:L, 1:R, 2:C, 3:Lb, 4:Rb, 5:Ls, 6:Rs, 7:Tfl, 8:Tfr, 9:Tbl, 10:Tbr
var baseEarlyTaps = [...]earlyTap{
	// Front L/R opposite-wall and ceiling reflections
	{0, 6, 312, 0.42}, // L -> Rs (~6.5 ms)
	{0, 7, 240, 0.32}, // L -> Tfl (~5.0 ms)
	{0, 4, 528, 0.28}, // L -> Rb (~11.0 ms)
	{1, 5, 326, 0.42}, // R -> Ls (~6.8 ms)
	{1, 8, 254, 0.32}, // R -> Tfr (~5.3 ms)
	{1, 3, 542, 0.28}, // R -> Lb (~11.3 ms)
	// Center ceiling and rear-wall reflections
	{2, 7, 268, 0.30}, // C -> Tfl (~5.6 ms)
	{2, 8, 282, 0.30}, // C -> Tfr (~5.9 ms)
	{2, 3, 610, 0.24}, // C -> Lb (~12.7 ms)
	{2, 4, 624, 0.24}, // C -> Rb (~13.0 ms)
	// Side surround cross-room and top reflections
	{5, 1, 360, 0.34},  // Ls -> R (~7.5 ms)
	{5, 9, 296, 0.26},  // Ls -> Tbl (~6.2 ms)
	{6, 0, 374, 0.34},  // Rs -> L (~7.8 ms)
	{6, 10, 310, 0.26}, // Rs -> Tbr (~6.5 ms)
	// Rear surround front-wall reflections
	{3, 1, 460, 0.28}, // Lb -> R (~9.6 ms)
	{4, 0, 474, 0.28}, // Rb -> L (~9.9 ms)
	// Overhead floor/wall bounce
	{7, 5, 340, 0.24},  // Tfl -> Ls
	{8, 6, 354, 0.24},  // Tfr -> Rs
	{9, 3, 390, 0.22},  // Tbl -> Lb
	{10, 4, 404, 0.22}, // Tbr -> Rb
}

type roomParams struct {
	earlyScale float32
	delayScale float32
	earlyLP    float32 // 1-pole lowpass alpha for wall absorption
	lateSend   float32
	lateWet    float32
	feedback   float32
	damp       float32 // 1-pole HF damping coefficient in FDN
}

func paramsForRoom(mode BinauralRoom) (roomParams, bool) {
	switch mode {
	case RoomNear:
		return roomParams{
			earlyScale: 0.14,
			delayScale: 0.72,
			earlyLP:    0.48,
			lateSend:   0.25,
			lateWet:    0.055,
			feedback:   0.44,
			damp:       0.42,
		}, true
	case RoomMid:
		return roomParams{
			earlyScale: 0.22,
			delayScale: 1.00,
			earlyLP:    0.42,
			lateSend:   0.32,
			lateWet:    0.095,
			feedback:   0.56,
			damp:       0.46,
		}, true
	case RoomFar:
		return roomParams{
			earlyScale: 0.30,
			delayScale: 1.32,
			earlyLP:    0.36,
			lateSend:   0.38,
			lateWet:    0.145,
			feedback:   0.66,
			damp:       0.50,
		}, true
	default:
		return roomParams{}, false
	}
}

type binauralRoom struct {
	mode   BinauralRoom
	p      roomParams
	delays [len(baseEarlyTaps)]int

	// Pre-HRIR early reflection state
	earlyRing [len(virtualSpeakers)][earlyBufLen]float32
	earlyLP   [len(virtualSpeakers)]float32
	earlyPos  int

	// Post-HRIR 4-line Hadamard FDN state
	d0 [fdnLen0]float32
	d1 [fdnLen1]float32
	d2 [fdnLen2]float32
	d3 [fdnLen3]float32
	p0 int
	p1 int
	p2 int
	p3 int
	lp [4]float32
}

func newBinauralRoom(mode BinauralRoom) *binauralRoom {
	p, ok := paramsForRoom(mode)
	if !ok {
		return nil
	}
	r := &binauralRoom{mode: mode, p: p}
	for i, tap := range baseEarlyTaps {
		d := int(float32(tap.delay) * p.delayScale)
		r.delays[i] = min(max(d, 32), earlyBufMask-1)
	}
	return r
}

func (r *binauralRoom) reset() {
	if r == nil {
		return
	}
	r.earlyRing = [len(virtualSpeakers)][earlyBufLen]float32{}
	r.earlyLP = [len(virtualSpeakers)]float32{}
	r.earlyPos = 0
	r.d0, r.d1, r.d2, r.d3 = [fdnLen0]float32{}, [fdnLen1]float32{}, [fdnLen2]float32{}, [fdnLen3]float32{}
	r.p0, r.p1, r.p2, r.p3 = 0, 0, 0, 0
	r.lp = [4]float32{}
}

// injectEarly adds wall/ceiling early reflections directly into the interleaved
// 12-channel virtual 7.1.4 buffer (in place) before HRIR convolution.
func (r *binauralRoom) injectEarly(virtual []float32, frames int) {
	if r == nil {
		return
	}
	alpha := r.p.earlyLP
	oneMinus := 1 - alpha
	scale := r.p.earlyScale

	for f := range frames {
		base := f * maxSpeakers
		pos := r.earlyPos
		// Record current direct virtual speaker energy through wall absorption LP.
		for ch, spk := range virtualSpeakers {
			x := virtual[base+spk]
			y := r.earlyLP[ch]*oneMinus + x*alpha
			r.earlyLP[ch] = y
			r.earlyRing[ch][pos] = y
		}
		// Sum delayed early reflections into target virtual speakers.
		for i, tap := range baseEarlyTaps {
			rd := (pos - r.delays[i]) & earlyBufMask
			v := r.earlyRing[tap.srcIdx][rd] * tap.gain * scale
			virtual[base+virtualSpeakers[tap.dstIdx]] += v
		}
		r.earlyPos = (pos + 1) & earlyBufMask
	}
}

// addLate mixes a stereo-decorrelated 4-line Hadamard FDN tail into interleaved
// stereo dst in place.
func (r *binauralRoom) addLate(dst []float32) {
	if r == nil {
		return
	}
	send := r.p.lateSend
	wet := r.p.lateWet
	fb := r.p.feedback
	damp := r.p.damp
	keep := 1 - damp

	for i := 0; i+1 < len(dst); i += 2 {
		inL, inR := dst[i]*send, dst[i+1]*send

		y0 := r.d0[r.p0]
		y1 := r.d1[r.p1]
		y2 := r.d2[r.p2]
		y3 := r.d3[r.p3]

		// One-pole HF damping per line.
		r.lp[0] = y0*keep + r.lp[0]*damp
		r.lp[1] = y1*keep + r.lp[1]*damp
		r.lp[2] = y2*keep + r.lp[2]*damp
		r.lp[3] = y3*keep + r.lp[3]*damp
		f0, f1, f2, f3 := r.lp[0], r.lp[1], r.lp[2], r.lp[3]

		// Unitary 4x4 Hadamard feedback matrix (scale 0.5).
		h0 := 0.5 * (f0 + f1 + f2 + f3)
		h1 := 0.5 * (f0 - f1 + f2 - f3)
		h2 := 0.5 * (f0 + f1 - f2 - f3)
		h3 := 0.5 * (f0 - f1 - f2 + f3)

		r.d0[r.p0] = h0*fb + inL
		r.d1[r.p1] = h1*fb + inR
		r.d2[r.p2] = h2*fb + 0.70710678*(inL+inR)
		r.d3[r.p3] = h3*fb + 0.70710678*(inL-inR)

		if r.p0++; r.p0 == fdnLen0 {
			r.p0 = 0
		}
		if r.p1++; r.p1 == fdnLen1 {
			r.p1 = 0
		}
		if r.p2++; r.p2 == fdnLen2 {
			r.p2 = 0
		}
		if r.p3++; r.p3 == fdnLen3 {
			r.p3 = 0
		}

		dst[i] += (y0 + y2) * wet
		dst[i+1] += (y1 - y3) * wet
	}
}
