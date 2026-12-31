package classic

import (
	"math/rand"
	"testing"
)

func BenchmarkClassicDecryptSingleSample(b *testing.B) {
	rng := rand.New(rand.NewSource(2026))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	for _, sz := range []int{4 << 10, 16 << 10, 64 << 10} {
		label := "Audio_" + sizeLabel(sz)
		b.Run(label, func(b *testing.B) {
			buf := make([]byte, sz)
			rng.Read(buf)
			spans := []sampleSpan{{Offset: 0, Size: int64(sz)}}
			b.SetBytes(int64(sz))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := decryptAudioSamples(buf, spans, key, iv); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	for _, sz := range []int{16 << 10, 64 << 10, 256 << 10} {
		label := "Video_" + sizeLabel(sz)
		b.Run(label, func(b *testing.B) {
			buf := make([]byte, sz)
			rng.Read(buf)
			spans := []sampleSpan{{Offset: 0, Size: int64(sz)}}
			b.SetBytes(int64(sz))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := decryptVideoSamples(buf, spans, key, iv); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkClassicStreamSampleInPlace(b *testing.B) {
	rng := rand.New(rand.NewSource(2026))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	makeCipher := func(isVideo bool) *streamSampleCipher {
		sc, err := newStreamSampleCipher("bench", isVideo, key, iv)
		if err != nil {
			b.Fatal(err)
		}
		return sc
	}

	for _, sz := range []int{4 << 10, 16 << 10, 64 << 10} {
		b.Run("Audio_"+sizeLabel(sz), func(b *testing.B) {
			sc := makeCipher(false)
			buf := make([]byte, sz)
			rng.Read(buf)
			var ctBuf []byte
			b.SetBytes(int64(sz))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				decryptStreamSampleInPlace(buf, sc, &ctBuf)
			}
		})
	}

	for _, sz := range []int{16 << 10, 64 << 10, 256 << 10} {
		b.Run("Video_"+sizeLabel(sz), func(b *testing.B) {
			sc := makeCipher(true)
			buf := make([]byte, sz)
			rng.Read(buf)
			var ctBuf []byte
			b.SetBytes(int64(sz))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				decryptStreamSampleInPlace(buf, sc, &ctBuf)
			}
		})
	}
}

func sizeLabel(n int) string {
	switch n {
	case 4 << 10:
		return "4KiB"
	case 16 << 10:
		return "16KiB"
	case 64 << 10:
		return "64KiB"
	case 256 << 10:
		return "256KiB"
	default:
		return "Custom"
	}
}
