package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
)

func TestSeekDoesNotRebufferWhileFindingPackets(t *testing.T) {
	t.Parallel()
	d := newTestDownload()
	defer d.Close()
	waiting := make(chan struct{}, 1)
	f := &downloadFile{dl: d, now: func() time.Time {
		select {
		case waiting <- struct{}{}:
		default:
		}
		return time.Now()
	}, rebufferBPS: 16000, isStarved: func() bool { return true }}
	s := &DecodedStream{file: f, Decoder: packetSeek{file: f}}
	done := make(chan error, 1)
	go func() { done <- s.SetPosition(80) }()
	<-waiting
	d.write(make([]byte, 81))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("seek waited for audio beyond the requested packet")
	}
}

type packetSeek struct{ file *downloadFile }

func (p packetSeek) SetPosition(frame int64) error {
	_, err := p.file.ReadAt(make([]byte, 1), frame)
	return err
}
func (packetSeek) Len() int64                  { return 100 }
func (packetSeek) SampleRate() int             { return 44100 }
func (packetSeek) Channels() int               { return 2 }
func (packetSeek) Read([]float32) (int, error) { return 0, io.EOF }

func indexedAAC(t *testing.T, ctx context.Context, cdn *httptest.Server, b []byte) *Download {
	t.Helper()
	off := []int{883, 8746, 17081, 25620, 34330, 43128, len(b)}
	var segments []stream.MediaSegment
	for i, start := range off[:len(off)-1] {
		segments = append(segments, stream.MediaSegment{Offset: int64(start), Length: int64(off[i+1] - start), Duration: float64(22*1024) / 44100})
	}
	open := stream.IndexedMedia{
		URL: cdn.URL, Client: cdn.Client(), Init: stream.Prefix{Data: b[:883], Total: int64(len(b))}, Segments: segments,
		Transform: func(_ context.Context, w io.Writer, r io.Reader) error { _, err := io.Copy(w, r); return err },
	}.OpenStream()
	if open == nil {
		t.Fatal("valid index rejected")
	}
	return StartDownload(ctx, "", 0, nil, nil, DownloadOptions{Open: open})
}

func TestSeekPastStalledPrefix(t *testing.T) {
	t.Parallel()
	b := readFixture(t, "seek-aac-frag.m4a")
	pcm := decodeAll(t, b)
	target := make(chan struct{}, 1)
	release := make(chan struct{})
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=883-51511":
			w.Header().Set("Content-Range", "bytes 883-51511/51512")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(b[883:8746])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		case "bytes=34330-51511":
			select {
			case target <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		default:
			t.Errorf("unexpected range %q", r.Header.Get("Range"))
		}
		http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader(b))
	}))
	defer cdn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d := indexedAAC(t, ctx, cdn, b)
	defer d.Close()
	s, err := OpenMP4Stream(d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	read, stop := context.WithCancel(ctx)
	s.SetReadContext(read)
	done := make(chan error, 1)
	go func() { done <- s.SetPosition(100000) }()
	select {
	case <-target:
	case <-ctx.Done():
		t.Fatal("did not jump past the stalled prefix")
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted seek: %v", err)
	}
	s.SetReadContext(ctx)
	close(release)
	for _, frame := range []int64{4000, 100000, 4096} {
		if err := s.SetPosition(frame); err != nil {
			t.Fatal(err)
		}
		buf := make([]float32, 4096)
		n, err := s.Read(buf)
		if err != nil || n == 0 || snr(buf[:n], pcm[frame*2:]) < 18 {
			t.Fatalf("wrong samples at %d: n=%d err=%v snr=%.1f", frame, n, err, snr(buf[:n], pcm[frame*2:]))
		}
	}
	if d.Done() || d.Progress() >= 0.5 {
		t.Fatal("a jump must not populate the complete file or its watermark")
	}
	// End of the suffix must not seek the still-stalled main reader to EOF.
	tail, stopTail := context.WithTimeout(ctx, time.Second)
	defer stopTail()
	s.SetReadContext(tail)
	if err := s.SetPosition(100000); err != nil {
		t.Fatal(err)
	}
	buf := make([]float32, 4096)
	for {
		n, err := s.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil || n == 0 {
			t.Fatalf("tail stalled at %d: %v", s.pos, err)
		}
	}
	if s.pos != int64(len(pcm)/2) {
		t.Fatalf("tail ended at %d, want %d", s.pos, len(pcm)/2)
	}
}
