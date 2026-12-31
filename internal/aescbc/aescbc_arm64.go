//go:build arm64 && !purego

package aescbc

import (
	"encoding/binary"
	"os"
	"runtime"
)

var hasARM64AES bool

func init() {
	switch runtime.GOOS {
	case "darwin":
		// All Apple Silicon arm64 CPUs implement ARMv8 AES crypto extensions.
		hasARM64AES = true
	case "linux":
		hasARM64AES = detectLinuxARM64AES()
	}
}

func detectLinuxARM64AES() bool {
	// Parse AT_HWCAP (tag 16) from /proc/self/auxv without external deps.
	// Bit 3 (1 << 3) is HWCAP_AES on linux/arm64.
	const (
		atNull  = 0
		atHWCap = 16
		hwcapAE = 1 << 3
	)
	raw, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return false
	}
	for i := 0; i+16 <= len(raw); i += 16 {
		tag := binary.LittleEndian.Uint64(raw[i : i+8])
		val := binary.LittleEndian.Uint64(raw[i+8 : i+16])
		if tag == atNull {
			break
		}
		if tag == atHWCap {
			return val&hwcapAE != 0
		}
	}
	return false
}

//go:noescape
func cbcDecryptARM64Asm(decRK *[11][16]byte, iv *[16]byte, data *byte, blocks int)

//go:noescape
func cbcDecryptStride1ARM64Asm(decRK *[11][16]byte, iv *[16]byte, data *byte, count, stride int)

//go:noescape
func cbcDecryptStride2ARM64Asm(decRK *[11][16]byte, chainIV *[16]byte, data *byte, steps, stride int)

func cbcDecryptBlocks(s *DecryptSchedule, iv *[IVSize]byte, data []byte, blocks int) {
	if blocks <= 0 {
		return
	}
	if hasARM64AES {
		cbcDecryptARM64Asm(&s.decRK, iv, &data[0], blocks)
		return
	}
	cbcDecryptBlocksGeneric(s, iv, data, blocks)
}

func cbcDecryptStride1(s *DecryptSchedule, iv *[IVSize]byte, data []byte, count, stride int) {
	if count <= 0 {
		return
	}
	if hasARM64AES {
		cbcDecryptStride1ARM64Asm(&s.decRK, iv, &data[0], count, stride)
		return
	}
	cbcDecryptStride1Generic(s, iv, data, count, stride)
}

func cbcDecryptStride2(s *DecryptSchedule, chainIV *[IVSize]byte, data []byte, steps, stride int) {
	if steps <= 0 {
		return
	}
	if hasARM64AES {
		cbcDecryptStride2ARM64Asm(&s.decRK, chainIV, &data[0], steps, stride)
		return
	}
	cbcDecryptStride2Generic(s, chainIV, data, steps, stride)
}
