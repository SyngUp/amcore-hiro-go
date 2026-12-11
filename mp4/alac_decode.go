package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
)

const maxALACDecodeFrameSamples = 65536

// ParseALACMagicCookie extracts [ALACParams] from an MP4/QuickTime ALAC magic
// cookie, unwrapping optional leading 'frma' and 'alac' wrapper atoms.
func ParseALACMagicCookie(cookie []byte) (ALACParams, error) {
	for len(cookie) >= 12 {
		switch string(cookie[4:8]) {
		case "frma", "alac":
			cookie = cookie[12:]
			continue
		}
		break
	}
	if len(cookie) < 24 {
		return ALACParams{}, errors.New("mp4: short ALAC magic cookie")
	}
	if cookie[4] != 0 {
		return ALACParams{}, fmt.Errorf("mp4: unsupported ALAC compatible version %d", cookie[4])
	}
	return ALACParams{
		MaxSamplesPerFrame: binary.BigEndian.Uint32(cookie[0:4]),
		SampleSize:         cookie[5],
		RiceHistoryMult:    cookie[6],
		RiceInitialHistory: cookie[7],
		RiceLimit:          cookie[8],
		Channels:           cookie[9],
		SampleRate:         binary.BigEndian.Uint32(cookie[20:24]),
	}, nil
}

// ALACDecoder decodes raw ALAC packets into sign-extended int32 PCM channel
// buffers using reusable scratch memory. It is safe for sequential packet
// streaming without per-packet heap allocations.
type ALACDecoder struct {
	params ALACParams

	res   [2][]int32
	pred  [2][]int32
	extra [2][]uint32
	out   [][]int32
	views [][]int32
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
		views:  make([][]int32, int(params.Channels)),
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
		if chOut == expectedCh && br.left() < 3 {
			// Some encoders omit the trailing ID_END element once all channels are written.
			if sampleCount <= 0 {
				return nil, 0, fmt.Errorf("mp4: incomplete ALAC packet: decoded %d/%d channels, %d samples", chOut, expectedCh, sampleCount)
			}
			for ch := 0; ch < expectedCh; ch++ {
				d.views[ch] = d.out[ch][:sampleCount]
			}
			return d.views, sampleCount, nil
		}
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
			for ch := 0; ch < expectedCh; ch++ {
				d.views[ch] = d.out[ch][:sampleCount]
			}
			return d.views, sampleCount, nil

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
	extSampleShift := uint(32 - sampleBits)
	if notCompressed != 0 {
		out0 := dst[0][:totalSamples]
		if elemCh == 1 {
			for i := 0; i < totalSamples; i++ {
				v, err := br.read(sampleBits)
				if err != nil {
					return 0, err
				}
				out0[i] = (int32(v) << extSampleShift) >> extSampleShift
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
			out0[i] = (int32(lv) << extSampleShift) >> extSampleShift
			out1[i] = (int32(rv) << extSampleShift) >> extSampleShift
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

	var predType [2]uint32
	var lpcQuant [2]int
	var riceMult [2]uint32
	var order [2]int
	for ch := 0; ch < elemCh; ch++ {
		hdr, err := br.read(16)
		if err != nil {
			return 0, err
		}
		pt := (hdr >> 12) & 0x0f
		if pt != 0 && pt != 15 {
			return 0, fmt.Errorf("mp4: unsupported ALAC predictor type %d", pt)
		}
		predType[ch] = pt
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
		if err := readALACExtraBits(br, elemCh, extraBits, totalSamples, d.extra[0][:totalSamples], d.extra[1][:totalSamples]); err != nil {
			return 0, err
		}
	}

	for ch := 0; ch < elemCh; ch++ {
		resBuf := d.res[ch][:totalSamples]
		if err := decodeALACRiceInto(br, resBuf, bps, riceMult[ch], &d.params); err != nil {
			return 0, err
		}
		if predType[ch] == 15 {
			// Mode 15 applies a first-order delta predictor before the main LPC stage.
			alacLPCPredictDelta(resBuf, resBuf, bps)
		}
		alacLPCPredictInto(d.pred[ch][:totalSamples], resBuf, d.coefs[ch][:order[ch]], lpcQuant[ch], bps)
	}

	if elemCh == 1 {
		c0 := d.pred[0][:totalSamples]
		out0 := dst[0][:totalSamples]
		_ = out0[totalSamples-1]
		_ = c0[totalSamples-1]
		if extraBits > 0 {
			ex0 := d.extra[0][:totalSamples]
			_ = ex0[totalSamples-1]
			shift := uint(extraBits)
			for i := 0; i < totalSamples; i++ {
				out0[i] = (((c0[i] << shift) | int32(ex0[i])) << extSampleShift) >> extSampleShift
			}
		} else {
			for i := 0; i < totalSamples; i++ {
				out0[i] = (c0[i] << extSampleShift) >> extSampleShift
			}
		}
		return totalSamples, nil
	}

	c0 := d.pred[0][:totalSamples]
	c1 := d.pred[1][:totalSamples]
	out0 := dst[0][:totalSamples]
	out1 := dst[1][:totalSamples]
	_ = c0[totalSamples-1]
	_ = c1[totalSamples-1]
	_ = out0[totalSamples-1]
	_ = out1[totalSamples-1]
	if extraBits > 0 {
		ex0 := d.extra[0][:totalSamples]
		ex1 := d.extra[1][:totalSamples]
		_ = ex0[totalSamples-1]
		_ = ex1[totalSamples-1]
		shift := uint(extraBits)
		if mixRes != 0 {
			mShift := uint(mixBits)
			for i := 0; i < totalSamples; i++ {
				rv := c0[i] - ((c1[i] * mixRes) >> mShift)
				lv := rv + c1[i]
				out0[i] = (((lv << shift) | int32(ex0[i])) << extSampleShift) >> extSampleShift
				out1[i] = (((rv << shift) | int32(ex1[i])) << extSampleShift) >> extSampleShift
			}
		} else {
			for i := 0; i < totalSamples; i++ {
				out0[i] = (((c0[i] << shift) | int32(ex0[i])) << extSampleShift) >> extSampleShift
				out1[i] = (((c1[i] << shift) | int32(ex1[i])) << extSampleShift) >> extSampleShift
			}
		}
	} else if mixRes != 0 {
		mShift := uint(mixBits)
		for i := 0; i < totalSamples; i++ {
			rv := c0[i] - ((c1[i] * mixRes) >> mShift)
			lv := rv + c1[i]
			out0[i] = (lv << extSampleShift) >> extSampleShift
			out1[i] = (rv << extSampleShift) >> extSampleShift
		}
	} else {
		for i := 0; i < totalSamples; i++ {
			out0[i] = (c0[i] << extSampleShift) >> extSampleShift
			out1[i] = (c1[i] << extSampleShift) >> extSampleShift
		}
	}
	return totalSamples, nil
}

// readALACExtraBits reads the unencoded low-order bits (8 or 16 bits/sample)
// for 24-bit and 32-bit ALAC frames using byte-level fast paths.
func readALACExtraBits(br *fastALACBitReader, elemCh, extraBits, totalSamples int, ex0, ex1 []uint32) error {
	needBits := elemCh * totalSamples * extraBits
	if br.pos+needBits > br.totalBits {
		return errALACBitEOF
	}
	bitOff := uint(br.pos & 7)
	bytePos := br.pos >> 3
	buf := br.buf

	if extraBits == 8 {
		if bitOff == 0 {
			src := buf[bytePos : bytePos+elemCh*totalSamples]
			if elemCh == 1 {
				_ = ex0[totalSamples-1]
				for i := 0; i < totalSamples; i++ {
					ex0[i] = uint32(src[i])
				}
			} else {
				_ = ex0[totalSamples-1]
				_ = ex1[totalSamples-1]
				for i := 0; i < totalSamples; i++ {
					ex0[i] = uint32(src[2*i])
					ex1[i] = uint32(src[2*i+1])
				}
			}
			br.pos += needBits
			return nil
		}
		// Unaligned 8-bit reads: need one trailing byte beyond the last sample.
		needBytes := elemCh*totalSamples + 1
		if bytePos+needBytes <= len(buf) {
			src := buf[bytePos : bytePos+needBytes]
			rShift := 8 - bitOff
			if elemCh == 1 {
				_ = ex0[totalSamples-1]
				prev := uint32(src[0])
				for i := 0; i < totalSamples; i++ {
					cur := uint32(src[i+1])
					ex0[i] = ((prev << bitOff) | (cur >> rShift)) & 0xff
					prev = cur
				}
			} else {
				_ = ex0[totalSamples-1]
				_ = ex1[totalSamples-1]
				prev := uint32(src[0])
				for i := 0; i < totalSamples; i++ {
					b1 := uint32(src[2*i+1])
					b2 := uint32(src[2*i+2])
					ex0[i] = ((prev << bitOff) | (b1 >> rShift)) & 0xff
					ex1[i] = ((b1 << bitOff) | (b2 >> rShift)) & 0xff
					prev = b2
				}
			}
			br.pos += needBits
			return nil
		}
	}

	if elemCh == 1 {
		for i := 0; i < totalSamples; i++ {
			v, err := br.read(extraBits)
			if err != nil {
				return err
			}
			ex0[i] = v
		}
	} else {
		for i := 0; i < totalSamples; i++ {
			lv, err := br.read(extraBits)
			if err != nil {
				return err
			}
			rv, err := br.read(extraBits)
			if err != nil {
				return err
			}
			ex0[i] = lv
			ex1[i] = rv
		}
	}
	return nil
}

func decodeALACRiceInto(br *fastALACBitReader, out []int32, bps int, riceMult uint32, params *ALACParams) error {
	totalSamples := len(out)
	if totalSamples == 0 {
		return nil
	}
	_ = out[totalSamples-1]

	buf := br.buf
	pos := br.pos
	totalBits := br.totalBits
	fastBitLimit := len(buf)*8 - 64
	if totalBits-64 < fastBitLimit {
		fastBitLimit = totalBits - 64
	}

	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)
	sh64Bps := uint(64 - bps)

	i := 0
	// Hot path: guaranteed >= 57 valid bits ahead in w (pos <= totalBits-64),
	// which always covers both normal Rice samples (<= 9+32=41 bits) and escape
	// samples (9+bps <= 41 bits) from the single in-bounds uint64 load.
	for i < totalSamples && pos >= 0 && pos <= fastBitLimit {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		w := binary.BigEndian.Uint64(buf[pos>>3:]) << (uint(pos) & 7)
		ones := bits.LeadingZeros64(^w)

		var x uint32
		if ones > 8 {
			x = uint32((w << 9) >> sh64Bps)
			pos += 9 + bps
		} else {
			prefix := ones + 1
			x = uint32(ones)
			if k == 1 {
				pos += prefix
			} else {
				suffix := uint32((w << (uint(prefix) & 63)) >> (uint(64-k) & 63))
				x = (x << (uint(k) & 31)) - x
				if suffix > 1 {
					x += suffix - 1
					pos += prefix + k
				} else {
					pos += prefix + k - 1
				}
			}
		}

		x += signModifier
		signModifier = 0
		out[i] = int32(x>>1) ^ -int32(x&1)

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
			blockSize, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k2, 16)
			if err != nil {
				br.pos = pos
				return err
			}
			pos = nextPos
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

	// Tail path: near the end of the packet, use exact bounds-checked reader.
	for i < totalSamples {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps)
		if err != nil {
			br.pos = pos
			return err
		}
		pos = nextPos
		x += signModifier
		signModifier = 0
		out[i] = int32(x>>1) ^ -int32(x&1)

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
			blockSize, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k2, 16)
			if err != nil {
				br.pos = pos
				return err
			}
			pos = nextPos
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
	br.pos = pos
	return nil
}

func alacLPCPredictDelta(out, errBuf []int32, bps int) {
	n := len(errBuf)
	if n == 0 {
		return
	}
	extShift := uint(32 - bps)
	_ = out[n-1]
	_ = errBuf[n-1]
	prev := (errBuf[0] << extShift) >> extShift
	out[0] = prev
	for i := 1; i < n; i++ {
		prev = ((prev + errBuf[i]) << extShift) >> extShift
		out[i] = prev
	}
}

// sign32 returns 1 if v > 0, -1 if v < 0, and 0 if v == 0 without branches.
func sign32(v int32) int32 {
	return int32(uint32(-v)>>31) - int32(uint32(v)>>31)
}

func abs32(v int32) int32 {
	m := v >> 31
	return (v ^ m) - m
}

func alacLPCPredictInto(out, errBuf []int32, coefs []int16, lpcQuant, bps int) {
	n := len(errBuf)
	if n == 0 {
		return
	}
	extShift := uint(32 - bps)
	_ = out[n-1]
	_ = errBuf[n-1]

	order := len(coefs)
	out[0] = (errBuf[0] << extShift) >> extShift
	if order == 0 {
		for i := 1; i < n; i++ {
			out[i] = (errBuf[i] << extShift) >> extShift
		}
		return
	}
	if order == 31 {
		alacLPCPredictDelta(out, errBuf, bps)
		return
	}
	lim := order + 1
	if lim > n {
		lim = n
	}
	for i := 1; i < lim; i++ {
		out[i] = ((out[i-1] + errBuf[i]) << extShift) >> extShift
	}
	if n <= order+1 {
		return
	}

	qShift := uint(lpcQuant)
	qRound := int32(1) << (qShift - 1)

	switch order {
	case 4:
		alacLPCPredict4(out, errBuf, coefs, qShift, qRound, extShift)
		return
	case 6:
		alacLPCPredict6(out, errBuf, coefs, qShift, qRound, extShift)
		return
	case 8:
		alacLPCPredict8(out, errBuf, coefs, qShift, qRound, extShift)
		return
	}

	var c [32]int16
	copy(c[:order], coefs)
	for i := order + 1; i < n; i++ {
		d := out[i-order-1]
		sum := qRound
		for j := 0; j < order; j++ {
			sum += (out[i-1-j] - d) * int32(c[j])
		}
		e := errBuf[i]
		out[i] = ((d + (sum >> qShift) + e) << extShift) >> extShift

		if e > 0 {
			for j := 0; j < order && e > 0; j++ {
				dd := d - out[i-order+j]
				sgn := sign32(dd)
				c[order-1-j] -= int16(sgn)
				e -= (abs32(dd) >> qShift) * int32(j+1)
			}
		} else if e < 0 {
			for j := 0; j < order && e < 0; j++ {
				dd := d - out[i-order+j]
				sgn := sign32(dd)
				c[order-1-j] += int16(sgn)
				e -= ((-abs32(dd)) >> qShift) * int32(j+1)
			}
		}
	}
}

func alacLPCPredict4(out, errBuf []int32, coefs []int16, qShift uint, qRound int32, extShift uint) {
	n := len(errBuf)
	_ = out[n-1]
	_ = errBuf[n-1]
	_ = coefs[3]
	c0, c1, c2, c3 := coefs[0], coefs[1], coefs[2], coefs[3]
	d, s3, s2, s1, s0 := out[0], out[1], out[2], out[3], out[4]

	for i := 5; i < n; i++ {
		sum := qRound +
			(s0-d)*int32(c0) +
			(s1-d)*int32(c1) +
			(s2-d)*int32(c2) +
			(s3-d)*int32(c3)
		e := errBuf[i]
		val := ((d + (sum >> qShift) + e) << extShift) >> extShift
		out[i] = val

		if e > 0 {
			if dd := d - s3; true {
				c3 -= int16(sign32(dd))
				e -= abs32(dd) >> qShift
			}
			if e > 0 {
				dd := d - s2
				c2 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 2
			}
			if e > 0 {
				dd := d - s1
				c1 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 3
			}
			if e > 0 {
				dd := d - s0
				c0 -= int16(sign32(dd))
			}
		} else if e < 0 {
			if dd := d - s3; true {
				c3 += int16(sign32(dd))
				e -= (-abs32(dd)) >> qShift
			}
			if e < 0 {
				dd := d - s2
				c2 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 2
			}
			if e < 0 {
				dd := d - s1
				c1 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 3
			}
			if e < 0 {
				dd := d - s0
				c0 += int16(sign32(dd))
			}
		}
		d, s3, s2, s1, s0 = s3, s2, s1, s0, val
	}
}

func alacLPCPredict6(out, errBuf []int32, coefs []int16, qShift uint, qRound int32, extShift uint) {
	n := len(errBuf)
	_ = out[n-1]
	_ = errBuf[n-1]
	_ = coefs[5]
	c0, c1, c2, c3, c4, c5 := coefs[0], coefs[1], coefs[2], coefs[3], coefs[4], coefs[5]
	d, s5, s4, s3, s2, s1, s0 := out[0], out[1], out[2], out[3], out[4], out[5], out[6]

	for i := 7; i < n; i++ {
		sum := qRound +
			(s0-d)*int32(c0) +
			(s1-d)*int32(c1) +
			(s2-d)*int32(c2) +
			(s3-d)*int32(c3) +
			(s4-d)*int32(c4) +
			(s5-d)*int32(c5)
		e := errBuf[i]
		val := ((d + (sum >> qShift) + e) << extShift) >> extShift
		out[i] = val

		if e > 0 {
			dd := d - s5
			c5 -= int16(sign32(dd))
			e -= abs32(dd) >> qShift
			if e > 0 {
				dd = d - s4
				c4 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 2
			}
			if e > 0 {
				dd = d - s3
				c3 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 3
			}
			if e > 0 {
				dd = d - s2
				c2 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 4
			}
			if e > 0 {
				dd = d - s1
				c1 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 5
			}
			if e > 0 {
				dd = d - s0
				c0 -= int16(sign32(dd))
			}
		} else if e < 0 {
			dd := d - s5
			c5 += int16(sign32(dd))
			e -= (-abs32(dd)) >> qShift
			if e < 0 {
				dd = d - s4
				c4 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 2
			}
			if e < 0 {
				dd = d - s3
				c3 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 3
			}
			if e < 0 {
				dd = d - s2
				c2 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 4
			}
			if e < 0 {
				dd = d - s1
				c1 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 5
			}
			if e < 0 {
				dd = d - s0
				c0 += int16(sign32(dd))
			}
		}
		d, s5, s4, s3, s2, s1, s0 = s5, s4, s3, s2, s1, s0, val
	}
}

func alacLPCPredict8(out, errBuf []int32, coefs []int16, qShift uint, qRound int32, extShift uint) {
	n := len(errBuf)
	_ = out[n-1]
	_ = errBuf[n-1]
	_ = coefs[7]
	c0, c1, c2, c3 := coefs[0], coefs[1], coefs[2], coefs[3]
	c4, c5, c6, c7 := coefs[4], coefs[5], coefs[6], coefs[7]
	d, s7, s6, s5, s4, s3, s2, s1, s0 := out[0], out[1], out[2], out[3], out[4], out[5], out[6], out[7], out[8]

	for i := 9; i < n; i++ {
		sum := qRound +
			(s0-d)*int32(c0) +
			(s1-d)*int32(c1) +
			(s2-d)*int32(c2) +
			(s3-d)*int32(c3) +
			(s4-d)*int32(c4) +
			(s5-d)*int32(c5) +
			(s6-d)*int32(c6) +
			(s7-d)*int32(c7)
		e := errBuf[i]
		val := ((d + (sum >> qShift) + e) << extShift) >> extShift
		out[i] = val

		if e > 0 {
			dd := d - s7
			c7 -= int16(sign32(dd))
			e -= abs32(dd) >> qShift
			if e > 0 {
				dd = d - s6
				c6 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 2
			}
			if e > 0 {
				dd = d - s5
				c5 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 3
			}
			if e > 0 {
				dd = d - s4
				c4 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 4
			}
			if e > 0 {
				dd = d - s3
				c3 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 5
			}
			if e > 0 {
				dd = d - s2
				c2 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 6
			}
			if e > 0 {
				dd = d - s1
				c1 -= int16(sign32(dd))
				e -= (abs32(dd) >> qShift) * 7
			}
			if e > 0 {
				dd = d - s0
				c0 -= int16(sign32(dd))
			}
		} else if e < 0 {
			dd := d - s7
			c7 += int16(sign32(dd))
			e -= (-abs32(dd)) >> qShift
			if e < 0 {
				dd = d - s6
				c6 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 2
			}
			if e < 0 {
				dd = d - s5
				c5 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 3
			}
			if e < 0 {
				dd = d - s4
				c4 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 4
			}
			if e < 0 {
				dd = d - s3
				c3 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 5
			}
			if e < 0 {
				dd = d - s2
				c2 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 6
			}
			if e < 0 {
				dd = d - s1
				c1 += int16(sign32(dd))
				e -= ((-abs32(dd)) >> qShift) * 7
			}
			if e < 0 {
				dd = d - s0
				c0 += int16(sign32(dd))
			}
		}
		d, s7, s6, s5, s4, s3, s2, s1, s0 = s7, s6, s5, s4, s3, s2, s1, s0, val
	}
}
