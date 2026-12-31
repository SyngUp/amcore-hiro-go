//go:build amd64 && !purego

package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math/rand"
	"testing"
)

func TestAMD64KeyDecryptSampleAllSizesAndAlignments(t *testing.T) {
	rng := rand.New(rand.NewSource(2026))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	k, err := NewKey(key[:], iv[:])
	if err != nil {
		t.Fatal(err)
	}
	stdBlk, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	for blocks := 1; blocks <= 100; blocks++ {
		sz := blocks * 16
		raw := make([]byte, sz+16)
		rng.Read(raw)
		for _, align := range []int{0, 1, 7, 15} {
			src := raw[align : align+sz]
			got := bytes.Clone(src)
			k.DecryptSample(got)

			want := bytes.Clone(src)
			cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want, want)
			if !bytes.Equal(got, want) {
				t.Fatalf("FairPlay amd64 mismatch at blocks=%d align=%d", blocks, align)
			}
		}
	}
}

func BenchmarkAMD64DecryptSample64KiB(b *testing.B) {
	rng := rand.New(rand.NewSource(2026))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])
	k, err := NewKey(key[:], iv[:])
	if err != nil {
		b.Fatal(err)
	}
	src := make([]byte, 64<<10)
	rng.Read(src)

	b.Run("Copy", func(b *testing.B) {
		buf := make([]byte, len(src))
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for b.Loop() {
			copy(buf, src)
			k.DecryptSample(buf)
		}
	})
	b.Run("InPlace", func(b *testing.B) {
		buf := bytes.Clone(src)
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for b.Loop() {
			k.DecryptSample(buf)
		}
	})
}
