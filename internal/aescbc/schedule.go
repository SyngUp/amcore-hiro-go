package aescbc

import (
	"crypto/aes"
	"encoding/binary"
)

const (
	// BlockSize is the AES block size in bytes.
	BlockSize = 16
	// KeySize is the AES-128 key size in bytes.
	KeySize = 16
	// IVSize is the AES-128-CBC initialization vector size in bytes.
	IVSize = 16
)

// Standard AES-128 S-box, inverse S-box, and round constants for Equivalent
// Inverse Cipher decryption key schedule expansion and pure-Go fallback.
//
// Expanded decryption round keys decRK[0..10] are stored in standard 16-byte
// big-endian block order:
//
//	decRK[0]    = K_10
//	decRK[1..9] = InvMixColumns(K_9 .. K_1)
//	decRK[10]   = K_0
//
// This layout matches x86 AESDEC/VAESDEC, ARM64 AESD/AESIMC, and the pure-Go
// Td-table fallback directly.
var aesSbox = [256]byte{
	0x63, 0x7c, 0x77, 0x7b, 0xf2, 0x6b, 0x6f, 0xc5, 0x30, 0x01, 0x67, 0x2b, 0xfe, 0xd7, 0xab, 0x76,
	0xca, 0x82, 0xc9, 0x7d, 0xfa, 0x59, 0x47, 0xf0, 0xad, 0xd4, 0xa2, 0xaf, 0x9c, 0xa4, 0x72, 0xc0,
	0xb7, 0xfd, 0x93, 0x26, 0x36, 0x3f, 0xf7, 0xcc, 0x34, 0xa5, 0xe5, 0xf1, 0x71, 0xd8, 0x31, 0x15,
	0x04, 0xc7, 0x23, 0xc3, 0x18, 0x96, 0x05, 0x9a, 0x07, 0x12, 0x80, 0xe2, 0xeb, 0x27, 0xb2, 0x75,
	0x09, 0x83, 0x2c, 0x1a, 0x1b, 0x6e, 0x5a, 0xa0, 0x52, 0x3b, 0xd6, 0xb3, 0x29, 0xe3, 0x2f, 0x84,
	0x53, 0xd1, 0x00, 0xed, 0x20, 0xfc, 0xb1, 0x5b, 0x6a, 0xcb, 0xbe, 0x39, 0x4a, 0x4c, 0x58, 0xcf,
	0xd0, 0xef, 0xaa, 0xfb, 0x43, 0x4d, 0x33, 0x85, 0x45, 0xf9, 0x02, 0x7f, 0x50, 0x3c, 0x9f, 0xa8,
	0x51, 0xa3, 0x40, 0x8f, 0x92, 0x9d, 0x38, 0xf5, 0xbc, 0xb6, 0xda, 0x21, 0x10, 0xff, 0xf3, 0xd2,
	0xcd, 0x0c, 0x13, 0xec, 0x5f, 0x97, 0x44, 0x17, 0xc4, 0xa7, 0x7e, 0x3d, 0x64, 0x5d, 0x19, 0x73,
	0x60, 0x81, 0x4f, 0xdc, 0x22, 0x2a, 0x90, 0x88, 0x46, 0xee, 0xb8, 0x14, 0xde, 0x5e, 0x0b, 0xdb,
	0xe0, 0x32, 0x3a, 0x0a, 0x49, 0x06, 0x24, 0x5c, 0xc2, 0xd3, 0xac, 0x62, 0x91, 0x95, 0xe4, 0x79,
	0xe7, 0xc8, 0x37, 0x6d, 0x8d, 0xd5, 0x4e, 0xa9, 0x6c, 0x56, 0xf4, 0xea, 0x65, 0x7a, 0xae, 0x08,
	0xba, 0x78, 0x25, 0x2e, 0x1c, 0xa6, 0xb4, 0xc6, 0xe8, 0xdd, 0x74, 0x1f, 0x4b, 0xbd, 0x8b, 0x8a,
	0x70, 0x3e, 0xb5, 0x66, 0x48, 0x03, 0xf6, 0x0e, 0x61, 0x35, 0x57, 0xb9, 0x86, 0xc1, 0x1d, 0x9e,
	0xe1, 0xf8, 0x98, 0x11, 0x69, 0xd9, 0x8e, 0x94, 0x9b, 0x1e, 0x87, 0xe9, 0xce, 0x55, 0x28, 0xdf,
	0x8c, 0xa1, 0x89, 0x0d, 0xbf, 0xe6, 0x42, 0x68, 0x41, 0x99, 0x2d, 0x0f, 0xb0, 0x54, 0xbb, 0x16,
}

var aesInvSbox = [256]byte{
	0x52, 0x09, 0x6a, 0xd5, 0x30, 0x36, 0xa5, 0x38, 0xbf, 0x40, 0xa3, 0x9e, 0x81, 0xf3, 0xd7, 0xfb,
	0x7c, 0xe3, 0x39, 0x82, 0x9b, 0x2f, 0xff, 0x87, 0x34, 0x8e, 0x43, 0x44, 0xc4, 0xde, 0xe9, 0xcb,
	0x54, 0x7b, 0x94, 0x32, 0xa6, 0xc2, 0x23, 0x3d, 0xee, 0x4c, 0x95, 0x0b, 0x42, 0xfa, 0xc3, 0x4e,
	0x08, 0x2e, 0xa1, 0x66, 0x28, 0xd9, 0x24, 0xb2, 0x76, 0x5b, 0xa2, 0x49, 0x6d, 0x8b, 0xd1, 0x25,
	0x72, 0xf8, 0xf6, 0x64, 0x86, 0x68, 0x98, 0x16, 0xd4, 0xa4, 0x5c, 0xcc, 0x5d, 0x65, 0xb6, 0x92,
	0x6c, 0x70, 0x48, 0x50, 0xfd, 0xed, 0xb9, 0xda, 0x5e, 0x15, 0x46, 0x57, 0xa7, 0x8d, 0x9d, 0x84,
	0x90, 0xd8, 0xab, 0x00, 0x8c, 0xbc, 0xd3, 0x0a, 0xf7, 0xe4, 0x58, 0x05, 0xb8, 0xb3, 0x45, 0x06,
	0xd0, 0x2c, 0x1e, 0x8f, 0xca, 0x3f, 0x0f, 0x02, 0xc1, 0xaf, 0xbd, 0x03, 0x01, 0x13, 0x8a, 0x6b,
	0x3a, 0x91, 0x11, 0x41, 0x4f, 0x67, 0xdc, 0xea, 0x97, 0xf2, 0xcf, 0xce, 0xf0, 0xb4, 0xe6, 0x73,
	0x96, 0xac, 0x74, 0x22, 0xe7, 0xad, 0x35, 0x85, 0xe2, 0xf9, 0x37, 0xe8, 0x1c, 0x75, 0xdf, 0x6e,
	0x47, 0xf1, 0x1a, 0x71, 0x1d, 0x29, 0xc5, 0x89, 0x6f, 0xb7, 0x62, 0x0e, 0xaa, 0x18, 0xbe, 0x1b,
	0xfc, 0x56, 0x3e, 0x4b, 0xc6, 0xd2, 0x79, 0x20, 0x9a, 0xdb, 0xc0, 0xfe, 0x78, 0xcd, 0x5a, 0xf4,
	0x1f, 0xdd, 0xa8, 0x33, 0x88, 0x07, 0xc7, 0x31, 0xb1, 0x12, 0x10, 0x59, 0x27, 0x80, 0xec, 0x5f,
	0x60, 0x51, 0x7f, 0xa9, 0x19, 0xb5, 0x4a, 0x0d, 0x2d, 0xe5, 0x7a, 0x9f, 0x93, 0xc9, 0x9c, 0xef,
	0xa0, 0xe0, 0x3b, 0x4d, 0xae, 0x2a, 0xf5, 0xb0, 0xc8, 0xeb, 0xbb, 0x3c, 0x83, 0x53, 0x99, 0x61,
	0x17, 0x2b, 0x04, 0x7e, 0xba, 0x77, 0xd6, 0x26, 0xe1, 0x69, 0x14, 0x63, 0x55, 0x21, 0x0c, 0x7d,
}

var aesRcon = [10]byte{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1b, 0x36}

var (
	td0 [256]uint32
	td1 [256]uint32
	td2 [256]uint32
	td3 [256]uint32
)

func init() {
	for x := range 256 {
		s := aesInvSbox[x]
		r0, r1, r2, r3 := invMixColumn(s, 0, 0, 0)
		td0[x] = uint32(r0)<<24 | uint32(r1)<<16 | uint32(r2)<<8 | uint32(r3)
		r0, r1, r2, r3 = invMixColumn(0, s, 0, 0)
		td1[x] = uint32(r0)<<24 | uint32(r1)<<16 | uint32(r2)<<8 | uint32(r3)
		r0, r1, r2, r3 = invMixColumn(0, 0, s, 0)
		td2[x] = uint32(r0)<<24 | uint32(r1)<<16 | uint32(r2)<<8 | uint32(r3)
		r0, r1, r2, r3 = invMixColumn(0, 0, 0, s)
		td3[x] = uint32(r0)<<24 | uint32(r1)<<16 | uint32(r2)<<8 | uint32(r3)
	}
}

func gfXtime(a byte) byte {
	if a&0x80 != 0 {
		return (a << 1) ^ 0x1b
	}
	return a << 1
}

// invMixColumn applies AES InvMixColumns to a single 4-byte column using
// branchless xtime chains (avoids bit-by-bit gfMul loops during key setup).
func invMixColumn(c0, c1, c2, c3 byte) (byte, byte, byte, byte) {
	a2 := gfXtime(c0)
	a4 := gfXtime(a2)
	a8 := gfXtime(a4)
	b2 := gfXtime(c1)
	b4 := gfXtime(b2)
	b8 := gfXtime(b4)
	d2 := gfXtime(c2)
	d4 := gfXtime(d2)
	d8 := gfXtime(d4)
	e2 := gfXtime(c3)
	e4 := gfXtime(e2)
	e8 := gfXtime(e4)

	return (a8 ^ a4 ^ a2) ^ (b8 ^ b2 ^ c1) ^ (d8 ^ d4 ^ c2) ^ (e8 ^ c3),
		(a8 ^ c0) ^ (b8 ^ b4 ^ b2) ^ (d8 ^ d2 ^ c2) ^ (e8 ^ e4 ^ c3),
		(a8 ^ a4 ^ c0) ^ (b8 ^ c1) ^ (d8 ^ d4 ^ d2) ^ (e8 ^ e2 ^ c3),
		(a8 ^ a2 ^ c0) ^ (b8 ^ b4 ^ c1) ^ (d8 ^ c2) ^ (e8 ^ e4 ^ e2)
}

// ExpandDecryptKeys computes the 11 Equivalent Inverse Cipher round keys
// from a 16-byte AES-128 key.
func ExpandDecryptKeys(key [KeySize]byte) [11][16]byte {
	var enc [11][16]byte
	enc[0] = key
	for r := 1; r <= 10; r++ {
		prev := enc[r-1]
		var cur [16]byte
		cur[0] = prev[0] ^ aesSbox[prev[13]] ^ aesRcon[r-1]
		cur[1] = prev[1] ^ aesSbox[prev[14]]
		cur[2] = prev[2] ^ aesSbox[prev[15]]
		cur[3] = prev[3] ^ aesSbox[prev[12]]
		for i := 4; i < 16; i++ {
			cur[i] = prev[i] ^ cur[i-4]
		}
		enc[r] = cur
	}
	var dec [11][16]byte
	dec[0] = enc[10]
	dec[10] = enc[0]
	for r := 1; r <= 9; r++ {
		src := enc[10-r]
		for col := 0; col < 16; col += 4 {
			dec[r][col], dec[r][col+1], dec[r][col+2], dec[r][col+3] =
				invMixColumn(src[col], src[col+1], src[col+2], src[col+3])
		}
	}
	return dec
}

// DecryptSchedule holds a pre-expanded AES-128 decryption key schedule.
// It is pure value data, immutable after initialization, safe for concurrent
// use across multiple goroutines, and stack-allocatable via [DecryptSchedule.Init].
type DecryptSchedule struct {
	key   [KeySize]byte
	decRK [11][16]byte
}

// Init expands key into s in place without heap allocation.
func (s *DecryptSchedule) Init(key []byte) error {
	if len(key) != KeySize {
		return aes.KeySizeError(len(key))
	}
	copy(s.key[:], key)
	s.decRK = ExpandDecryptKeys(s.key)
	return nil
}

// NewDecryptSchedule expands a 16-byte AES-128 key into a hardware-ready
// decryption schedule.
func NewDecryptSchedule(key []byte) (*DecryptSchedule, error) {
	s := new(DecryptSchedule)
	if err := s.Init(key); err != nil {
		return nil, err
	}
	return s, nil
}

// NewDecryptSchedule16 expands a fixed 16-byte AES-128 key.
func NewDecryptSchedule16(key [KeySize]byte) *DecryptSchedule {
	return &DecryptSchedule{
		key:   key,
		decRK: ExpandDecryptKeys(key),
	}
}

// Key returns a copy of the 16-byte AES-128 key.
func (s *DecryptSchedule) Key() [KeySize]byte {
	return s.key
}

// DecryptBlocks decrypts the 16-byte-aligned prefix of data in place using
// AES-128-CBC starting from *iv. Any trailing bytes shorter than 16 bytes are
// left untouched, and *iv is never mutated.
func (s *DecryptSchedule) DecryptBlocks(data []byte, iv *[IVSize]byte) {
	blocks := len(data) >> 4
	if blocks == 0 {
		return
	}
	cbcDecryptBlocks(s, iv, data[:blocks<<4], blocks)
}

// DecryptPattern decrypts data in place using ISO/IEC 23001-7 CBCS pattern
// encryption (cryptBlocks encrypted 16-byte blocks followed by skipBlocks clear
// 16-byte blocks, repeating with continuous CBC chaining across encrypted
// blocks). When cryptBlocks <= 0 or skipBlocks <= 0, full-region CBC is used.
// Skipped blocks and any trailing bytes shorter than 16 bytes are left
// untouched, and *iv is never mutated.
func (s *DecryptSchedule) DecryptPattern(data []byte, iv *[IVSize]byte, cryptBlocks, skipBlocks int) {
	if len(data) < BlockSize {
		return
	}
	if cryptBlocks <= 0 || skipBlocks <= 0 {
		s.DecryptBlocks(data, iv)
		return
	}

	maxBlocks := len(data) >> 4
	if cryptBlocks == 1 {
		if skipBlocks >= maxBlocks {
			// Stride exceeds remaining data: only block 0 is encrypted.
			cbcDecryptBlocks(s, iv, data[:BlockSize], 1)
			return
		}
		stride := (1 + skipBlocks) << 4
		count := (len(data)-BlockSize)/stride + 1
		cbcDecryptStride1(s, iv, data, count, stride)
		return
	}

	if cryptBlocks == 2 {
		if skipBlocks >= maxBlocks-1 {
			// Only the first step fits in data (1 or 2 blocks).
			n := min(2, maxBlocks)
			cbcDecryptBlocks(s, iv, data[:n<<4], n)
			return
		}
		stride := (2 + skipBlocks) << 4
		fullSteps := len(data) / stride
		rem := len(data) - fullSteps*stride
		hasLastSingle := false
		if rem >= 2*BlockSize {
			fullSteps++
		} else if rem >= BlockSize {
			hasLastSingle = true
		}
		chainIV := *iv
		if fullSteps > 0 {
			cbcDecryptStride2(s, &chainIV, data, fullSteps, stride)
		}
		if hasLastSingle {
			off := fullSteps * stride
			cbcDecryptBlocks(s, &chainIV, data[off:off+BlockSize], 1)
		}
		return
	}

	// General pattern (cryptBlocks >= 3, skipBlocks >= 1).
	if skipBlocks > maxBlocks || cryptBlocks > maxBlocks-skipBlocks {
		// Only the first partial or full crypt run fits in data.
		n := min(cryptBlocks, maxBlocks)
		cbcDecryptBlocks(s, iv, data[:n<<4], n)
		return
	}
	cryptBytes := cryptBlocks << 4
	patternBytes := (cryptBlocks + skipBlocks) << 4
	chainIV := *iv
	var nextIV [BlockSize]byte
	for idx := 0; idx < len(data); idx += patternBytes {
		cryptEnd := idx + cryptBytes
		if cryptEnd > len(data) {
			cryptEnd = len(data)
		}
		aligned := (cryptEnd - idx) &^ 15
		if aligned == 0 {
			break
		}
		copy(nextIV[:], data[idx+aligned-BlockSize:idx+aligned])
		cbcDecryptBlocks(s, &chainIV, data[idx:idx+aligned], aligned>>4)
		chainIV = nextIV
	}
}

// decryptBlockPureGo decrypts a single 16-byte block in place using the
// Equivalent Inverse Cipher round keys and Td tables (0 allocs).
func decryptBlockPureGo(decRK *[11][16]byte, block []byte, iv *[BlockSize]byte) {
	rk0 := &decRK[0]
	s0 := binary.BigEndian.Uint32(block[0:4]) ^ binary.BigEndian.Uint32(rk0[0:4])
	s1 := binary.BigEndian.Uint32(block[4:8]) ^ binary.BigEndian.Uint32(rk0[4:8])
	s2 := binary.BigEndian.Uint32(block[8:12]) ^ binary.BigEndian.Uint32(rk0[8:12])
	s3 := binary.BigEndian.Uint32(block[12:16]) ^ binary.BigEndian.Uint32(rk0[12:16])

	for r := 1; r <= 9; r++ {
		rk := &decRK[r]
		t0 := td0[byte(s0>>24)] ^ td1[byte(s3>>16)] ^ td2[byte(s2>>8)] ^ td3[byte(s1)] ^ binary.BigEndian.Uint32(rk[0:4])
		t1 := td0[byte(s1>>24)] ^ td1[byte(s0>>16)] ^ td2[byte(s3>>8)] ^ td3[byte(s2)] ^ binary.BigEndian.Uint32(rk[4:8])
		t2 := td0[byte(s2>>24)] ^ td1[byte(s1>>16)] ^ td2[byte(s0>>8)] ^ td3[byte(s3)] ^ binary.BigEndian.Uint32(rk[8:12])
		t3 := td0[byte(s3>>24)] ^ td1[byte(s2>>16)] ^ td2[byte(s1>>8)] ^ td3[byte(s0)] ^ binary.BigEndian.Uint32(rk[12:16])
		s0, s1, s2, s3 = t0, t1, t2, t3
	}

	rk10 := &decRK[10]
	o0 := (uint32(aesInvSbox[byte(s0>>24)])<<24 | uint32(aesInvSbox[byte(s3>>16)])<<16 | uint32(aesInvSbox[byte(s2>>8)])<<8 | uint32(aesInvSbox[byte(s1)])) ^ binary.BigEndian.Uint32(rk10[0:4]) ^ binary.BigEndian.Uint32(iv[0:4])
	o1 := (uint32(aesInvSbox[byte(s1>>24)])<<24 | uint32(aesInvSbox[byte(s0>>16)])<<16 | uint32(aesInvSbox[byte(s3>>8)])<<8 | uint32(aesInvSbox[byte(s2)])) ^ binary.BigEndian.Uint32(rk10[4:8]) ^ binary.BigEndian.Uint32(iv[4:8])
	o2 := (uint32(aesInvSbox[byte(s2>>24)])<<24 | uint32(aesInvSbox[byte(s1>>16)])<<16 | uint32(aesInvSbox[byte(s0>>8)])<<8 | uint32(aesInvSbox[byte(s3)])) ^ binary.BigEndian.Uint32(rk10[8:12]) ^ binary.BigEndian.Uint32(iv[8:12])
	o3 := (uint32(aesInvSbox[byte(s3>>24)])<<24 | uint32(aesInvSbox[byte(s2>>16)])<<16 | uint32(aesInvSbox[byte(s1>>8)])<<8 | uint32(aesInvSbox[byte(s0)])) ^ binary.BigEndian.Uint32(rk10[12:16]) ^ binary.BigEndian.Uint32(iv[12:16])

	binary.BigEndian.PutUint32(block[0:4], o0)
	binary.BigEndian.PutUint32(block[4:8], o1)
	binary.BigEndian.PutUint32(block[8:12], o2)
	binary.BigEndian.PutUint32(block[12:16], o3)
}

func cbcDecryptBlocksGeneric(s *DecryptSchedule, iv *[IVSize]byte, data []byte, blocks int) {
	chainIV := *iv
	var nextIV [BlockSize]byte
	for i := 0; i < blocks; i++ {
		off := i << 4
		b := data[off : off+BlockSize]
		copy(nextIV[:], b)
		decryptBlockPureGo(&s.decRK, b, &chainIV)
		chainIV = nextIV
	}
}

func cbcDecryptStride1Generic(s *DecryptSchedule, iv *[IVSize]byte, data []byte, count, stride int) {
	chainIV := *iv
	var nextIV [BlockSize]byte
	for i := 0; i < count; i++ {
		off := i * stride
		b := data[off : off+BlockSize]
		copy(nextIV[:], b)
		decryptBlockPureGo(&s.decRK, b, &chainIV)
		chainIV = nextIV
	}
}

func cbcDecryptStride2Generic(s *DecryptSchedule, chainIV *[IVSize]byte, data []byte, steps, stride int) {
	var nextIV [BlockSize]byte
	for i := 0; i < steps; i++ {
		off := i * stride
		b0 := data[off : off+BlockSize]
		copy(nextIV[:], b0)
		decryptBlockPureGo(&s.decRK, b0, chainIV)
		*chainIV = nextIV

		b1 := data[off+BlockSize : off+2*BlockSize]
		copy(nextIV[:], b1)
		decryptBlockPureGo(&s.decRK, b1, chainIV)
		*chainIV = nextIV
	}
}
