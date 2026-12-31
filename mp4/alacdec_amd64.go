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
