package audio

import (
	"fmt"
	"math/bits"
)

var errSpeakerLayout = fmt.Errorf("%w: speaker positions unavailable", ErrDevice)

// Speaker positions use WAVEFORMATEXTENSIBLE bits, in ascending order.
// Both 7.1 and 5.1.2 are eight channels. The mask must survive every
// decoder wrapper, the mixer and device negotiation.
type speakerLayout uint32

const (
	stereoLayout speakerLayout = 0x3
	layout51     speakerLayout = 0x60f
	layout71     speakerLayout = 0x63f
	layout512    speakerLayout = 0x560f
	layout714    speakerLayout = 0x2d63f
)

func (l speakerLayout) channels() int { return bits.OnesCount32(uint32(l)) }
func (l speakerLayout) height() bool  { return l == layout512 || l == layout714 }

// ChannelMask returns a decoder's WAVEFORMATEXTENSIBLE mask, or zero for a
// decoder without an explicit mapping. A decoder can implement ChannelMask()
// uint32 in addition to Decoder. The default order for 6, 8 and 12 channels
// is 5.1(side), 7.1 and 7.1.4. Both standard top-front 5.1.2 masks
// (0x560f with sides, 0x503f with backs) keep heights in the last pair.
func ChannelMask(d Decoder) uint32 {
	if m, ok := d.(interface{ ChannelMask() uint32 }); ok {
		return m.ChannelMask()
	}
	return 0
}

func layoutFor(ch int, mask uint32) speakerLayout {
	switch ch {
	case 6:
		return layout51
	case 8:
		// Like 5.1(back), 5.1.2(back) has a single surround pair in
		// slots 4 and 5. Route it to our side surrounds.
		if mask == uint32(layout512) || mask == 0x503f {
			return layout512
		}
		return layout71
	case 12:
		return layout714
	default:
		return stereoLayout
	}
}

// When the device layout follows a different voice during a transition,
// keep common speakers in place. Fold missing backs into the sides, and
// missing overheads into their nearest row. Center and LFE stay discrete.
type speakerRoute struct {
	index int
	gain  float32
}

func speakerRoutes(src, dst speakerLayout) [MaxChannels]speakerRoute {
	var routes [MaxChannels]speakerRoute
	var counts [MaxChannels]int
	for i := 0; src != 0; i++ {
		bit := src & -src
		src &^= bit
		if dst&bit == 0 {
			switch bit {
			case 0x10, 0x20: // back -> side
				bit <<= 5
			case 0x1000, 0x4000: // top front -> front
				if bit == 0x1000 {
					bit = 1
				} else {
					bit = 2
				}
			case 0x8000, 0x20000: // top back -> top front, back or side
				if dst == layout512 {
					bit >>= 3
				} else {
					if bit == 0x8000 {
						bit = 0x10
					} else {
						bit = 0x20
					}
					if dst&bit == 0 {
						bit <<= 5
					}
				}
			}
		}
		j := (dst & (bit - 1)).channels()
		counts[j]++
		routes[i].index = j
	}
	for i := range routes {
		// Attenuate only when summing multiple inputs into a speaker.
		routes[i].gain = 1 / float32(max(1, counts[routes[i].index]))
	}
	return routes
}
