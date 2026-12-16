package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestHeightLayoutsFromWAV(t *testing.T) {
	for _, tc := range []struct{ source, want speakerLayout }{
		{layout71, layout71}, {layout512, layout512}, {0x503f, layout512}, {layout714, layout714},
	} {
		ch := tc.source.channels()
		wav := make([]byte, 68+ch*4)
		le := binary.LittleEndian
		copy(wav, "RIFF")
		le.PutUint32(wav[4:], uint32(len(wav)-8))
		copy(wav[8:], "WAVEfmt ")
		le.PutUint32(wav[16:], 40)
		le.PutUint16(wav[20:], 0xfffe)
		le.PutUint16(wav[22:], uint16(ch))
		le.PutUint32(wav[24:], 48000)
		le.PutUint16(wav[34:], 32)
		le.PutUint16(wav[36:], 22)
		le.PutUint16(wav[38:], 32)
		le.PutUint32(wav[40:], uint32(tc.source))
		le.PutUint16(wav[44:], 3)
		copy(wav[60:], "data")
		le.PutUint32(wav[64:], uint32(4*ch))
		d, _, err := NewDecoder(bytes.NewReader(wav))
		if err != nil {
			t.Fatal(err)
		}
		if ChannelMask(d) != uint32(tc.source) {
			t.Fatal("dropped mask")
		}
		s, err := ReadSound(d)
		if err != nil {
			t.Fatal(err)
		}
		p := s.NewPlayer()
		if p.v.layout != tc.want {
			t.Fatalf("source %x: layout %x, want %x", tc.source, p.v.layout, tc.want)
		}
		p.Close()
	}
}

func TestHeightMixerRouting(t *testing.T) {
	for _, tc := range []struct {
		src, dst speakerLayout
		order    []int
	}{
		{layout714, layout714, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}},
		{layout512, layout512, []int{0, 1, 2, 3, 4, 5, 6, 7}},
		{layout512, layout71, []int{0, 1, 2, 3, 6, 7, 0, 1}},
		{layout71, layout512, []int{0, 1, 2, 3, 4, 5, 4, 5}},
		{layout714, layout512, []int{0, 1, 2, 3, 4, 5, 4, 5, 6, 7, 6, 7}},
		{layout714, layout51, []int{0, 1, 2, 3, 4, 5, 4, 5, 0, 1, 4, 5}},
		{layout512, layout714, []int{0, 1, 2, 3, 6, 7, 8, 9}},
		{layout71, layout714, []int{0, 1, 2, 3, 4, 5, 6, 7}},
		{layout714, layout71, []int{0, 1, 2, 3, 4, 5, 6, 7, 0, 1, 4, 5}},
		{layout714, stereoLayout, []int{0, 1, -2, -1, 0, 1, 0, 1, 0, 1, 0, 1}},
	} {
		src, dst := tc.src.channels(), tc.dst.channels()
		setupChannels(t, dst)
		mu.Lock()
		outLayout = tc.dst
		mu.Unlock()
		for _, rate := range []int{48000, 44100} {
			for c, want := range tc.order {
				pcm := make([]float32, 1024*src)
				for i := range 1024 {
					pcm[i*src+c] = .5
				}
				s := NewSound(rate, src, pcm)
				s.mask = uint32(tc.src)
				p := s.Play()
				out := renderCh(672, dst)
				p.Close()
				for i := 320; i < 672; i++ {
					for j, v := range out[i*dst : (i+1)*dst] {
						if math.IsNaN(float64(v)) || (v > 0) != (j == want || want == -2) {
							t.Fatalf("%x -> %x, rate %d frame %d channel %d -> %d = %g, want route %d", tc.src, tc.dst, rate, i, c, j, v, want)
						}
					}
				}
			}
		}
	}
}

func TestSameWidthLayoutChange(t *testing.T) {
	setupChannels(t, 8)
	s := NewSound(defaultRate, 8, make([]float32, 8*512))
	p := s.Play()
	_, first, _ := outputFormat()
	s.mask = uint32(layout512)
	q := s.Play()
	_, second, _ := outputFormat()
	q.Close()
	p.Close()
	if first != layout71 || second != layout512 {
		t.Fatalf("device would not reopen: %x -> %x", first, second)
	}
}

type stereoOnly struct{ called bool }

func (s *stereoOnly) Reset()                 {}
func (s *stereoOnly) Process([]float32, int) { s.called = true }

func TestHeightProcessorIsolation(t *testing.T) {
	setupChannels(t, 12)
	data := make([]float32, 1024*12)
	data[11] = .25
	s := NewSound(defaultRate, 12, data).NewPlayer()
	defer s.Close()
	eq, err := (Equalizer{PreampDB: 6.0206, Bands: []EQBand{{Frequency: 800, Q: 1, GainDB: 3}}}).NewProcessor()
	if err != nil {
		t.Fatal(err)
	}
	old := &stereoOnly{}
	s.SetProcessor(Chain{eq, old})
	s.Play()
	pcm := renderCh(512, 12)
	if old.called || pcm[11] < .5 {
		t.Fatal("invalid processor dispatch", old.called, pcm[11])
	}
	for i, v := range pcm {
		if i%12 != 11 && v != 0 {
			t.Fatalf("filtered sample reached speaker %d", i%12)
		}
	}
}
