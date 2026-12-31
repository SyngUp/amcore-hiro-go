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

func alacLPCPredictStereoSIMD(
	out0, out1, err0, err1 []int32,
	coef0, coef1 []int16,
	q0, q1, extShift uint32,
) bool {
	return false
}

func alacFinishMono0(out0, c0 []int32, extSampleShift uint) {
	alacFinishMono0PureGo(out0, c0, extSampleShift)
}

func alacFinishMonoExtra8(out0, c0 []int32, buf []byte, extraStartBit int, extSampleShift uint) {
	alacFinishMonoExtra8PureGo(out0, c0, buf, extraStartBit, extSampleShift)
}

func alacFinishStereo0(out0, out1, c0, c1 []int32, mixBits uint, mixRes int32, extSampleShift uint) {
	alacFinishStereo0PureGo(out0, out1, c0, c1, mixBits, mixRes, extSampleShift)
}

func alacFinishStereoExtra8(out0, out1, c0, c1 []int32, buf []byte, extraStartBit int, mixBits uint, mixRes int32, extSampleShift uint) {
	alacFinishStereoExtra8PureGo(out0, out1, c0, c1, buf, extraStartBit, mixBits, mixRes, extSampleShift)
}
