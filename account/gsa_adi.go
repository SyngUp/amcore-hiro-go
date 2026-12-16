package account

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ---- Generic GrandSlam secondary cipher ----

// decodeGSASecondary decrypts a GrandSlam secondary block with the supplied
// secondary cipher parameters (Android 384-byte / macOS 400-byte / Windows
// 208-byte profiles).
func decodeGSASecondary(ciphertext []byte, p secondaryCipherParams) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext)%16 != 0 {
		return nil, errors.New("auth: secondary cipher input must be complete AES blocks")
	}
	prev := p.iv[:]
	out := make([]byte, len(ciphertext))
	for off := 0; off < len(ciphertext); off += 16 {
		blk := ciphertext[off : off+16]
		pt, err := aesBlockDecrypt(p.key[:], blk)
		if err != nil {
			return nil, err
		}
		for i := 0; i < 16; i++ {
			val := pt[i] ^ prev[i] ^ p.whitening[i]
			out[off+i] = p.apply(i, val)
		}
		prev = blk
	}
	return out, nil
}

func secondaryParamsFromBytes(data []byte) (secondaryCipherParams, error) {
	var out secondaryCipherParams
	if len(data) != 80 {
		return out, fmt.Errorf("auth: expected 80-byte secondary cipher block, got %d", len(data))
	}
	r := &paramReader{data: data}
	return readSecondaryCipher(r)
}

// ---- Android GrandSlam (384-byte secondary) ----

func androidSecondaryParams() (secondaryCipherParams, error) {
	return secondaryParamsFromBytes(androidSecondaryCipher[:])
}

func mixAndroidKeyState(state []byte) ([]byte, error) {
	if len(state) != 384 {
		return nil, errors.New("auth: expected 384-byte android opaque state")
	}
	value := make([]byte, 384)
	for i, b := range state {
		value[i] = b ^ 0x46
	}
	feedback := value[378] + value[286] + value[106] + value[93]
	value[74] -= feedback
	for _, dst := range androidMixingPositions {
		cur := value[dst]
		switch feedback & 3 {
		case 0:
			cur += feedback
		case 1:
			cur -= feedback
		case 2:
			cur ^= feedback
		}
		value[dst] = cur
		feedback = (feedback ^ cur) + 0x1B
	}
	for i := range value {
		value[i] ^= 0x46
	}
	return value, nil
}

func decodeAndroidFinalRoundKey(mixedState []byte) ([]byte, error) {
	if len(mixedState) != 384 {
		return nil, errors.New("auth: expected 384-byte mixed android state")
	}
	key := append([]byte(nil), androidKeyOffsets[:]...)
	for i := 0; i < 16; i++ {
		base := i * 3
		s0, s1, s2 := androidKeySources[base], androidKeySources[base+1], androidKeySources[base+2]
		key[i] ^= mixedState[s0] ^ applyLinear(androidKeyMap[:], mixedState[s1]^mixedState[s2])
	}
	return key, nil
}

// decodeAndroidDeviceKey recovers the 16-byte AES-128 OTP device key from a
// 384-byte Android GrandSlam secondary block.
func decodeAndroidDeviceKey(opaqueState []byte) ([]byte, error) {
	if len(opaqueState) != 384 {
		return nil, fmt.Errorf("auth: expected 384-byte android opaque state, got %d", len(opaqueState))
	}
	params, err := androidSecondaryParams()
	if err != nil {
		return nil, err
	}
	decoded, err := decodeGSASecondary(opaqueState, params)
	if err != nil {
		return nil, err
	}
	mixed, err := mixAndroidKeyState(decoded)
	if err != nil {
		return nil, err
	}
	rk, err := decodeAndroidFinalRoundKey(mixed)
	if err != nil {
		return nil, err
	}
	return recoverAES128Key(rk)
}

// ---- macOS GrandSlam (400-byte secondary) ----

func macSecondaryParams() (secondaryCipherParams, error) {
	return secondaryParamsFromBytes(macSecondaryCipher[:])
}

func mixMacKeyState(state []byte) ([]byte, error) {
	if len(state) != 400 {
		return nil, errors.New("auth: expected 400-byte mac opaque state")
	}
	value := make([]byte, 400)
	for i, b := range state {
		value[i] = b ^ 0x4D
	}
	feedback := value[14] + value[292] + value[290] + value[319]
	value[108] -= feedback
	for _, dst := range macMixingPositions {
		cur := value[dst]
		switch feedback & 7 {
		case 0:
			cur -= feedback
		case 1:
			cur += feedback
		case 2, 3:
			cur ^= feedback
		}
		value[dst] = cur
		feedback = (feedback ^ cur) + 0x12
	}
	for i := range value {
		value[i] ^= 0x4D
	}
	return value, nil
}

func decodeMacFinalRoundKey(mixedState []byte) ([]byte, error) {
	if len(mixedState) != 400 {
		return nil, errors.New("auth: expected 400-byte mixed mac state")
	}
	key := append([]byte(nil), macKeyOffsets[:]...)
	for i := 0; i < 16; i++ {
		base := i * 4
		s0, s1, s2, s3 := macKeySources[base], macKeySources[base+1], macKeySources[base+2], macKeySources[base+3]
		encoded := mixedState[s1] ^ mixedState[s2] ^ mixedState[s3]
		key[i] ^= mixedState[s0] ^ applyLinear(macKeyMap[:], encoded)
	}
	return key, nil
}

// decodeMacDeviceKey recovers the 16-byte AES-128 OTP device key from a
// 400-byte macOS GrandSlam secondary block.
func decodeMacDeviceKey(opaqueState []byte) ([]byte, error) {
	if len(opaqueState) != 400 {
		return nil, fmt.Errorf("auth: expected 400-byte mac opaque state, got %d", len(opaqueState))
	}
	params, err := macSecondaryParams()
	if err != nil {
		return nil, err
	}
	decoded, err := decodeGSASecondary(opaqueState, params)
	if err != nil {
		return nil, err
	}
	mixed, err := mixMacKeyState(decoded)
	if err != nil {
		return nil, err
	}
	rk, err := decodeMacFinalRoundKey(mixed)
	if err != nil {
		return nil, err
	}
	return recoverAES128Key(rk)
}

// ---- Android GrandSlam custom hash and OTP ----

func androidHashRound(st [8]uint32, msg, constant uint32) [8]uint32 {
	a, b, c, d, e, f, g, h := st[0], st[1], st[2], st[3], st[4], st[5], st[6], st[7]
	sigmaE := rotr32(e, 25) - rotr32(e, 6) - rotr32(e, 11)
	mixedEFG := (e + g) ^ (e + f) ^ g
	first := h + sigmaE + mixedEFG + msg + constant
	sigmaA := (rotr32(a, 2) - rotr32(a, 13)) ^ rotr32(a, 22)
	mixedABC := (b ^ c) + ((a ^ b) ^ (a + c))
	second := sigmaA ^ mixedABC
	return [8]uint32{first + second, a, b, c, d + first, e, f, g}
}

func androidHashScheduleWord(oldest, fifteen, seven, two uint32) uint32 {
	first := (rotr32(fifteen, 7) ^ rotr32(fifteen, 18)) + (fifteen >> 3)
	second := (rotr32(two, 17) - rotr32(two, 19)) ^ (two >> 10)
	return ((first ^ seven) ^ second) - oldest
}

func androidHashCompress(initSt [8]uint32, block []byte) [8]uint32 {
	var words [64]uint32
	for i := 0; i < 16; i++ {
		words[i] = binary.BigEndian.Uint32(block[i*4 : i*4+4])
	}
	for i := 16; i < 64; i++ {
		words[i] = androidHashScheduleWord(words[i-16], words[i-15], words[i-7], words[i-2])
	}
	st := initSt
	for i := 0; i < 64; i++ {
		st = androidHashRound(st, words[i], androidHashRoundConsts[i])
	}
	return [8]uint32{
		st[0] - initSt[0],
		st[1] + initSt[1],
		st[2] + initSt[2],
		st[3] + initSt[3],
		st[4] ^ initSt[4],
		st[5] - initSt[5],
		st[6] + initSt[6],
		st[7] ^ initSt[7],
	}
}

// androidHash computes the 32-byte Android GrandSlam custom hash digest.
func androidHash(message []byte) [32]byte {
	st := androidHashInitial
	complete := len(message) - len(message)%64
	for off := 0; off < complete; off += 64 {
		st = androidHashCompress(st, message[off:off+64])
	}
	rem := len(message) - complete
	var tail [128]byte
	copy(tail[:rem], message[complete:])
	tail[rem] = 0x80
	padded := 64
	if rem >= 56 {
		padded = 128
	}
	binary.BigEndian.PutUint64(tail[padded-8:padded], uint64(len(message))*8)
	for off := 0; off < padded; off += 64 {
		st = androidHashCompress(st, tail[off:off+64])
	}
	var out [32]byte
	for i, w := range st {
		binary.BigEndian.PutUint32(out[i*4:i*4+4], w)
	}
	return out
}

// generateAndroidOTP computes the 16-byte Android GrandSlam OTP payload.
func generateAndroidOTP(seed []byte, counter uint32, deviceKey []byte) ([]byte, error) {
	seedHash := androidHash(seed)
	exp := expandArithmeticDigest(seedHash[:])
	cnt := storeCounterMessage(seed, counter)
	hashes := [3][32]byte{
		seedHash,
		androidHash(exp[:]),
		androidHash(cnt[:]),
	}
	return computeOTPMAC(hashes, deviceKey)
}

// ---- macOS GrandSlam custom hash and OTP ----

func macHashRound(st [8]uint32, msg, constant uint32) [8]uint32 {
	a, b, c, d, e, f, g, h := st[0], st[1], st[2], st[3], st[4], st[5], st[6], st[7]
	sigmaE := rotr32(e, 6) - rotr32(e, 11) + rotr32(e, 25)
	first := (sigmaE ^ h) + 2*g - e - (f ^ e) + constant - msg
	mixedABC := (a ^ b) - (a ^ c) + c - b
	second := rotr32(a, 2) ^ rotr32(a, 13) ^ rotr32(a, 22) ^ mixedABC
	return [8]uint32{first + second, a, b, c, d + first, e, f, g}
}

func macHashScheduleWord(oldest, fifteen, seven, two uint32) uint32 {
	first := (rotr32(fifteen, 7) ^ rotr32(fifteen, 18)) - (fifteen >> 3)
	second := (rotr32(two, 17) ^ rotr32(two, 19)) ^ (two >> 10)
	return oldest + (first ^ seven ^ second)
}

func macHashCompress(initSt [8]uint32, block []byte) [8]uint32 {
	var words [64]uint32
	for i := 0; i < 16; i++ {
		words[i] = binary.BigEndian.Uint32(block[i*4 : i*4+4])
	}
	for i := 16; i < 64; i++ {
		words[i] = macHashScheduleWord(words[i-16], words[i-15], words[i-7], words[i-2])
	}
	st := initSt
	for i := 0; i < 64; i++ {
		st = macHashRound(st, words[i], macHashRoundConsts[i])
	}
	return [8]uint32{
		st[0] - initSt[0],
		st[1] ^ initSt[1],
		st[2] - initSt[2],
		st[3] ^ initSt[3],
		st[4] + initSt[4],
		st[5] ^ initSt[5],
		st[6] - initSt[6],
		st[7] - initSt[7],
	}
}

// macHash computes the 32-byte macOS GrandSlam custom hash digest.
func macHash(message []byte) [32]byte {
	st := macHashInitial
	complete := len(message) - len(message)%64
	for off := 0; off < complete; off += 64 {
		st = macHashCompress(st, message[off:off+64])
	}
	rem := len(message) - complete
	var tail [128]byte
	copy(tail[:rem], message[complete:])
	tail[rem] = 0x80
	padded := 64
	if rem >= 56 {
		padded = 128
	}
	binary.BigEndian.PutUint64(tail[padded-8:padded], uint64(len(message))*8)
	for off := 0; off < padded; off += 64 {
		st = macHashCompress(st, tail[off:off+64])
	}
	var out [32]byte
	for i, w := range st {
		binary.BigEndian.PutUint32(out[i*4:i*4+4], w)
	}
	return out
}

// generateMacOTP computes the 16-byte macOS GrandSlam OTP payload.
func generateMacOTP(seed []byte, counter uint32, deviceKey []byte) ([]byte, error) {
	seedHash := macHash(seed)
	exp := expandArithmeticDigest(seedHash[:])
	cnt := storeCounterMessage(seed, counter)
	hashes := [3][32]byte{
		seedHash,
		macHash(exp[:]),
		macHash(cnt[:]),
	}
	return computeOTPMAC(hashes, deviceKey)
}
