//go:build arm64 && !purego

package mp4

import (
	"encoding/binary"
	"os"
	"runtime"
)

var ac3CRC16UsePMULL bool

func init() {
	switch runtime.GOOS {
	case "darwin":
		// All Apple Silicon arm64 CPUs implement ARMv8 PMULL crypto extensions.
		ac3CRC16UsePMULL = true
	case "linux":
		ac3CRC16UsePMULL = detectLinuxARM64PMULL()
	}
}

func detectLinuxARM64PMULL() bool {
	// Parse AT_HWCAP (tag 16) from /proc/self/auxv without external deps.
	// Bit 4 (1 << 4) is HWCAP_PMULL on linux/arm64.
	const (
		atNull     = 0
		atHWCap    = 16
		hwcapPMULL = 1 << 4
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
			return val&hwcapPMULL != 0
		}
	}
	return false
}

// Precondition: len(data) >= 16.
//
//go:noescape
func ac3CRC16PMULL(data []byte) uint16

func ac3CRC16(data []byte) uint16 {
	if len(data) >= 16 && ac3CRC16UsePMULL {
		return ac3CRC16PMULL(data)
	}
	return ac3CRC16Generic(data)
}
