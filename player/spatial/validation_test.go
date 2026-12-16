package spatial

import (
	"io"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/eac3"
)

// Use a locally supplied clear file only. No account, network or media in
// the repository. Compare small windows instead of retaining a whole mix.
func TestLocalSpatialFile(t *testing.T) {
	path := os.Getenv("AMCORE_SPATIAL_TEST_FILE")
	if path == "" {
		t.Skip("set AMCORE_SPATIAL_TEST_FILE to a local EC-3 JOC MP4")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, layout := range []Layout{Surround714, Surround512, Binaural} {
		t.Run(string(layout), func(t *testing.T) {
			s, err := OpenMP4(f, layout)
			if err != nil {
				t.Fatal(err)
			}
			const window = 257
			buf := make([]float32, window*s.Channels())
			var samples int64
			var peak float32
			var checkpoints []int64
			var expected [][]float32
			var tail []float32
			var last int64
			for {
				n, err := s.Read(buf)
				if err == io.EOF {
					break
				}
				if err != nil || n == 0 || n%s.Channels() != 0 {
					t.Fatalf("at %d: %d, %v", samples, n, err)
				}
				for _, v := range buf[:n] {
					if math.IsInf(float64(v), 0) || math.IsNaN(float64(v)) {
						t.Fatalf("nonfinite sample after %d", samples)
					}
					peak = max(peak, abs(v))
				}
				if samples >= int64(len(checkpoints))*int64(s.SampleRate())*5 {
					checkpoints = append(checkpoints, samples)
					expected = append(expected, slices.Clone(buf[:n]))
				}
				tail = append(tail[:0], buf[:n]...)
				last = samples
				samples += int64(n / s.Channels())
			}
			if samples == 0 || samples != s.Len() || peak == 0 {
				t.Fatalf("%d frames, want %d, peak %g", samples, s.Len(), peak)
			}
			t.Logf("%d frames at %d Hz, peak %.6f", samples, s.SampleRate(), peak)
			checkpoints = append(checkpoints, last)
			expected = append(expected, tail)
			for i := len(checkpoints) - 1; i >= 0; i-- {
				offset := checkpoints[i]
				if err := s.SetPosition(offset); err != nil {
					t.Fatal(err)
				}
				got := buf[:len(expected[i])]
				for n := 0; n < len(got); {
					k, err := s.Read(got[n:])
					if err != nil || k == 0 {
						t.Fatalf("seek %d, read %d, %v", offset, k, err)
					}
					n += k
				}
				if !slices.Equal(got, expected[i]) {
					t.Fatalf("seek differs from continuous PCM at %d", offset)
				}
			}
		})
	}
}

// Match the full cost of a 15-row, 12-band, fine-resolution programme,
// including the LFE, moving pan gains and the two surround phase filters.
// Cycle over all non-splice sequence numbers so every iteration is a normal
// continuous frame. The backing tone comes from the repository fixture.
func benchmarkFrames() [][]byte {
	var j writer
	j.put(3, 3)
	j.put(14, 6)
	j.put(0, 3)
	j.put(128, 8)
	j.put(0, 10)
	for range 15 {
		j.put(1, 1)
		j.put(5, 3)
		j.put(4, 4)
	}
	for obj := range 15 {
		for ch := range 5 {
			for k := range 12 {
				j.symbol(denseFine, (obj+ch+k)%3)
			}
		}
	}
	frames := make([][]byte, 1023)
	for i := range frames {
		seq := i + 1
		j.buf[2] = j.buf[2]&0xf0 | byte(seq>>6)
		j.buf[3] = j.buf[3]&3 | byte(seq<<2)
		// Change X per frame without changing the number of active rows.
		var oa writer
		oa.put(0, 2)
		oa.put(15, 5)
		oa.put(3, 2)
		oa.put(0, 1)
		oa.put(1, 4)
		oa.element(1, objectElement((5+i)%63, 17, 2, 15))
		frames[i] = testAux(oa.buf, j.buf)
	}
	return frames
}

func BenchmarkSpatial(b *testing.B) {
	aux := benchmarkFrames()
	if m, err := ParseMetadata(aux[0]); err != nil || m.Rows != 15 || m.Row[14].Bands != 12 || !m.Row[14].Fine {
		b.Fatalf("benchmark metadata: %v", err)
	}
	b.Run("Metadata", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseMetadata(aux[0]); err != nil {
				b.Fatal(err)
			}
		}
	})
	fixture, err := os.ReadFile("../../eac3/testdata/tones_48k_5p1_384k.eac3")
	if err != nil {
		b.Fatal(err)
	}
	for _, layout := range []Layout{"", Surround714, Binaural} {
		name := string(layout)
		if name == "" {
			name = "Objects"
		}
		b.Run(name, func(b *testing.B) {
			core := eac3.NewDecoder()
			core.SetDRCScale(0)
			var decoder Decoder
			var planes [5][]float32
			var render *Renderer
			if layout != "" {
				r, err := NewRenderer(layout, 48000)
				if err != nil {
					b.Fatal(err)
				}
				render = r
			}
			out := make([]float32, layout.Channels()*Samples)
			index := 0
			step := func() {
				i := index % 32
				if err := core.DecodeFrame(fixture[i*1536:][:1536]); err != nil {
					b.Fatal(err)
				}
				for i, j := range [...]int{0, 2, 1, 3, 4} {
					planes[i] = core.Samples(j)
				}
				f, err := decoder.DecodePCM(aux[index%len(aux)], planes[:], core.Samples(5))
				if err != nil {
					b.Fatal(err)
				}
				if render != nil && f != nil {
					if err := render.Render(f, out); err != nil {
						b.Fatal(err)
					}
				}
				index++
			}
			step()
			b.ReportAllocs()
			for b.Loop() {
				step()
			}
			b.ReportMetric(float64(b.N)*Samples/48000/b.Elapsed().Seconds(), "x-real-time")
		})
	}
}
