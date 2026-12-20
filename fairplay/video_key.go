package fairplay

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

const (
	extendedVideoPayloadLen = 448
	videoKeyScheduleMod     = 444
	videoKeyScheduleIters   = 445
	videoKeyScheduleRounds  = 10
	videoKeyScheduleWords   = 104
	videoKeyBasisWords      = 8
)

var (
	// ErrNoExtendedCK reports that a CKC message has no ExtendedCK key block.
	ErrNoExtendedCK = errors.New("fairplay: CKC has no ExtendedCK block")
	// ErrExtendedCKPayload reports an invalid or undecryptable ExtendedCK payload.
	ErrExtendedCKPayload = errors.New("fairplay: invalid ExtendedCK payload")
)

// videoKeyMultiplierBase64 encodes the 890 little-endian uint32 multiplier
// tables (445 forward and 445 backward) from the FairPlay ExtendedCK video
// key-schedule stage, packed as <890I.
const videoKeyMultiplierBase64 = "" +
	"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"

type videoKeyMultipliers struct {
	fwd []uint32
	rev []uint32
}

var (
	videoKeyTablesOnce sync.Once
	videoKeyTables     videoKeyMultipliers
	videoKeyTablesErr  error
)

// deriveVideoKey derives the 16-byte HLS video AES key from a decrypted
// 448-byte ExtendedCK payload. The algorithm mirrors Hiro/Kotone video_kd.
func deriveVideoKey(extendedPayload []byte) ([]byte, error) {
	if len(extendedPayload) != extendedVideoPayloadLen {
		return nil, fmt.Errorf("%w: payload length must be %d bytes, got %d", ErrExtendedCKPayload, extendedVideoPayloadLen, len(extendedPayload))
	}
	fwd, rev, err := videoKeyMultiplierTables()
	if err != nil {
		return nil, err
	}
	buf := append([]byte(nil), extendedPayload...)
	// Forward pass mutates overlapping little-endian uint32 words at byte
	// offsets 0..444, matching the reference implementation exactly.
	for idx := range videoKeyScheduleIters {
		word := binary.LittleEndian.Uint32(buf[idx : idx+4])
		binary.LittleEndian.PutUint32(buf[idx:idx+4], word*fwd[idx])
	}
	// Backward pass mutates overlapping big-endian uint32 words at byte
	// offsets 444..0.
	for idx := range videoKeyScheduleIters {
		pos := videoKeyScheduleIters - 1 - idx
		word := binary.BigEndian.Uint32(buf[pos : pos+4])
		binary.BigEndian.PutUint32(buf[pos:pos+4], word*rev[idx])
	}
	v1 := int(binary.LittleEndian.Uint16(buf[446:448])) % videoKeyScheduleMod
	v2 := int(binary.LittleEndian.Uint16(buf[444:446])) % videoKeyScheduleMod
	words := make([]uint32, videoKeyScheduleWords)
	for k := range videoKeyScheduleWords {
		w0 := buf[modIndex(v1+(4*k+6)*v2)]
		w1 := buf[modIndex(v1+(4*k+5)*v2)]
		w2 := buf[modIndex(v1+(4*k+4)*v2)]
		w3 := buf[modIndex(v1+(4*k+3)*v2)]
		words[k] = uint32(w0)<<24 | uint32(w1)<<16 | uint32(w2)<<8 | uint32(w3)
	}
	var basis [videoKeyBasisWords]byte
	for j := range videoKeyBasisWords {
		basis[j] = buf[modIndex(v1-(10+j)*v2)] ^ buf[modIndex(v1-(18+j)*v2)]
	}
	var basisLUT [256]byte
	seen := make(map[byte]struct{}, 256)
	for x := range 256 {
		var val byte
		for bit := range 8 {
			if (x>>(7-bit))&1 != 0 {
				val ^= basis[bit]
			}
		}
		basisLUT[x] = val
		seen[val] = struct{}{}
	}
	if len(seen) != 256 {
		return nil, fmt.Errorf("%w: extended payload basis is singular", ErrExtendedCKPayload)
	}
	key, err := extractVideoKey(words, basisLUT)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExtendedCKPayload, err)
	}
	return key, nil
}

func modIndex(x int) int {
	r := x % videoKeyScheduleMod
	if r < 0 {
		r += videoKeyScheduleMod
	}
	return r
}

func videoKeyMultiplierTables() ([]uint32, []uint32, error) {
	videoKeyTablesOnce.Do(func() {
		raw, err := base64.StdEncoding.DecodeString(videoKeyMultiplierBase64)
		if err != nil || len(raw) != 890*4 {
			videoKeyTablesErr = fmt.Errorf("fairplay: decode video key multiplier table: %v", err)
			return
		}
		all := make([]uint32, 890)
		for i := range all {
			all[i] = binary.LittleEndian.Uint32(raw[i*4 : i*4+4])
		}
		videoKeyTables = videoKeyMultipliers{fwd: all[:445], rev: all[445:]}
	})
	return videoKeyTables.fwd, videoKeyTables.rev, videoKeyTablesErr
}

func extractVideoKey(words []uint32, basisLUT [256]byte) ([]byte, error) {
	var inv [256]byte
	for idx, val := range basisLUT {
		inv[val] = byte(idx)
	}
	decode := func(word uint32) uint32 {
		return uint32(inv[byte(word)]) |
			uint32(inv[byte(word>>8)])<<8 |
			uint32(inv[byte(word>>16)])<<16 |
			uint32(inv[byte(word>>24)])<<24
	}
	var first, last [4]uint32
	for k := range 4 {
		first[k] = decode(words[k] ^ words[44+k])
		last[k] = decode(words[40+k] ^ words[84+k])
	}
	for rot := range 4 {
		var key [16]byte
		for idx := range 4 {
			binary.BigEndian.PutUint32(key[idx*4:idx*4+4], first[(idx-rot+4)%4])
		}
		expected := [4]uint32{
			last[(0-rot+4)%4],
			last[(1-rot+4)%4],
			last[(2-rot+4)%4],
			last[(3-rot+4)%4],
		}
		if aes128LastRoundKey(key[:]) == expected {
			return append([]byte(nil), key[:]...), nil
		}
	}
	return nil, errors.New("extended payload does not contain a valid AES-128 key schedule")
}

func aes128LastRoundKey(key []byte) [4]uint32 {
	rk := make([]byte, 16, 176)
	copy(rk, key)
	rc := byte(1)
	for range videoKeyScheduleRounds {
		n := len(rk)
		temp := [4]byte{
			aesSBox[rk[n-3]] ^ rc,
			aesSBox[rk[n-2]],
			aesSBox[rk[n-1]],
			aesSBox[rk[n-4]],
		}
		rc = gfMulByte(rc, 2, 0x1B)
		for range 4 {
			n = len(rk)
			var next [4]byte
			for k := range 4 {
				next[k] = rk[n-16+k] ^ temp[k]
			}
			rk = append(rk, next[:]...)
			temp = next
		}
	}
	var out [4]uint32
	for i := range 4 {
		out[i] = binary.BigEndian.Uint32(rk[160+i*4 : 164+i*4])
	}
	return out
}

func gfMulByte(a, b, poly byte) byte {
	var result byte
	for range 8 {
		if b&1 != 0 {
			result ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= poly
		}
		b >>= 1
	}
	return result
}

var aesSBox = buildAESSBox()

func buildAESSBox() [256]byte {
	var exp [512]byte
	var log [256]byte
	value := byte(1)
	for idx := range 255 {
		exp[idx] = value
		exp[idx+255] = value
		log[value] = byte(idx)
		value = gfMulByte(value, 3, 0x1B)
	}
	var sbox [256]byte
	for idx := range 256 {
		var inv byte
		if idx != 0 {
			inv = exp[255-int(log[idx])]
		}
		sbox[idx] = inv ^
			((inv << 1) | (inv >> 7)) ^
			((inv << 2) | (inv >> 6)) ^
			((inv << 3) | (inv >> 5)) ^
			((inv << 4) | (inv >> 4)) ^
			0x63
	}
	return sbox
}
