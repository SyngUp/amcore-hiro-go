package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"unsafe"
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
	if err := params.validate(); err != nil {
		return nil, err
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

func (params *ALACParams) validate() error {
	if params.MaxSamplesPerFrame == 0 || params.MaxSamplesPerFrame > maxALACDecodeFrameSamples {
		return fmt.Errorf("mp4: invalid ALAC maxSamplesPerFrame %d", params.MaxSamplesPerFrame)
	}
	if params.SampleSize < 8 || params.SampleSize > 32 {
		return fmt.Errorf("mp4: unsupported ALAC sample size %d", params.SampleSize)
	}
	if params.Channels == 0 || params.Channels > 8 {
		return fmt.Errorf("mp4: unsupported ALAC channel count %d", params.Channels)
	}
	if params.RiceLimit > 32 {
		return fmt.Errorf("mp4: invalid ALAC rice limit %d", params.RiceLimit)
	}

	return nil
}

// Params returns the [ALACParams] this decoder was configured with.
func (d *ALACDecoder) Params() ALACParams {
	return d.params
}

// DecodePacket decodes one complete ALAC access unit into sign-extended int32
// PCM channel slices (one slice per channel, each of length sampleCount).
//
// Once all audio is complete, playback tolerates a missing or overwritten
// END slot. Use [ALACDecoder.DecodeAndInspectPacket] or [InspectALACPacket]
// to check the terminator as well.
//
// The returned channel slices alias internal decoder buffers and are
// overwritten on the next decode call.
func (d *ALACDecoder) DecodePacket(packet []byte) (channels [][]int32, sampleCount int, err error) {
	if len(packet) == 0 {
		return nil, 0, errors.New("mp4: empty ALAC packet")
	}

	br := fastALACBitReader{buf: packet, totalBits: len(packet) * 8}
	n, _, err := br.readPacket(&d.params, d, d.out, false)
	if err != nil {
		return nil, 0, err
	}
	for ch := range d.views {
		d.views[ch] = d.out[ch][:n]
	}
	return d.views, n, nil
}

// DecodeAndInspectPacket decodes one complete ALAC access unit into
// sign-extended int32 PCM channel slices while simultaneously classifying its
// bitstream terminator and escape-frame tail health in a single pass with zero
// allocations.
//
// The returned [ALACPacketInspection] matches [InspectALACPacket](packet, d.Params())
// bit-for-bit. When decoding fails, err is non-nil and inspection.Valid() is
// false. The returned channel slices alias internal decoder buffers and are
// overwritten on the next decode call.
func (d *ALACDecoder) DecodeAndInspectPacket(packet []byte) (channels [][]int32, sampleCount int, inspection ALACPacketInspection, err error) {
	n, st, err := d.decodeAndInspectInto(packet, d.out)
	if err != nil {
		return nil, 0, st, err
	}
	for ch := range d.views {
		d.views[ch] = d.out[ch][:n]
	}
	return d.views, n, st, nil
}

func (d *ALACDecoder) decodeAndInspectInto(packet []byte, dst [][]int32) (int, ALACPacketInspection, error) {
	if len(packet) == 0 {
		return 0, ALACPacketInspection{BodyEndBit: -1, TrailingPadBits: -1}, errors.New("mp4: empty ALAC packet")
	}

	br := fastALACBitReader{buf: packet, totalBits: len(packet) * 8}
	n, isEscape, err := br.readPacket(&d.params, d, dst, false)
	if err != nil {
		return 0, ALACPacketInspection{BodyEndBit: -1, TrailingPadBits: -1}, err
	}
	return n, inspectALACTail(packet, br.pos, isEscape), nil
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

func readALACVerbatim(br *fastALACBitReader, dst [][]int32, sampleBits, totalSamples int) error {
	extSampleShift := uint(32 - sampleBits)
	out0 := dst[0][:totalSamples]
	if len(dst) == 1 {
		for i := 0; i < totalSamples; i++ {
			v, err := br.read(sampleBits)
			if err != nil {
				return err
			}
			out0[i] = (int32(v) << extSampleShift) >> extSampleShift
		}
		return nil
	}
	out1 := dst[1][:totalSamples]
	for i := 0; i < totalSamples; i++ {
		lv, err := br.read(sampleBits)
		if err != nil {
			return err
		}
		rv, err := br.read(sampleBits)
		if err != nil {
			return err
		}
		out0[i] = (int32(lv) << extSampleShift) >> extSampleShift
		out1[i] = (int32(rv) << extSampleShift) >> extSampleShift
	}
	return nil
}

// A short destination requests only the prefix used for concealment.
func (d *ALACDecoder) decodeElement(br *fastALACBitReader, h *alacElement, dst [][]int32) error {
	elemCh, sampleBits := h.channels, int(d.params.SampleSize)
	totalSamples := min(h.samples, len(dst[0]))
	if h.escape {
		return readALACVerbatim(br, dst, sampleBits, totalSamples)
	}
	extSampleShift := uint(32 - sampleBits)
	extraBits, mixBits, mixRes := h.extraBits, h.mixBits, h.mixRes
	var extraStartBit int
	var fusedExtra8 bool
	if extraBits > 0 {
		if extraBits == 8 {
			needBits := h.samples * elemCh * 8
			if br.pos+needBits > br.totalBits {
				return errALACBitEOF
			}
			extraStartBit = br.pos
			br.pos += needBits
			fusedExtra8 = true
		} else {
			if err := readALACExtraBits(br, elemCh, extraBits, totalSamples, d.extra[0][:totalSamples], d.extra[1][:totalSamples]); err != nil {
				return err
			}
			if err := br.skip((h.samples - totalSamples) * elemCh * extraBits); err != nil {
				return err
			}
		}
	}

	for ch := 0; ch < elemCh; ch++ {
		p := &h.pred[ch]
		// When recovering a stereo prefix, locate the second channel with
		// the scanner instead of allocating the entire first residual stream.
		var nextChannel int
		if ch+1 < elemCh && totalSamples < h.samples {
			end, err := skipALACRiceFast(br, h.samples, h.bps, p.riceMult, &d.params)
			if err != nil {
				return err
			}
			nextChannel = end
		}
		resBuf := d.res[ch][:totalSamples]
		if err := decodeALACRiceInto(br, resBuf, h.samples, h.bps, p.riceMult, &d.params); err != nil {
			return err
		}
		if nextChannel != 0 {
			br.pos = nextChannel
		}
		if p.delta {
			alacLPCPredictDelta(resBuf, resBuf, h.bps)
		}
	}
	if elemCh == 2 {
		alacLPCPredictStereoInto(
			d.pred[0][:totalSamples], d.pred[1][:totalSamples],
			d.res[0][:totalSamples], d.res[1][:totalSamples],
			d.coefs[0][:h.pred[0].order], d.coefs[1][:h.pred[1].order],
			h.pred[0].quant, h.pred[1].quant, h.bps,
		)
	} else {
		p := &h.pred[0]
		alacLPCPredictInto(d.pred[0][:totalSamples], d.res[0][:totalSamples], d.coefs[0][:p.order], p.quant, h.bps)
	}

	if elemCh == 1 {
		c0 := d.pred[0][:totalSamples]
		out0 := dst[0][:totalSamples]
		if fusedExtra8 {
			alacFinishMonoExtra8(out0, c0, br.buf, extraStartBit, extSampleShift)
		} else if extraBits > 0 {
			ex0 := d.extra[0][:totalSamples]
			_ = out0[totalSamples-1]
			_ = c0[totalSamples-1]
			_ = ex0[totalSamples-1]
			shift := uint(extraBits)
			for i := 0; i < totalSamples; i++ {
				out0[i] = (((c0[i] << shift) | int32(ex0[i])) << extSampleShift) >> extSampleShift
			}
		} else {
			alacFinishMono0(out0, c0, extSampleShift)
		}
		return nil
	}

	c0 := d.pred[0][:totalSamples]
	c1 := d.pred[1][:totalSamples]
	out0 := dst[0][:totalSamples]
	out1 := dst[1][:totalSamples]
	if fusedExtra8 {
		alacFinishStereoExtra8(out0, out1, c0, c1, br.buf, extraStartBit, mixBits, mixRes, extSampleShift)
	} else if extraBits > 0 {
		ex0 := d.extra[0][:totalSamples]
		ex1 := d.extra[1][:totalSamples]
		_ = c0[totalSamples-1]
		_ = c1[totalSamples-1]
		_ = out0[totalSamples-1]
		_ = out1[totalSamples-1]
		_ = ex0[totalSamples-1]
		_ = ex1[totalSamples-1]
		shift := uint(extraBits)
		if mixRes != 0 {
			for i := 0; i < totalSamples; i++ {
				rv := c0[i] - ((c1[i] * mixRes) >> mixBits)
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
	} else {
		alacFinishStereo0(out0, out1, c0, c1, mixBits, mixRes, extSampleShift)
	}
	return nil
}

func alacFinishMono0PureGo(out0, c0 []int32, extSampleShift uint) {
	n := len(c0)
	if n == 0 {
		return
	}
	_ = out0[n-1]
	_ = c0[n-1]
	for i := 0; i < n; i++ {
		out0[i] = (c0[i] << extSampleShift) >> extSampleShift
	}
}

func alacFinishMonoExtra8PureGo(out0, c0 []int32, buf []byte, extraStartBit int, extSampleShift uint) {
	n := len(c0)
	if n == 0 {
		return
	}
	_ = out0[n-1]
	_ = c0[n-1]
	bitOff := uint(extraStartBit & 7)
	bytePos := extraStartBit >> 3
	if bitOff == 0 {
		src := buf[bytePos : bytePos+n]
		for i := 0; i < n; i++ {
			out0[i] = (((c0[i] << 8) | int32(src[i])) << extSampleShift) >> extSampleShift
		}
		return
	}
	src := buf[bytePos : bytePos+n+1]
	rShift := 8 - bitOff
	prev := uint32(src[0])
	for i := 0; i < n; i++ {
		cur := uint32(src[i+1])
		ex := ((prev << bitOff) | (cur >> rShift)) & 0xff
		prev = cur
		out0[i] = (((c0[i] << 8) | int32(ex)) << extSampleShift) >> extSampleShift
	}
}

func alacFinishStereo0PureGo(out0, out1, c0, c1 []int32, mixBits uint, mixRes int32, extSampleShift uint) {
	n := len(c0)
	if n == 0 {
		return
	}
	_ = c0[n-1]
	_ = c1[n-1]
	_ = out0[n-1]
	_ = out1[n-1]
	if mixRes != 0 {
		for i := 0; i < n; i++ {
			rv := c0[i] - ((c1[i] * mixRes) >> mixBits)
			lv := rv + c1[i]
			out0[i] = (lv << extSampleShift) >> extSampleShift
			out1[i] = (rv << extSampleShift) >> extSampleShift
		}
	} else {
		for i := 0; i < n; i++ {
			out0[i] = (c0[i] << extSampleShift) >> extSampleShift
			out1[i] = (c1[i] << extSampleShift) >> extSampleShift
		}
	}
}

func alacFinishStereoExtra8PureGo(out0, out1, c0, c1 []int32, buf []byte, extraStartBit int, mixBits uint, mixRes int32, extSampleShift uint) {
	n := len(c0)
	if n == 0 {
		return
	}
	_ = c0[n-1]
	_ = c1[n-1]
	_ = out0[n-1]
	_ = out1[n-1]
	bitOff := uint(extraStartBit & 7)
	bytePos := extraStartBit >> 3
	if bitOff == 0 {
		src := buf[bytePos : bytePos+2*n]
		if mixRes != 0 {
			for i := 0; i < n; i++ {
				rv := c0[i] - ((c1[i] * mixRes) >> mixBits)
				lv := rv + c1[i]
				out0[i] = (((lv << 8) | int32(src[2*i])) << extSampleShift) >> extSampleShift
				out1[i] = (((rv << 8) | int32(src[2*i+1])) << extSampleShift) >> extSampleShift
			}
		} else {
			for i := 0; i < n; i++ {
				out0[i] = (((c0[i] << 8) | int32(src[2*i])) << extSampleShift) >> extSampleShift
				out1[i] = (((c1[i] << 8) | int32(src[2*i+1])) << extSampleShift) >> extSampleShift
			}
		}
		return
	}
	src := buf[bytePos : bytePos+2*n+1]
	rShift := 8 - bitOff
	prev := uint32(src[0])
	if mixRes != 0 {
		for i := 0; i < n; i++ {
			b1 := uint32(src[2*i+1])
			b2 := uint32(src[2*i+2])
			ex0 := ((prev << bitOff) | (b1 >> rShift)) & 0xff
			ex1 := ((b1 << bitOff) | (b2 >> rShift)) & 0xff
			prev = b2
			rv := c0[i] - ((c1[i] * mixRes) >> mixBits)
			lv := rv + c1[i]
			out0[i] = (((lv << 8) | int32(ex0)) << extSampleShift) >> extSampleShift
			out1[i] = (((rv << 8) | int32(ex1)) << extSampleShift) >> extSampleShift
		}
	} else {
		for i := 0; i < n; i++ {
			b1 := uint32(src[2*i+1])
			b2 := uint32(src[2*i+2])
			ex0 := ((prev << bitOff) | (b1 >> rShift)) & 0xff
			ex1 := ((b1 << bitOff) | (b2 >> rShift)) & 0xff
			prev = b2
			out0[i] = (((c0[i] << 8) | int32(ex0)) << extSampleShift) >> extSampleShift
			out1[i] = (((c1[i] << 8) | int32(ex1)) << extSampleShift) >> extSampleShift
		}
	}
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

// decodeALACRiceHotPureGo is the pure-Go fallback (and reference oracle) for
// decodeALACRiceHot. Caller guarantees signModifier == 0,
// fastBitLimit <= (len(buf)-8)*8, 1 <= limit < 32, 1 <= bps <= 32, and outPtr
// points to at least rem int32 elements.
//
//go:noinline
func decodeALACRiceHotPureGo(
	basePtr, outPtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	sh64Bps := uint(64-bps) & 63
	for rem > 0 && pos <= fastBitLimit {
		w := binary.BigEndian.Uint64((*(*[8]byte)(unsafe.Add(basePtr, uintptr(pos>>3))))[:]) << (uint(pos) & 7)

		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		decay := history - ((history * riceMult) >> 9)
		ones := bits.LeadingZeros64(^w)

		var x uint32
		if ones > 8 {
			x = uint32((w << 9) >> sh64Bps)
			pos += 9 + bps
		} else {
			prefix := ones + 1
			// Also exact for k == 1: suffix is 0 or 1 so suffix > 1 is false,
			// x = (ones<<1)-ones = ones, and pos += prefix + 1 - 1 = prefix.
			suffix := uint32((w << (uint(prefix) & 63)) >> (uint(64-k) & 63))
			x = (uint32(ones) << (uint(k) & 31)) - uint32(ones)
			if suffix > 1 {
				x += suffix - 1
				pos += prefix + k
			} else {
				pos += prefix + k - 1
			}
		}

		*(*int32)(outPtr) = int32(x>>1) ^ -int32(x&1)

		if x > 0xffff {
			history = 0xffff
		} else {
			history = decay + x*riceMult
		}
		if history < 128 && rem > 1 {
			return pos, rem, history, true
		}
		rem--
		if rem > 0 {
			outPtr = unsafe.Add(outPtr, 4)
		}
	}
	return pos, rem, history, false
}

// A requested prefix can end within a run. Validate against the full
// channel length while only materializing the samples requested by out.
func decodeALACRiceInto(br *fastALACBitReader, out []int32, frameSamples, bps int, riceMult uint32, params *ALACParams) error {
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

	i := 0
	// Hot path: guaranteed >= 57 valid bits ahead (pos <= fastBitLimit),
	// covering normal Rice samples (<= 9+31=40 bits) and escape samples
	// (9+bps <= 41 bits) from a single in-bounds uint64 load.
	if fastBitLimit >= 0 && limit >= 1 && limit < 32 && bps >= 1 && bps <= 32 {
		basePtr := unsafe.Pointer(unsafe.SliceData(buf))
		outBase := unsafe.Pointer(unsafe.SliceData(out))
		for i < totalSamples && pos >= 0 && pos <= fastBitLimit {
			var zeroRun bool
			if signModifier != 0 {
				// Peel the single sample with signModifier == 1 immediately
				// following a zero-run so decodeALACRiceHot never carries it
				// and legacy FFmpeg 0xffff clamp detection remains exact.
				k := bits.Len32((history>>9)+3) - 1
				if k > limit {
					k = limit
				}
				x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps, limit)
				if err != nil {
					br.pos = pos
					return err
				}
				pos = nextPos
				clamp := br.rice.clamp(x, signModifier, buf, params)
				x += signModifier
				history = alacRiceHistory(history, x, riceMult, clamp)
				signModifier = 0
				out[i] = int32(x>>1) ^ -int32(x&1)
				zeroRun = history < 128 && i+1 < totalSamples
				if !zeroRun {
					i++
					continue
				}
			} else {
				var rem int
				pos, rem, history, zeroRun = decodeALACRiceHot(
					basePtr, unsafe.Add(outBase, uintptr(i)*4),
					pos, fastBitLimit, totalSamples-i, bps, limit,
					history, riceMult,
				)
				i = totalSamples - rem
				if !zeroRun {
					break
				}
			}
			// Zero-run handling (history < 128 && i+1 < totalSamples).
			run, next, modifier, err := decodeALACRun(buf, pos, totalBits, history, limit, frameSamples-i-1)
			if err != nil {
				br.pos = pos
				return err
			}
			pos, signModifier = next, modifier
			clear(out[i+1 : min(i+1+run, totalSamples)])
			i += run
			history = 0
			i++
		}
	}

	// Tail path: near the end of the packet (or non-standard limit/bps),
	// use exact bounds-checked reader.
	for i < totalSamples {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps, limit)
		if err != nil {
			br.pos = pos
			return err
		}
		pos = nextPos
		clamp := br.rice.clamp(x, signModifier, buf, params)
		x += signModifier
		history = alacRiceHistory(history, x, riceMult, clamp)
		signModifier = 0
		out[i] = int32(x>>1) ^ -int32(x&1)

		if history < 128 && i+1 < totalSamples {
			run, next, modifier, err := decodeALACRun(buf, pos, totalBits, history, limit, frameSamples-i-1)
			if err != nil {
				br.pos = pos
				return err
			}
			pos, signModifier = next, modifier
			clear(out[i+1 : min(i+1+run, totalSamples)])
			i += run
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

	// SIMD fast path for Apple Music / FFmpeg orders 4, 6, 8, 10, 12.
	// Guarded by bps <= 31 (no -2^31 difference), bps - lpcQuant <= 24
	// (monotonic exclusive-prefix-sum early-stop equivalence), and
	// bps + lpcQuant <= 32 (exact pre-shift folding of (d+e)<<qShift before
	// quantize + sign-extend, always satisfied for 16-bit & 24-bit ALAC with
	// bps <= 17 and lpcQuant <= 15).
	if bps >= 1 && bps <= 31 && lpcQuant >= 1 && lpcQuant <= 15 && bps-lpcQuant <= 24 && bps+lpcQuant <= 32 {
		if alacLPCPredictSIMD(out, errBuf, coefs, uint32(lpcQuant), uint32(extShift)) {
			return
		}
	}

	alacLPCPredictBodyPureGo(out, errBuf, coefs, lpcQuant, extShift)
}

func alacLPCPredictStereoInto(
	out0, out1, err0, err1 []int32,
	coef0, coef1 []int16,
	q0, q1, bps int,
) {
	n := len(err0)
	order := len(coef0)
	if n > order+1 && order == len(coef1) && order == 6 &&
		bps >= 1 && bps <= 31 &&
		q0 >= 1 && q0 <= 15 && bps-q0 <= 24 && bps+q0 <= 32 &&
		q1 >= 1 && q1 <= 15 && bps-q1 <= 24 && bps+q1 <= 32 {
		extShift := uint(32 - bps)
		_ = out0[n-1]
		_ = out1[n-1]
		_ = err0[n-1]
		_ = err1[n-1]
		out0[0] = (err0[0] << extShift) >> extShift
		out1[0] = (err1[0] << extShift) >> extShift
		for i := 1; i <= order; i++ {
			out0[i] = ((out0[i-1] + err0[i]) << extShift) >> extShift
			out1[i] = ((out1[i-1] + err1[i]) << extShift) >> extShift
		}
		if alacLPCPredictStereoSIMD(out0, out1, err0, err1, coef0, coef1, uint32(q0), uint32(q1), uint32(extShift)) {
			return
		}
		if !alacLPCPredictSIMD(out0, err0, coef0, uint32(q0), uint32(extShift)) {
			alacLPCPredictBodyPureGo(out0, err0, coef0, q0, extShift)
		}
		if !alacLPCPredictSIMD(out1, err1, coef1, uint32(q1), uint32(extShift)) {
			alacLPCPredictBodyPureGo(out1, err1, coef1, q1, extShift)
		}
		return
	}
	alacLPCPredictInto(out0, err0, coef0, q0, bps)
	alacLPCPredictInto(out1, err1, coef1, q1, bps)
}

// alacLPCPredictPureGo is the full pure-Go reference implementation of
// alacLPCPredictInto, used both as fallback and as bit-exact test oracle.
func alacLPCPredictPureGo(out, errBuf []int32, coefs []int16, lpcQuant, bps int) {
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
	alacLPCPredictBodyPureGo(out, errBuf, coefs, lpcQuant, extShift)
}

func alacLPCPredictBodyPureGo(out, errBuf []int32, coefs []int16, lpcQuant int, extShift uint) {
	n := len(errBuf)
	order := len(coefs)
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
