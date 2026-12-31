package mp4

import (
	"bytes"
	"math/rand"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func BenchmarkCBCSDecrypt(b *testing.B) {
	rng := rand.New(rand.NewSource(2026))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	runPattern := func(name string, size int, cryptBlocks, skipBlocks byte) {
		b.Run(name, func(b *testing.B) {
			dec, err := NewCBCSDecrypter(key, iv, cryptBlocks, skipBlocks)
			if err != nil {
				b.Fatal(err)
			}
			src := make([]byte, size)
			rng.Read(src)
			buf := make([]byte, size)
			enc := SampleEncryption{IV: iv}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				copy(buf, src)
				if err := dec.DecryptSample(buf, enc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	// In-place pure decrypt benchmarks (no copy overhead) to measure true kernel throughput.
	runPatternInPlace := func(name string, size int, cryptBlocks, skipBlocks byte) {
		b.Run(name, func(b *testing.B) {
			dec, err := NewCBCSDecrypter(key, iv, cryptBlocks, skipBlocks)
			if err != nil {
				b.Fatal(err)
			}
			buf := make([]byte, size)
			rng.Read(buf)
			enc := SampleEncryption{IV: iv}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := dec.DecryptSample(buf, enc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	runPattern("Full_64KiB_Copy", 64<<10, 0, 0)
	runPatternInPlace("Full_64KiB_InPlace", 64<<10, 0, 0)
	runPattern("Pattern1_9_64KiB_Copy", 64<<10, 1, 9)
	runPatternInPlace("Pattern1_9_64KiB_InPlace", 64<<10, 1, 9)
	runPattern("Pattern1_9_256KiB_Copy", 256<<10, 1, 9)
	runPatternInPlace("Pattern1_9_256KiB_InPlace", 256<<10, 1, 9)
	runPatternInPlace("Pattern2_8_64KiB_InPlace", 64<<10, 2, 8)
	runPatternInPlace("Pattern5_5_64KiB_InPlace", 64<<10, 5, 5)

	b.Run("CBC1_MultiSubsample_64KiB", func(b *testing.B) {
		dec, err := newCBC1Decrypter(key, iv)
		if err != nil {
			b.Fatal(err)
		}
		// 8 subsamples with clear NAL headers and non-16B-aligned protected spans totaling ~64 KiB.
		const totalSize = 64 << 10
		src := make([]byte, totalSize)
		rng.Read(src)
		buf := make([]byte, totalSize)
		subs := make([]mp4ff.SubSamplePattern, 8)
		rem := totalSize
		for i := range subs {
			clr := uint16(5 + (i % 4))
			prot := uint32(rem / (len(subs) - i))
			if i == len(subs)-1 {
				prot = uint32(rem) - uint32(clr)
			} else {
				prot -= uint32(clr)
				// Force cross-block splits (odd protected lengths).
				prot |= 1
			}
			subs[i] = mp4ff.SubSamplePattern{BytesOfClearData: clr, BytesOfProtectedData: prot}
			rem -= int(clr) + int(prot)
		}
		enc := SampleEncryption{IV: iv, SubSamples: subs}
		b.SetBytes(totalSize)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			copy(buf, src)
			if err := dec.DecryptSample(buf, enc); err != nil {
				b.Fatal(err)
			}
		}
	})
}

var _ = bytes.Clone
