//go:build (!amd64 && !arm64) || purego

package aescbc

func cbcDecryptBlocks(s *DecryptSchedule, iv *[IVSize]byte, data []byte, blocks int) {
	cbcDecryptBlocksGeneric(s, iv, data, blocks)
}

func cbcDecryptStride1(s *DecryptSchedule, iv *[IVSize]byte, data []byte, count, stride int) {
	cbcDecryptStride1Generic(s, iv, data, count, stride)
}

func cbcDecryptStride2(s *DecryptSchedule, chainIV *[IVSize]byte, data []byte, steps, stride int) {
	cbcDecryptStride2Generic(s, chainIV, data, steps, stride)
}
