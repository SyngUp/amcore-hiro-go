package spatial

import "github.com/SyngUp/amcore-hiro-go/eac3"

// Frame is a time-aligned object frame. PCM[i] belongs to object i in each
// metadata update, including the LFE. Samples are unclipped and do not yet
// include the per-object render gains. Only the first Metadata.Objects planes
// are valid. Discontinuity marks the start of a new sequence.
type Frame struct {
	Metadata      Metadata
	PCM           [MaxObjects][Samples]float32
	Discontinuity bool
}

// Decoder reconstructs object PCM in order, with one access unit of lookahead.
// Its zero value is ready for use. Use a separate Decoder per stream. The
// returned Frame belongs to the decoder until the next Decode, Flush or Reset.
type Decoder struct {
	bank        reconstructor
	params      parameters
	pending     Metadata
	have, first bool
	tail        [MaxObjects][Samples - pipelineDelay]float32
	frame       Frame
}

// Reset discards history and pending PCM after a seek or a stream switch.
func (d *Decoder) Reset() { *d = Decoder{} }

// Decode accepts an already decoded 1536-sample E-AC-3 access unit with
// discrete output enabled. Call core.SetDecodeDependent(true) before the
// first access unit to include custom D0 layouts such as 5.X + 2.
// Decode returns nil, nil for the first unit. Call Flush
// once at EOF to recover the last frame. Failed parses leave history intact.
func (d *Decoder) Decode(core *eac3.Decoder) (*Frame, error) {
	if core == nil || core.Header().Sync.Bsid < eac3.MinEAC3BSID && core.Dependent() == nil {
		return nil, ErrNoJOC
	}
	var src downmix
	if err := src.mapPlanes(core); err != nil {
		return nil, err
	}
	if dep := core.Dependent(); dep != nil {
		if err := src.mapPlanes(dep); err != nil {
			return nil, err
		}
	}
	n := 5
	if src.pair != "" {
		n = 7
	}
	return d.decode(core.AuxData(), src.channels[:n], src.lfe, src.pair)
}

// TS 102 366 E.2.8.2. A dependent may both replace existing channels and
// add new ones. Follow the coded order, even for the non-adjacent L/R pair.
type downmix struct {
	channels [maxInputs][]float32
	lfe      []float32
	pair     string
}

func (s *downmix) mapPlanes(core *eac3.Decoder) error {
	if h := core.Header(); h.Chanmape {
		return s.customMap(h.Chanmap, core)
	}
	for i, c := range core.OutputLayout() {
		var j int
		switch c {
		case eac3.ChannelLeft:
			j = 0
		case eac3.ChannelRight:
			j = 1
		case eac3.ChannelCenter:
			j = 2
		case eac3.ChannelLeftSurround, eac3.ChannelSideLeft:
			j = 3
		case eac3.ChannelRightSurround, eac3.ChannelSideRight:
			j = 4
		case eac3.ChannelBackLeft:
			j, s.pair = 5, "back"
		case eac3.ChannelBackRight:
			j, s.pair = 6, "back"
		case eac3.ChannelLFE:
			s.lfe = core.Samples(i)
			continue
		default:
			return unsupported("core channel %v", c)
		}
		s.channels[j] = core.Samples(i)
	}
	return nil
}

// Table E.1.4 is MSB first. Vhl/Vhr supply Tfl/Tfr in the 5.X + 2
// downmix. Neither these nor the rear pair are interchangeable with sides.
func (s *downmix) customMap(mask uint16, dep *eac3.Decoder) error {
	const rear, height = 0x0200, 0x0010
	if mask & ^uint16(0xF800|rear|height|1) != 0 || mask&rear != 0 && mask&height != 0 {
		return unsupported("dependent channel map %#04x", mask)
	}
	i := 0
	put := func(dst *[]float32) {
		if i < dep.OutputChannels() {
			*dst = dep.Samples(i)
		}
		i++
	}
	for k, ch := range [...]int{0, 2, 1, 3, 4} {
		if mask&(0x8000>>k) != 0 {
			put(&s.channels[ch])
		}
	}
	if mask&(rear|height) != 0 {
		s.pair = "back"
		if mask&height != 0 {
			s.pair = "front height"
		}
		put(&s.channels[5])
		put(&s.channels[6])
	}
	if mask&1 != 0 {
		put(&s.lfe)
	}
	if i != dep.OutputChannels() {
		return invalid("dependent map %#04x names %d of %d channels", mask, i, dep.OutputChannels())
	}
	return nil
}

// DecodePCM accepts planar PCM from an external core decoder. Supply L, R,
// C, Ls, Rs, optionally followed by Lb/Rb (index 1) or Tfl/Tfr (2 and 4).
// Pass nil for an absent LFE. All planes must have Samples values. aux is
// the assembled EMDF data for this same unit. Timing is as for Decode.
func (d *Decoder) DecodePCM(aux []byte, channels [][]float32, lfe []float32) (*Frame, error) {
	return d.decode(aux, channels, lfe, "")
}

func (d *Decoder) decode(aux []byte, channels [][]float32, lfe []float32, pair string) (*Frame, error) {
	var m Metadata
	if err := parseMetadata(aux, &m, &d.params); err != nil {
		return nil, err
	}
	if pair != "" && (pair == "front height") != (m.Downmix == 2 || m.Downmix == 4) {
		return nil, unsupported("core has %s pair for downmix %d", pair, m.Downmix)
	}
	if len(channels) != m.Inputs || (m.LFE >= 0) != (lfe != nil) {
		return nil, unsupported("core does not match downmix %d and LFE assignment", m.Downmix)
	}
	for _, v := range channels {
		if len(v) != Samples {
			return nil, unsupported("expected %d samples per channel, got %d", Samples, len(v))
		}
	}
	if lfe != nil && len(lfe) != Samples {
		return nil, invalid("LFE plane length %d", len(lfe))
	}

	// Complete the old sequence without feeding it any PCM from the new one.
	// Counter zero is a splice. 1023 wraps to 1, not 0 (clause 6.3.3.3).
	var result *Frame
	if d.have && !continuous(&d.pending, &m) {
		result = d.Flush()
	}
	d.bank.process(&m, &d.params, channels, lfe)
	if d.have {
		result = d.emit()
	}
	for i := range m.Objects {
		copy(d.tail[i][:], d.bank.raw[i][pipelineDelay:])
	}
	d.pending = m
	d.first = !d.have
	d.have = true
	return result, nil
}

func continuous(prev, next *Metadata) bool {
	return next.Sequence == prev.Sequence%1023+1 && next.Downmix == prev.Downmix &&
		prev.Objects == next.Objects && prev.LFE == next.LFE && prev.Bed == next.Bed && prev.ISF == next.ISF
}

// Flush drains the filter banks with silence and the last matrix held fixed.
// It returns nil if there is no pending frame. Decoding can then restart.
func (d *Decoder) Flush() *Frame {
	if !d.have {
		return nil
	}
	d.bank.process(&d.pending, nil, nil, nil)
	d.emit()
	d.have = false
	d.bank = reconstructor{}
	return &d.frame
}

func (d *Decoder) emit() *Frame {
	d.frame.Metadata = d.pending
	d.frame.Discontinuity = d.first
	for i := range d.pending.Objects {
		n := copy(d.frame.PCM[i][:], d.tail[i][:])
		copy(d.frame.PCM[i][n:], d.bank.raw[i][:pipelineDelay])
	}
	return &d.frame
}

type reconstructor struct {
	analysis [maxInputs]analysis
	delay    [maxInputs][phaseSlots]bands
	phase    [2]phaseFilter
	pos      int
	lfe      [pipelineDelay]float32
	lfePos   int
	synth    [MaxObjects]synthesis
	prev     [MaxObjects]matrix
	gain     float32
	raw      [MaxObjects][Samples]float32
}

func (r *reconstructor) process(m *Metadata, p *parameters, pcm [][]float32, lfe []float32) {
	if r.gain == 0 {
		r.gain = m.ClipGain
	}
	step := (m.ClipGain - r.gain) / 256
	for ts := range slots {
		start := ts * subbands
		var gains block
		g := m.ClipGain
		if ts < 4 {
			g = r.gain + step*float32(start)
		}
		for i := range gains {
			gains[i] = g
			if ts < 4 {
				g += step
			}
		}
		var in [maxInputs]bands
		for ch := range m.Inputs {
			var x block
			if pcm != nil {
				src := pcm[ch][start : start+subbands]
				for k := range x {
					x[k] = src[k] * gains[k]
				}
			}
			delay := &r.delay[ch][r.pos]
			in[ch] = *delay
			r.analysis[ch].process(&x, delay)
			if (ch == 3 || ch == 4) && (m.Downmix == 3 || m.Downmix == 4) {
				r.phase[ch-3].rotate(&in[ch], delay[0])
			}
		}
		r.pos = (r.pos + 1) % phaseSlots
		if m.LFE >= 0 {
			for k := range subbands {
				v := float32(0)
				if lfe != nil {
					v = lfe[start+k] * gains[k]
				}
				r.raw[m.LFE][start+k] = r.lfe[r.lfePos]
				r.lfe[r.lfePos] = v
				r.lfePos = (r.lfePos + 1) % pipelineDelay
			}
		}
		for j := range m.Rows {
			var y bands
			if p == nil {
				mix(&y, &in, m.Inputs, &r.prev[j], nil, 0)
			} else if row := &m.Row[j]; row.Points != 0 {
				a, b, t := coefficients(row, ts, &r.prev[j], &p[j])
				mix(&y, &in, m.Inputs, a, b, t)
			}
			obj := j
			if m.LFE >= 0 && j >= m.LFE {
				obj++
			}
			r.synth[j].process(&y, (*block)(r.raw[obj][start:]))
		}
	}
	if p != nil {
		for j := range m.Rows {
			if n := m.Row[j].Points; n > 0 {
				r.prev[j] = p[j][n-1]
			} else {
				r.prev[j] = matrix{}
			}
		}
	}
	r.gain = m.ClipGain
}

// TS 103 420 clause 6.6.5. The first smooth ramp starts at a zero
// matrix, and the last slot of each interval reaches its target exactly.
func coefficients(row *Row, ts int, prev *matrix, points *[2]matrix) (*matrix, *matrix, float32) {
	if row.Steep {
		// Compare like slot numbers. Section 6.3.4.4 adds one to the
		// coded position. Pseudocode 6 compares against zero-based ts,
		// which would put a change at position 23 beyond the last slot.
		// joc-core and OpenJOC's single-precision mode switch here.
		if ts+1 < row.Offset[0] {
			return prev, nil, 0
		}
		if row.Points == 2 && ts+1 >= row.Offset[1] {
			return &points[1], nil, 0
		}
		return &points[0], nil, 0
	}
	span := slots / row.Points
	k := ts / span
	if k == 1 {
		prev = &points[0]
	}
	n := ts%span + 1
	if n == span {
		return &points[k], nil, 0
	}
	return prev, &points[k], float32(n) / float32(span)
}

func mix(dst *bands, in *[maxInputs]bands, n int, a, b *matrix, t float32) {
	for ch := range n {
		x, c := &in[ch], &a[ch]
		if b == nil {
			for k, v := range c {
				dst[k] += x[k] * complex(v, 0)
			}
		} else {
			z := &b[ch]
			for k, v := range c {
				dst[k] += x[k] * complex(v+(z[k]-v)*t, 0)
			}
		}
	}
}
