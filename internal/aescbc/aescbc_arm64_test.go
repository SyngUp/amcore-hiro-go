//go:build arm64 && !purego

package aescbc

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math/rand"
	"testing"
)

func TestARM64CryptoKernelsAllSizesAndAlignments(t *testing.T) {
	if !hasARM64AES {
		t.Skip("CPU does not advertise ARMv8 AES crypto extensions")
	}
	rng := rand.New(rand.NewSource(2026))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	sched := NewDecryptSchedule16(key)
	stdBlk, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	t.Run("Contiguous", func(t *testing.T) {
		for blocks := 1; blocks <= 100; blocks++ {
			sz := blocks * 16
			raw := make([]byte, sz+16)
			rng.Read(raw)
			for _, align := range []int{0, 1, 7, 15} {
				src := raw[align : align+sz]
				got := bytes.Clone(src)
				ivCopy := iv
				cbcDecryptARM64Asm(&sched.decRK, &ivCopy, &got[0], blocks)
				if ivCopy != iv {
					t.Fatalf("ARM64 contiguous mutated IV at blocks=%d", blocks)
				}
				want := bytes.Clone(src)
				cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want, want)
				if !bytes.Equal(got, want) {
					t.Fatalf("ARM64 contiguous mismatch at blocks=%d align=%d", blocks, align)
				}
			}
		}
	})

	t.Run("Stride1", func(t *testing.T) {
		for _, skip := range []int{1, 3, 9} {
			stride := (1 + skip) * 16
			for count := 1; count <= 40; count++ {
				sz := (count-1)*stride + 16
				raw := make([]byte, sz+16)
				rng.Read(raw)
				for _, align := range []int{0, 1, 7, 15} {
					src := raw[align : align+sz]
					got := bytes.Clone(src)
					ivCopy := iv
					cbcDecryptStride1ARM64Asm(&sched.decRK, &ivCopy, &got[0], count, stride)
					if ivCopy != iv {
						t.Fatalf("ARM64 stride1 mutated IV at skip=%d count=%d", skip, count)
					}
					want := referenceDecryptPattern(key[:], iv[:], src, 1, skip)
					if !bytes.Equal(got, want) {
						t.Fatalf("ARM64 stride1 mismatch at skip=%d count=%d align=%d", skip, count, align)
					}
				}
			}
		}
	})

	t.Run("Stride2", func(t *testing.T) {
		for _, skip := range []int{1, 8, 30} {
			stride := (2 + skip) * 16
			for steps := 1; steps <= 30; steps++ {
				sz := (steps-1)*stride + 32
				raw := make([]byte, sz+16)
				rng.Read(raw)
				for _, align := range []int{0, 1, 7, 15} {
					src := raw[align : align+sz]
					got := bytes.Clone(src)
					chainIV := iv
					cbcDecryptStride2ARM64Asm(&sched.decRK, &chainIV, &got[0], steps, stride)
					wantIV := src[(steps-1)*stride+16 : (steps-1)*stride+32]
					if !bytes.Equal(chainIV[:], wantIV) {
						t.Fatalf("ARM64 stride2 chainIV mismatch at skip=%d steps=%d", skip, steps)
					}
					want := referenceDecryptPattern(key[:], iv[:], src, 2, skip)
					if !bytes.Equal(got, want) {
						t.Fatalf("ARM64 stride2 mismatch at skip=%d steps=%d align=%d", skip, steps, align)
					}
				}
			}
		}
	})
}
