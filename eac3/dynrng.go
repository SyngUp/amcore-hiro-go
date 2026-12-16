package eac3

import "math"

// Dynamic range control, clause 7.7.1.
//
// An encoder measures how far each block strays from the programme's dialogue
// level and sends a gain that pulls it back: quiet passages up, loud ones
// down, up to 24 dB either way. It is metadata, not coding - the coefficients
// are complete without it - and a decoder that ignores it still reconstructs
// the signal, just with the dynamics the mix was made with rather than the
// ones the encoder asked for.
//
// By default drcScale is 1 (full DRC, matching reference decoders). Call
// SetDRCScale(0) for uncompressed music playback (matching ffmpeg -drc_scale 0),
// or a fractional scale in (0, 1) to attenuate dynamic range compression.

// dynrngGains maps the 8 bit dynrng code to its gain.
//
// The code is a 3 bit exponent and a 5 bit mantissa. The exponent is signed in
// two's complement, which is what the subtraction of eight when the top bit is
// set does, and the mantissa carries an implicit leading one, which is what the
// or with 0x20 does. Together they cover 1/16 to just under 16, that is -24 to
// +24 dB.
var dynrngGains = func() (out [256]float32) {
	for i := range out {
		exp := i>>5 - i>>7<<3 - 5
		mant := i&0x1f | 0x20
		g := float32(mant)
		if exp >= 0 {
			g *= float32(uint32(1) << uint(exp))
		} else {
			g /= float32(uint32(1) << uint(-exp))
		}
		out[i] = g
	}
	return out
}()

// dynrngNone is the code for a gain of one: a zero exponent, which the bias
// turns into 2^-5, against the smallest mantissa the implicit leading one
// allows, which is 32. A block that sends no gain and has none to inherit uses
// it.
//
// It is code zero and not, as it looks like it should be, the code whose
// exponent field reads 5: the exponent is signed, so a field of 5 has its top
// bit set and means -3, which is a gain of an eighth rather than of one.
const dynrngNone = 0

// SetDRCScale controls how strongly the stream's dynamic range control (dynrng)
// gains are applied, matching FFmpeg's -drc_scale option:
//   - 0 disables DRC completely (unity gain, preserving full music dynamics).
//   - 1 (the default) applies the full encoded DRC gain.
//   - values > 0 raise the linear gain to the power of scale (g^scale).
//
// Negative or NaN values are clamped to 0.
func (d *Decoder) SetDRCScale(scale float32) {
	if !(scale > 0) {
		d.drcScale = 0
		return
	}
	d.drcScale = scale
}

// DRCScale returns the current dynamic range control scale factor.
func (d *Decoder) DRCScale() float32 { return d.drcScale }

// dynamicRange returns the gain a channel's block is scaled by.
//
// The dual mono mode carries two independent programmes and a gain for each,
// so which one a channel takes depends on which programme it belongs to. Every
// other mode is one programme and one gain.
func (d *Decoder) dynamicRange(ch int) float32 {
	if d.drcScale == 0 {
		return 1
	}
	code := d.dynrng[0]
	if d.h.Acmod == AcmodDualMono && ch < 2 {
		code = d.dynrng[1-ch]
	}
	if code == dynrngNone {
		return 1
	}
	g := dynrngGains[code]
	if d.drcScale == 1 {
		return g
	}
	return float32(math.Pow(float64(g), float64(d.drcScale)))
}
