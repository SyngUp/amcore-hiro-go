package spatial

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"testing"
)

func TestWriteWAV(t *testing.T) {
	for _, l := range []Layout{Surround51, Surround71, Surround512, Surround714, Binaural} {
		t.Run(string(l), func(t *testing.T) {
			s, err := OpenMP4(bytes.NewReader(ToneMP4(t, 17, 0)), l)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.CreateTemp(t.TempDir(), "spatial*.wav")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			const prefix = 7
			if _, err = f.Write(make([]byte, prefix)); err != nil {
				t.Fatal(err)
			}
			const at = 47000
			if err = s.SetPosition(at); err != nil {
				t.Fatal(err)
			}
			n, err := s.WriteWAV(t.Context(), f)
			if err != nil || n != s.Len()-at {
				t.Fatal(n, s.Len(), err)
			}
			ch := s.Channels()
			total := headerBytes + int(n)*ch*4
			if pos, err := f.Seek(0, io.SeekCurrent); err != nil || pos != int64(prefix+total) {
				t.Fatal(pos, err)
			}
			b := make([]byte, total)
			if _, err = f.ReadAt(b, prefix); err != nil {
				t.Fatal(err)
			}
			u32 := func(off int) uint32 { return binary.LittleEndian.Uint32(b[off:]) }
			u16 := func(off int) uint16 { return binary.LittleEndian.Uint16(b[off:]) }
			if string(b[:4]) != "RIFF" || u32(4) != uint32(total-8) || string(b[8:16]) != "WAVEfmt " ||
				u32(16) != 40 || u16(20) != 0xfffe || int(u16(22)) != ch || u32(24) != 48000 || u32(28) != uint32(ch*4*48000) ||
				int(u16(32)) != 4*ch || u16(34) != 32 || u16(36) != 22 || u16(38) != 32 || u32(40) != l.ChannelMask() ||
				u32(44) != 3 || string(b[60:64]) != "fact" || u32(68) != uint32(n) || string(b[72:76]) != "data" || u32(76) != uint32(total-headerBytes) {
				t.Fatalf("header %x", b[:80])
			}
			if err = s.SetPosition(at); err != nil {
				t.Fatal(err)
			}
			for i, v := range readAll(t, s) {
				if u32(headerBytes+4*i) != math.Float32bits(v) {
					t.Fatalf("float %d differs", i)
				}
			}
		})
	}
}

type shortWriteSeeker struct{ io.WriteSeeker }

func (shortWriteSeeker) Write(b []byte) (int, error) { return len(b) - 1, nil }

func TestWAVErrors(t *testing.T) {
	s, err := OpenMP4(bytes.NewReader(ToneMP4(t, 0, 1)), Surround714)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(t.TempDir(), "spatial*.wav")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = s.WriteWAV(ctx, f); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = s.WriteWAV(t.Context(), shortWriteSeeker{f}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	s.len.Store(math.MaxUint32/48 + 1)
	if _, err = s.WriteWAV(t.Context(), f); !errors.Is(err, ErrWAVTooLarge) {
		t.Fatal(err)
	}
}
