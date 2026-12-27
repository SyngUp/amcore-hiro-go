package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

func buildClipTestWAV(sampleRate, channels, seconds int) []byte {
	frames := sampleRate * seconds
	dataBytes := frames * channels * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], uint16(channels))
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*channels*2))
	binary.LittleEndian.PutUint16(buf[32:34], uint16(channels*2))
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := range frames {
		s := int16(18000 * math.Sin(2*math.Pi*660*float64(i)/float64(sampleRate)))
		for c := range channels {
			binary.LittleEndian.PutUint16(buf[44+(i*channels+c)*2:], uint16(s))
		}
	}
	return buf
}

func TestDecodeClipTo16kFormats(t *testing.T) {
	t.Parallel()
	wav := buildClipTestWAV(44100, 2, 4)

	pcm, err := DecodeClipTo16k(context.Background(), "clip.wav", wav)
	if err != nil {
		t.Fatalf("decode WAV: %v", err)
	}
	want := 4 * recognize.TargetSampleRate
	if diff := len(pcm) - want; diff < -32 || diff > 32 {
		t.Fatalf("WAV len=%d, want ~%d", len(pcm), want)
	}

	// Verify canceled context is respected.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := DecodeClipTo16k(canceled, "clip.wav", wav); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if _, err := DecodeClipPureGo("empty.wav", nil); !errors.Is(err, ErrUnsupportedClipFormat) {
		t.Fatalf("expected ErrUnsupportedClipFormat for empty input, got %v", err)
	}

	// Verify ALAC M4A, AAC M4A, FLAC, and MP3 decode locally with zero CGO.
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return
	}
	td := t.TempDir()
	wavPath := filepath.Join(td, "in.wav")
	if err := os.WriteFile(wavPath, wav, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ext  string
		args []string
	}{
		{"alac_m4a", ".m4a", []string{"-c:a", "alac"}},
		{"aac_m4a", ".m4a", []string{"-c:a", "aac", "-b:a", "128k"}},
		{"aac_adts", ".aac", []string{"-c:a", "aac", "-b:a", "128k"}},
		{"flac", ".flac", []string{"-c:a", "flac"}},
		{"mp3", ".mp3", []string{"-c:a", "libmp3lame", "-b:a", "128k"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outPath := filepath.Join(td, tc.name+tc.ext)
			args := append([]string{"-v", "error", "-y", "-i", wavPath}, tc.args...)
			args = append(args, outPath)
			if out, err := exec.Command(ffmpegBin, args...).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg %s: %v (%s)", tc.name, err, out)
			}
			raw, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeClipPureGo(filepath.Base(outPath), raw)
			if err != nil {
				t.Fatalf("DecodeClipPureGo(%s): %v", tc.name, err)
			}
			if len(got) < 3*recognize.TargetSampleRate {
				t.Fatalf("%s decoded too few samples: %d", tc.name, len(got))
			}
			streamed, err := DecodeFileTo16k(t.Context(), bytes.NewReader(raw), int64(len(raw)))
			if err != nil || len(streamed) < 3*recognize.TargetSampleRate || recognize.PCMLevel(streamed) == 0 {
				t.Fatalf("stream %s: %d samples, err=%v", tc.name, len(streamed), err)
			}
		})
	}
}

func TestDecodeFileTo16kHiResFLAC(t *testing.T) {
	t.Parallel()
	for _, channels := range []int{2, 6} {
		checkHiResFLAC(t, channels)
	}
}

func checkHiResFLAC(t *testing.T, channels int) {
	t.Helper()
	const rate = 96000
	raw, samples := makeTestFLAC(t, testFLACSpec{
		sampleRate: rate, channels: channels, bitDepth: 24, frames: rate * recognize.MinClipSeconds,
	})
	got, err := DecodeFileTo16k(t.Context(), bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	want := recognize.DownmixAndResampleTo16k(samples, channels, rate)
	if len(got) != len(want) {
		t.Fatalf("minimum length clip: %d samples, want %d", len(got), len(want))
	}
	for i := range got {
		if delta := int(got[i]) - int(want[i]); delta < -1 || delta > 1 {
			t.Fatalf("sample %d = %d, want %d", i, got[i], want[i])
		}
	}
}

type cancelFileReader struct {
	*bytes.Reader
	cancel context.CancelFunc
}

func (r cancelFileReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= 44 {
		r.cancel()
	}
	return r.Reader.ReadAt(p, off)
}

func TestDecodeFileTo16kLargeFileAndCancel(t *testing.T) {
	t.Parallel()
	// A large trailing chunk must not be read or counted as audio.
	wav := buildClipTestWAV(44100, 2, 3)
	const size = 150 << 20
	got, err := DecodeFileTo16k(t.Context(), bytes.NewReader(wav), size)
	if err != nil || len(got) != 3*recognize.TargetSampleRate {
		t.Fatalf("large WAV: %d samples, err=%v", len(got), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := cancelFileReader{bytes.NewReader(wav), cancel}
	if got, err := DecodeFileTo16k(ctx, r, size); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("canceled mid-read: %d samples, err=%v", len(got), err)
	}
}
