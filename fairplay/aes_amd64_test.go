//go:build amd64 && !purego

package fairplay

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

	k, err := newAESCBCKey(key, iv)
	if err != nil {
		t.Fatal(err)
	}
	stdBlk, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	type kernel struct {
		name string
		ok   bool
		fn   func(*[11][16]byte, *[16]byte, *byte, int)
	}
	kernels := []kernel{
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
					kn.fn(&k.decRK, &k.iv, &got[0], blocks)

					want := bytes.Clone(src)
					cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want, want)
					if !bytes.Equal(got, want) {
						t.Fatalf("%s mismatch at blocks=%d align=%d", kn.name, blocks, align)
					}
				}
			}
		})
	}
}

func BenchmarkAMD64Kernels64KiB(b *testing.B) {
	rng := rand.New(rand.NewSource(2026))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])
	k, err := newAESCBCKey(key, iv)
	if err != nil {
		b.Fatal(err)
	}
	src := make([]byte, 64<<10)
	rng.Read(src)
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
				fn(&k.decRK, &k.iv, &buf[0], blocks)
			}
		})
	}
	run("AESNI", hasAESNI, cbcDecryptAESNIAsm)
	run("VAES256", hasVAES256, cbcDecryptVAES256Asm)
	run("VAES512", hasVAES512, cbcDecryptVAES512Asm)
}
