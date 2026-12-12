package mp4

import "testing"

func TestPCMWindowUsesMediaClockAndRejectsAmbiguousLengths(t *testing.T) {
	hdr := PlaybackHeader{AudioStreamInfo: AudioStreamInfo{Codec: "mp4a"}, Timescale: 24000, Priming: 1024, Padding: 16, OriginalSamples: 24000}
	for _, tc := range []struct {
		edit           bool
		decoded, start int64
		ok             bool
	}{
		{false, 50080, 2048, true},
		{true, 48032, 0, true},
		{true, 50080, 0, false},
		{false, 48000, 0, false},
		{false, -1, 0, false},
		{false, 50081, 0, false},
	} {
		hdr.HasEditList = tc.edit
		start, length, ok := hdr.PCMWindow(48000, tc.decoded)
		if ok != tc.ok || start != tc.start || ok && length != 48000 {
			t.Errorf("%+v: got %d/%d %v", tc, start, length, ok)
		}
	}
}
