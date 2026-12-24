//go:build darwin

package audio

import (
	"math"
	"testing"
	"unsafe"
)

func TestExtractTapMonoFloat32DuplexAndLayouts(t *testing.T) {
	t.Parallel()

	// Duplex output sub-device puts mic input in buf[0] and process tap in buf[1].
	micNoise := []float32{-0.9, 0.8, -0.7, 0.6}
	tapMono := []float32{0.25, 0.5, -0.25, -0.5}
	bufs := []caTapAudioBuffer{
		{numberChannels: 1, dataByteSize: uint32(len(micNoise) * 4), data: unsafe.Pointer(&micNoise[0])},
		{numberChannels: 1, dataByteSize: uint32(len(tapMono) * 4), data: unsafe.Pointer(&tapMono[0])},
	}
	asbdMono := audioStreamBasicDescription{
		sampleRate:       48000,
		formatID:         kAudioFormatLinearPCM,
		formatFlags:      caTapFormatFlagIsFloat,
		channelsPerFrame: 1,
		bitsPerChannel:   32,
	}
	got := extractTapMonoFloat32(bufs, asbdMono, 1)
	if len(got) != len(tapMono) {
		t.Fatalf("duplex skip len=%d, want %d", len(got), len(tapMono))
	}
	for i := range tapMono {
		if math.Abs(float64(got[i]-tapMono[i])) > 1e-6 {
			t.Fatalf("duplex sample[%d]=%v, want %v", i, got[i], tapMono[i])
		}
	}

	// Single interleaved stereo buffer must still downmix even if ASBD sets
	// non-interleaved flag.
	stereoInterleaved := []float32{0.2, 0.6, -0.4, 0.0, 0.8, -0.2}
	stereoBufs := []caTapAudioBuffer{
		{numberChannels: 2, dataByteSize: uint32(len(stereoInterleaved) * 4), data: unsafe.Pointer(&stereoInterleaved[0])},
	}
	asbdStaleNI := audioStreamBasicDescription{
		sampleRate:       48000,
		formatID:         kAudioFormatLinearPCM,
		formatFlags:      caTapFormatFlagIsFloat | caTapFormatFlagIsNonInterleaved,
		channelsPerFrame: 2,
		bitsPerChannel:   32,
	}
	gotStereo := extractTapMonoFloat32(stereoBufs, asbdStaleNI, 0)
	wantStereo := []float32{0.4, -0.2, 0.3}
	if len(gotStereo) != len(wantStereo) {
		t.Fatalf("interleaved fallback len=%d, want %d", len(gotStereo), len(wantStereo))
	}
	for i := range wantStereo {
		if math.Abs(float64(gotStereo[i]-wantStereo[i])) > 1e-6 {
			t.Fatalf("stereo sample[%d]=%v, want %v", i, gotStereo[i], wantStereo[i])
		}
	}
}
