package spatial

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/eac3"
)

// Reframe a real stereo tone as D0. Preserve all coded blocks and put the
// EMDF pair exclusively in its trailer, as required by TS 103 420 clause 8.2.
func dependentTone(t testing.TB, stereo []byte, mask int, aux []byte) []byte {
	t.Helper()
	const size = 864
	var w writer
	w.put(0x0b77, 16)
	w.put(1, 2)
	w.put(0, 3)
	w.put(size/2-1, 11)
	for i := 32; i < (len(stereo)-4)*8; i++ {
		if i == 51 { // after the fixture's dialnorm and compre=0
			if mask == 0 {
				w.put(0, 1)
			} else {
				w.put(1, 1)
				w.put(mask, 16)
			}
		}
		// The second stereo fixture frame has independent-only converter
		// strategies at bit 87 and six convsnroffste flags at these offsets.
		if i >= 87 && i < 97 {
			continue
		}
		switch i {
		case 1005, 1855, 2700, 3545, 4390, 5235:
			if stereo[i/8]>>(7-i%8)&1 != 0 {
				t.Fatal("fixture SNR offset changed")
			}
			continue
		}
		w.put(int(stereo[i/8])>>(7-i%8), 1)
	}
	p := make([]byte, size)
	copy(p, w.buf)
	copy(p[size-4-len(aux):], aux)
	p[size-4] = byte(len(aux) >> 3)
	p[size-3] = byte(len(aux)<<5 | 2)
	sealPacket(t, p)
	return p
}

func TestDependentReappearsAfterGap(t *testing.T) {
	raw, err := os.ReadFile("../../eac3/testdata/tones_48k_stereo_192k.eac3")
	if err != nil {
		t.Fatal(err)
	}
	main, err := os.ReadFile("../../eac3/testdata/tones_48k_5p1_384k.eac3")
	if err != nil {
		t.Fatal(err)
	}
	d0 := dependentTone(t, raw[768:1536], 0x10, nil)
	packet := bytes.Join([][]byte{main[:1536], d0}, nil)
	d := eac3.NewDecoder()
	d.SetDecodeDependent(true)
	d.SetDither(false)
	decode := func(b []byte) {
		t.Helper()
		if err := d.DecodeFrame(b); err != nil {
			t.Fatal(err)
		}
	}
	decode(packet)
	cold := slices.Clone(d.Dependent().Samples(0))
	decode(packet)
	if slices.Equal(cold, d.Dependent().Samples(0)) {
		t.Fatal("continuous D0 lost IMDCT overlap")
	}
	decode(main[:1536])
	decode(packet)
	if !slices.Equal(cold, d.Dependent().Samples(0)) {
		t.Fatal("D0 reused overlap from before the gap")
	}
}

func TestDependentDownmix(t *testing.T) {
	raw, err := os.ReadFile("../../eac3/testdata/tones_48k_stereo_192k.eac3")
	if err != nil {
		t.Fatal(err)
	}
	main, err := os.ReadFile("../../eac3/testdata/tones_48k_5p1_384k.eac3")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mask, dmx, ch int
		want          error
	}{
		{0x10, 2, 5, nil}, {0x10, 4, 6, nil}, {0x200, 1, 6, nil},
		{0xc000, 3, 2, nil}, {0xa000, 0, 1, nil}, {0, 0, 0, nil},
		{0x200, 2, 6, ErrUnsupported}, {0x10, 1, 6, ErrUnsupported},
		{0x0040, 4, 6, ErrUnsupported}, {0x8000, 0, 1, ErrInvalid},
	} {
		d := eac3.NewDecoder()
		d.SetDRCScale(0)
		d.SetDither(false)
		var dec, direct Decoder
		for seq := range 3 {
			i0 := main[seq*1536:][:1536]
			stereo := raw[768:1536]
			aux := testAux(objectPayload(31, 0, 0), jocPayload(tc.dmx, seq, tc.ch))
			d0 := dependentTone(t, stereo, tc.mask, aux)
			packet := bytes.Join([][]byte{i0, d0}, nil)
			if seq == 0 {
				if err := d.DecodeFrame(packet); err != nil || d.Dependent() != nil || len(d.AuxData()) != 0 || d.OutputChannels() != 6 {
					t.Fatalf("default core changed: %v", err)
				}
				d.Reset()
				d.SetDecodeDependent(true)
			}
			if err := d.DecodeFrame(packet); err != nil {
				t.Fatal(err)
			}
			dep := d.Dependent()
			if dep == nil || dep.DRCScale() != 0 || !bytes.Equal(d.AuxData(), aux) || d.OutputChannels() != 6 {
				t.Fatalf("D0 map %#x", tc.mask)
			}
			f, err := dec.Decode(d)
			if !errors.Is(err, tc.want) {
				t.Fatalf("mask %#x dmx %d: %v, want %v", tc.mask, tc.dmx, err, tc.want)
			}
			if tc.want != nil {
				break
			}
			// Independent reconstruction with explicitly selected D0 plane.
			n := 5
			if tc.ch >= 5 {
				n = 7
			}
			pcm := testPlanes(n)
			src := 1
			if tc.ch == 0 || tc.ch == 5 {
				src = 0
			}
			pcm[tc.ch] = dep.Samples(src)
			want, err := direct.DecodePCM(aux, pcm, d.Samples(5))
			if err != nil || (f == nil) != (want == nil) || f != nil && f.PCM != want.PCM {
				t.Fatalf("misrouted D0 map %#x: %v", tc.mask, err)
			}
			if seq == 2 {
				if f.PCM[1] == [Samples]float32{} {
					t.Fatal("silent dependent fixture")
				}
				if err := d.DecodeFrame(i0); err != nil || d.Dependent() != nil || len(d.AuxData()) != 0 {
					t.Fatal("stale D0", err)
				}
			}
		}
	}
}
