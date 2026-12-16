package spatial

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
)

// ErrWAVTooLarge reports an export that would overflow RIFF's 32-bit sizes.
var ErrWAVTooLarge = errors.New("spatial: output exceeds the RIFF size limit")

const headerBytes = 80

// WriteWAV writes the remainder of the stream as unclipped, interleaved
// float32 WAVEFORMATEXTENSIBLE at w's current offset. It returns the number
// of complete PCM frames written. It backpatches the sizes on success and
// leaves w at the end of the data. The caller owns w and any partial output.
func (s *Stream) WriteWAV(ctx context.Context, w io.WriteSeeker) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ch := s.Channels()
	limit := int64(math.MaxUint32-(headerBytes-8)) / int64(4*ch)
	if s.Len()-s.pos > limit {
		return 0, ErrWAVTooLarge
	}
	start, err := w.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	var h [headerBytes]byte
	if err := writeFull(w, h[:]); err != nil {
		return 0, err
	}
	var count int64
	pcm := make([]float32, Samples*ch)
	data := make([]byte, 4*len(pcm))
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		n, err := s.Read(pcm)
		if err == io.EOF {
			break
		}
		if err != nil {
			return count, err
		}
		frames := int64(n / ch)
		if count+frames > limit {
			return count, ErrWAVTooLarge
		}
		for i, x := range pcm[:n] {
			binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(x))
		}
		if err := writeFull(w, data[:4*n]); err != nil {
			return count, err
		}
		count += frames
	}

	if _, err = w.Seek(start, io.SeekStart); err != nil {
		return count, err
	}
	size := uint32(count) * uint32(ch*4)
	le := binary.LittleEndian
	copy(h[:], "RIFF")
	le.PutUint32(h[4:], size+headerBytes-8)
	copy(h[8:], "WAVEfmt ")
	le.PutUint32(h[16:], 40)
	le.PutUint16(h[20:], 0xfffe)
	le.PutUint16(h[22:], uint16(ch))
	le.PutUint32(h[24:], uint32(s.SampleRate()))
	le.PutUint32(h[28:], uint32(ch*4*s.SampleRate()))
	le.PutUint16(h[32:], uint16(ch*4))
	le.PutUint16(h[34:], 32)
	le.PutUint16(h[36:], 22)
	le.PutUint16(h[38:], 32)
	le.PutUint32(h[40:], s.ChannelMask())
	// KSDATAFORMAT_SUBTYPE_IEEE_FLOAT, GUID in Windows byte order.
	copy(h[44:], []byte{3, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71})
	copy(h[60:], "fact")
	le.PutUint32(h[64:], 4)
	le.PutUint32(h[68:], uint32(count))
	copy(h[72:], "data")
	le.PutUint32(h[76:], size)
	if err = writeFull(w, h[:]); err != nil {
		return count, err
	}
	_, err = w.Seek(start+headerBytes+int64(size), io.SeekStart)
	return count, err
}

func writeFull(w io.Writer, b []byte) error {
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}
