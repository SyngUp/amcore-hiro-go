package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"

	mygomp4 "github.com/egoist/mygo/audio/mp4"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

var errNotBuffered = errors.New("player: packet not yet buffered")

// A seek window is a temporary decoder, never a second complete download.
// The ordinary transfer remains authoritative for the cache, previous seeks
// and the exact end of the track. Its completion also unblocks a stalled jump.
type seekWindow struct {
	audio.Decoder
	body   io.ReadCloser
	done   <-chan struct{}
	source *windowReader
}

func (s *DecodedStream) dropWindow() {
	if w := s.jump; w != nil {
		_ = w.body.Close()
		s.jump = nil
	}
}

func (s *DecodedStream) seekIndexed(frame int64) error {
	s.dl.mu.Lock()
	main := s.dl.indexed
	s.dl.mu.Unlock()
	if main == nil {
		return s.Decoder.SetPosition(frame)
	}
	select {
	case <-main.Done():
		return s.Decoder.SetPosition(frame)
	default:
	}
	// Ask the actual packet index, not a bitrate estimate. MyGo retains its
	// parser position on a non-EOF ReadAt failure.
	s.file.tryCached = true
	err := s.Decoder.SetPosition(frame)
	s.file.tryCached = false
	if !errors.Is(err, errNotBuffered) {
		return err
	}

	ctx := s.file.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var preroll int64
	if s.header.Codec == "mp4a" {
		preroll = 4096
	}
	offset, base := main.Locate(frame, preroll, s.SampleRate())
	if base == 0 {
		return s.Decoder.SetPosition(frame)
	}
	err = s.openWindow(ctx, main, offset, frame-base)
	if err == nil {
		return nil
	}
	s.dropWindow()
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Decoder.SetPosition(frame)
}

func (s *DecodedStream) openWindow(ctx context.Context, main *stream.Index, offset, local int64) error {
	body, resume, err := main.OpenWindow(ctx, offset)
	if err != nil {
		return err
	}
	defer resume()
	w := &seekWindow{body: body, done: main.Done(), source: &windowReader{src: body}}
	s.jump = w
	r := io.NewSectionReader(w.source, 0, math.MaxInt64)
	w.Decoder, err = mygomp4.NewDecoder(r)
	if err != nil {
		return err
	}
	if w.SampleRate() != s.SampleRate() || w.Channels() != s.ch {
		return ErrStreamChanged
	}
	if trim, ok := s.Decoder.(*pcmWindow); ok {
		local += trim.start
	}
	return w.SetPosition(local)
}

func (s *DecodedStream) readAudio(dst []float32) (int, error) {
	if w := s.jump; w != nil {
		if ctx := s.file.ctx; ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		select {
		case <-w.done:
		default:
			if trim, ok := s.Decoder.(*pcmWindow); ok {
				left := trim.Len() - s.pos
				if left <= 0 {
					s.dropWindow()
					return 0, io.EOF
				}
				dst = dst[:min(int64(len(dst)), left*int64(s.ch))]
			}
			n, err := w.Read(dst)
			if n > 0 {
				return n, nil
			}
			if ctx := s.file.ctx; ctx != nil && ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err == nil {
				return 0, io.ErrNoProgress
			}
			// The MP4 decoder may turn a truncated header into EOF. Only a
			// clean suffix end can finish without the original transfer.
			if err == io.EOF && w.source.err == io.EOF {
				s.dropWindow()
				return 0, io.EOF
			}
		}
		s.dropWindow()
		s.file.seeking = true
		err := s.Decoder.SetPosition(s.pos)
		s.file.seeking = false
		if err != nil {
			return 0, err
		}
	}
	return s.Decoder.Read(dst)
}

// MyGo reads the next fragment header before the last packet of the
// previous fragment. Retain a bounded lookbehind and pull only on demand.
type windowReader struct {
	src  io.Reader
	buf  bytes.Buffer
	base int64
	err  error
}

func (r *windowReader) ReadAt(p []byte, off int64) (int, error) {
	const keep = 2 << 20
	if off < r.base || len(p) > keep {
		return 0, errNotBuffered
	}
	for need := off + int64(len(p)) - r.base - int64(r.buf.Len()); need > 0; {
		if r.buf.Len() > keep {
			r.base += int64(len(r.buf.Next(r.buf.Len() - keep)))
		}
		n, err := io.CopyN(&r.buf, r.src, min(need, 64<<10))
		if err != nil {
			r.err = err
			return 0, err
		}
		need -= n
	}
	return copy(p, r.buf.Bytes()[off-r.base:]), nil
}
