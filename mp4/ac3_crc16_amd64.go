//go:build amd64 && !purego

package mp4

var (
	ac3CRC16UsePCLMUL  bool
	ac3CRC16UseVPCLMUL bool
)

func init() {
	maxLeaf, _, _, _ := alacCPUID(0, 0)
	if maxLeaf < 1 {
		return
	}
	_, _, ecx1, _ := alacCPUID(1, 0)
	pclmulqdq := ecx1&(1<<1) != 0
	ssse3 := ecx1&(1<<9) != 0
	osxsave := ecx1&(1<<27) != 0
	avx := ecx1&(1<<28) != 0
	ac3CRC16UsePCLMUL = pclmulqdq && ssse3
	if !osxsave || !avx || maxLeaf < 7 {
		return
	}
	xcr0, _ := ac3XGETBV(0)
	// Require OS saving of XMM (bit 1), YMM (bit 2), opmask (bit 5),
	// ZMM_Hi256 (bit 6), and Hi16_ZMM (bit 7).
	if xcr0&0xe6 != 0xe6 {
		return
	}
	_, ebx7, ecx7, _ := alacCPUID(7, 0)
	avx2 := ebx7&(1<<5) != 0
	avx512f := ebx7&(1<<16) != 0
	avx512bw := ebx7&(1<<30) != 0
	avx512vl := ebx7&(1<<31) != 0
	vpclmulqdq := ecx7&(1<<10) != 0
	ac3CRC16UseVPCLMUL = avx2 && avx512f && avx512bw && avx512vl && vpclmulqdq
}

//go:noescape
func ac3XGETBV(ecxArg uint32) (eax, edx uint32)

// Precondition: len(data) >= 16.
//
//go:noescape
func ac3CRC16PCLMUL(data []byte) uint16

// Precondition: len(data) >= 64.
//
//go:noescape
func ac3CRC16VPCLMUL(data []byte) uint16

func ac3CRC16(data []byte) uint16 {
	n := len(data)
	if n >= 16 {
		if n >= 256 && ac3CRC16UseVPCLMUL {
			return ac3CRC16VPCLMUL(data)
		}
		if ac3CRC16UsePCLMUL {
			return ac3CRC16PCLMUL(data)
		}
	}
	return ac3CRC16Generic(data)
}
