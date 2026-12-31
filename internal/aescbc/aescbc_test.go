package aescbc

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math"
	"math/rand"
	"sync"
	"testing"
)

func referenceDecryptPattern(key, iv, data []byte, cryptBlocks, skipBlocks int) []byte {
	out := bytes.Clone(data)
	if len(out) < BlockSize {
		return out
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	if cryptBlocks <= 0 || skipBlocks <= 0 {
		aligned := len(out) &^ 15
		if aligned > 0 {
			cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out[:aligned], out[:aligned])
		}
		return out
	}
	maxBlocks := len(out) >> 4
	if skipBlocks > maxBlocks || cryptBlocks > maxBlocks-skipBlocks {
		n := min(cryptBlocks, maxBlocks)
		if n > 0 {
			cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out[:n<<4], out[:n<<4])
		}
		return out
	}
	cryptBytes := cryptBlocks * BlockSize
	patternBytes := (cryptBlocks + skipBlocks) * BlockSize
	chainIV := bytes.Clone(iv)
	var nextIV [BlockSize]byte
	for idx := 0; idx < len(out); idx += patternBytes {
		cryptEnd := min(idx+cryptBytes, len(out))
		aligned := (cryptEnd - idx) &^ 15
		if aligned == 0 {
			break
		}
		copy(nextIV[:], out[idx+aligned-BlockSize:idx+aligned])
		cipher.NewCBCDecrypter(blk, chainIV).CryptBlocks(out[idx:idx+aligned], out[idx:idx+aligned])
		copy(chainIV, nextIV[:])
	}
	return out
}

func TestDecryptBlocksMatchesStdlibAllSizesAndAlignments(t *testing.T) {
	rng := rand.New(rand.NewSource(1337))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	sched, err := NewDecryptSchedule(key[:])
	if err != nil {
		t.Fatal(err)
	}
	if sched.Key() != key {
		t.Fatal("Key() mismatch")
	}

	sizes := make([]int, 0, 128)
	for b := 0; b <= 72; b++ {
		sizes = append(sizes, b*16)
	}
	sizes = append(sizes, 0, 1, 7, 15, 17, 31, 33, 65, 127, 129, 255, 257, 511, 513, 4096, 65536+13, 262144+7)

	for _, sz := range sizes {
		raw := make([]byte, sz+32)
		rng.Read(raw)
		for align := range 16 {
			src := raw[align : align+sz]
			got := bytes.Clone(src)
			ivCopy := iv
			sched.DecryptBlocks(got, &ivCopy)
			if ivCopy != iv {
				t.Fatalf("sz=%d align=%d: DecryptBlocks mutated iv", sz, align)
			}
			want := referenceDecryptPattern(key[:], iv[:], src, 0, 0)
			if !bytes.Equal(got, want) {
				t.Fatalf("sz=%d align=%d: mismatch", sz, align)
			}
		}
	}
}

func TestDecryptPatternMatchesStdlibMatrix(t *testing.T) {
	rng := rand.New(rand.NewSource(4242))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	sched := NewDecryptSchedule16(key)

	patterns := [][2]int{
		{0, 0},
		{1, 0},
		{0, 9},
		{1, 1},
		{1, 3},
		{1, 9},
		{1, 15},
		{2, 1},
		{2, 8},
		{2, 30}, // Classic video pattern
		{3, 7},
		{5, 5},
		{9, 1},
		{1, 10000},
		{2, 10000},
		{3, 10000},
		{1, math.MaxInt},
		{2, math.MaxInt},
		{5, math.MaxInt},
	}

	sizes := []int{
		0, 1, 15, 16, 17, 31, 32, 33, 47, 48, 64, 159, 160, 161, 175, 176, 177,
		320, 336, 511, 512, 528, 544, 545, 1024, 160*7 + 16, 160*8 + 15,
		160*16 + 17, 160*32 + 15, 160*33 + 19, 160*65 + 7, 512*17 + 20,
		512*33 + 35, 65536, 65536 + 19, 262144 + 11,
	}

	for _, pat := range patterns {
		cBlk, sBlk := pat[0], pat[1]
		for _, sz := range sizes {
			raw := make([]byte, sz+16)
			rng.Read(raw)
			for _, align := range []int{0, 1, 7, 15} {
				src := raw[align : align+sz]
				got := bytes.Clone(src)
				ivCopy := iv
				sched.DecryptPattern(got, &ivCopy, cBlk, sBlk)
				if ivCopy != iv {
					t.Fatalf("pat=%d:%d sz=%d align=%d: mutated iv", cBlk, sBlk, sz, align)
				}
				want := referenceDecryptPattern(key[:], iv[:], src, cBlk, sBlk)
				if !bytes.Equal(got, want) {
					t.Fatalf("pat=%d:%d sz=%d align=%d: mismatch", cBlk, sBlk, sz, align)
				}
			}
		}
	}
}

func TestDecryptScheduleConcurrentSafety(t *testing.T) {
	rng := rand.New(rand.NewSource(999))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	sched := NewDecryptSchedule16(key)
	src := make([]byte, 64<<10+19)
	rng.Read(src)

	wantFull := referenceDecryptPattern(key[:], iv[:], src, 0, 0)
	want19 := referenceDecryptPattern(key[:], iv[:], src, 1, 9)
	want230 := referenceDecryptPattern(key[:], iv[:], src, 2, 30)
	want55 := referenceDecryptPattern(key[:], iv[:], src, 5, 5)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]byte, len(src))
			for iter := range 20 {
				copy(buf, src)
				switch (id + iter) % 4 {
				case 0:
					sched.DecryptBlocks(buf, &iv)
					if !bytes.Equal(buf, wantFull) {
						t.Errorf("concurrent full mismatch")
						return
					}
				case 1:
					sched.DecryptPattern(buf, &iv, 1, 9)
					if !bytes.Equal(buf, want19) {
						t.Errorf("concurrent 1:9 mismatch")
						return
					}
				case 2:
					sched.DecryptPattern(buf, &iv, 2, 30)
					if !bytes.Equal(buf, want230) {
						t.Errorf("concurrent 2:30 mismatch")
						return
					}
				case 3:
					sched.DecryptPattern(buf, &iv, 5, 5)
					if !bytes.Equal(buf, want55) {
						t.Errorf("concurrent 5:5 mismatch")
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestDecryptScheduleZeroAllocs(t *testing.T) {
	var key, iv [16]byte
	for i := range key {
		key[i] = byte(i + 1)
		iv[i] = byte(i + 17)
	}
	buf := make([]byte, 64<<10)

	allocs := testing.AllocsPerRun(50, func() {
		var sched DecryptSchedule
		if err := sched.Init(key[:]); err != nil {
			t.Fatal(err)
		}
		sched.DecryptBlocks(buf, &iv)
		sched.DecryptPattern(buf, &iv, 1, 9)
		sched.DecryptPattern(buf, &iv, 2, 30)
		sched.DecryptPattern(buf, &iv, 5, 5)
	})
	if allocs > 0 {
		t.Fatalf("expected 0 allocs/op, got %v", allocs)
	}
}

func TestNewDecryptScheduleInvalidKey(t *testing.T) {
	for _, n := range []int{0, 1, 15, 17, 24, 32} {
		if _, err := NewDecryptSchedule(make([]byte, n)); err == nil {
			t.Fatalf("expected error for key length %d", n)
		}
	}
}

func FuzzDecryptPattern(f *testing.F) {
	f.Add(make([]byte, 16), make([]byte, 16), make([]byte, 1024), uint8(1), uint8(9))
	f.Add(bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 16), make([]byte, 4096+13), uint8(2), uint8(30))
	f.Add(bytes.Repeat([]byte{0x33}, 16), bytes.Repeat([]byte{0x44}, 16), make([]byte, 512+7), uint8(5), uint8(5))
	f.Add(bytes.Repeat([]byte{0x55}, 16), bytes.Repeat([]byte{0x66}, 16), make([]byte, 2000), uint8(0), uint8(0))

	f.Fuzz(func(t *testing.T, key, iv, data []byte, cryptB, skipB uint8) {
		if len(key) < 16 || len(iv) < 16 {
			return
		}
		var k, v [16]byte
		copy(k[:], key[:16])
		copy(v[:], iv[:16])
		sched := NewDecryptSchedule16(k)

		got := bytes.Clone(data)
		vCopy := v
		sched.DecryptPattern(got, &vCopy, int(cryptB), int(skipB))
		if vCopy != v {
			t.Fatalf("DecryptPattern mutated IV")
		}
		want := referenceDecryptPattern(k[:], v[:], data, int(cryptB), int(skipB))
		if !bytes.Equal(got, want) {
			t.Fatalf("mismatch for len=%d pat=%d:%d", len(data), cryptB, skipB)
		}
	})
}
