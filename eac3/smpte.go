package eac3

// Standard SMPTE / WAV / OS multichannel ordering helpers.
//
// AC-3 / E-AC-3 codes 3/2+LFE channels internally in the order
// L, C, R, Ls, Rs, LFE. Most audio sinks and tools (WAV, FFmpeg, PulseAudio,
// PipeWire, ALSA, CoreAudio, WASAPI) expect SMPTE order:
//   - 5.1: L, R, C, LFE, Ls, Rs
//   - 7.1: L, R, C, LFE, BL, BR, SL, SR (already matches Layout7point1)

// Common SMPTE/WAV multichannel layouts.
var (
	Layout5point1      = Layout{ChannelLeft, ChannelCenter, ChannelRight, ChannelLeftSurround, ChannelRightSurround, ChannelLFE}
	Layout5point1SMPTE = Layout{ChannelLeft, ChannelRight, ChannelCenter, ChannelLFE, ChannelLeftSurround, ChannelRightSurround}
)

// smpteRank defines the canonical SMPTE/WAVEFORMATEXTENSIBLE channel order.
func smpteRank(c Channel) int {
	switch c {
	case ChannelLeft, ChannelCh1:
		return 0
	case ChannelRight, ChannelCh2:
		return 1
	case ChannelCenter:
		return 2
	case ChannelLFE:
		return 3
	case ChannelBackLeft:
		return 4
	case ChannelBackRight:
		return 5
	case ChannelMonoSurround:
		return 6
	case ChannelLeftSurround, ChannelSideLeft:
		return 7
	case ChannelRightSurround, ChannelSideRight:
		return 8
	default:
		return 99
	}
}

// smpteOrder computes the mapping dstIdx -> srcIdx that reorders src into
// canonical SMPTE order, writing into order[:len(src)].
func smpteOrder(src Layout, order []int) {
	n := len(src)
	for i := range n {
		order[i] = i
	}
	// Insertion sort (n <= 8): allocation-free and stable.
	for i := 1; i < n; i++ {
		idx := order[i]
		r := smpteRank(src[idx])
		j := i - 1
		for j >= 0 && smpteRank(src[order[j]]) > r {
			order[j+1] = order[j]
			j--
		}
		order[j+1] = idx
	}
}

// SMPTELayout returns a copy of l reordered into standard SMPTE/WAV order.
func SMPTELayout(l Layout) Layout {
	if len(l) <= 1 {
		return append(Layout(nil), l...)
	}
	var order [8]int
	smpteOrder(l, order[:len(l)])
	out := make(Layout, len(l))
	for i := range l {
		out[i] = l[order[i]]
	}
	return out
}

// SMPTELayout returns the decoder's current output layout in standard SMPTE/WAV
// channel order.
func (d *Decoder) SMPTELayout() Layout {
	l := d.OutputLayout()
	// Fast path for the two dominant layouts (zero allocations).
	if len(l) == 6 && l[0] == ChannelLeft && l[1] == ChannelCenter && l[2] == ChannelRight &&
		l[3] == ChannelLeftSurround && l[4] == ChannelRightSurround && l[5] == ChannelLFE {
		return Layout5point1SMPTE
	}
	if len(l) == 8 && d.output71 {
		return Layout7point1
	}
	if len(l) == 2 && l[0] == ChannelLeft && l[1] == ChannelRight {
		return LayoutStereo
	}
	if len(l) == 1 && l[0] == ChannelCenter {
		return LayoutMono
	}
	return SMPTELayout(l)
}

// SMPTESamples returns the decoded float32 plane for channel ch in standard
// SMPTE/WAV channel order (matching SMPTELayout()).
func (d *Decoder) SMPTESamples(ch int) []float32 {
	l := d.OutputLayout()
	var order [8]int
	smpteOrder(l, order[:len(l)])
	return d.Samples(order[ch])
}

// AppendInterleavedSMPTE appends the last decoded frame's samples to dst as
// interleaved float32 PCM in canonical SMPTE/WAV channel order (for 5.1:
// L, R, C, LFE, Ls, Rs; for 7.1: L, R, C, LFE, BL, BR, SL, SR), preserving all
// discrete channels without downmixing.
func (d *Decoder) AppendInterleavedSMPTE(dst []float32) []float32 {
	l := d.OutputLayout()
	ch := len(l)
	if ch == 0 {
		return dst
	}
	var order [8]int
	smpteOrder(l, order[:ch])

	var planes [8][]float32
	for i := range ch {
		planes[i] = d.Samples(order[i])
	}
	nsamp := len(planes[0])
	if nsamp == 0 {
		return dst
	}

	base := len(dst)
	need := base + nsamp*ch
	if cap(dst) < need {
		grown := make([]float32, need)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:need]
	}
	out := dst[base:need]

	switch ch {
	case 6:
		p0, p1, p2, p3, p4, p5 := planes[0][:nsamp], planes[1][:nsamp], planes[2][:nsamp], planes[3][:nsamp], planes[4][:nsamp], planes[5][:nsamp]
		for i := range nsamp {
			j := i * 6
			out[j+0] = p0[i]
			out[j+1] = p1[i]
			out[j+2] = p2[i]
			out[j+3] = p3[i]
			out[j+4] = p4[i]
			out[j+5] = p5[i]
		}
	case 8:
		p0, p1, p2, p3, p4, p5, p6, p7 := planes[0][:nsamp], planes[1][:nsamp], planes[2][:nsamp], planes[3][:nsamp], planes[4][:nsamp], planes[5][:nsamp], planes[6][:nsamp], planes[7][:nsamp]
		for i := range nsamp {
			j := i * 8
			out[j+0] = p0[i]
			out[j+1] = p1[i]
			out[j+2] = p2[i]
			out[j+3] = p3[i]
			out[j+4] = p4[i]
			out[j+5] = p5[i]
			out[j+6] = p6[i]
			out[j+7] = p7[i]
		}
	case 2:
		p0, p1 := planes[0][:nsamp], planes[1][:nsamp]
		for i := range nsamp {
			j := i * 2
			out[j+0] = p0[i]
			out[j+1] = p1[i]
		}
	case 1:
		copy(out, planes[0][:nsamp])
	default:
		for i := range nsamp {
			j := i * ch
			for c := range ch {
				out[j+c] = planes[c][i]
			}
		}
	}
	return dst
}
