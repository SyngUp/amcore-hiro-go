//go:build amd64 && !purego

package mp4

import "unsafe"

var (
	hasALACDecAVX  bool
	hasALACDecAVX2 bool
)

func init() {
	maxLeaf, _, _, _ := alacCPUID(0, 0)
	if maxLeaf < 1 {
		return
	}
	_, _, ecx1, _ := alacCPUID(1, 0)
	sse41 := ecx1&(1<<19) != 0
	osxsave := ecx1&(1<<27) != 0
	avx := ecx1&(1<<28) != 0
	if !sse41 || !osxsave || !avx {
		return
	}
	xcr0, _ := alacXGETBV(0)
	if xcr0&0x6 != 0x6 {
		return
	}
	hasALACDecAVX = true
	if maxLeaf < 7 {
		return
	}
	_, ebx7, _, _ := alacCPUID(7, 0)
	hasALACDecAVX2 = ebx7&(1<<5) != 0
}

//go:noescape
func alacXGETBV(ecxArg uint32) (eax, edx uint32)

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
	if hasALACRiceAsm {
		return decodeALACRiceHotAsm(basePtr, outPtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
	}
	return decodeALACRiceHotPureGo(basePtr, outPtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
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

//go:noescape
func alacLPCPredictStereo6AVX2(
	out0, out1, err0, err1, coef0, coef1 unsafe.Pointer,
	n int,
	q0, q1, extShift uint32,
)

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
	if !hasALACDecAVX2 || !hasALACRiceBMI2 {
		return false
	}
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
	if !hasALACDecAVX2 || !hasALACRiceBMI2 {
		return false
	}
	order := len(coef0)
	if order != 6 || len(coef1) != 6 {
		return false
	}
	n := len(err0)
	iters := n - order - 1
	if !alacCoefsSafeInt32(coef0, iters) || !alacCoefsSafeInt32(coef1, iters) {
		return false
	}
	alacLPCPredictStereo6AVX2(
		unsafe.Pointer(unsafe.SliceData(out0)),
		unsafe.Pointer(unsafe.SliceData(out1)),
		unsafe.Pointer(unsafe.SliceData(err0)),
		unsafe.Pointer(unsafe.SliceData(err1)),
		unsafe.Pointer(unsafe.SliceData(coef0)),
		unsafe.Pointer(unsafe.SliceData(coef1)),
		n, q0, q1, extShift,
	)
	return true
}

//go:noescape
func alacFinishMono0AVX2(out0, c0 unsafe.Pointer, n int, extShift uint32)

//go:noescape
func alacFinishMonoExtra8AVX2(out0, c0, extraSrc unsafe.Pointer, n int, bitOff, extShift uint32)

//go:noescape
func alacFinishStereo0AVX2(out0, out1, c0, c1 unsafe.Pointer, n int, mixBits, extShift uint32, mixRes int32)

//go:noescape
func alacFinishStereoExtra8AVX2(
	out0, out1, c0, c1, extraSrc unsafe.Pointer,
	n int,
	bitOff, mixBits, extShift uint32,
	mixRes int32,
)

func alacFinishMono0(out0, c0 []int32, extSampleShift uint) {
	n := len(c0)
	if hasALACDecAVX2 && n >= 8 {
		bulk := n &^ 7
		alacFinishMono0AVX2(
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
	if hasALACDecAVX2 && hasALACRiceBMI2 && n >= 8 {
		bulk := n &^ 7
		bitOff := uint(extraStartBit & 7)
		bytePos := extraStartBit >> 3
		needBytes := bulk
		if bitOff != 0 {
			needBytes++
		}
		if bytePos >= 0 && bytePos+needBytes <= len(buf) {
			alacFinishMonoExtra8AVX2(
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
	if hasALACDecAVX2 && n >= 8 {
		bulk := n &^ 7
		alacFinishStereo0AVX2(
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
	if hasALACDecAVX2 && hasALACRiceBMI2 && n >= 8 {
		bulk := n &^ 7
		bitOff := uint(extraStartBit & 7)
		bytePos := extraStartBit >> 3
		needBytes := 2 * bulk
		if bitOff != 0 {
			needBytes++
		}
		if bytePos >= 0 && bytePos+needBytes <= len(buf) {
			alacFinishStereoExtra8AVX2(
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
