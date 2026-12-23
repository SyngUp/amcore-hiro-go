package player

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/spatial"
	mp3pcm "github.com/tphakala/go-mp3/pcm"
)

func makeTestMP3(t *testing.T, sampleRate, channels, frames int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.mp3")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := mp3pcm.NewEncoder(f, mp3pcm.Config{
		SampleRate: sampleRate,
		Channels:   channels,
		Bitrate:    192000,
	})
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	pcm := make([]byte, frames*channels*2)
	for i := range frames {
		for ch := range channels {
			freq := 220.0 + float64(ch)*110.0
			v := 0.5 * math.Sin(2*math.Pi*freq*float64(i)/float64(sampleRate))
			q := int16(math.Round(v * 32767))
			binary.LittleEndian.PutUint16(pcm[(i*channels+ch)*2:], uint16(q))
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
	return raw
}

func TestMP3ProbeAndOpenFile(t *testing.T) {
	t.Parallel()
	raw := makeTestMP3(t, 44100, 2, 44100/2)

	// Test both raw MP3 sync header and ID3v2-prefixed MP3.
	id3 := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 0}, raw...)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "raw", data: raw},
		{name: "id3", data: id3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			info, err := ProbeFile(bytes.NewReader(tc.data), int64(len(tc.data)))
			if err != nil {
				t.Fatalf("ProbeFile: %v", err)
			}
			if info.Type != "mp3" || info.Codec != "mp3" || info.SampleRate != 44100 {
				t.Fatalf("ProbeFile = %+v, want mp3 44100Hz", info)
			}

			p := filepath.Join(t.TempDir(), "track.mp3")
			if err := os.WriteFile(p, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			eng := NewEngine(Events{})
			defer eng.Close()
			eng.SetVolume(0)
			h, err := eng.OpenFile(t.Context(), FileRequest{Path: p, TrackID: "i.mp3", Key: "k-mp3"})
			if err != nil {
				t.Fatalf("OpenFile: %v", err)
			}
			defer h.Close()
			if h.Info.Type != "mp3" || h.Info.Codec != "mp3" || h.Format.SampleRate != 44100 || h.Format.Channels != 2 {
				t.Fatalf("handle info=%+v format=%+v, want mp3 44100Hz 2ch", h.Info, h.Format)
			}
		})
	}
}

func TestMP3StreamDecodeAndSeek(t *testing.T) {
	t.Parallel()
	raw := makeTestMP3(t, 44100, 2, 44100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "track.mp3", time.Time{}, bytes.NewReader(raw))
	}))
	defer srv.Close()

	dl := StartDownload(t.Context(), srv.URL, int64(len(raw)), nil, nil, DownloadOptions{Client: srv.Client()})
	defer dl.Close()

	dec, err := openAudioStream(dl, &StreamInfo{Type: "mp3", Size: int64(len(raw))}, false, nil, "", spatial.BinauralOptions{})
	if err != nil {
		t.Fatalf("openAudioStream: %v", err)
	}
	defer dec.Close()
	if dec.SampleRate() != 44100 || dec.Channels() != 2 {
		t.Fatalf("stream = %dHz %dch", dec.SampleRate(), dec.Channels())
	}
	buf := make([]float32, 2048)
	n, err := dec.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("Read: %v", err)
	}
	if n == 0 {
		t.Fatal("Read returned 0 samples")
	}
	if err := dec.SetPosition(11025); err != nil {
		t.Fatalf("SetPosition: %v", err)
	}
	n2, err := dec.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("Read after seek: %v", err)
	}
	if n2 == 0 {
		t.Fatal("Read after seek returned 0 samples")
	}
}

func TestMP3StreamStartsWithoutTailBytes(t *testing.T) {
	t.Parallel()
	// Encode a tagless CBR MP3 (no Xing/VBRI header) so go-mp3 would normally
	// try SeekEnd to inspect the last 128 bytes for ID3v1 / CBR duration.
	path := filepath.Join(t.TempDir(), "tagless.mp3")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := mp3pcm.NewEncoder(f, mp3pcm.Config{
		SampleRate:     44100,
		Channels:       2,
		Bitrate:        192000,
		OmitGaplessTag: true,
	})
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	pcm := make([]byte, 44100*2*2*2) // 2s stereo
	if _, err := enc.Write(pcm); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	releaseTail := make(chan struct{})
	defer close(releaseTail)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", itoa(len(raw)))
		w.WriteHeader(http.StatusOK)
		split := min(len(raw)/2, 16384)
		_, _ = w.Write(raw[:split])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseTail:
			_, _ = w.Write(raw[split:])
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	dl := StartDownload(t.Context(), srv.URL, int64(len(raw)), nil, nil, DownloadOptions{Client: srv.Client()})
	defer dl.Close()

	done := make(chan error, 1)
	go func() {
		dec, err := openAudioStream(dl, &StreamInfo{Type: "mp3", Size: int64(len(raw))}, false, nil, "", spatial.BinauralOptions{})
		if err != nil {
			done <- err
			return
		}
		defer dec.Close()
		buf := make([]float32, 2048)
		n, rerr := dec.Read(buf)
		if rerr != nil && rerr != io.EOF {
			done <- rerr
			return
		}
		if n == 0 {
			done <- io.ErrUnexpectedEOF
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tagless MP3 startup failed while tail withheld: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tagless MP3 startup blocked waiting for unbuffered tail bytes")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
