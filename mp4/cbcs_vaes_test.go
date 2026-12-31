package mp4

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math/rand"
	"sync"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func stdlibCBCSDecrypt(key, iv, sample []byte, cryptBlocks, skipBlocks int, chainSubsamples bool, subs []mp4ff.SubSamplePattern) []byte {
	out := bytes.Clone(sample)
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	var fullIV [16]byte
	copy(fullIV[:], iv)

	decryptRegion := func(region []byte) {
		if len(region) < 16 {
			return
		}
		if cryptBlocks == 0 || skipBlocks == 0 {
			aligned := len(region) &^ 15
			if aligned > 0 {
				cipher.NewCBCDecrypter(blk, fullIV[:]).CryptBlocks(region[:aligned], region[:aligned])
			}
			return
		}
		cryptBytes := cryptBlocks * 16
		patternBytes := (cryptBlocks + skipBlocks) * 16
		chainIV := fullIV
		var nextIV [16]byte
		for idx := 0; idx < len(region); idx += patternBytes {
			cryptEnd := min(idx+cryptBytes, len(region))
			aligned := (cryptEnd - idx) &^ 15
			if aligned == 0 {
				break
			}
			copy(nextIV[:], region[idx+aligned-16:idx+aligned])
			cipher.NewCBCDecrypter(blk, chainIV[:]).CryptBlocks(region[idx:idx+aligned], region[idx:idx+aligned])
			chainIV = nextIV
		}
	}

	if len(subs) == 0 {
		decryptRegion(out)
		return out
	}
	if chainSubsamples && cryptBlocks == 0 && skipBlocks == 0 && len(subs) > 1 {
		var enc []byte
		cursor := 0
		for _, sub := range subs {
			cursor += int(sub.BytesOfClearData)
			end := cursor + int(sub.BytesOfProtectedData)
			enc = append(enc, out[cursor:end]...)
			cursor = end
		}
		aligned := len(enc) &^ 15
		if aligned > 0 {
			cipher.NewCBCDecrypter(blk, fullIV[:]).CryptBlocks(enc[:aligned], enc[:aligned])
		}
		off := 0
		cursor = 0
		for _, sub := range subs {
			cursor += int(sub.BytesOfClearData)
			size := int(sub.BytesOfProtectedData)
			copy(out[cursor:cursor+size], enc[off:off+size])
			off += size
			cursor += size
		}
		return out
	}
	cursor := 0
	for _, sub := range subs {
		cursor += int(sub.BytesOfClearData)
		end := cursor + int(sub.BytesOfProtectedData)
		if end > cursor {
			decryptRegion(out[cursor:end])
		}
		cursor = end
	}
	return out
}

func TestCBCSMatchesStdlibComprehensiveMatrix(t *testing.T) {
	rng := rand.New(rand.NewSource(202604))
	key := make([]byte, 16)
	iv16 := make([]byte, 16)
	iv8 := make([]byte, 8)
	rng.Read(key)
	rng.Read(iv16)
	rng.Read(iv8)

	patterns := [][2]byte{
		{0, 0},
		{1, 0},
		{0, 9},
		{1, 9},
		{2, 8},
		{5, 5},
		{1, 1},
		{2, 30},
	}

	sizes := []int{
		0, 1, 15, 16, 17, 31, 32, 33, 47, 48, 159, 160, 161, 175, 176,
		511, 512, 528, 1024, 4096, 4096 + 13, 16384 + 7, 65536, 65536 + 19, 262144,
	}

	for _, pat := range patterns {
		for _, iv := range [][]byte{iv16, iv8} {
			dec, err := NewCBCSDecrypter(key, iv, pat[0], pat[1])
			if err != nil {
				t.Fatalf("NewCBCSDecrypter(%d:%d): %v", pat[0], pat[1], err)
			}
			for _, sz := range sizes {
				raw := make([]byte, sz+16)
				rng.Read(raw)
				for _, align := range []int{0, 1, 7, 15} {
					src := raw[align : align+sz]
					got := bytes.Clone(src)
					if err := dec.DecryptSample(got, SampleEncryption{}); err != nil {
						t.Fatalf("pat=%d:%d ivLen=%d sz=%d align=%d: %v", pat[0], pat[1], len(iv), sz, align, err)
					}
					want := stdlibCBCSDecrypt(key, iv, src, int(pat[0]), int(pat[1]), false, nil)
					if !bytes.Equal(got, want) {
						t.Fatalf("pat=%d:%d ivLen=%d sz=%d align=%d: mismatch", pat[0], pat[1], len(iv), sz, align)
					}
				}
			}
		}
	}
}

func TestCBC1AndCBCSSubsamplesAllPaths(t *testing.T) {
	rng := rand.New(rand.NewSource(777))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	cases := []struct {
		name string
		subs []mp4ff.SubSamplePattern
	}{
		{
			name: "aligned_no_split_fastpath",
			subs: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 5, BytesOfProtectedData: 32},
				{BytesOfClearData: 4, BytesOfProtectedData: 48},
				{BytesOfClearData: 3, BytesOfProtectedData: 21}, // trailing partial only on last
			},
		},
		{
			name: "aligned_with_empty_trailing",
			subs: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 5, BytesOfProtectedData: 21},
				{BytesOfClearData: 4, BytesOfProtectedData: 0},
			},
		},
		{
			name: "split_small_stack_buf",
			subs: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 5, BytesOfProtectedData: 7},
				{BytesOfClearData: 3, BytesOfProtectedData: 13},
				{BytesOfClearData: 9, BytesOfProtectedData: 100},
				{BytesOfClearData: 2, BytesOfProtectedData: 5},
			},
		},
		{
			name: "split_subblock_under_16B",
			subs: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 3, BytesOfProtectedData: 5},
				{BytesOfClearData: 4, BytesOfProtectedData: 6},
			},
		},
		{
			name: "split_large_pooled_buf_64KiB",
			subs: []mp4ff.SubSamplePattern{
				{BytesOfClearData: 5, BytesOfProtectedData: 1024 + 7},
				{BytesOfClearData: 4, BytesOfProtectedData: 16384 + 9},
				{BytesOfClearData: 6, BytesOfProtectedData: 32768 + 3},
				{BytesOfClearData: 5, BytesOfProtectedData: 16384 + 11},
			},
		},
	}

	cbc1Dec, err := newCBC1Decrypter(key, iv)
	if err != nil {
		t.Fatal(err)
	}
	cbcs19Dec, err := NewCBCSDecrypter(key, iv, 1, 9)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			total := 0
			for _, s := range tc.subs {
				total += int(s.BytesOfClearData) + int(s.BytesOfProtectedData)
			}
			src := make([]byte, total)
			rng.Read(src)

			gotCBC1 := bytes.Clone(src)
			if err := cbc1Dec.DecryptSample(gotCBC1, SampleEncryption{SubSamples: tc.subs}); err != nil {
				t.Fatalf("cbc1 DecryptSample: %v", err)
			}
			wantCBC1 := stdlibCBCSDecrypt(key, iv, src, 0, 0, true, tc.subs)
			if !bytes.Equal(gotCBC1, wantCBC1) {
				t.Fatalf("cbc1 mismatch")
			}

			got19 := bytes.Clone(src)
			if err := cbcs19Dec.DecryptSample(got19, SampleEncryption{SubSamples: tc.subs}); err != nil {
				t.Fatalf("cbcs 1:9 DecryptSample: %v", err)
			}
			want19 := stdlibCBCSDecrypt(key, iv, src, 1, 9, false, tc.subs)
			if !bytes.Equal(got19, want19) {
				t.Fatalf("cbcs 1:9 mismatch")
			}
		})
	}
}

func TestCBCSAndCBC1ConcurrentSafety(t *testing.T) {
	rng := rand.New(rand.NewSource(888))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	decFull, err := NewCBCSDecrypter(key, iv, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	dec19, err := NewCBCSDecrypter(key, iv, 1, 9)
	if err != nil {
		t.Fatal(err)
	}
	decCBC1, err := newCBC1Decrypter(key, iv)
	if err != nil {
		t.Fatal(err)
	}

	src := make([]byte, 64<<10+17)
	rng.Read(src)
	subs := []mp4ff.SubSamplePattern{
		{BytesOfClearData: 5, BytesOfProtectedData: 16385},
		{BytesOfClearData: 4, BytesOfProtectedData: 16387},
		{BytesOfClearData: 8, BytesOfProtectedData: uint32(len(src) - 5 - 16385 - 4 - 16387 - 8)},
	}

	wantFull := stdlibCBCSDecrypt(key, iv, src, 0, 0, false, nil)
	want19 := stdlibCBCSDecrypt(key, iv, src, 1, 9, false, nil)
	wantCBC1 := stdlibCBCSDecrypt(key, iv, src, 0, 0, true, subs)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]byte, len(src))
			for iter := range 15 {
				copy(buf, src)
				switch (id + iter) % 3 {
				case 0:
					if err := decFull.DecryptSample(buf, SampleEncryption{}); err != nil || !bytes.Equal(buf, wantFull) {
						t.Errorf("concurrent full err=%v match=%v", err, bytes.Equal(buf, wantFull))
						return
					}
				case 1:
					if err := dec19.DecryptSample(buf, SampleEncryption{}); err != nil || !bytes.Equal(buf, want19) {
						t.Errorf("concurrent 1:9 err=%v match=%v", err, bytes.Equal(buf, want19))
						return
					}
				case 2:
					if err := decCBC1.DecryptSample(buf, SampleEncryption{SubSamples: subs}); err != nil || !bytes.Equal(buf, wantCBC1) {
						t.Errorf("concurrent cbc1 err=%v match=%v", err, bytes.Equal(buf, wantCBC1))
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestCBCSZeroAllocs(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 16)
	iv := bytes.Repeat([]byte{0x22}, 16)
	decFull, _ := NewCBCSDecrypter(key, iv, 0, 0)
	dec19, _ := NewCBCSDecrypter(key, iv, 1, 9)
	decCBC1, _ := newCBC1Decrypter(key, iv)

	buf64k := make([]byte, 64<<10)
	bufSmall := make([]byte, 2048)
	enc := SampleEncryption{IV: iv}
	smallSubs := SampleEncryption{
		IV: iv,
		SubSamples: []mp4ff.SubSamplePattern{
			{BytesOfClearData: 5, BytesOfProtectedData: 101},
			{BytesOfClearData: 4, BytesOfProtectedData: 1938},
		},
	}

	if a := testing.AllocsPerRun(50, func() { _ = decFull.DecryptSample(buf64k, enc) }); a > 0 {
		t.Fatalf("CBCS full allocs/op = %v, want 0", a)
	}
	if a := testing.AllocsPerRun(50, func() { _ = dec19.DecryptSample(buf64k, enc) }); a > 0 {
		t.Fatalf("CBCS 1:9 allocs/op = %v, want 0", a)
	}
	if a := testing.AllocsPerRun(50, func() { _ = decCBC1.DecryptSample(bufSmall, smallSubs) }); a > 0 {
		t.Fatalf("CBC1 small split allocs/op = %v, want 0", a)
	}
}

func FuzzCBCSDecryptSample(f *testing.F) {
	f.Add(bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 16), make([]byte, 2048+7), uint8(1), uint8(9), false)
	f.Add(bytes.Repeat([]byte{0x33}, 16), bytes.Repeat([]byte{0x44}, 16), make([]byte, 4096+19), uint8(2), uint8(8), false)
	f.Add(bytes.Repeat([]byte{0x55}, 16), bytes.Repeat([]byte{0x66}, 16), make([]byte, 5000), uint8(0), uint8(0), true)

	f.Fuzz(func(t *testing.T, key, iv, sample []byte, cryptB, skipB uint8, chain bool) {
		if len(key) < 16 || len(iv) < 16 {
			return
		}
		k := key[:16]
		v := iv[:16]
		var (
			dec SampleDecrypter
			err error
		)
		if chain {
			cryptB, skipB = 0, 0
			dec, err = newCBC1Decrypter(k, v)
		} else {
			dec, err = NewCBCSDecrypter(k, v, cryptB, skipB)
		}
		if err != nil {
			t.Fatal(err)
		}

		// Test both whole-sample and 3-way subsample split.
		got := bytes.Clone(sample)
		if err := dec.DecryptSample(got, SampleEncryption{}); err != nil {
			t.Fatal(err)
		}
		want := stdlibCBCSDecrypt(k, v, sample, int(cryptB), int(skipB), chain, nil)
		if !bytes.Equal(got, want) {
			t.Fatalf("whole-sample mismatch len=%d pat=%d:%d chain=%v", len(sample), cryptB, skipB, chain)
		}

		if len(sample) >= 20 {
			c1, p1 := 3, len(sample)/3-3
			c2, p2 := 4, len(sample)/3-4
			c3 := 5
			p3 := len(sample) - c1 - p1 - c2 - p2 - c3
			if p1 >= 0 && p2 >= 0 && p3 >= 0 {
				subs := []mp4ff.SubSamplePattern{
					{BytesOfClearData: uint16(c1), BytesOfProtectedData: uint32(p1)},
					{BytesOfClearData: uint16(c2), BytesOfProtectedData: uint32(p2)},
					{BytesOfClearData: uint16(c3), BytesOfProtectedData: uint32(p3)},
				}
				gotSub := bytes.Clone(sample)
				if err := dec.DecryptSample(gotSub, SampleEncryption{SubSamples: subs}); err != nil {
					t.Fatal(err)
				}
				wantSub := stdlibCBCSDecrypt(k, v, sample, int(cryptB), int(skipB), chain, subs)
				if !bytes.Equal(gotSub, wantSub) {
					t.Fatalf("subsample mismatch len=%d pat=%d:%d chain=%v", len(sample), cryptB, skipB, chain)
				}
			}
		}
	})
}
