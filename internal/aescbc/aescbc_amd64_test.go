//go:build amd64 && !purego

package aescbc

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math/rand"
	"testing"
)

func TestAMD64AllKernelsIndividually(t *testing.T) {
	rng := rand.New(rand.NewSource(2026))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	sched := NewDecryptSchedule16(key)
	stdBlk, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	// 1. Contiguous CBC kernels.
	t.Run("Contiguous", func(t *testing.T) {
		kernels := []struct {
			name string
			ok   bool
			fn   func(*[11][16]byte, *[16]byte, *byte, int)
		}{
			{"AESNI", hasAESNI, cbcDecryptAESNIAsm},
			{"VAES256", hasVAES256, cbcDecryptVAES256Asm},
			{"VAES512", hasVAES512, cbcDecryptVAES512Asm},
		}
		for _, kn := range kernels {
			t.Run(kn.name, func(t *testing.T) {
				if !kn.ok {
					t.Skipf("CPU does not support %s", kn.name)
				}
				for blocks := 1; blocks <= 100; blocks++ {
					sz := blocks * 16
					raw := make([]byte, sz+16)
					rng.Read(raw)
					for _, align := range []int{0, 1, 7, 15} {
						src := raw[align : align+sz]
						got := bytes.Clone(src)
						ivCopy := iv
						kn.fn(&sched.decRK, &ivCopy, &got[0], blocks)
						if ivCopy != iv {
							t.Fatalf("%s mutated IV at blocks=%d", kn.name, blocks)
						}
						want := bytes.Clone(src)
						cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want, want)
						if !bytes.Equal(got, want) {
							t.Fatalf("%s mismatch at blocks=%d align=%d", kn.name, blocks, align)
						}
					}
				}
			})
		}
	})

	// 2. Stride-1 (cryptBlocks == 1) pattern kernels.
	t.Run("Stride1", func(t *testing.T) {
		kernels := []struct {
			name string
			ok   bool
			fn   func(*[11][16]byte, *[16]byte, *byte, int, int)
		}{
			{"AESNI", hasAESNI, cbcDecryptStride1AESNIAsm},
			{"VAES256", hasVAES256, cbcDecryptStride1VAES256Asm},
			{"VAES512", hasVAES512, cbcDecryptStride1VAES512Asm},
		}
		for _, kn := range kernels {
			t.Run(kn.name, func(t *testing.T) {
				if !kn.ok {
					t.Skipf("CPU does not support %s", kn.name)
				}
				for _, skip := range []int{1, 3, 9} {
					stride := (1 + skip) * 16
					for count := 1; count <= 70; count++ {
						sz := (count-1)*stride + 16
						raw := make([]byte, sz+16)
						rng.Read(raw)
						for _, align := range []int{0, 1, 7, 15} {
							src := raw[align : align+sz]
							got := bytes.Clone(src)
							ivCopy := iv
							kn.fn(&sched.decRK, &ivCopy, &got[0], count, stride)
							if ivCopy != iv {
								t.Fatalf("%s mutated IV at skip=%d count=%d", kn.name, skip, count)
							}
							want := referenceDecryptPattern(key[:], iv[:], src, 1, skip)
							if !bytes.Equal(got, want) {
								t.Fatalf("%s mismatch at skip=%d count=%d align=%d", kn.name, skip, count, align)
							}
						}
					}
				}
			})
		}
	})

	// 3. Stride-2 (cryptBlocks == 2) pattern kernels.
	t.Run("Stride2", func(t *testing.T) {
		kernels := []struct {
			name string
			ok   bool
			fn   func(*[11][16]byte, *[16]byte, *byte, int, int)
		}{
			{"AESNI", hasAESNI, cbcDecryptStride2AESNIAsm},
			{"VAES256", hasVAES256, cbcDecryptStride2VAES256Asm},
			{"VAES512", hasVAES512, cbcDecryptStride2VAES512Asm},
		}
		for _, kn := range kernels {
			t.Run(kn.name, func(t *testing.T) {
				if !kn.ok {
					t.Skipf("CPU does not support %s", kn.name)
				}
				for _, skip := range []int{1, 8, 30} {
					stride := (2 + skip) * 16
					for steps := 1; steps <= 40; steps++ {
						sz := (steps-1)*stride + 32
						raw := make([]byte, sz+16)
						rng.Read(raw)
						for _, align := range []int{0, 1, 7, 15} {
							src := raw[align : align+sz]
							got := bytes.Clone(src)
							chainIV := iv
							kn.fn(&sched.decRK, &chainIV, &got[0], steps, stride)
							wantIV := src[(steps-1)*stride+16 : (steps-1)*stride+32]
							if !bytes.Equal(chainIV[:], wantIV) {
								t.Fatalf("%s chainIV mismatch at skip=%d steps=%d", kn.name, skip, steps)
							}
							want := referenceDecryptPattern(key[:], iv[:], src, 2, skip)
							if !bytes.Equal(got, want) {
								t.Fatalf("%s mismatch at skip=%d steps=%d align=%d", kn.name, skip, steps, align)
							}
						}
					}
				}
			})
		}
	})
}

func BenchmarkAMD64Kernels64KiB(b *testing.B) {
	rng := rand.New(rand.NewSource(2026))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])
	sched := NewDecryptSchedule16(key)
	src := make([]byte, 64<<10)
	rng.Read(src)

	b.Run("Contiguous", func(b *testing.B) {
		blocks := len(src) >> 4
		run := func(name string, ok bool, fn func(*[11][16]byte, *[16]byte, *byte, int)) {
			b.Run(name, func(b *testing.B) {
				if !ok {
					b.Skipf("CPU does not support %s", name)
				}
				buf := make([]byte, len(src))
				b.SetBytes(int64(len(src)))
				b.ReportAllocs()
				for b.Loop() {
					copy(buf, src)
					fn(&sched.decRK, &iv, &buf[0], blocks)
				}
			})
		}
		run("AESNI", hasAESNI, cbcDecryptAESNIAsm)
		run("VAES256", hasVAES256, cbcDecryptVAES256Asm)
		run("VAES512", hasVAES512, cbcDecryptVAES512Asm)
	})

	b.Run("Stride1_1_9", func(b *testing.B) {
		const stride = 160
		count := (len(src)-16)/stride + 1
		run := func(name string, ok bool, fn func(*[11][16]byte, *[16]byte, *byte, int, int)) {
			b.Run(name, func(b *testing.B) {
				if !ok {
					b.Skipf("CPU does not support %s", name)
				}
				buf := bytes.Clone(src)
				b.SetBytes(int64(len(src)))
				b.ReportAllocs()
				for b.Loop() {
					fn(&sched.decRK, &iv, &buf[0], count, stride)
				}
			})
		}
		run("AESNI", hasAESNI, cbcDecryptStride1AESNIAsm)
		run("VAES256", hasVAES256, cbcDecryptStride1VAES256Asm)
		run("VAES512", hasVAES512, cbcDecryptStride1VAES512Asm)
	})

	b.Run("Stride2_2_30", func(b *testing.B) {
		const stride = 512
		steps := len(src) / stride
		run := func(name string, ok bool, fn func(*[11][16]byte, *[16]byte, *byte, int, int)) {
			b.Run(name, func(b *testing.B) {
				if !ok {
					b.Skipf("CPU does not support %s", name)
				}
				buf := bytes.Clone(src)
				b.SetBytes(int64(len(src)))
				b.ReportAllocs()
				for b.Loop() {
					chainIV := iv
					fn(&sched.decRK, &chainIV, &buf[0], steps, stride)
				}
			})
		}
		run("AESNI", hasAESNI, cbcDecryptStride2AESNIAsm)
		run("VAES256", hasVAES256, cbcDecryptStride2VAES256Asm)
		run("VAES512", hasVAES512, cbcDecryptStride2VAES512Asm)
	})
}
