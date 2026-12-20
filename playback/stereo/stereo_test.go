package stereo

import "testing"

func TestSlotForSignal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		quality, codec string
		rate, bitRate  int
		want           string
	}{
		{"lossless", "alac", 96000, 0, HiRes},
		{"hires", "alac", 48000, 0, Lossless},
		{"", "flac", 44100, 0, Lossless},
		{"atmos-binaural", "aac", 0, 64000, AtmosBinaural},
		{"atmos-downmix", "aac", 0, 256000, AtmosDownmix},
		{"atmos-ec3", "ec3", 48000, 768000, AtmosEC3},
		{"", "ec3", 48000, 768000, AtmosEC3},
		{"", "ec-3", 48000, 768000, AtmosEC3},
		{"efficient", "aac", 0, 70000, Efficient},
		{"high", "aac", 0, 64000, High},
		{"", "aac", 0, 64000, Efficient},
		{"", "aac", 0, 0, High},
		{"", "", 0, 0, ""},
	} {
		if got := SlotForSignal(tc.quality, tc.codec, tc.rate, tc.bitRate); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}
