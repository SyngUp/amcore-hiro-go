//go:build arm64 && !purego

package mp4

import "unsafe"

//go:noescape
func decodeALACRiceHotAsm(
	basePtr, outPtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool)

func decodeALACRiceHot(
	basePtr, outPtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	return decodeALACRiceHotAsm(basePtr, outPtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
}

//go:noescape
func alacLPCPredict4Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)

//go:noescape
func alacLPCPredict5Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)

//go:noescape
func alacLPCPredict6Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)

//go:noescape
func alacLPCPredict8Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)

//go:noescape
func alacLPCPredict10Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)

//go:noescape
func alacLPCPredict12Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)

func alacCoefsSafeInt32(coefs []int16, iters int) bool {
	if iters > 32767 {
		return false
	}
	lim := int32(32767 - iters)
	for _, c := range coefs {
		v := int32(c)
		if v < 0 {
			v = -v
		}
		if v > lim {
			return false
		}
	}
	return true
}

func alacLPCPredictSIMD(out, errBuf []int32, coefs []int16, qShift, extShift uint32) bool {
	order := len(coefs)
	n := len(errBuf)
	if !alacCoefsSafeInt32(coefs, n-order-1) {
		return false
	}
	outPtr := unsafe.Pointer(unsafe.SliceData(out))
	errPtr := unsafe.Pointer(unsafe.SliceData(errBuf))
	coefPtr := unsafe.Pointer(unsafe.SliceData(coefs))
	switch order {
	case 4:
		alacLPCPredict4Asm(outPtr, errPtr, coefPtr, n, qShift, extShift)
		return true
	case 5:
		alacLPCPredict5Asm(outPtr, errPtr, coefPtr, n, qShift, extShift)
		return true
	case 6:
		alacLPCPredict6Asm(outPtr, errPtr, coefPtr, n, qShift, extShift)
		return true
	case 8:
		alacLPCPredict8Asm(outPtr, errPtr, coefPtr, n, qShift, extShift)
		return true
	case 10:
		alacLPCPredict10Asm(outPtr, errPtr, coefPtr, n, qShift, extShift)
		return true
	case 12:
		alacLPCPredict12Asm(outPtr, errPtr, coefPtr, n, qShift, extShift)
		return true
	}
	return false
}

func alacLPCPredictStereoSIMD(
	out0, out1, err0, err1 []int32,
	coef0, coef1 []int16,
	q0, q1, extShift uint32,
) bool {
	return false
}

//go:noescape
func alacFinishMono0NEON(out0, c0 unsafe.Pointer, n int, extShift uint32)

//go:noescape
func alacFinishMonoExtra8NEON(out0, c0, extraSrc unsafe.Pointer, n int, bitOff, extShift uint32)

//go:noescape
func alacFinishStereo0NEON(out0, out1, c0, c1 unsafe.Pointer, n int, mixBits, extShift uint32, mixRes int32)

//go:noescape
func alacFinishStereoExtra8NEON(
	out0, out1, c0, c1, extraSrc unsafe.Pointer,
	n int,
	bitOff, mixBits, extShift uint32,
	mixRes int32,
)

func alacFinishMono0(out0, c0 []int32, extSampleShift uint) {
	n := len(c0)
	if n >= 8 {
		bulk := n &^ 7
		alacFinishMono0NEON(
			unsafe.Pointer(unsafe.SliceData(out0)),
			unsafe.Pointer(unsafe.SliceData(c0)),
			bulk, uint32(extSampleShift),
		)
		if bulk < n {
			alacFinishMono0PureGo(out0[bulk:], c0[bulk:], extSampleShift)
		}
		return
	}
	alacFinishMono0PureGo(out0, c0, extSampleShift)
}

func alacFinishMonoExtra8(out0, c0 []int32, buf []byte, extraStartBit int, extSampleShift uint) {
	n := len(c0)
	if n >= 8 {
		bulk := n &^ 7
		bitOff := uint(extraStartBit & 7)
		bytePos := extraStartBit >> 3
		needBytes := bulk
		if bitOff != 0 {
			needBytes++
		}
		if bytePos >= 0 && bytePos+needBytes <= len(buf) {
			alacFinishMonoExtra8NEON(
				unsafe.Pointer(unsafe.SliceData(out0)),
				unsafe.Pointer(unsafe.SliceData(c0)),
				unsafe.Pointer(&buf[bytePos]),
				bulk, uint32(bitOff), uint32(extSampleShift),
			)
			if bulk < n {
				alacFinishMonoExtra8PureGo(out0[bulk:], c0[bulk:], buf, extraStartBit+bulk*8, extSampleShift)
			}
			return
		}
	}
	alacFinishMonoExtra8PureGo(out0, c0, buf, extraStartBit, extSampleShift)
}

func alacFinishStereo0(out0, out1, c0, c1 []int32, mixBits uint, mixRes int32, extSampleShift uint) {
	n := len(c0)
	if n >= 8 {
		bulk := n &^ 7
		alacFinishStereo0NEON(
			unsafe.Pointer(unsafe.SliceData(out0)),
			unsafe.Pointer(unsafe.SliceData(out1)),
			unsafe.Pointer(unsafe.SliceData(c0)),
			unsafe.Pointer(unsafe.SliceData(c1)),
			bulk, uint32(mixBits), uint32(extSampleShift), mixRes,
		)
		if bulk < n {
			alacFinishStereo0PureGo(out0[bulk:], out1[bulk:], c0[bulk:], c1[bulk:], mixBits, mixRes, extSampleShift)
		}
		return
	}
	alacFinishStereo0PureGo(out0, out1, c0, c1, mixBits, mixRes, extSampleShift)
}

func alacFinishStereoExtra8(out0, out1, c0, c1 []int32, buf []byte, extraStartBit int, mixBits uint, mixRes int32, extSampleShift uint) {
	n := len(c0)
	if n >= 8 {
		bulk := n &^ 7
		bitOff := uint(extraStartBit & 7)
		bytePos := extraStartBit >> 3
		needBytes := 2 * bulk
		if bitOff != 0 {
			needBytes++
		}
		if bytePos >= 0 && bytePos+needBytes <= len(buf) {
			alacFinishStereoExtra8NEON(
				unsafe.Pointer(unsafe.SliceData(out0)),
				unsafe.Pointer(unsafe.SliceData(out1)),
				unsafe.Pointer(unsafe.SliceData(c0)),
				unsafe.Pointer(unsafe.SliceData(c1)),
				unsafe.Pointer(&buf[bytePos]),
				bulk, uint32(bitOff), uint32(mixBits), uint32(extSampleShift), mixRes,
			)
			if bulk < n {
				alacFinishStereoExtra8PureGo(out0[bulk:], out1[bulk:], c0[bulk:], c1[bulk:], buf, extraStartBit+bulk*16, mixBits, mixRes, extSampleShift)
			}
			return
		}
	}
	alacFinishStereoExtra8PureGo(out0, out1, c0, c1, buf, extraStartBit, mixBits, mixRes, extSampleShift)
}
