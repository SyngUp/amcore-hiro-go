package mp4

import (
	"math/rand/v2"
	"testing"
)

// ac3CRC16Ref is the canonical byte-at-a-time ETSI TS 102 366 CRC-16 reference.
func ac3CRC16Ref(data []byte) uint16 {
	var crc uint16
	t := &ac3CRC16Table[0]
	for _, b := range data {
		crc = (crc << 8) ^ t[byte(crc>>8)^b]
	}
	return crc
}

func assertAC3CRC16MatchesRef(t *testing.T, name string, fn func([]byte) uint16, minLen int) {
	t.Helper()
	rng := rand.New(rand.NewPCG(0xac3c0de1, 0x0b77feed))
	buf := make([]byte, 8192+32)
	for i := range buf {
		buf[i] = byte(rng.UintN(256))
	}

	// Exhaustive lengths 0..600 covering every branch threshold (16, 64, 128, 256, 512)
	// and every remainder mod 16 / mod 64 / mod 256.
	for n := minLen; n <= 600; n++ {
		off := n % 31 // exercise unaligned starts including +2 (real AC-3 frame[2:])
		in := buf[off : off+n]
		want := ac3CRC16Ref(in)
		got := fn(in)
		if got != want {
			t.Fatalf("%s(len=%d, off=%d) = 0x%04x, want 0x%04x", name, n, off, got, want)
		}
	}

	// Real AC-3 / E-AC-3 frame sizes (minus 2-byte syncword) and larger buffers.
	sizes := []int{
		638, 639, 640, 641,
		958, 1022, 1024, 1025,
		1118, 1534, 1536, 1598,
		1790, 1792, 2046, 2048,
		2558, 3070, 3072, 3838,
		4095, 4096, 4097, 8190, 8192,
	}
	for _, n := range sizes {
		if n < minLen {
			continue
		}
		for _, off := range []int{0, 1, 2, 7, 15, 16, 31} {
			in := buf[off : off+n]
			want := ac3CRC16Ref(in)
			got := fn(in)
			if got != want {
				t.Fatalf("%s(len=%d, off=%d) = 0x%04x, want 0x%04x", name, n, off, got, want)
			}
		}
	}

	// Degenerate bit patterns.
	for _, fill := range []byte{0x00, 0xFF, 0xAA, 0x55} {
		pat := make([]byte, 300)
		for i := range pat {
			pat[i] = fill
		}
		for _, n := range []int{minLen, 16, 17, 63, 64, 65, 127, 128, 255, 256, 257, 300} {
			if n < minLen {
				continue
			}
			want := ac3CRC16Ref(pat[:n])
			if got := fn(pat[:n]); got != want {
				t.Fatalf("%s(fill=0x%02x, len=%d) = 0x%04x, want 0x%04x", name, fill, n, got, want)
			}
		}
	}

	// Single-bit impulse test on 270-byte buffer (hits 256B main loop + 14B tail).
	if 270 >= minLen {
		imp := make([]byte, 270)
		for byteIdx := 0; byteIdx < len(imp); byteIdx++ {
			for bit := range 8 {
				imp[byteIdx] = 1 << uint(bit)
				want := ac3CRC16Ref(imp)
				if got := fn(imp); got != want {
					t.Fatalf("%s(impulse byte=%d bit=%d) = 0x%04x, want 0x%04x", name, byteIdx, bit, got, want)
				}
				imp[byteIdx] = 0
			}
		}
	}
}

func TestAC3CRC16Equivalence(t *testing.T) {
	t.Parallel()
	t.Run("generic-slicing8", func(t *testing.T) {
		t.Parallel()
		assertAC3CRC16MatchesRef(t, "ac3CRC16Generic", ac3CRC16Generic, 0)
	})
	t.Run("dispatch", func(t *testing.T) {
		t.Parallel()
		assertAC3CRC16MatchesRef(t, "AC3CRC16", AC3CRC16, 0)
	})
}

func TestAC3CRC16Update(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(0x11223344, 0x55667788))
	buf := make([]byte, 1024)
	for i := range buf {
		buf[i] = byte(rng.UintN(256))
	}
	want := AC3CRC16(buf)
	for _, split := range []int{0, 1, 2, 7, 8, 15, 16, 63, 64, 255, 256, 513, 1023, 1024} {
		c1 := AC3CRC16(buf[:split])
		got := AC3CRC16Update(c1, buf[split:])
		if got != want {
			t.Fatalf("split=%d: AC3CRC16Update = 0x%04x, want 0x%04x", split, got, want)
		}
	}
	// Multi-chunk streaming update.
	var streamCRC uint16
	for off := 0; off < len(buf); {
		step := min(len(buf)-off, 13)
		streamCRC = AC3CRC16Update(streamCRC, buf[off:off+step])
		off += step
	}
	if streamCRC != want {
		t.Fatalf("multi-chunk AC3CRC16Update = 0x%04x, want 0x%04x", streamCRC, want)
	}
}

func TestAC3CRC16SelfCheckAndContinuation(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(9001, 4242))
	for _, words := range []int{64, 128, 512, 768, 1280} {
		frameBytes := words * 2
		crc1End := ((5 * words) >> 3) * 2
		frame := make([]byte, frameBytes)
		for i := 2; i < frameBytes; i++ {
			frame[i] = byte(rng.UintN(256))
		}
		c1 := AC3CRC16(frame[2 : crc1End-2])
		frame[crc1End-2] = byte(c1 >> 8)
		frame[crc1End-1] = byte(c1)
		if rem := AC3CRC16(frame[2:crc1End]); rem != 0 {
			t.Fatalf("words=%d crc1 residue = 0x%04x, want 0", words, rem)
		}
		c2 := AC3CRC16(frame[crc1End : frameBytes-2])
		frame[frameBytes-2] = byte(c2 >> 8)
		frame[frameBytes-1] = byte(c2)
		if rem := AC3CRC16(frame[2:frameBytes]); rem != 0 {
			t.Fatalf("words=%d full frame residue = 0x%04x, want 0", words, rem)
		}
		// Flip one bit -> must fail residue check.
		frame[frameBytes/2] ^= 0x01
		if rem := AC3CRC16(frame[2:frameBytes]); rem == 0 {
			t.Fatalf("words=%d bit flip produced zero residue", words)
		}
	}
}
