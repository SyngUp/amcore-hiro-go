package mp4

import (
	"bytes"
	"context"
	"io"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func buildBenchFairPlayMP4(b *testing.B, ct []byte, frags, samplesPerFrag int) []byte {
	b.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	kid := make([]byte, 16)
	constIV := make([]byte, 16)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", kid, 0, constIV, 1, 0))

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		b.Fatal(err)
	}
	var dt uint64
	for f := range frags {
		frag, err := mp4ff.CreateFragment(uint32(f+1), trak.Tkhd.TrackID)
		if err != nil {
			b.Fatal(err)
		}
		for range samplesPerFrag {
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 4096, uint32(len(ct)), 0),
				DecodeTime: dt,
				Data:       bytes.Clone(ct),
			})
			dt += 4096
		}
		if err := frag.Encode(&buf); err != nil {
			b.Fatal(err)
		}
	}
	return buf.Bytes()
}

func BenchmarkDecryptStreamFairPlay(b *testing.B) {
	keyBytes := bytes.Repeat([]byte{0x5a}, 16)
	ivBytes := bytes.Repeat([]byte{0xa5}, 16)
	ct := make([]byte, 9354)
	for i := range ct {
		ct[i] = byte(i*17 + 3)
	}
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		b.Fatal(err)
	}
	fpDec, err := NewFairPlayDecrypter(fpKey)
	if err != nil {
		b.Fatal(err)
	}
	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return fpDec, nil }

	// ~4.47 MiB ALAC stream (10 fragments x 50 samples x 9,354 bytes).
	raw := buildBenchFairPlayMP4(b, ct, 10, 50)

	b.Run("Passthrough_1w", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if err := DecryptStream(context.Background(), bytes.NewReader(raw), io.Discard, keyOf, StreamOptions{
				Mode:    OutputPassthrough,
				Workers: 1,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Passthrough_default", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if err := DecryptStream(context.Background(), bytes.NewReader(raw), io.Discard, keyOf, StreamOptions{
				Mode: OutputPassthrough,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Refragment_1w", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if err := DecryptStream(context.Background(), bytes.NewReader(raw), io.Discard, keyOf, StreamOptions{
				Mode:    OutputRefragment,
				Workers: 1,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Refragment_default", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if err := DecryptStream(context.Background(), bytes.NewReader(raw), io.Discard, keyOf, StreamOptions{
				Mode: OutputRefragment,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
