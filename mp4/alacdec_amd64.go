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
	if !hasALACDecAVX || !hasALACRiceBMI2 {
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
