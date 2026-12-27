package player

import (
	"context"
	"errors"
	"io"

	"github.com/SyngUp/amcore-hiro-go/player/audio"
	mygoaudio "github.com/egoist/mygo/audio"
)

// DecodeFileTo16k reads up to the first five minutes of a local audio file
// for recognition. It streams source frames into 16 kHz mono PCM, so the
// caller need not buffer the file or truncate a container to fit the clip
// limit. The caller retains ownership of src and sets the file size policy.
func DecodeFileTo16k(ctx context.Context, src io.ReaderAt, size int64) ([]int16, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src == nil || size < 12 {
		return nil, ErrUnsupportedClipFormat
	}
	r := io.NewSectionReader(clipReader{ctx, src}, 0, size)
	dec, err := openClipDecoder(r)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	pcm, err := audio.ReadMono16k(ctx, dec, maxClipDecodeSeconds)
	if err == nil && len(pcm) == 0 {
		return nil, ErrUnsupportedClipFormat
	}
	return pcm, err
}

// Check cancellation during container indexing too, before the first frame.
type clipReader struct {
	ctx context.Context
	src io.ReaderAt
}

func (r clipReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.ReadAt(p, off)
}

func openClipDecoder(r *io.SectionReader) (audio.Decoder, error) {
	var head [12]byte
	if _, err := r.ReadAt(head[:], 0); err != nil {
		return nil, err
	}
	if isFLACClip(head[:]) {
		return newFLACDecoderWithLimit(r, audio.MaxChannels)
	}
	// MyGo recognizes WAV, MP4 and ADTS (including ID3-prefixed AAC).
	dec, _, err := mygoaudio.NewDecoder(r)
	if errors.Is(err, mygoaudio.ErrFormat) {
		if isMP3Header(head[:]) {
			return newMP3Decoder(r)
		}
		return nil, ErrUnsupportedClipFormat
	}
	return dec, err
}
