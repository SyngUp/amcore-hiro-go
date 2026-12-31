package mp4

import (
	"errors"
	"fmt"
)

// The decoder, packet inspector and concealment prefix reader must agree on
// where the audio ends. In particular, FIL and DSE may also follow the audio.
type alacElement struct {
	channels, samples int
	escape            bool
	extraBits, bps    int
	mixBits           uint
	mixRes            int32
	pred              [2]alacPredictor
}

type alacPredictor struct {
	delta        bool
	order, quant int
	riceMult     uint32
}

// Leave the reader on the first non-auxiliary tag, or on an incomplete tag.
func (br *fastALACBitReader) skipAuxiliary() error {
	for br.left() >= 3 {
		start := br.pos
		tag, _ := br.read(3) // guarded by left() above
		var err error
		switch tag {
		case 4: // ID_DSE
			err = skipALACDSE(br)
		case 6: // ID_FIL
			err = skipALACFIL(br)
		default:
			br.pos = start
			return nil
		}
		if err != nil {
			br.pos = start
			return err
		}
	}
	return nil
}

// skipTrailingAuxiliary consumes auxiliary elements after all audio channels.
// Once the remaining tail fits a single byte-aligned END slot (<= 10 bits:
// 3-bit ID_END plus 0..7 pad bits), a 7-bit empty FIL(0) is only accepted
// when immediately followed by a valid ID_END (the exact 10-bit boundary);
// otherwise those <= 10 bits belong to an overwritten END slot and must stay
// intact for InspectALACPacket, ConcealALACEscapePacket, and RepairALAC.
func (br *fastALACBitReader) skipTrailingAuxiliary() error {
	for br.left() >= 3 {
		if br.left() <= 10 {
			start := br.pos
			tag, _ := br.read(3)
			if tag == 6 && skipALACFIL(br) == nil && alacEndTagAt(br.buf, br.pos) {
				return nil
			}
			br.pos = start
			return nil
		}
		start := br.pos
		tag, _ := br.read(3)
		var err error
		switch tag {
		case 4: // ID_DSE
			err = skipALACDSE(br)
		case 6: // ID_FIL
			err = skipALACFIL(br)
		default:
			br.pos = start
			return nil
		}
		if err != nil {
			br.pos = start
			return err
		}
	}
	return nil
}

// readElement reads one audio element up to the PCM or shifted low bits.
// Inspection passes nil to skip the coefficient table without copying it.
func (br *fastALACBitReader) readElement(params *ALACParams, coefs *[2][32]int16) (alacElement, error) {
	var h alacElement
	if err := br.skipAuxiliary(); err != nil {
		return h, err
	}
	tag, err := br.read(3)
	if err != nil {
		return h, err
	}
	switch tag {
	case 0, 3: // ID_SCE, ID_LFE
		h.channels = 1
	case 1: // ID_CPE
		h.channels = 2
	case 7:
		return h, errors.New("mp4: ALAC END before all channels")
	default:
		return h, fmt.Errorf("mp4: unsupported ALAC element tag %d", tag)
	}

	// Instance tag (4), reserved (12), partial frame, shifted bytes and escape.
	flags, err := br.read(20)
	if err != nil {
		return h, err
	}
	h.extraBits = int((flags>>1)&3) * 8
	if flags&0xfff0 != 0 || h.extraBits == 24 {
		return h, errors.New("mp4: invalid ALAC element header")
	}
	samples := params.MaxSamplesPerFrame
	if flags&8 != 0 {
		samples, err = br.read(32)
		if err != nil {
			return h, err
		}
	}
	if samples == 0 || samples > params.MaxSamplesPerFrame {
		return h, fmt.Errorf("mp4: bad ALAC output samples %d", samples)
	}
	h.samples = int(samples)
	h.escape = flags&1 != 0
	if h.escape {
		// Verbatim stereo uses the sample width, with no difference bit
		// and no Rice parameters (FFmpeg level 0 sets them all to zero).
		return h, nil
	}
	if params.RiceLimit == 0 {
		return h, errors.New("mp4: zero Rice limit for compressed ALAC element")
	}
	h.bps = int(params.SampleSize) - h.extraBits + h.channels - 1
	if h.bps < 1 || h.bps > 32 {
		return h, fmt.Errorf("mp4: bad ALAC bits-per-sample %d", h.bps)
	}
	mix, err := br.read(16)
	if err != nil {
		return h, err
	}
	h.mixBits, h.mixRes = uint(mix>>8), int32(int8(mix))
	if h.channels == 2 && h.mixRes != 0 && h.mixBits > 31 {
		return h, errors.New("mp4: invalid ALAC stereo shift")
	}
	for ch := 0; ch < h.channels; ch++ {
		hdr, err := br.read(16)
		if err != nil {
			return h, err
		}
		p := &h.pred[ch]
		p.delta = hdr>>12 != 0
		p.quant = int(hdr >> 8 & 15)
		p.riceMult = (hdr >> 5 & 7) * uint32(params.RiceHistoryMult) / 4
		p.order = int(hdr & 31)
		// Orders 0 (direct) and 31 (delta) don't use quantization.
		if p.order != 0 && p.order != 31 && (p.quant == 0 || p.order >= int(params.MaxSamplesPerFrame)) {
			return h, errors.New("mp4: bad ALAC LPC header")
		}
		if coefs == nil {
			if err := br.skip(p.order * 16); err != nil {
				return h, err
			}
			continue
		}
		for j := 0; j < p.order; j++ {
			v, err := br.read(16)
			if err != nil {
				return h, err
			}
			coefs[ch][j] = int16(v)
		}
	}
	return h, nil
}

// readPacket consumes exactly the configured channels and all complete
// auxiliary elements. With no decoder it only advances over the audio.
// When d is non-nil and dst is nil, decoded PCM is written into d.out.
func (br *fastALACBitReader) readPacket(params *ALACParams, d *ALACDecoder, dst [][]int32, slow bool) (samples int, escape bool, err error) {
	var coefs *[2][32]int16
	if d != nil {
		coefs = &d.coefs
		if dst == nil {
			dst = d.out
		}
	}
	for ch := 0; ch < int(params.Channels); {
		h, err := br.readElement(params, coefs)
		if err != nil {
			return 0, false, err
		}
		if ch+h.channels > int(params.Channels) {
			return 0, false, errors.New("mp4: too many ALAC channels")
		}
		if ch != 0 && samples != h.samples {
			return 0, false, fmt.Errorf("mp4: ALAC element sample count mismatch (%d vs %d)", h.samples, samples)
		}
		samples = h.samples
		escape = escape || h.escape
		if d != nil {
			err = d.decodeElement(br, &h, dst[ch:ch+h.channels])
		} else {
			err = br.skipAudio(&h, params, slow)
		}
		if err != nil {
			return 0, false, err
		}
		ch += h.channels
	}

	// After all audio, at most an END tag and its byte alignment can be
	// missing or overwritten. Never interpret a larger payload as padding.
	err = br.skipTrailingAuxiliary()
	if br.left() > 10 {
		if err != nil {
			return 0, false, err
		}
		if !alacEndTagAt(br.buf, br.pos) {
			return 0, false, errors.New("mp4: unexpected data after ALAC audio")
		}
	}
	return samples, escape, nil
}
