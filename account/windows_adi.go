package account

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// WindowsSecondarySize is the ADI secondary block size for Windows GrandSlam profiles (platform=2).
const windowsSecondarySize = 208

var windowsGSAMixPositions = [192]byte{
	159, 50, 19, 192, 58, 95, 24, 84, 99, 185, 34, 77, 173, 174, 154, 75,
	172, 187, 165, 88, 125, 11, 160, 92, 83, 54, 26, 143, 82, 55, 146, 149,
	162, 76, 33, 194, 93, 196, 135, 190, 0, 89, 141, 129, 87, 14, 102, 120,
	126, 204, 111, 49, 72, 189, 97, 43, 79, 96, 30, 177, 153, 63, 73, 107,
	195, 104, 27, 35, 170, 148, 37, 113, 80, 116, 51, 62, 48, 181, 142, 21,
	70, 98, 4, 41, 144, 6, 186, 108, 2, 67, 25, 46, 65, 85, 115, 179,
	47, 138, 94, 118, 64, 68, 106, 201, 182, 86, 203, 140, 22, 158, 71, 91,
	193, 105, 127, 74, 117, 133, 197, 42, 121, 52, 61, 119, 166, 151, 17, 101,
	13, 110, 23, 12, 205, 59, 169, 112, 109, 200, 152, 103, 16, 191, 175, 156,
	5, 56, 3, 180, 100, 32, 163, 199, 157, 18, 176, 1, 28, 130, 188, 161,
	122, 124, 206, 137, 171, 36, 39, 40, 132, 136, 167, 38, 15, 57, 20, 69,
	198, 183, 155, 9, 178, 184, 66, 7, 10, 168, 90, 202, 53, 150, 164, 44,
}

var windowsGSAHashInitial = [8]uint32{
	3481272343, 3862591541, 2115189746, 1788536285,
	3494272004, 2717007399, 2494983586, 3877164374,
}

var windowsGSAHashRoundConsts = [64]uint32{
	2239154206, 1202861797, 609672876, 4002092304,
	3276384831, 2225363295, 1873695851, 1290230411,
	1318321799, 435187848, 3772605670, 513012047,
	359808331, 469477922, 783322323, 1440512286,
	1870578328, 1482873088, 2648675629, 204221773,
	2424116381, 1943955722, 3871887849, 256904300,
	1139377672, 1085305857, 1162934361, 3022254776,
	387910562, 2922002383, 958232290, 4084927945,
	1799217563, 567090877, 272824026, 1558655147,
	2075973333, 2068725395, 365010466, 3163829114,
	3922629528, 2743807160, 3865223669, 4039135872,
	1568601535, 3657809638, 2753852019, 961691207,
	1012611323, 775325757, 1327416987, 2850187304,
	3497845678, 4259701451, 1163971385, 4171534492,
	1504161601, 1847534870, 401952675, 1120492996,
	1860325140, 1586561675, 2500722008, 3214278570,
}

func decodeWindowsSecondary(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) != windowsSecondarySize {
		return nil, fmt.Errorf("auth: expected %d-byte windows secondary state, got %d", windowsSecondarySize, len(ciphertext))
	}
	p := getStateParams().secondaryCipher
	prev := p.iv[:]
	out := make([]byte, windowsSecondarySize)
	for off := 0; off < windowsSecondarySize; off += 16 {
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

func mixWindowsKeyState(state []byte) ([]byte, error) {
	if len(state) != windowsSecondarySize {
		return nil, fmt.Errorf("auth: expected %d-byte windows state, got %d", windowsSecondarySize, len(state))
	}
	val := make([]byte, windowsSecondarySize)
	for i, b := range state {
		val[i] = b ^ 5
	}
	feedback := val[207] + val[147] + val[8] + val[123]
	val[31] -= feedback
	for _, dst := range windowsGSAMixPositions {
		cur := val[dst]
		switch feedback & 7 {
		case 3:
			cur -= feedback
		case 5:
			cur += feedback
		case 6, 7:
			cur ^= feedback
		}
		val[dst] = cur
		feedback = (feedback ^ cur) + 0x6E
	}
	for i := range val {
		val[i] ^= 5
	}
	return val, nil
}

func decodeWindowsFinalRoundKey(mixedState []byte) ([]byte, error) {
	if len(mixedState) != windowsSecondarySize {
		return nil, fmt.Errorf("auth: expected %d-byte mixed windows state, got %d", windowsSecondarySize, len(mixedState))
	}
	mk := getStateParams().mixedKey
	rk := make([]byte, 16)
	for i := 0; i < 16; i++ {
		src := mk.sources[i]
		if int(src[0]) >= windowsSecondarySize || int(src[1]) >= windowsSecondarySize || int(src[2]) >= windowsSecondarySize {
			return nil, errors.New("auth: windows key source exceeds 208-byte state")
		}
		mapped := mixedState[src[1]] ^ mixedState[src[2]]
		rk[i] = mk.offsets[i] ^ mixedState[src[0]] ^ applyLinear(mk.mappedSources[:], mapped)
	}
	return rk, nil
}

// decodeWindowsDeviceKey recovers the 16-byte AES-128 OTP device key from a
// 208-byte Windows GrandSlam secondary block.
func decodeWindowsDeviceKey(opaqueState []byte) ([]byte, error) {
	decoded, err := decodeWindowsSecondary(opaqueState)
	if err != nil {
		return nil, err
	}
	mixed, err := mixWindowsKeyState(decoded)
	if err != nil {
		return nil, err
	}
	rk, err := decodeWindowsFinalRoundKey(mixed)
	if err != nil {
		return nil, err
	}
	return recoverAES128Key(rk)
}

func windowsGSAHashRound(st [8]uint32, msg, constant uint32) [8]uint32 {
	a, b, c, d, e, f, g, h := st[0], st[1], st[2], st[3], st[4], st[5], st[6], st[7]
	sigmaA := rotr32(a, 2) + rotr32(a, 13) - rotr32(a, 22)
	mixedABC := (a ^ b) - (a ^ c) - b - c
	sigmaE := (rotr32(e, 6) - rotr32(e, 11)) ^ rotr32(e, 25)
	mixedEFG := (((f + e) ^ e ^ g) + g)
	first := (h + sigmaE - mixedEFG + constant) ^ msg
	second := sigmaA ^ mixedABC
	return [8]uint32{first + second, a, b, c, d + first, e, f, g}
}

func windowsGSAHashScheduleWord(oldest, prev15, prev7, prev2 uint32) uint32 {
	first := rotr32(prev15, 7) - rotr32(prev15, 18) - (prev15 >> 3)
	second := (rotr32(prev2, 17) ^ rotr32(prev2, 19)) + (prev2 >> 10)
	return (first - second - prev7) ^ oldest
}

func windowsGSAHashCompress(initSt [8]uint32, block []byte) [8]uint32 {
	var words [64]uint32
	for i := 0; i < 16; i++ {
		words[i] = binary.BigEndian.Uint32(block[i*4 : i*4+4])
	}
	for i := 16; i < 64; i++ {
		words[i] = windowsGSAHashScheduleWord(words[i-16], words[i-15], words[i-7], words[i-2])
	}
	st := initSt
	for i := 0; i < 64; i++ {
		st = windowsGSAHashRound(st, words[i], windowsGSAHashRoundConsts[i])
	}
	return [8]uint32{
		st[0] - initSt[0],
		st[1] + initSt[1],
		st[2] ^ initSt[2],
		st[3] ^ initSt[3],
		st[4] - initSt[4],
		st[5] - initSt[5],
		st[6] - initSt[6],
		st[7] + initSt[7],
	}
}

func windowsGSAHash(message []byte) [32]byte {
	st := windowsGSAHashInitial
	complete := len(message) - len(message)%64
	for off := 0; off < complete; off += 64 {
		st = windowsGSAHashCompress(st, message[off:off+64])
	}
	rem := len(message) - complete
	padded := 64
	if rem >= 56 {
		padded = 128
	}
	var tail [128]byte
	copy(tail[:rem], message[complete:])
	tail[rem] = 0x80
	binary.BigEndian.PutUint64(tail[padded-8:padded], uint64(len(message))*8)
	for off := 0; off < padded; off += 64 {
		st = windowsGSAHashCompress(st, tail[off:off+64])
	}
	var out [32]byte
	for i, w := range st {
		binary.BigEndian.PutUint32(out[i*4:i*4+4], w)
	}
	return out
}

func generateWindowsOTP(seed []byte, counter uint32, deviceKey []byte) ([]byte, error) {
	seedHash := windowsGSAHash(seed)
	exp := expandArithmeticDigest(seedHash[:])
	cnt := storeCounterMessage(seed, counter)
	hashes := [3][32]byte{
		seedHash,
		windowsGSAHash(exp[:]),
		windowsGSAHash(cnt[:]),
	}
	return computeOTPMAC(hashes, deviceKey)
}

// WindowsMachineGUID generates a 7-segment uppercase hex Windows machine GUID
// matching AuthKitWin layout (e.g. "AABBCCDD.11223344..."). If seed is nil,
// random bytes are used; otherwise SHA-256(seed)[:28] is used deterministically.
func windowsMachineGUID(seed []byte) (string, error) {
	var raw [28]byte
	if seed == nil {
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
	} else {
		sum := sha256.Sum256(seed)
		copy(raw[:], sum[:28])
	}
	parts := make([]string, 7)
	for i := 0; i < 7; i++ {
		parts[i] = strings.ToUpper(hex.EncodeToString(raw[i*4 : i*4+4]))
	}
	return strings.Join(parts, "."), nil
}
