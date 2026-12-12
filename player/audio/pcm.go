package audio

import (
	"encoding/binary"
	"math"
)

// PCM formats at a native write boundary. In the 32-bit container the
// significant 24 bits may be left (S32) or right (ALSA S24) justified.
type pcmFormat uint8

const (
	pcmFloat pcmFormat = iota
	pcm16
	pcm24Packed
	pcm24
	pcm32
)

func (f pcmFormat) width() int {
	switch f {
	case pcm16:
		return 2
	case pcm24Packed:
		return 3
	}
	return 4
}
func (f pcmFormat) String() string {
	switch f {
	case pcm16:
		return "s16le"
	case pcm24Packed:
		return "s24le"
	case pcm24:
		return "s24-in-32le"
	case pcm32:
		return "s32le"
	}
	return "float32"
}

// Signed 16- and 24-bit samples scaled by an exact power of two round-trip
// through float32. Lowering precision rounds and saturates instead of wrapping.
func (f pcmFormat) encode(dst []byte, samples []float32) []byte {
	size := len(samples) * f.width()
	if cap(dst) < size {
		dst = make([]byte, size)
	}
	dst = dst[:size]
	for i, s := range samples {
		value := float64(s)
		switch f {
		case pcm16:
			binary.LittleEndian.PutUint16(dst[2*i:], uint16(int16(min(max(math.Round(value*32768), -32768), 32767))))
		case pcm24Packed, pcm24:
			v := int32(min(max(math.Round(value*8388608), -8388608), 8388607))
			if f == pcm24Packed {
				b := dst[i*3 : i*3+3]
				b[0], b[1], b[2] = byte(v), byte(v>>8), byte(v>>16)
			} else {
				binary.LittleEndian.PutUint32(dst[4*i:], uint32(v))
			}
		case pcm32:
			binary.LittleEndian.PutUint32(dst[4*i:], uint32(int32(min(max(math.Round(value*2147483648), -2147483648), 2147483647))))
		}
	}
	return dst
}
