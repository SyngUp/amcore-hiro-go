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
