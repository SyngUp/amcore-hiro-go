//go:build linux && (amd64 || arm64)

package audio

import (
	"slices"
	"testing"
)

func TestPulseSpeakerPositions(t *testing.T) {
	for layout, want := range map[speakerLayout][]int32{
		layout51:  {1, 2, 3, 7, 10, 11},
		layout71:  {1, 2, 3, 7, 5, 6, 10, 11},
		layout512: {1, 2, 3, 7, 10, 11, 45, 46},
		layout714: {1, 2, 3, 7, 5, 6, 10, 11, 45, 46, 48, 49},
	} {
		m := pulseChannelMap(layout)
		if !slices.Equal(m.positions[:m.channels], want) || m.mask() != uint32(layout) {
			t.Fatalf("layout %x -> %+v", layout, m)
		}
	}
}
