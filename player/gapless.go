package player

import (
	"io"

	coremp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

// availableAudio snapshots only bytes the decoder has already received.
// Metadata probing must never make streaming wait for the next fragment.
type availableAudio struct{ d *Download }

func (a availableAudio) ReadAt(p []byte, offset int64) (int, error) {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	n, err := a.d.readAt(p, offset)
	if n < len(p) && err == nil {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (s *DecodedStream) readPlaybackHeader() error {
	s.dl.mu.Lock()
	available := s.dl.n
	s.dl.mu.Unlock()
	hdr, err := coremp4.ProbePlaybackHeader(availableAudio{s.dl}, available)
	if err != nil {
		// Optional metadata cannot make otherwise decodable music unplayable.
		// An unverified format is never eligible for direct output.
		s.headerErr = err
		return nil
	}
	s.header = hdr
	if start, n, ok := hdr.PCMWindow(s.SampleRate(), s.Len()); ok {
		w := &pcmWindow{Decoder: s.Decoder, start: start, length: n}
		if err := w.SetPosition(0); err != nil {
			return err
		}
		s.Decoder = w
	}
	if hdr.Codec == "alac" || hdr.Codec == "mp4a" {
		s.dl.seeks.configure(s)
	}
	return nil
}

type pcmWindow struct {
	audio.Decoder
	start, length, position int64
}

func (w *pcmWindow) Len() int64 { return w.length }
func (w *pcmWindow) SetPosition(frame int64) error {
	frame = min(max(frame, 0), w.length)
	if err := w.Decoder.SetPosition(w.start + frame); err != nil {
		return err
	}
	w.position = frame
	return nil
}
func (w *pcmWindow) Read(dst []float32) (int, error) {
	if w.position >= w.length {
		return 0, io.EOF
	}
	ch := int64(w.Channels())
	limit := min(int64(len(dst))/ch, w.length-w.position)
	n, err := w.Decoder.Read(dst[:limit*ch])
	w.position += int64(n) / ch
	return n, err
}
