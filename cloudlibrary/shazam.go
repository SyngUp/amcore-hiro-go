package cloudlibrary

import (
	"encoding/binary"
	"hash/crc32"
)

// BuildMinimalShazamSignature builds Apple's 132-byte signature container with
// a single synthetic record per frequency band, not an acoustic fingerprint.
func BuildMinimalShazamSignature(durationMS int) []byte {
	const rate = 44100
	b := make([]byte, 132)
	put := binary.LittleEndian.PutUint32
	put(b, 0x25802580)
	put(b[4:], 2)
	put(b[8:], 12)
	put(b[12:], 0xcafe2580)
	put(b[20:], uint32(len(b)-60))
	put(b[24:], 0x43504010)
	put(b[40:], 5<<27)
	put(b[52:], uint32(int64(durationMS)*rate/1000+rate/4))
	put(b[56:], 0x007c0000)
	put(b[60:], 0x40000000)
	put(b[64:], uint32(len(b)-60))
	for i := range 4 {
		band := b[68+16*i:]
		put(band, 0x60030040+uint32(i))
		put(band[4:], 8)
		band[8] = 1 // one time step, zero magnitude, padded to 4 bytes
	}
	put(b[16:], crc32.ChecksumIEEE(b[20:]))
	return b
}
