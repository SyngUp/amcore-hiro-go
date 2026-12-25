package recognize

import (
	"encoding/binary"
	"hash/crc32"
	"math"
	"testing"
)

func FuzzDecodeBinaryAndURI(f *testing.F) {
	sig := Signature{
		SampleRateHz:  TargetSampleRate,
		NumberSamples: TargetSampleRate * 6,
		Bands: [4][]FrequencyPeak{
			{{FFTPass: 1, PeakMagnitude: 9000, CorrectedFreqBin: 1600}, {FFTPass: 310, PeakMagnitude: 10200, CorrectedFreqBin: 1900}},
			{{FFTPass: 4, PeakMagnitude: 8500, CorrectedFreqBin: 5000}},
			nil,
			{{FFTPass: 12, PeakMagnitude: 9200, CorrectedFreqBin: 36000}},
		},
	}
	if raw, err := sig.EncodeBinary(); err == nil {
		f.Add(raw)
	}
	if uri, err := sig.EncodeURI(); err == nil {
		f.Add([]byte(uri))
	}
	f.Add([]byte(nil))
	f.Add(make([]byte, 56))

	f.Fuzz(func(t *testing.T, data []byte) {
		if s, err := DecodeBinary(data); err == nil {
			checkDecodedSignature(t, s)
		}
		if s, err := DecodeURI(string(data)); err == nil {
			checkDecodedSignature(t, s)
		}
	})
}

func FuzzDecodeBinaryValidCRC(f *testing.F) {
	f.Add(uint8(3), uint32(TargetSampleRate*6), []byte{})
	f.Add(uint8(3), uint32(TargetSampleRate*6), []byte{
		0x40, 0x00, 0x03, 0x60, 0x05, 0x00, 0x00, 0x00,
		0x01, 0x28, 0x23, 0x40, 0x06, 0x00, 0x00, 0x00,
	})
	// Duplicate band chunk and backwards 0xff pass jump.
	f.Add(uint8(3), uint32(TargetSampleRate*6), []byte{
		0x40, 0x00, 0x03, 0x60, 0x0a, 0x00, 0x00, 0x00,
		0xff, 0x10, 0x00, 0x00, 0x00, 0x01, 0x10, 0x20, 0x30, 0x40, 0x00, 0x00,
		0x40, 0x00, 0x03, 0x60, 0x05, 0x00, 0x00, 0x00,
		0x01, 0x10, 0x20, 0x30, 0x40, 0x00, 0x00, 0x00,
	})

	f.Fuzz(func(t *testing.T, srID uint8, samplesPlus uint32, payload []byte) {
		// Wrap fuzzed payload with valid magic, size, and CRC32 so the fuzzer
		// exercises band headers, delta jumps, padding, and overflow edge cases.
		frame := make([]byte, sigHeaderBytes+8+len(payload))
		sizeMinusHeader := uint32(len(frame) - sigHeaderBytes)
		binary.LittleEndian.PutUint32(frame[0:4], sigMagic1)
		binary.LittleEndian.PutUint32(frame[8:12], sizeMinusHeader)
		binary.LittleEndian.PutUint32(frame[12:16], sigMagic2)
		binary.LittleEndian.PutUint32(frame[28:32], uint32(srID&0x1f)<<27)
		binary.LittleEndian.PutUint32(frame[40:44], samplesPlus)
		binary.LittleEndian.PutUint32(frame[48:52], sigChunkSizeMarker)
		binary.LittleEndian.PutUint32(frame[52:56], sizeMinusHeader)
		copy(frame[56:], payload)
		binary.LittleEndian.PutUint32(frame[4:8], crc32.ChecksumIEEE(frame[8:]))

		s, err := DecodeBinary(frame)
		if err != nil {
			return
		}
		checkDecodedSignature(t, s)
	})
}

func checkDecodedSignature(t *testing.T, s Signature) {
	t.Helper()
	if _, ok := sampleRateID(s.SampleRateHz); !ok {
		t.Fatalf("DecodeBinary accepted unsupported SampleRateHz=%d", s.SampleRateHz)
	}
	if s.DurationMS() < 0 {
		t.Fatalf("negative DurationMS=%d", s.DurationMS())
	}
	// Verify monotonicity per band so EncodeBinary roundtrips cleanly whenever monotonic.
	monotonic := true
	for b := range 4 {
		var prev uint32
		for i, p := range s.Bands[b] {
			if i > 0 && p.FFTPass < prev {
				monotonic = false
			}
			prev = p.FFTPass
		}
	}
	if monotonic {
		re, err := s.EncodeBinary()
		if err != nil {
			t.Fatalf("EncodeBinary failed on decoded monotonic signature: %v", err)
		}
		rt, err := DecodeBinary(re)
		if err != nil {
			t.Fatalf("DecodeBinary(EncodeBinary(s)) failed: %v", err)
		}
		if rt.SampleRateHz != s.SampleRateHz || rt.NumberSamples != s.NumberSamples || rt.PeakCount() != s.PeakCount() {
			t.Fatalf("roundtrip mismatch: got sr=%d samples=%d peaks=%d, want %d/%d/%d",
				rt.SampleRateHz, rt.NumberSamples, rt.PeakCount(), s.SampleRateHz, s.NumberSamples, s.PeakCount())
		}
	}
}

func FuzzParseShazamResponse(f *testing.F) {
	f.Add([]byte(`{"matches":[{"id":"1","offset":12.5}],"retryms":2000,"track":{"key":"99","title":"Song","subtitle":"Artist","isrc":"usrc17607839","images":{"coverarthq":"https://img"},"hub":{"actions":[{"type":"applemusicplay","id":"1440857781"}]},"sections":[{"type":"SONG","metadata":[{"title":"Album","text":"My Album"}]}]}}`))
	f.Add([]byte(`{"track":{"title":"T","hub":{"options":[{"beacondata":{"adamid":"12345"},"actions":[{"uri":"https://music.apple.com/us/album/foo/1?i=67890"}]}]}}}`))
	f.Add([]byte(`{"matches":[],"retryms":5000}`))
	f.Add([]byte(`{`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		m, err := parseShazamResponse(raw)
		if err != nil {
			return
		}
		if math.IsNaN(m.OffsetSec) || math.IsInf(m.OffsetSec, 0) {
			t.Fatalf("parseShazamResponse returned non-finite OffsetSec=%v", m.OffsetSec)
		}
		if m.AppleMusicID != "" && !isDigits(m.AppleMusicID) {
			t.Fatalf("parseShazamResponse returned non-digit AppleMusicID=%q", m.AppleMusicID)
		}
		_ = IsLikelyDirtyISRCCollision("12345", "Test Song", "Test Artist", m)
	})
}

func FuzzGenerateAndResample(f *testing.F) {
	f.Add(make([]byte, 256), uint8(1), uint16(16000))
	f.Add([]byte{0xff, 0x7f, 0x00, 0x80, 0xff, 0x7f, 0x00, 0x80}, uint8(2), uint16(48000))

	f.Fuzz(func(t *testing.T, data []byte, chRaw uint8, srRaw uint16) {
		if len(data) > 4096 {
			data = data[:4096]
		}
		// Interpret bytes as int16 PCM for Generate + PCMLevel.
		pcm := make([]int16, len(data)/2)
		for i := range pcm {
			pcm[i] = int16(binary.LittleEndian.Uint16(data[i*2 : i*2+2]))
		}
		lvl := PCMLevel(pcm)
		if math.IsNaN(float64(lvl)) || lvl < 0 || lvl > 1 {
			t.Fatalf("PCMLevel out of [0,1]: %v", lvl)
		}
		sig := Generate(pcm)
		raw, err := sig.EncodeBinary()
		if err != nil {
			t.Fatalf("Generate signature EncodeBinary failed: %v", err)
		}
		rt, err := DecodeBinary(raw)
		if err != nil {
			t.Fatalf("DecodeBinary(Generate) failed: %v", err)
		}
		if rt.PeakCount() != sig.PeakCount() || rt.NumberSamples != sig.NumberSamples {
			t.Fatalf("Generate roundtrip mismatch: peaks %d!=%d samples %d!=%d",
				rt.PeakCount(), sig.PeakCount(), rt.NumberSamples, sig.NumberSamples)
		}

		// Interpret bytes as float32 samples (including NaN/Inf/subnormals) for resampler.
		channels := int(chRaw%4) + 1
		sampleRate := 8000 + int(srRaw%40001) // [8000..48000]
		f32 := make([]float32, len(data)/4)
		for i := range f32 {
			f32[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[i*4 : i*4+4]))
		}
		_ = DownmixAndResampleTo16k(f32, channels, sampleRate)
	})
}
