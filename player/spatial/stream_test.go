package spatial

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/eac3"
)

const toneFile = "../../eac3/testdata/tones_48k_5p1_384k.eac3.mp4"

// Add one synthetic moving object to the repository's fragmented tone fixture.
// Each moof uses a relative data offset and a fixed tfhd sample size. Leave
// dec3 unmodified to test remuxed streams with missing JOC signalling.
func ToneMP4(t testing.TB, prime, padding int) []byte {
	return toneWithAux(t, prime, padding, func(seq int) []byte {
		return testAux(objectPayload((seq*11)%62, (seq*7)%62, seq%16), jocPayload(3, seq, seq%5))
	})
}

func toneWithAux(t testing.TB, prime, padding int, build func(int) []byte) []byte {
	t.Helper()
	src, err := os.ReadFile(toneFile)
	if err != nil {
		t.Fatal(err)
	}
	const size = 1536 + 64
	be := binary.BigEndian
	var out []byte
	var seq int
	for len(src) > 0 {
		n := int(be.Uint32(src))
		box := src[:n]
		src = src[n:]
		switch string(box[4:8]) {
		case "moov":
			be.PutUint32(box[bytes.Index(box, []byte("elst"))+16:], uint32(prime))
			if padding > 0 {
				be.PutUint32(box[bytes.Index(box, []byte("mdhd"))+20:], uint32(32*Samples-padding))
			}
		case "moof":
			be.PutUint32(box[bytes.Index(box, []byte("tfhd"))+16:], size)
		case "mdat":
			out = be.AppendUint32(out, 8+4*size)
			out = append(out, "mdat"...)
			for pos := 8; pos < n; pos += 1536 {
				packet := make([]byte, size)
				copy(packet, box[pos:pos+1536])
				be.PutUint16(packet[2:], size/2-1)
				aux := build(seq)
				copy(packet[size-4-len(aux):], aux)
				be.PutUint16(packet[size-4:], uint16(len(aux)<<5|2))
				sealPacket(t, packet)
				seq++
				out = append(out, packet...)
			}
			continue
		case "mfra":
			continue // no longer addresses the re-sized fragments
		}
		out = append(out, box...)
	}
	if seq != 32 {
		t.Fatal("unexpected fixture length", seq)
	}
	return out
}

func TestHeadphoneSplicePreservesTail(t *testing.T) {
	// Start another sequence every four access units, on fragment boundaries.
	data := toneWithAux(t, 0, 0, func(seq int) []byte {
		return testAux(objectPayload(31, 12, 7), jocPayload(3, seq%4, 0))
	})
	first := bytes.Index(data, []byte("moof"))
	end := first + 4 + bytes.Index(data[first+4:], []byte("moof")) - 4
	decode := func(b []byte) []float32 {
		s, err := OpenMP4(bytes.NewReader(b), Binaural)
		if err != nil {
			t.Fatal(err)
		}
		return readAll(t, s)
	}
	a := decode(data[:end])
	b := decode(data)
	if len(a) != 4*Samples*2 || len(b) != 32*Samples*2 {
		t.Fatalf("unexpected segment lengths %d and %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("first sequence changed %d frames before splice", (len(a)-i+1)/2)
		}
	}
}

func TestSeekThroughInterruptedRamps(t *testing.T) {
	// Each update arrives before the last 2048-sample ramp can finish.
	// Finite filter history alone is insufficient to recover the exact gain.
	data := toneWithAux(t, 0, 0, func(seq int) []byte {
		e := objectRamp(62*(seq%2), 0, 0, 1, 2048)
		return testAux(singleObject(e), jocPayload(3, seq, 0))
	})
	for _, layout := range []Layout{Surround714, Binaural} {
		s, err := OpenMP4(bytes.NewReader(data), layout)
		if err != nil {
			t.Fatal(err)
		}
		continuous := readAll(t, s)
		for _, pos := range []int64{10 * Samples, 21*Samples + 300, 31*Samples + 1500} {
			if err := s.SetPosition(pos); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(readAll(t, s), continuous[int(pos)*s.Channels():]) {
				t.Errorf("%s: gain history differs at sample %d", layout, pos)
			}
		}
	}
}

func readAll(t testing.TB, s *Stream) []float32 {
	t.Helper()
	b := make([]float32, 719*s.Channels()+1)
	var out []float32
	for {
		n, err := s.Read(b)
		if n%s.Channels() != 0 || n == 0 && err == nil {
			t.Fatal("invalid read", n, err)
		}
		out = append(out, b[:n]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestStreamEditListSeekAndDrain(t *testing.T) {
	const prime, padding = 2160, 812
	for _, l := range []Layout{Binaural, Surround512, Surround714} {
		t.Run(string(l), func(t *testing.T) {
			raw, err := OpenMP4(bytes.NewReader(ToneMP4(t, 0, 0)), l)
			if err != nil || raw.Len() != -1 {
				t.Fatalf("open with unknown length: %v", err)
			}
			all := readAll(t, raw)
			ch := l.Channels()
			if len(all) != 32*Samples*ch || raw.Len() != 32*Samples || raw.ChannelMask() != l.ChannelMask() {
				t.Fatal("raw format or length", len(all), raw.Len(), raw.ChannelMask())
			}
			if !slices.ContainsFunc(all, func(x float32) bool { return abs(x) > .01 }) {
				t.Fatal("silent output")
			}
			for _, at := range []int64{raw.Len() - 1, raw.Len() - earDelay, raw.Len() - Samples - 13, raw.Len()} {
				if err := raw.SetPosition(at); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(readAll(t, raw), all[int(at)*ch:]) {
					t.Fatalf("drain after seek to %d", at)
				}
			}

			s, err := OpenMP4(bytes.NewReader(ToneMP4(t, prime, padding)), l)
			if err != nil {
				t.Fatal(err)
			}
			want := all[prime*ch : len(all)-padding*ch]
			if s.Len() != int64(len(want)/ch) || s.SampleRate() != 48000 {
				t.Fatalf("length or rate %d %d", s.Len(), s.SampleRate())
			}
			if n, err := s.Read(make([]float32, ch-1)); n != 0 || err != io.ErrShortBuffer {
				t.Fatalf("short read: %d %v", n, err)
			}
			if !slices.Equal(readAll(t, s), want) {
				t.Fatal("incorrect trim")
			}
			for _, at := range []int64{0, 1, 12289, 25664, s.Len() - 1, s.Len(), math.MaxInt64, -3} {
				if err := s.SetPosition(at); err != nil {
					t.Fatal(err)
				}
				off := int(min(max(at, 0), s.Len())) * ch
				if !slices.Equal(readAll(t, s), want[off:]) {
					t.Fatalf("mismatch after seek to %d", at)
				}
			}
		})
	}
}

func TestStreamRejectsOrdinaryEAC3(t *testing.T) {
	f, err := os.Open(toneFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = OpenMP4(f, Binaural); !errors.Is(err, ErrNoJOC) {
		t.Fatalf("ordinary EC-3: %v", err)
	}
}

func TestStreamConcurrentPoseAndSeek(t *testing.T) {
	s, err := OpenMP4(bytes.NewReader(ToneMP4(t, 0, 0)), Binaural)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := s.SetOrientation(Orientation{Yaw: float64(i%360 - 180)}); err != nil {
				done <- err
				return
			}
			_ = s.Len()
			runtime.Gosched()
		}
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, at := range []int64{0, 7849, 2487} {
		if err := s.SetPosition(at); err != nil {
			t.Fatal(err)
		}
		if n := int64(len(readAll(t, s)) / 2); n != 32*Samples-at {
			t.Fatalf("got %d frames after seek to %d", n, at)
		}
	}
}

func TestListenerFollowsTwoStreams(t *testing.T) {
	b := ToneMP4(t, 0, 0)
	var listener Listener
	open := func() *Stream {
		s, err := OpenMP4(bytes.NewReader(b), Binaural)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UseListener(&listener); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, bstream := open(), open()
	read := func(s *Stream) [Samples]float32 {
		if err := s.SetPosition(2 * Samples); err != nil {
			t.Fatal(err)
		}
		var dst [Samples]float32
		if n, err := s.Read(dst[:]); err != nil || n != len(dst) {
			t.Fatal(n, err)
		}
		return dst
	}
	front := read(a)
	if err := listener.SetOrientation(Orientation{Yaw: -90, Pitch: 5, Roll: 12}); err != nil {
		t.Fatal(err)
	}
	if left := read(a); left == front || left != read(bstream) {
		t.Fatal("streams did not follow the same rotated pose")
	}
	if err := bstream.SetOrientation(Orientation{}); err != nil || read(a) != front {
		t.Fatal("recenter changed the original signal", err)
	}
}

func TestStreamMetadataFailure(t *testing.T) {
	b := ToneMP4(t, 0, 0)
	const packet = 1600
	pos := bytes.Index(b, []byte("mdat")) + 4 + packet*2
	// Corrupt the third frame's EMDF size without touching the core audio.
	start := bytes.Index(b[pos:pos+packet], []byte{0x58, 0x38})
	b[pos+start+2] = 255
	s, err := OpenMP4(bytes.NewReader(b), Surround714)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]float32, Samples*12)
	if _, err := s.Read(buf); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if n, err := s.Read(buf); n != 0 || !errors.Is(err, ErrInvalid) {
			t.Fatalf("metadata error lost: %d %v", n, err)
		}
	}
	if err := s.SetPosition(0); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Read(buf); err != nil {
		t.Fatal(err)
	}
}

func TestStreamRejectsTruncatedPacket(t *testing.T) {
	data := ToneMP4(t, 0, 0)
	s, err := OpenMP4(bytes.NewReader(data[:len(data)-1]), Surround714)
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]float32, Samples*12)
	for {
		if _, err := s.Read(dst); err != nil {
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated AU: %v", err)
			}
			break
		}
	}
}

func TestStreamDurationRoundingAndTruncation(t *testing.T) {
	t.Parallel()
	be := binary.BigEndian

	t.Run("sub-packet mdhd rounding finishes with EOF", func(t *testing.T) {
		t.Parallel()
		const prime = 1920
		const over = 16 // +0.333 ms at 48 kHz (typical ms-rounded HLS EXTINF drift)
		data := ToneMP4(t, prime, 0)
		mdhd := bytes.Index(data, []byte("mdhd"))
		be.PutUint32(data[mdhd+20:], uint32(32*Samples+over))

		s, err := OpenMP4(bytes.NewReader(data), Binaural)
		if err != nil {
			t.Fatal(err)
		}
		got := readAll(t, s)
		const wantFrames = 32*Samples - prime
		if int64(len(got)/s.Channels()) != wantFrames {
			t.Fatalf("decoded %d frames, want %d", len(got)/s.Channels(), wantFrames)
		}
		if s.Len() != wantFrames {
			t.Fatalf("final Len() = %d, want %d", s.Len(), wantFrames)
		}
		// Seeking to the slightly overstated pre-EOF frame clamps cleanly to EOF.
		if err := s.SetPosition(wantFrames + over - 1); err != nil {
			t.Fatalf("SetPosition near rounded end: %v", err)
		}
		if tail := readAll(t, s); len(tail) != 0 {
			t.Fatalf("expected empty tail past true EOF, got %d samples", len(tail))
		}
	})

	t.Run("missing fragment still fails with ErrUnexpectedEOF", func(t *testing.T) {
		t.Parallel()
		data := ToneMP4(t, 0, 0)
		mdhd := bytes.Index(data, []byte("mdhd"))
		be.PutUint32(data[mdhd+20:], uint32(32*Samples))

		// Truncate cleanly at a moof boundary after the first fragment (4 AUs).
		first := bytes.Index(data, []byte("moof"))
		second := first + 4 + bytes.Index(data[first+4:], []byte("moof")) - 4
		s, err := OpenMP4(bytes.NewReader(data[:second]), Binaural)
		if err != nil {
			t.Fatal(err)
		}
		dst := make([]float32, Samples*2)
		for {
			if _, err := s.Read(dst); err != nil {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("missing fragments: got %v, want io.ErrUnexpectedEOF", err)
				}
				break
			}
		}
	})
}

func sealPacket(t testing.TB, packet []byte) {
	t.Helper()
	var crc uint16
	for _, v := range packet[2 : len(packet)-2] {
		crc ^= uint16(v) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	binary.BigEndian.PutUint16(packet[len(packet)-2:], crc)
	if err := eac3.CheckCRC(packet); err != nil {
		t.Fatal(err)
	}
}
