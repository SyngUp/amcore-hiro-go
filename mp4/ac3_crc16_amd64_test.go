//go:build amd64 && !purego

package mp4

import "testing"

func TestAC3CRC16AMD64Paths(t *testing.T) {
	t.Parallel()
	t.Run("pclmul", func(t *testing.T) {
		t.Parallel()
		if !ac3CRC16UsePCLMUL {
			t.Skip("CPU lacks PCLMULQDQ+SSSE3")
		}
		assertAC3CRC16MatchesRef(t, "ac3CRC16PCLMUL", ac3CRC16PCLMUL, 16)
	})
	t.Run("vpclmul", func(t *testing.T) {
		t.Parallel()
		if !ac3CRC16UseVPCLMUL {
			t.Skip("CPU lacks AVX-512 VPCLMULQDQ+BW+VL")
		}
		assertAC3CRC16MatchesRef(t, "ac3CRC16VPCLMUL", ac3CRC16VPCLMUL, 64)
	})
}
