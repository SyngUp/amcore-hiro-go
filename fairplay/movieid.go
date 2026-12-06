package fairplay

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

const (
	mtN         = 624
	mtM         = 397
	mtMatrixA   = uint32(0x9908B0DF)
	mtUpperMask = uint32(0x80000000)
	mtLowerMask = uint32(0x7FFFFFFF)
	mtInitMult  = uint32(0x6C078965)
	movieIDXor  = byte(0x47)
)

// MovieIDGenerator implements the per-word-twist MT19937 movieId PRNG.
type MovieIDGenerator struct {
	mt  [mtN]uint32
	mti int
}

func mtInitState(seed uint32) [mtN]uint32 {
	var mt [mtN]uint32
	mt[0] = seed
	for i := 1; i < mtN; i++ {
		prev := mt[i-1]
		mt[i] = mtInitMult*(prev^(prev>>30)) + uint32(i)
	}
	return mt
}

func mtTwist(mt *[mtN]uint32) {
	for kk := 0; kk < mtN-mtM; kk++ {
		y := (mt[kk] & mtUpperMask) | (mt[kk+1] & mtLowerMask)
		mag := uint32(0)
		if y&1 != 0 {
			mag = mtMatrixA
		}
		mt[kk] = mt[kk+mtM] ^ (y >> 1) ^ mag
	}
	for kk := mtN - mtM; kk < mtN-1; kk++ {
		y := (mt[kk] & mtUpperMask) | (mt[kk+1] & mtLowerMask)
		mag := uint32(0)
		if y&1 != 0 {
			mag = mtMatrixA
		}
		mt[kk] = mt[kk-(mtN-mtM)] ^ (y >> 1) ^ mag
	}
	y := (mt[mtN-1] & mtUpperMask) | (mt[0] & mtLowerMask)
	mag := uint32(0)
	if y&1 != 0 {
		mag = mtMatrixA
	}
	mt[mtN-1] = mt[mtM-1] ^ (y >> 1) ^ mag
}

func mtTemper(y uint32) uint32 {
	y ^= y >> 11
	y ^= (y << 7) & 0x9D2C5680
	y ^= (y << 15) & 0xEFC60000
	y ^= y >> 18
	return y
}

// MixEntropySeed mixes 3 arc4random words and 2 (sec, usec) pairs into a 32-bit seed.
func MixEntropySeed(arc4 [3]uint32, gtod [2][2]uint64) uint32 {
	acc := uint32(0x811C9DC5)
	words := [9]uint32{
		arc4[0], arc4[1], arc4[2],
		uint32(gtod[0][0]), uint32(gtod[0][0] >> 32), uint32(gtod[0][1]),
		uint32(gtod[1][0]), uint32(gtod[1][0] >> 32), uint32(gtod[1][1]),
	}
	for idx, w := range words {
		acc ^= w + uint32(idx)*0x9E3779B9
		acc = acc*mtInitMult + 1
	}
	return acc
}

// NewMovieIDGeneratorSeeded creates a deterministic MovieIDGenerator from seed.
func NewMovieIDGeneratorSeeded(seed uint32) *MovieIDGenerator {
	return &MovieIDGenerator{mt: mtInitState(seed)}
}

// NewMovieIDGenerator creates a MovieIDGenerator seeded from OS randomness and clock.
func NewMovieIDGenerator() *MovieIDGenerator {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	arc4 := [3]uint32{
		binary.LittleEndian.Uint32(raw[0:4]),
		binary.LittleEndian.Uint32(raw[4:8]),
		binary.LittleEndian.Uint32(raw[8:12]),
	}
	ns0 := time.Now().UnixNano()
	ns1 := time.Now().UnixNano()
	gtod := [2][2]uint64{
		{uint64(ns0 / 1_000_000_000), uint64((ns0 % 1_000_000_000) / 1000)},
		{uint64(ns1 / 1_000_000_000), uint64((ns1 % 1_000_000_000) / 1000)},
	}
	return NewMovieIDGeneratorSeeded(MixEntropySeed(arc4, gtod))
}

// NextMovieID returns the next 64-bit movieId (8 big-endian non-zero bytes).
func (g *MovieIDGenerator) NextMovieID() uint64 {
	var out [8]byte
	pos := 7
	for pos >= 0 {
		mtTwist(&g.mt)
		if g.mti >= mtN {
			g.mti = 0
		}
		w := mtTemper(g.mt[g.mti])
		g.mti++
		for shift := uint(0); shift < 32; shift += 8 {
			b := byte(w>>shift) ^ movieIDXor
			if b == 0 {
				continue
			}
			out[pos] = b
			pos--
			if pos < 0 {
				break
			}
		}
	}
	return binary.BigEndian.Uint64(out[:])
}

// GenerateMovieID returns a freshly generated valid 64-bit movieId.
func GenerateMovieID() uint64 {
	return NewMovieIDGenerator().NextMovieID()
}

// GenerateMovieIDSeeded returns a deterministic 64-bit movieId for seed.
func GenerateMovieIDSeeded(seed uint32) uint64 {
	return NewMovieIDGeneratorSeeded(seed).NextMovieID()
}

// IsValidMovieID reports whether movieID has no 0x00 bytes in its 8-byte BE encoding.
func IsValidMovieID(movieID uint64) bool {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], movieID)
	for _, b := range buf {
		if b == 0 {
			return false
		}
	}
	return true
}
