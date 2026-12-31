//go:build (!amd64 && !arm64) || purego

package mp4

import "unsafe"

func decodeALACRiceHot(
	basePtr, outPtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	return decodeALACRiceHotPureGo(basePtr, outPtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
}

func alacLPCPredictSIMD(out, errBuf []int32, coefs []int16, qShift, extShift uint32) bool {
	return false
}
