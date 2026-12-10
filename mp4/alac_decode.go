package mp4

import (
	"errors"
	"fmt"
	"math/bits"
)

const maxALACDecodeFrameSamples = 65536

// ALACDecoder decodes raw ALAC packets into sign-extended int32 PCM channel
// buffers using reusable scratch memory. It is safe for sequential packet
// streaming without per-packet heap allocations.
type ALACDecoder struct {
	params ALACParams

	res   [2][]int32
	pred  [2][]int32
	extra [2][]uint32
	out   [][]int32
	coefs [2][32]int16
}

// NewALACDecoder constructs a reusable pure-Go ALAC packet decoder configured
// from an MP4 ALAC magic cookie ([ALACParams]).
func NewALACDecoder(params ALACParams) (*ALACDecoder, error) {
	if params.MaxSamplesPerFrame == 0 || params.MaxSamplesPerFrame > maxALACDecodeFrameSamples {
		return nil, fmt.Errorf("mp4: invalid ALAC maxSamplesPerFrame %d", params.MaxSamplesPerFrame)
	}
	if params.SampleSize < 8 || params.SampleSize > 32 {
		return nil, fmt.Errorf("mp4: unsupported ALAC sample size %d", params.SampleSize)
	}
	if params.Channels == 0 || params.Channels > 8 {
		return nil, fmt.Errorf("mp4: unsupported ALAC channel count %d", params.Channels)
	}
	if params.RiceLimit == 0 || params.RiceLimit > 32 {
		return nil, fmt.Errorf("mp4: invalid ALAC rice limit %d", params.RiceLimit)
	}

	maxN := int(params.MaxSamplesPerFrame)
	d := &ALACDecoder{
		params: params,
		out:    make([][]int32, int(params.Channels)),
	}
	d.res[0] = make([]int32, maxN)
	d.res[1] = make([]int32, maxN)
	d.pred[0] = make([]int32, maxN)
	d.pred[1] = make([]int32, maxN)
	d.extra[0] = make([]uint32, maxN)
	d.extra[1] = make([]uint32, maxN)
	for ch := range d.out {
		d.out[ch] = make([]int32, maxN)
	}
	return d, nil
}

// Params returns the [ALACParams] this decoder was configured with.
func (d *ALACDecoder) Params() ALACParams {
	return d.params
}

// DecodePacket decodes one complete ALAC access unit into sign-extended int32
// PCM channel slices (one slice per channel, each of length sampleCount).
//
// The returned channel slices alias internal decoder buffers and are
// overwritten on the next call to DecodePacket.
func (d *ALACDecoder) DecodePacket(packet []byte) (channels [][]int32, sampleCount int, err error) {
	if len(packet) == 0 {
		return nil, 0, errors.New("mp4: empty ALAC packet")
	}

	br := fastALACBitReader{buf: packet, totalBits: len(packet) * 8}
	chOut := 0
	expectedCh := int(d.params.Channels)
	sampleCount = -1

	for {
		elem, err := br.read(3)
		if err != nil {
			return nil, 0, fmt.Errorf("mp4: read ALAC element tag: %w", err)
		}
		switch elem {
		case 0, 1, 3: // ID_SCE (mono), ID_CPE (stereo), ID_LFE (mono)
			elemCh := 1
			if elem == 1 {
				elemCh = 2
			}
			if chOut+elemCh > expectedCh {
				return nil, 0, fmt.Errorf("mp4: ALAC packet channels (%d) exceed config (%d)", chOut+elemCh, expectedCh)
			}
			n, err := d.decodeElement(&br, elemCh, d.out[chOut:chOut+elemCh])
			if err != nil {
				return nil, 0, err
			}
			if sampleCount < 0 {
				sampleCount = n
			} else if n != sampleCount {
				return nil, 0, fmt.Errorf("mp4: ALAC element sample count mismatch (%d vs %d)", n, sampleCount)
			}
			chOut += elemCh

		case 4: // ID_DSE
			if err := skipALACDSE(&br); err != nil {
				return nil, 0, err
			}

		case 6: // ID_FIL
			if err := skipALACFIL(&br); err != nil {
				return nil, 0, err
			}

		case 7: // ID_END
			if chOut != expectedCh || sampleCount <= 0 {
				return nil, 0, fmt.Errorf("mp4: incomplete ALAC packet: decoded %d/%d channels, %d samples", chOut, expectedCh, sampleCount)
			}
			res := make([][]int32, expectedCh)
			for ch := 0; ch < expectedCh; ch++ {
				res[ch] = d.out[ch][:sampleCount]
			}
			return res, sampleCount, nil

		default:
			return nil, 0, fmt.Errorf("mp4: unsupported ALAC element tag %d", elem)
		}
	}
}

// DecodeALACPacket decodes a single ALAC packet into freshly allocated
// sign-extended int32 PCM channel buffers. For streaming many packets, reuse an
// [ALACDecoder] created with [NewALACDecoder] instead.
func DecodeALACPacket(packet []byte, params ALACParams) ([][]int32, int, error) {
	dec, err := NewALACDecoder(params)
	if err != nil {
		return nil, 0, err
	}
	return dec.DecodePacket(packet)
}

func skipALACDSE(br *fastALACBitReader) error {
	if err := br.skip(4); err != nil { // element_instance_tag
		return err
	}
	byteAlign, err := br.read(1)
	if err != nil {
		return err
	}
	count, err := br.read(8)
	if err != nil {
		return err
	}
	if count == 255 {
		esc, err := br.read(8)
		if err != nil {
			return err
		}
		count += esc
	}
	if byteAlign != 0 {
		if rem := br.pos & 7; rem != 0 {
			if err := br.skip(8 - rem); err != nil {
				return err
			}
		}
	}
	return br.skip(int(count) * 8)
}

func skipALACFIL(br *fastALACBitReader) error {
	count, err := br.read(4)
	if err != nil {
		return err
	}
	if count == 15 {
		esc, err := br.read(8)
		if err != nil {
			return err
		}
		count += esc - 1
	}
	return br.skip(int(count) * 8)
}

func (d *ALACDecoder) decodeElement(br *fastALACBitReader, elemCh int, dst [][]int32) (int, error) {
	// 4-bit element_instance_tag + 12-bit unused header bits.
	if err := br.skip(16); err != nil {
		return 0, err
	}
	flags, err := br.read(4)
	if err != nil {
		return 0, err
	}
	hasSize := (flags >> 3) & 1
	extraBits := int((flags>>1)&3) << 3
	notCompressed := flags & 1

	totalSamples := int(d.params.MaxSamplesPerFrame)
	if hasSize != 0 {
		v, err := br.read(32)
		if err != nil {
			return 0, err
		}
		totalSamples = int(v)
	}
	if totalSamples <= 0 || totalSamples > int(d.params.MaxSamplesPerFrame) {
		return 0, fmt.Errorf("mp4: bad ALAC output samples %d", totalSamples)
	}

	sampleBits := int(d.params.SampleSize)
	if notCompressed != 0 {
		out0 := dst[0][:totalSamples]
		if elemCh == 1 {
			for i := 0; i < totalSamples; i++ {
				v, err := br.read(sampleBits)
				if err != nil {
					return 0, err
				}
				out0[i] = alacSignExtend(int32(v), sampleBits)
			}
			return totalSamples, nil
		}
		out1 := dst[1][:totalSamples]
		for i := 0; i < totalSamples; i++ {
			lv, err := br.read(sampleBits)
			if err != nil {
				return 0, err
			}
			rv, err := br.read(sampleBits)
			if err != nil {
				return 0, err
			}
			out0[i] = alacSignExtend(int32(lv), sampleBits)
			out1[i] = alacSignExtend(int32(rv), sampleBits)
		}
		return totalSamples, nil
	}

	bps := sampleBits - extraBits + elemCh - 1
	if bps < 1 || bps > 32 {
		return 0, fmt.Errorf("mp4: bad ALAC bits-per-sample %d", bps)
	}
	mixBitsU, err := br.read(8)
	if err != nil {
		return 0, err
	}
	mixResU, err := br.read(8)
	if err != nil {
		return 0, err
	}
	mixBits := int(mixBitsU)
	mixRes := int32(mixResU)

	var lpcQuant [2]int
	var riceMult [2]uint32
	var order [2]int
	for ch := 0; ch < elemCh; ch++ {
		hdr, err := br.read(16)
		if err != nil {
			return 0, err
		}
		predType := (hdr >> 12) & 0x0f
		if predType != 0 {
			return 0, fmt.Errorf("mp4: unsupported ALAC predictor type %d", predType)
		}
		lpcQuant[ch] = int((hdr >> 8) & 0x0f)
		riceMult[ch] = (uint32((hdr>>5)&0x07) * uint32(d.params.RiceHistoryMult)) / 4
		ord := int(hdr & 0x1f)
		if ord >= int(d.params.MaxSamplesPerFrame) {
			return 0, errors.New("mp4: bad ALAC LPC order")
		}
		if ord > 0 && ord != 31 && lpcQuant[ch] == 0 {
			return 0, errors.New("mp4: bad ALAC LPC quantization")
		}
		order[ch] = ord
		for j := 0; j < ord; j++ {
			cv, err := br.read(16)
			if err != nil {
				return 0, err
			}
			d.coefs[ch][j] = int16(cv)
		}
	}

	if extraBits > 0 {
		ex0 := d.extra[0][:totalSamples]
		if elemCh == 1 {
			for i := 0; i < totalSamples; i++ {
				v, err := br.read(extraBits)
				if err != nil {
					return 0, err
				}
				ex0[i] = v
			}
		} else {
			ex1 := d.extra[1][:totalSamples]
			for i := 0; i < totalSamples; i++ {
				lv, err := br.read(extraBits)
				if err != nil {
					return 0, err
				}
				rv, err := br.read(extraBits)
				if err != nil {
					return 0, err
				}
				ex0[i] = lv
				ex1[i] = rv
			}
		}
	}

	for ch := 0; ch < elemCh; ch++ {
		resBuf := d.res[ch][:totalSamples]
		if err := decodeALACRiceInto(br, resBuf, bps, riceMult[ch], &d.params); err != nil {
			return 0, err
		}
		alacLPCPredictInto(d.pred[ch][:totalSamples], resBuf, d.coefs[ch][:order[ch]], lpcQuant[ch], bps)
	}

	if elemCh == 1 {
		c0 := d.pred[0][:totalSamples]
		out0 := dst[0][:totalSamples]
		if extraBits > 0 {
			ex0 := d.extra[0][:totalSamples]
			shift := uint(extraBits)
			for i := 0; i < totalSamples; i++ {
				out0[i] = alacSignExtend((c0[i]<<shift)|int32(ex0[i]), sampleBits)
			}
		} else {
			for i := 0; i < totalSamples; i++ {
				out0[i] = alacSignExtend(c0[i], sampleBits)
			}
		}
		return totalSamples, nil
	}

	c0 := d.pred[0][:totalSamples]
	c1 := d.pred[1][:totalSamples]
	out0 := dst[0][:totalSamples]
	out1 := dst[1][:totalSamples]
	if extraBits > 0 {
		ex0 := d.extra[0][:totalSamples]
		ex1 := d.extra[1][:totalSamples]
		shift := uint(extraBits)
		if mixRes != 0 {
			mShift := uint(mixBits)
			for i := 0; i < totalSamples; i++ {
				rv := c0[i] - ((c1[i] * mixRes) >> mShift)
				lv := rv + c1[i]
				out0[i] = alacSignExtend((lv<<shift)|int32(ex0[i]), sampleBits)
				out1[i] = alacSignExtend((rv<<shift)|int32(ex1[i]), sampleBits)
			}
		} else {
			for i := 0; i < totalSamples; i++ {
				out0[i] = alacSignExtend((c0[i]<<shift)|int32(ex0[i]), sampleBits)
				out1[i] = alacSignExtend((c1[i]<<shift)|int32(ex1[i]), sampleBits)
			}
		}
	} else if mixRes != 0 {
		mShift := uint(mixBits)
		for i := 0; i < totalSamples; i++ {
			rv := c0[i] - ((c1[i] * mixRes) >> mShift)
			lv := rv + c1[i]
			out0[i] = alacSignExtend(lv, sampleBits)
			out1[i] = alacSignExtend(rv, sampleBits)
		}
	} else {
		for i := 0; i < totalSamples; i++ {
			out0[i] = alacSignExtend(c0[i], sampleBits)
			out1[i] = alacSignExtend(c1[i], sampleBits)
		}
	}
	return totalSamples, nil
}

func decodeALACRiceInto(br *fastALACBitReader, out []int32, bps int, riceMult uint32, params *ALACParams) error {
	totalSamples := len(out)
	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)

	for i := 0; i < totalSamples; {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, nextPos, err := decodeALACScalarExact(br.buf, br.pos, br.totalBits, k, bps)
		if err != nil {
			return err
		}
		br.pos = nextPos
		x += signModifier
		signModifier = 0

		if (x & 1) != 0 {
			out[i] = -int32((x + 1) >> 1)
		} else {
			out[i] = int32(x >> 1)
		}

		if x > 0xffff {
			history = 0xffff
		} else {
			history = history + x*riceMult - ((history * riceMult) >> 9)
		}
		if history < 128 && i+1 < totalSamples {
			var hLog int
			if history != 0 {
				hLog = bits.Len32(history) - 1
			}
			k2 := 7 - hLog + int((history+16)>>6)
			if k2 > limit {
				k2 = limit
			}
			blockSize, nextPos, err := decodeALACScalarExact(br.buf, br.pos, br.totalBits, k2, 16)
			if err != nil {
				return err
			}
			br.pos = nextPos
			if blockSize > 0 {
				if int(blockSize) >= totalSamples-i {
					blockSize = uint32(totalSamples - i - 1)
				}
				clear(out[i+1 : i+1+int(blockSize)])
				i += int(blockSize)
			}
			if blockSize <= 0xffff {
				signModifier = 1
			}
			history = 0
		}
		i++
	}
	return nil
}

func alacLPCPredictInto(out, errBuf []int32, coefs []int16, lpcQuant, bps int) {
	n := len(errBuf)
	if n == 0 {
		return
	}
	order := len(coefs)
	out[0] = alacSignExtend(errBuf[0], bps)
	if order == 0 {
		for i := 1; i < n; i++ {
			out[i] = alacSignExtend(errBuf[i], bps)
		}
		return
	}
	if order == 31 {
		for i := 1; i < n; i++ {
			out[i] = alacSignExtend(out[i-1]+errBuf[i], bps)
		}
		return
	}
	var c [32]int16
	copy(c[:order], coefs)
	lim := order + 1
	if lim > n {
		lim = n
	}
	for i := 1; i < lim; i++ {
		out[i] = alacSignExtend(out[i-1]+errBuf[i], bps)
	}
	qShift := uint(lpcQuant)
	qRound := int32(1) << (qShift - 1)
	for i := order + 1; i < n; i++ {
		d := out[i-order-1]
		sum := qRound
		for j := 0; j < order; j++ {
			sum += (out[i-1-j] - d) * int32(c[j])
		}
		out[i] = alacSignExtend(d+(sum>>qShift)+errBuf[i], bps)

		e := errBuf[i]
		if e > 0 {
			for j := 0; j < order && e > 0; j++ {
				dd := d - out[i-order+j]
				var sgn int32
				if dd > 0 {
					sgn = 1
				} else if dd < 0 {
					sgn = -1
				}
				c[order-1-j] -= int16(sgn)
				if sgn != 0 {
					e -= ((dd * sgn) >> qShift) * int32(j+1)
				}
			}
		} else if e < 0 {
			for j := 0; j < order && e < 0; j++ {
				dd := d - out[i-order+j]
				var sgn int32
				if dd > 0 {
					sgn = -1
				} else if dd < 0 {
					sgn = 1
				}
				c[order-1-j] -= int16(sgn)
				if sgn != 0 {
					e -= ((dd * sgn) >> qShift) * int32(j+1)
				}
			}
		}
	}
}
