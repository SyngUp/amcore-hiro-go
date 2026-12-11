package player

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	mygomp4 "github.com/egoist/mygo/audio/mp4"

	"github.com/SyngUp/amcore-hiro-go/mp4"
)

func TestSpectrumLazyAndActiveGating(t *testing.T) {
	const rate = 48000
	var active atomic.Bool
	s := newSpectrumGated(rate, &active)

	stereo := make([]float32, rate*2)
	for i := range rate {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/rate))
		stereo[2*i], stereo[2*i+1] = v, v
	}

	// Inactive: feed does not allocate PCM ring or record chunks.
	s.feed(0, stereo)
	if s.pcm != nil {
		t.Fatal("allocated PCM ring while spectrum inactive")
	}
	if _, ok := s.At(rate / 2); ok {
		t.Fatal("At succeeded for audio fed while inactive")
	}

	// Active: feed captures mono chunks lazily without running FFT until At().
	active.Store(true)
	s.feed(rate, stereo)
	if s.pcm == nil {
		t.Fatal("expected PCM ring after active feed")
	}
	targetChunk := int64(rate+rate/2) / fftSize
	idx := int(targetChunk % int64(len(s.ring)))
	if s.ring[idx].done {
		t.Fatal("FFT ran eagerly during feed instead of lazily in At")
	}
	bands, ok := s.At(rate + rate/2)
	if !ok {
		t.Fatal("At failed for captured chunk")
	}
	if !s.ring[idx].done {
		t.Fatal("At did not cache computed bands")
	}
	var peak float32
	for _, b := range bands {
		if b > peak {
			peak = b
		}
	}
	if peak < 0.4 {
		t.Fatalf("expected strong 440 Hz tone peak, got %v (bands=%v)", peak, bands)
	}
	// Second lookup returns cached bands identically.
	bands2, ok2 := s.At(rate + rate/2)
	if !ok2 || bands2 != bands {
		t.Fatalf("cached At mismatch: got (%v, %v), want (%v, true)", bands2, ok2, bands)
	}
}

func TestEngineSetSpectrumActive(t *testing.T) {
	eng := NewEngine(Events{}, WithSpectrum())
	defer eng.Close()
	if !eng.spectrumActive.Load() {
		t.Fatal("WithSpectrum should start active")
	}
	eng.SetSpectrumActive(false)
	if _, ok := eng.Levels(); ok {
		t.Fatal("Levels returned true while spectrum inactive")
	}
	eng.SetSpectrumActive(true)
	if !eng.spectrumActive.Load() {
		t.Fatal("SetSpectrumActive(true) did not re-enable spectrum")
	}
}

func TestALACCodecDecodesFFmpegStream(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH")
	}
	dir := t.TempDir()
	wavPath := filepath.Join(dir, "in.wav")
	m4aPath := filepath.Join(dir, "out.m4a")

	const rate = 48000
	const frames = rate / 2
	var wav bytes.Buffer
	dataSize := frames * 2 * 3
	wav.WriteString("RIFF")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(36+dataSize))
	wav.WriteString("WAVEfmt ")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(1))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(2))
	_ = binary.Write(&wav, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&wav, binary.LittleEndian, uint32(rate*2*3))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(2*3))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(24))
	wav.WriteString("data")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(dataSize))

	want := make([]float32, frames*2)
	const maxVal = float64((1 << 23) - 2)
	for i := range frames {
		l := int32(math.Round(0.6 * math.Sin(2*math.Pi*440*float64(i)/rate) * maxVal))
		r := int32(math.Round(0.5 * math.Cos(2*math.Pi*880*float64(i)/rate) * maxVal))
		want[2*i] = float32(l) / float32(1<<23)
		want[2*i+1] = float32(r) / float32(1<<23)
		wav.WriteByte(byte(l))
		wav.WriteByte(byte(l >> 8))
		wav.WriteByte(byte(l >> 16))
		wav.WriteByte(byte(r))
		wav.WriteByte(byte(r >> 8))
		wav.WriteByte(byte(r >> 16))
	}
	if err := os.WriteFile(wavPath, wav.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(ffmpegPath, "-v", "error", "-y", "-i", wavPath, "-c:a", "alac", "-sample_fmt", "s32p", m4aPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v (%s)", err, string(out))
	}
	data, err := os.ReadFile(m4aPath)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := mygomp4.NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if dec.SampleRate() != rate {
		t.Fatalf("SampleRate = %d, want %d", dec.SampleRate(), rate)
	}
	got := make([]float32, 0, len(want))
	buf := make([]float32, 4096)
	for {
		n, err := dec.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("decoded %d samples, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-6 {
			t.Fatalf("sample %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

func BenchmarkSpectrumFeedActive1s48k(b *testing.B) {
	const rate = 48000
	s := newSpectrum(rate)
	stereo := make([]float32, rate*2)
	for i := range rate {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/rate))
		stereo[2*i], stereo[2*i+1] = v, v
	}
	b.ReportAllocs()
	b.ResetTimer()
	var at int64
	for range b.N {
		s.feed(at, stereo)
		at += rate
	}
}

func BenchmarkSpectrumAt24fps(b *testing.B) {
	const rate = 48000
	s := newSpectrum(rate)
	stereo := make([]float32, rate*2)
	for i := range rate {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/rate))
		stereo[2*i], stereo[2*i+1] = v, v
	}
	s.feed(0, stereo)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		// Simulate 24 uncached FFT evaluations (1 second at 24 fps).
		for k := range 24 {
			chunk := int64(k)
			s.ring[chunk%int64(len(s.ring))].done = false
			_, _ = s.At(chunk * fftSize)
		}
	}
}

func BenchmarkALACCodec1s96k24bit(b *testing.B) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		b.Skip("ffmpeg not found on PATH")
	}
	dir := b.TempDir()
	wavPath := filepath.Join(dir, "in.wav")
	m4aPath := filepath.Join(dir, "out.m4a")
	const rate = 96000
	var wav bytes.Buffer
	dataSize := rate * 2 * 3
	wav.WriteString("RIFF")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(36+dataSize))
	wav.WriteString("WAVEfmt ")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(1))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(2))
	_ = binary.Write(&wav, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&wav, binary.LittleEndian, uint32(rate*2*3))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(2*3))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(24))
	wav.WriteString("data")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(dataSize))
	const maxVal = float64((1 << 23) - 2)
	for i := range rate {
		t := float64(i) / rate
		l := int32(math.Round((0.6*math.Sin(2*math.Pi*440*t) + 0.2*math.Cos(2*math.Pi*1100*t)) * maxVal))
		r := int32(math.Round((0.5*math.Cos(2*math.Pi*660*t) + 0.2*math.Sin(2*math.Pi*1650*t)) * maxVal))
		wav.WriteByte(byte(l))
		wav.WriteByte(byte(l >> 8))
		wav.WriteByte(byte(l >> 16))
		wav.WriteByte(byte(r))
		wav.WriteByte(byte(r >> 8))
		wav.WriteByte(byte(r >> 16))
	}
	if err := os.WriteFile(wavPath, wav.Bytes(), 0o644); err != nil {
		b.Fatal(err)
	}
	cmd := exec.Command(ffmpegPath, "-v", "error", "-y", "-i", wavPath, "-c:a", "alac", "-sample_fmt", "s32p", m4aPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("ffmpeg: %v (%s)", err, string(out))
	}
	f, err := os.Open(m4aPath)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		b.Fatal(err)
	}
	layout, err := mp4.InspectMP4Layout(f, st.Size())
	if err != nil {
		b.Fatal(err)
	}
	tr := layout.Tracks[0]
	pkts := make([][]byte, len(tr.Samples))
	for i, loc := range tr.Samples {
		buf := make([]byte, loc.Size)
		if _, err := f.ReadAt(buf, loc.Offset); err != nil {
			b.Fatal(err)
		}
		pkts[i] = buf
	}
	// Construct a 24-byte ALAC magic cookie from parsed params.
	cookie := make([]byte, 24)
	binary.BigEndian.PutUint32(cookie[0:4], tr.ALAC.MaxSamplesPerFrame)
	cookie[5] = tr.ALAC.SampleSize
	cookie[6] = tr.ALAC.RiceHistoryMult
	cookie[7] = tr.ALAC.RiceInitialHistory
	cookie[8] = tr.ALAC.RiceLimit
	cookie[9] = tr.ALAC.Channels
	binary.BigEndian.PutUint32(cookie[20:24], tr.ALAC.SampleRate)
	codec, err := openALACCodec(cookie)
	if err != nil {
		b.Fatal(err)
	}
	dst := make([]float32, 0, tr.ALAC.MaxSamplesPerFrame*2)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, pkt := range pkts {
			dst, err = codec.Decode(dst[:0], pkt)
			if err != nil {
				b.Fatal(err)
			}
		}
	}
	_ = time.Second
}
