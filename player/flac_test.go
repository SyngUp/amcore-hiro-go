package player

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cache"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	flacpcm "github.com/tphakala/go-flac/pcm"
)

type testFLACSpec struct {
	sampleRate int
	channels   int
	bitDepth   int
	frames     int
	seekTable  bool
	tags       map[string]string
	padding    int
}

func makeTestFLAC(t *testing.T, spec testFLACSpec) ([]byte, []float32) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.flac")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := flacpcm.Config{
		SampleRate: spec.sampleRate,
		Channels:   spec.channels,
		BitDepth:   spec.bitDepth,
	}
	if spec.seekTable {
		cfg.SeekTableInterval = spec.sampleRate / 4
	}
	enc, err := flacpcm.NewEncoder(f, cfg)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	bytesPS := (spec.bitDepth + 7) / 8
	scale := float64(int64(1) << (spec.bitDepth - 1))
	maxPos := int32((int64(1) << (spec.bitDepth - 1)) - 1)
	pcm := make([]byte, spec.frames*spec.channels*bytesPS)
	want := make([]float32, spec.frames*spec.channels)
	pos := 0
	for i := range spec.frames {
		for ch := range spec.channels {
			freq := 220.0 + float64(ch)*110.0
			v := 0.5 * math.Sin(2*math.Pi*freq*float64(i)/float64(spec.sampleRate))
			q := int32(math.Round(v * scale))
			if q > maxPos {
				q = maxPos
			}
			want[i*spec.channels+ch] = float32(float64(q) / scale)
			for b := range bytesPS {
				pcm[pos+b] = byte(q >> (8 * b))
			}
			pos += bytesPS
		}
	}
	if _, err := enc.Write(pcm); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.tags) > 0 || spec.padding > 0 {
		raw = injectFLACMetadata(t, raw, spec.tags, spec.padding)
	}
	return raw, want
}

// injectFLACMetadata inserts optional VORBIS_COMMENT and PADDING blocks right
// after STREAMINFO while keeping the existing last-metadata flag valid.
func injectFLACMetadata(t *testing.T, raw []byte, tags map[string]string, padding int) []byte {
	t.Helper()
	if len(raw) < 42 || string(raw[:4]) != "fLaC" {
		t.Fatal("invalid base FLAC")
	}
	// Walk existing metadata blocks to find the start of audio frames.
	off := 4
	var blocks [][]byte
	for {
		hdr := raw[off : off+4]
		isLast := (hdr[0] & 0x80) != 0
		length := int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3])
		blk := append([]byte(nil), raw[off:off+4+length]...)
		blk[0] &^= 0x80
		blocks = append(blocks, blk)
		off += 4 + length
		if isLast {
			break
		}
	}
	audioData := raw[off:]

	if len(tags) > 0 {
		var vc bytes.Buffer
		vendor := "amcore-test"
		_ = binary.Write(&vc, binary.LittleEndian, uint32(len(vendor)))
		vc.WriteString(vendor)
		_ = binary.Write(&vc, binary.LittleEndian, uint32(len(tags)))
		for k, v := range tags {
			entry := k + "=" + v
			_ = binary.Write(&vc, binary.LittleEndian, uint32(len(entry)))
			vc.WriteString(entry)
		}
		payload := vc.Bytes()
		hdr := []byte{4, byte(len(payload) >> 16), byte(len(payload) >> 8), byte(len(payload))}
		blocks = append(blocks, append(hdr, payload...))
	}
	if padding > 0 {
		hdr := []byte{1, byte(padding >> 16), byte(padding >> 8), byte(padding)}
		blocks = append(blocks, append(hdr, make([]byte, padding)...))
	}
	blocks[len(blocks)-1][0] |= 0x80

	var out bytes.Buffer
	out.WriteString("fLaC")
	for _, b := range blocks {
		out.Write(b)
	}
	out.Write(audioData)
	return out.Bytes()
}

func TestProbeFileFLACAndM4A(t *testing.T) {
	t.Parallel()

	raw, _ := makeTestFLAC(t, testFLACSpec{
		sampleRate: 96000,
		channels:   2,
		bitDepth:   24,
		frames:     48000,
		padding:    64 << 10,
		tags: map[string]string{
			"REPLAYGAIN_TRACK_GAIN": "-7.50 dB",
			"REPLAYGAIN_TRACK_PEAK": "0.985000",
			"REPLAYGAIN_ALBUM_GAIN": "-6.25 dB",
			"REPLAYGAIN_ALBUM_PEAK": "0.992000",
		},
	})
	info, err := ProbeFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("ProbeFile(FLAC): %v", err)
	}
	if info.Type != "flac" || info.Codec != "flac" || info.SampleRate != 96000 || info.BitDepth != 24 || info.Size != int64(len(raw)) {
		t.Fatalf("unexpected FLAC StreamInfo: %+v", info)
	}
	if math.Abs(info.Gain-(-5.50)) > 1e-6 || math.Abs(info.Peak-0.985) > 1e-6 {
		t.Fatalf("unexpected track loudness: gain=%v peak=%v", info.Gain, info.Peak)
	}
	if math.Abs(info.AlbumGain-(-4.25)) > 1e-6 || math.Abs(info.AlbumPeak-0.992) > 1e-6 {
		t.Fatalf("unexpected album loudness: gain=%v peak=%v", info.AlbumGain, info.AlbumPeak)
	}

	// Verify existing M4A fixtures still probe accurately.
	for _, tc := range []struct {
		file, codec string
		bitDepth    int
	}{
		{"seek.m4a", "alac", 16},
		{"seek-aac.m4a", "aac", 0},
	} {
		f, err := os.Open(filepath.Join("testdata", tc.file))
		if err != nil {
			t.Fatal(err)
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			t.Fatal(err)
		}
		got, err := ProbeFile(f, fi.Size())
		f.Close()
		if err != nil {
			t.Fatalf("ProbeFile(%s): %v", tc.file, err)
		}
		if got.Type != "m4a" || got.Codec != tc.codec || got.SampleRate != 44100 {
			t.Fatalf("ProbeFile(%s) = %+v", tc.file, got)
		}
		if tc.bitDepth > 0 && got.BitDepth != tc.bitDepth {
			t.Fatalf("ProbeFile(%s) bitDepth = %d, want %d", tc.file, got.BitDepth, tc.bitDepth)
		}
	}

	// Corrupt / non-audio data must fail with audio.ErrFormat.
	if _, err := ProbeFile(bytes.NewReader([]byte("not audio at all!!")), 18); !errors.Is(err, audio.ErrFormat) {
		t.Fatalf("expected audio.ErrFormat, got %v", err)
	}
	// Truncated FLAC with no audio frame sync must fail.
	if _, err := ProbeFile(bytes.NewReader(raw[:42]), 42); !errors.Is(err, audio.ErrFormat) {
		t.Fatalf("expected audio.ErrFormat for truncated FLAC, got %v", err)
	}
}

func TestFLACDecoderBitAccuracyAndSeek(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		rate      int
		ch        int
		bits      int
		seekTable bool
	}{
		{"16bit-44k-stereo", 44100, 2, 16, true},
		{"24bit-96k-stereo-notable", 96000, 2, 24, false},
		{"16bit-48k-mono", 48000, 1, 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			frames := tc.rate // 1 second
			raw, want := makeTestFLAC(t, testFLACSpec{
				sampleRate: tc.rate,
				channels:   tc.ch,
				bitDepth:   tc.bits,
				frames:     frames,
				seekTable:  tc.seekTable,
			})
			dec, err := newFLACDecoder(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("newFLACDecoder: %v", err)
			}
			if dec.SampleRate() != tc.rate || dec.Channels() != tc.ch || dec.Len() != int64(frames) {
				t.Fatalf("meta = (%d Hz, %d ch, %d frames)", dec.SampleRate(), dec.Channels(), dec.Len())
			}

			var got []float32
			buf := make([]float32, 1024*tc.ch)
			for {
				n, err := dec.Read(buf)
				if n > 0 {
					got = append(got, buf[:n]...)
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
			}
			if len(got) != len(want) {
				t.Fatalf("decoded %d samples, want %d", len(got), len(want))
			}
			for i := range want {
				if diff := math.Abs(float64(got[i] - want[i])); diff > 1e-6 {
					t.Fatalf("sample %d: got %g, want %g (diff %g)", i, got[i], want[i], diff)
				}
			}

			// Verify sample-accurate seeks across multiple targets.
			for _, target := range []int64{0, 1, 4095, 4096, int64(frames / 2), int64(frames - 10), 1234} {
				if err := dec.SetPosition(target); err != nil {
					t.Fatalf("SetPosition(%d): %v", target, err)
				}
				probe := make([]float32, 8*tc.ch)
				n, err := dec.Read(probe)
				if err != nil && !errors.Is(err, io.EOF) {
					t.Fatalf("Read after seek(%d): %v", target, err)
				}
				if n < tc.ch {
					t.Fatalf("Read after seek(%d) returned %d samples", target, n)
				}
				base := int(target) * tc.ch
				for i := range n {
					if diff := math.Abs(float64(probe[i] - want[base+i])); diff > 1e-6 {
						t.Fatalf("seek(%d) sample +%d: got %g, want %g", target, i, probe[i], want[base+i])
					}
				}
			}
		})
	}
}

func TestOpenFileFLACAndBitPerfectEligible(t *testing.T) {
	t.Parallel()

	raw, _ := makeTestFLAC(t, testFLACSpec{
		sampleRate: 96000,
		channels:   2,
		bitDepth:   24,
		frames:     96000 * 2,
		seekTable:  true,
		tags: map[string]string{
			"REPLAYGAIN_TRACK_GAIN": "-8.0 dB",
			"REPLAYGAIN_TRACK_PEAK": "0.95",
		},
	})
	path := filepath.Join(t.TempDir(), "hires.flac")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(Events{})
	defer e.Close()
	e.SetVolume(0)
	c := NewCache(t.TempDir(), 4<<20)
	e.SetCache(c)

	h, err := e.OpenFile(t.Context(), FileRequest{Path: path, TrackID: "flac-1", Key: "k1"})
	if err != nil {
		t.Fatalf("OpenFile(FLAC): %v", err)
	}
	defer h.Close()

	f := h.Download.file
	if h.Info.Type != "flac" || h.Info.Codec != "flac" || h.Format.SampleRate != 96000 || h.Format.BitDepth != 24 || h.Duration < 1900*time.Millisecond {
		t.Fatalf("unexpected handle: info=%+v format=%+v dur=%v", h.Info, h.Format, h.Duration)
	}
	if math.Abs(h.Info.Gain-(-6.0)) > 1e-6 || math.Abs(h.Info.Peak-0.95) > 1e-6 {
		t.Fatalf("expected ReplayGain->SoundCheck gain=-6 peak=0.95, got %+v", h.Info)
	}
	if !h.directEligible() {
		t.Fatal("expected 24-bit stereo FLAC handle to be bit-perfect directEligible")
	}
	if _, err := e.Activate(h, ActivationRequest{Paused: true, Position: 500 * time.Millisecond}); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if p := e.SignalPath(); !p.Verified || p.TrackID != "flac-1" || p.Source.Codec != "flac" || p.Decoded.Codec != "flac" || p.Decoded.BitDepth != 24 || p.Decoded.SampleRate != 96000 {
		t.Fatalf("unexpected SignalPath: %+v", p)
	}
	if _, err := e.Seek(time.Second); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	e.Stop()
	if c.Size() != 0 {
		t.Fatal("local FLAC file should not be copied into cache")
	}
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatal("FLAC track not released after stop")
	}
	if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("FLAC file still open after stop: %v", err)
	}
}

func TestOpenTrackRemoteHTTPFLACAndCache(t *testing.T) {
	t.Parallel()

	raw, _ := makeTestFLAC(t, testFLACSpec{
		sampleRate: 48000,
		channels:   2,
		bitDepth:   16,
		frames:     48000 * 2,
		seekTable:  true,
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/flac")
		if r.URL.Path == "/chunked" {
			// Omit Content-Length to test unknown-length streaming FLAC.
			fl, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			if fl != nil {
				fl.Flush()
			}
			return
		}
		http.ServeContent(w, r, "track.flac", time.Unix(1, 0), bytes.NewReader(raw))
	}))
	defer srv.Close()

	e := NewEngine(Events{})
	defer e.Close()
	e.SetVolume(0)
	c := NewCache(t.TempDir(), 8<<20)
	e.SetCache(c)

	// 1. Remote HTTP FLAC with Content-Type MIME string ("audio/flac") as remoteBridge sends.
	h, err := e.OpenTrack(t.Context(), TrackRequest{
		TrackID: "remote-flac",
		Quality: "lossless",
		URL:     srv.URL + "/track.flac",
		Info: &StreamInfo{
			Type:    "audio/flac",
			Quality: "lossless",
			Size:    int64(len(raw)),
		},
	})
	if err != nil {
		t.Fatalf("OpenTrack(HTTP FLAC): %v", err)
	}
	if h.Format.Codec != "flac" || h.Format.SampleRate != 48000 || h.Format.BitDepth != 16 {
		h.Close()
		t.Fatalf("unexpected remote FLAC format: %+v", h.Format)
	}
	if _, err := e.Activate(h, ActivationRequest{Paused: true}); err != nil {
		h.Close()
		t.Fatalf("Activate remote FLAC: %v", err)
	}
	if _, err := e.Seek(time.Second); err != nil {
		t.Fatalf("Seek remote FLAC: %v", err)
	}
	e.Stop()
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatal("remote FLAC track not released")
	}

	// Wait briefly for cache keep to finish and verify CacheStats/Lookup/ClearCache include .flac.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Size() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c.Size() == 0 {
		t.Fatal("expected HTTP FLAC stream to be kept in cache")
	}
	rep, err := c.CacheStats(t.Context())
	if err != nil || rep[cache.Audio].Bytes == 0 {
		t.Fatalf("CacheStats did not count cached .flac: rep=%+v err=%v", rep, err)
	}
	dl, st, ok := c.Lookup("remote-flac", "lossless")
	if !ok || dl == nil || st == nil || st.Type != "flac" {
		t.Fatalf("Cache.Lookup(remote-flac) = (%v, %+v, %v)", dl, st, ok)
	}
	dl.Close()
	if err := c.ClearCache(t.Context(), cache.Audio); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if c.Size() != 0 {
		t.Fatalf("expected ClearCache to remove .flac entries, remaining size=%d", c.Size())
	}

	// 2. Chunked HTTP FLAC without Content-Length or Type hint (magic detection + forward-only).
	h2, err := e.OpenTrack(t.Context(), TrackRequest{
		TrackID: "chunked-flac",
		URL:     srv.URL + "/chunked",
	})
	if err != nil {
		t.Fatalf("OpenTrack(chunked FLAC): %v", err)
	}
	defer h2.Close()
	if h2.Format.Codec != "flac" || h2.Format.SampleRate != 48000 || h2.Format.BitDepth != 16 {
		t.Fatalf("unexpected chunked FLAC format: %+v", h2.Format)
	}
}
