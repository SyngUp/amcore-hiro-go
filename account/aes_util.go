package account

import (
	"crypto/aes"
	"fmt"
)

var (
	aesSBox    [256]byte
	aesInvSBox [256]byte
	aesRcon    = [10]byte{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1B, 0x36}
)

func init() {
	for i := 0; i < 256; i++ {
		s := aesSubstitute(byte(i))
		aesSBox[i] = s
		aesInvSBox[s] = byte(i)
	}
}

func aesMultiply(left, right byte) byte {
	var result byte
	for right != 0 {
		if right&1 != 0 {
			result ^= left
		}
		hi := left & 0x80
		left <<= 1
		if hi != 0 {
			left ^= 0x1B
		}
		right >>= 1
	}
	return result
}

func invertAESFieldByte(v byte) byte {
	if v == 0 {
		return 0
	}
	var inv byte = 1
	pow := v
	for exp := 254; exp > 0; exp >>= 1 {
		if exp&1 != 0 {
			inv = aesMultiply(inv, pow)
		}
		pow = aesMultiply(pow, pow)
	}
	return inv
}

func aesSubstitute(v byte) byte {
	inv := invertAESFieldByte(v)
	res := inv ^ 0x63
	for rot := uint(1); rot < 5; rot++ {
		res ^= (inv << rot) | (inv >> (8 - rot))
	}
	return res
}

func expandAES128Key(key []byte) ([11][16]byte, error) {
	var sched [11][16]byte
	if len(key) != 16 {
		return sched, fmt.Errorf("auth: AES-128 key must be 16 bytes, got %d", len(key))
	}
	copy(sched[0][:], key)
	var rcon byte = 1
	for r := 1; r < 11; r++ {
		prev := sched[r-1]
		trans := [4]byte{
			aesSBox[prev[13]] ^ rcon,
			aesSBox[prev[14]],
			aesSBox[prev[15]],
			aesSBox[prev[12]],
		}
		for i := 0; i < 16; i++ {
			if i < 4 {
				sched[r][i] = prev[i] ^ trans[i]
			} else {
				sched[r][i] = prev[i] ^ sched[r][i-4]
			}
		}
		rcon = aesMultiply(rcon, 2)
	}
	return sched, nil
}

func recoverAES128Key(round10 []byte) ([]byte, error) {
	if len(round10) != 16 {
		return nil, fmt.Errorf("auth: round key must be 16 bytes, got %d", len(round10))
	}
	var cur [16]byte
	copy(cur[:], round10)
	for r := len(aesRcon); r > 0; r-- {
		var prev [16]byte
		for i := 4; i < 16; i++ {
			prev[i] = cur[i] ^ cur[i-4]
		}
		trans := [4]byte{
			aesSBox[prev[13]] ^ aesRcon[r-1],
			aesSBox[prev[14]],
			aesSBox[prev[15]],
			aesSBox[prev[12]],
		}
		for i := 0; i < 4; i++ {
			prev[i] = cur[i] ^ trans[i]
		}
		cur = prev
	}
	return cur[:], nil
}

func aesBlockEncrypt(key, block []byte) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 16)
	c.Encrypt(out, block)
	return out, nil
}

func aesBlockDecrypt(key, block []byte) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 16)
	c.Decrypt(out, block)
	return out, nil
}

func applyLinear(basis []byte, value byte) byte {
	var res byte
	for bit := uint(0); bit < 8; bit++ {
		if (value>>bit)&1 != 0 {
			res ^= basis[bit]
		}
	}
	return res
}

func xorshiftDecode32(values []uint32, seed uint32) []uint32 {
	state := seed
	out := make([]uint32, len(values))
	for i, v := range values {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		out[i] = v ^ state
	}
	return out
}

func xorshiftDecode8(values []byte, seed uint32) []byte {
	state := seed
	out := make([]byte, len(values))
	for i, v := range values {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		out[i] = v ^ byte(state)
	}
	return out
}

func rotr32(v uint32, n uint) uint32 {
	return (v >> n) | (v << (32 - n))
}
