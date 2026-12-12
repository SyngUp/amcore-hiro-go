//go:build arm64 && !purego

package mp4

import "testing"

func TestAC3CRC16ARM64PMULL(t *testing.T) {
	t.Parallel()
	if !ac3CRC16UsePMULL {
		t.Skip("CPU lacks ARM64 PMULL")
	}
	assertAC3CRC16MatchesRef(t, "ac3CRC16PMULL", ac3CRC16PMULL, 16)
}
