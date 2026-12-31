package classic

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math/rand"
	"sync"
	"testing"
)

func stdlibDecryptAudioSample(sample, key, iv []byte) []byte {
	out := bytes.Clone(sample)
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	nblk := len(out) &^ 15
	if nblk > 0 {
		cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out[:nblk], out[:nblk])
	}
	return out
}

func stdlibDecryptVideoSample(sample, key, iv []byte) []byte {
	out := bytes.Clone(sample)
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	var ctBuf []byte
	decryptOneVideoSampleFallback(out, blk, iv, &ctBuf)
	return out
}

func TestClassicDecryptMatchesStdlibAllSizesAndAlignments(t *testing.T) {
	rng := rand.New(rand.NewSource(202605))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	audCipher, err := newStreamSampleCipher("audio", false, key, iv)
	if err != nil {
		t.Fatal(err)
	}
	vidCipher, err := newStreamSampleCipher("video", true, key, iv)
	if err != nil {
		t.Fatal(err)
	}

	sizes := []int{
		0, 1, 15, 16, 17, 31, 32, 33, 47, 48, 49, 63, 64, 511, 512, 527, 528,
		543, 544, 545, 559, 560, 561, 1024, 1040, 1056, 4096, 4096 + 13,
		16384 + 7, 16*512 + 32, 16*512 + 48, 32*512 + 35, 65536, 65536 + 19, 262144 + 21,
	}

	for _, sz := range sizes {
		raw := make([]byte, sz+16)
		rng.Read(raw)
		for _, align := range []int{0, 1, 7, 15} {
			src := raw[align : align+sz]
			spans := []sampleSpan{{Offset: 0, Size: int64(sz)}}

			// Audio via batch decryptAudioSamples and streamSampleCipher.
			wantAud := stdlibDecryptAudioSample(src, key, iv)
			gotAud := bytes.Clone(src)
			if _, err := decryptAudioSamples(gotAud, spans, key, iv); err != nil {
				t.Fatalf("decryptAudioSamples sz=%d align=%d: %v", sz, align, err)
			}
			if !bytes.Equal(gotAud, wantAud) {
				t.Fatalf("decryptAudioSamples mismatch sz=%d align=%d", sz, align)
			}
			gotAudStream := bytes.Clone(src)
			var ctBuf []byte
			decryptStreamSampleInPlace(gotAudStream, audCipher, &ctBuf)
			if !bytes.Equal(gotAudStream, wantAud) {
				t.Fatalf("stream audio mismatch sz=%d align=%d", sz, align)
			}

			// Video via batch decryptVideoSamples and streamSampleCipher.
			wantVid := stdlibDecryptVideoSample(src, key, iv)
			gotVid := bytes.Clone(src)
			if _, err := decryptVideoSamples(gotVid, spans, key, iv); err != nil {
				t.Fatalf("decryptVideoSamples sz=%d align=%d: %v", sz, align, err)
			}
			if !bytes.Equal(gotVid, wantVid) {
				t.Fatalf("decryptVideoSamples mismatch sz=%d align=%d", sz, align)
			}
			gotVidStream := bytes.Clone(src)
			decryptStreamSampleInPlace(gotVidStream, vidCipher, &ctBuf)
			if !bytes.Equal(gotVidStream, wantVid) {
				t.Fatalf("stream video mismatch sz=%d align=%d", sz, align)
			}
		}
	}
}

func TestClassicStreamSampleCipherConcurrentSafety(t *testing.T) {
	rng := rand.New(rand.NewSource(909))
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rng.Read(key)
	rng.Read(iv)

	audCipher, err := newStreamSampleCipher("audio", false, key, iv)
	if err != nil {
		t.Fatal(err)
	}
	vidCipher, err := newStreamSampleCipher("video", true, key, iv)
	if err != nil {
		t.Fatal(err)
	}

	src := make([]byte, 64<<10+23)
	rng.Read(src)
	wantAud := stdlibDecryptAudioSample(src, key, iv)
	wantVid := stdlibDecryptVideoSample(src, key, iv)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]byte, len(src))
			var ctBuf []byte
			for iter := range 20 {
				copy(buf, src)
				if (id+iter)%2 == 0 {
					decryptStreamSampleInPlace(buf, audCipher, &ctBuf)
					if !bytes.Equal(buf, wantAud) {
						t.Errorf("concurrent audio mismatch")
						return
					}
				} else {
					decryptStreamSampleInPlace(buf, vidCipher, &ctBuf)
					if !bytes.Equal(buf, wantVid) {
						t.Errorf("concurrent video mismatch")
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestClassicDecryptZeroAllocs(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 16)
	iv := bytes.Repeat([]byte{0x22}, 16)
	audCipher, _ := newStreamSampleCipher("audio", false, key, iv)
	vidCipher, _ := newStreamSampleCipher("video", true, key, iv)

	buf := make([]byte, 64<<10)
	spans := []sampleSpan{{Offset: 0, Size: int64(len(buf))}}
	var ctBuf []byte

	if a := testing.AllocsPerRun(50, func() { _, _ = decryptAudioSamples(buf, spans, key, iv) }); a > 0 {
		t.Fatalf("decryptAudioSamples allocs/op = %v, want 0", a)
	}
	if a := testing.AllocsPerRun(50, func() { _, _ = decryptVideoSamples(buf, spans, key, iv) }); a > 0 {
		t.Fatalf("decryptVideoSamples allocs/op = %v, want 0", a)
	}
	if a := testing.AllocsPerRun(50, func() { decryptStreamSampleInPlace(buf, audCipher, &ctBuf) }); a > 0 {
		t.Fatalf("stream audio allocs/op = %v, want 0", a)
	}
	if a := testing.AllocsPerRun(50, func() { decryptStreamSampleInPlace(buf, vidCipher, &ctBuf) }); a > 0 {
		t.Fatalf("stream video allocs/op = %v, want 0", a)
	}
}

func FuzzClassicDecryptAudioVideo(f *testing.F) {
	f.Add(bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 16), make([]byte, 1024+17))
	f.Add(bytes.Repeat([]byte{0x33}, 16), bytes.Repeat([]byte{0x44}, 16), make([]byte, 512*17+35))

	f.Fuzz(func(t *testing.T, key, iv, sample []byte) {
		if len(key) < 16 || len(iv) < 16 {
			return
		}
		k := key[:16]
		v := iv[:16]
		spans := []sampleSpan{{Offset: 0, Size: int64(len(sample))}}

		gotAud := bytes.Clone(sample)
		if _, err := decryptAudioSamples(gotAud, spans, k, v); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotAud, stdlibDecryptAudioSample(sample, k, v)) {
			t.Fatalf("audio mismatch len=%d", len(sample))
		}

		gotVid := bytes.Clone(sample)
		if _, err := decryptVideoSamples(gotVid, spans, k, v); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotVid, stdlibDecryptVideoSample(sample, k, v)) {
			t.Fatalf("video mismatch len=%d", len(sample))
		}
	})
}
