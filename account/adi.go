package account

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	ProfileStore     uint64 = 0xFFFFFFFFFFFFFFFF
	ProfileGrandSlam uint64 = 0xFFFFFFFFFFFFFFFE
)

var (
	counterModuli = xorshiftDecode32([]uint32{0xBFD6E222, 0xAB5D4239, 0x854D91DA, 0xBDB8F5EE}, 0x3C0D2741)
	storeWordMask = xorshiftDecode8([]byte{0x7E, 0x20, 0xB9, 0x8B}, 0xC84575C4)
)

// StateBody holds the ADI profile state persisted inside Hiro device.json.
type StateBody struct {
	Profile       uint64
	ProfileData   []byte
	Secondary     []byte
	EncryptedSeed []byte
	ExtraData     []byte
	Option        *int
}

// adiProfileID marshals as a JSON uint64 (matching Hiro's device.json) while
// accepting both JSON integers and hex/decimal strings (e.g. "0xffffffffffffffff"
// from JS runtimes where uint64 max exceeds Number.MAX_SAFE_INTEGER).
type adiProfileID uint64

func (p adiProfileID) MarshalJSON() ([]byte, error) {
	return strconv.AppendUint(nil, uint64(p), 10), nil
}

func (p *adiProfileID) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = 0
		return nil
	}
	if trimmed[0] == '"' {
		var raw string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			*p = 0
			return nil
		}
		v, err := strconv.ParseUint(raw, 0, 64)
		if err != nil {
			return fmt.Errorf("auth: invalid ADI profile %q: %w", raw, err)
		}
		*p = adiProfileID(v)
		return nil
	}
	v, err := strconv.ParseUint(string(trimmed), 10, 64)
	if err != nil {
		return fmt.Errorf("auth: invalid ADI profile %s: %w", string(trimmed), err)
	}
	*p = adiProfileID(v)
	return nil
}

// stateBodyJSON is the JSON representation compatible with Hiro's device.json.
type stateBodyJSON struct {
	Profile       adiProfileID `json:"profile"`
	ProfileData   string       `json:"profile_data"`
	Secondary     string       `json:"secondary"`
	EncryptedSeed string       `json:"encrypted_seed"`
	ExtraData     string       `json:"extra_data"`
	Option        *int         `json:"option"`
}

// Validate verifies StateBody invariants.
func (s StateBody) Validate() error {
	switch s.Profile {
	case ProfileStore:
		if len(s.Secondary) != 272 {
			return fmt.Errorf("auth: store profile requires 272-byte secondary, got %d", len(s.Secondary))
		}
	case ProfileGrandSlam:
		if len(s.Secondary) != 208 && len(s.Secondary) != 384 && len(s.Secondary) != 400 {
			return fmt.Errorf("auth: grandslam profile requires 208, 384, or 400-byte secondary, got %d", len(s.Secondary))
		}
	default:
		return fmt.Errorf("auth: unsupported ADI profile 0x%x", s.Profile)
	}
	if len(s.ProfileData) != 60 {
		return fmt.Errorf("auth: profile_data must be 60 bytes, got %d", len(s.ProfileData))
	}
	if len(s.EncryptedSeed) != 32 {
		return fmt.Errorf("auth: encrypted_seed must be 32 bytes, got %d", len(s.EncryptedSeed))
	}
	if len(s.ExtraData) != 8 {
		return fmt.Errorf("auth: extra_data must be 8 bytes, got %d", len(s.ExtraData))
	}
	return nil
}

// ToJSON converts StateBody to its Hiro-compatible JSON struct.
func (s StateBody) ToJSON() stateBodyJSON {
	return stateBodyJSON{
		Profile:       adiProfileID(s.Profile),
		ProfileData:   hex.EncodeToString(s.ProfileData),
		Secondary:     hex.EncodeToString(s.Secondary),
		EncryptedSeed: hex.EncodeToString(s.EncryptedSeed),
		ExtraData:     hex.EncodeToString(s.ExtraData),
		Option:        s.Option,
	}
}

// stateBodyFromJSON parses a Hiro-compatible stateBodyJSON.
func stateBodyFromJSON(j stateBodyJSON) (StateBody, error) {
	pd, err := hex.DecodeString(j.ProfileData)
	if err != nil {
		return StateBody{}, fmt.Errorf("auth: decode profile_data: %w", err)
	}
	sec, err := hex.DecodeString(j.Secondary)
	if err != nil {
		return StateBody{}, fmt.Errorf("auth: decode secondary: %w", err)
	}
	seed, err := hex.DecodeString(j.EncryptedSeed)
	if err != nil {
		return StateBody{}, fmt.Errorf("auth: decode encrypted_seed: %w", err)
	}
	extra, err := hex.DecodeString(j.ExtraData)
	if err != nil {
		return StateBody{}, fmt.Errorf("auth: decode extra_data: %w", err)
	}
	sb := StateBody{
		Profile:       uint64(j.Profile),
		ProfileData:   pd,
		Secondary:     sec,
		EncryptedSeed: seed,
		ExtraData:     extra,
		Option:        j.Option,
	}
	if err := sb.Validate(); err != nil {
		return StateBody{}, err
	}
	return sb, nil
}

// Seed decrypts the 32-byte ADI seed from EncryptedSeed.
func (s StateBody) Seed() ([]byte, error) {
	p := getStateParams().seedCipher
	return decodeStateSeed(s.EncryptedSeed, p.key[:], p.iv[:])
}

// decodeStateSeed decrypts a 32-byte encrypted ADI seed using CBC-style block decrypt.
func decodeStateSeed(ciphertext, key, iv []byte) ([]byte, error) {
	if len(ciphertext) != 32 {
		return nil, fmt.Errorf("auth: encrypted seed must be 32 bytes, got %d", len(ciphertext))
	}
	prev := append([]byte(nil), iv...)
	out := make([]byte, 32)
	for off := 0; off < 32; off += 16 {
		blk := ciphertext[off : off+16]
		pt, err := aesBlockDecrypt(key, blk)
		if err != nil {
			return nil, err
		}
		for i := 0; i < 16; i++ {
			out[off+i] = pt[i] ^ prev[i]
		}
		prev = blk
	}
	return out, nil
}

// ---- Common OTP helpers ----

func expandArithmeticDigest(digest []byte) [64]byte {
	var out [64]byte
	n := len(digest)
	for i := 0; i < 64; i++ {
		left := (5*i + 7) % n
		right := (5*i*i + 9) % n
		out[i] = digest[left] ^ (digest[right] + 42)
	}
	return out
}

func storeCounterMessage(seed []byte, counter uint32) [55]byte {
	var msg [55]byte
	for i, mod := range counterModuli {
		rem := counter % mod
		msg[i*2] = byte(rem >> 8)
		msg[i*2+1] = byte(rem)
	}
	rolling := uint32(0x6B532D89)
	for i := 0; i < len(seed)*3; i++ {
		dst := (i + 7) % 55
		mixed := byte((rolling^0x1A)&0xFF) + seed[(i*2+1)%len(seed)]
		msg[dst] ^= mixed
		rolling ^= uint32(msg[dst]) * 0x5D809044
	}
	return msg
}

func computeOTPMAC(hashes [3][32]byte, deviceKey []byte) ([]byte, error) {
	if len(deviceKey) != 16 {
		return nil, errors.New("auth: device key must be 16 bytes")
	}
	state := make([]byte, 16)
	for _, digest := range hashes {
		for off := 0; off < 32; off += 16 {
			for i := 0; i < 16; i++ {
				state[i] ^= digest[off+i]
			}
			enc, err := aesBlockEncrypt(deviceKey, state)
			if err != nil {
				return nil, err
			}
			state = enc
		}
	}
	return state, nil
}

// timeCounter returns the 30-second OTP counter for unixSeconds.
func timeCounter(unixSeconds int64) (uint32, error) {
	if unixSeconds < 0 || uint64(unixSeconds/30) > 0xFFFFFFFF {
		return 0, errors.New("auth: time outside OTP counter range")
	}
	return uint32(unixSeconds / 30), nil
}

// storeOTPHeader encodes a 16-byte Store OTP payload into the X-Apple-AMD header value.
func storeOTPHeader(payload []byte) string {
	return encodeOTPHeader(payload, false, 1)
}

// encodeOTPHeader wraps a 16-byte OTP payload into a Store (X-Apple-AMD) or
// GrandSlam (X-Apple-I-MD) base64 header envelope.
func encodeOTPHeader(payload []byte, grandslam bool, platform byte) string {
	ver := byte(4)
	capLen := 24
	if grandslam {
		ver = 5
		capLen = 28
	}
	buf := make([]byte, 0, capLen)
	buf = append(buf, 0, 0, 0, ver, 0, 0, 0, 16)
	buf = append(buf, payload...)
	if grandslam {
		buf = append(buf, 0, 0, 0, platform)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// machineIDHeader encodes profile_data into the X-Apple-AMD-M header value.
func machineIDHeader(machineID []byte) string {
	return base64.StdEncoding.EncodeToString(machineID)
}

// ---- Store profile (272-byte secondary) + arithmetic_hash ----

func arithmeticHashRound(st [8]uint32, msg, constant uint32) [8]uint32 {
	a, b, c, d, e, f, g, h := st[0], st[1], st[2], st[3], st[4], st[5], st[6], st[7]
	first := h + rotr32(e, 25) + (rotr32(e, 6) ^ rotr32(e, 11)) + 2*g + e + (f ^ e) + msg + constant
	second := c - a - (a ^ c) + 2*b + rotr32(a, 2) - rotr32(a, 13) - rotr32(a, 22)
	return [8]uint32{first + second, a, b, c, d + first, e, f, g}
}

func arithmeticHashCompress(initSt [8]uint32, block []byte) [8]uint32 {
	var words [64]uint32
	for i := 0; i < 16; i++ {
		words[i] = binary.BigEndian.Uint32(block[i*4 : i*4+4])
	}
	for i := 16; i < 64; i++ {
		fifteen := words[i-15]
		two := words[i-2]
		first := rotr32(fifteen, 7) + rotr32(fifteen, 18) - (fifteen >> 3)
		second := rotr32(two, 17) - rotr32(two, 19) - (two >> 10)
		words[i] = words[i-7] - words[i-16] + (first ^ second)
	}
	st := initSt
	for i := 0; i < 64; i++ {
		st = arithmeticHashRound(st, words[i], adiArithHashRoundConsts[i])
	}
	return [8]uint32{
		st[0] - initSt[0],
		st[1] - initSt[1],
		st[2] - initSt[2],
		st[3] + initSt[3],
		st[4] - initSt[4],
		st[5] + initSt[5],
		st[6] ^ initSt[6],
		st[7] ^ initSt[7],
	}
}

// arithmeticHash computes the 32-byte Store arithmetic_hash digest.
func arithmeticHash(message []byte) [32]byte {
	st := adiArithHashInitial
	complete := len(message) - len(message)%64
	for off := 0; off < complete; off += 64 {
		st = arithmeticHashCompress(st, message[off:off+64])
	}
	var tail [128]byte
	rem := len(message) - complete
	copy(tail[:rem], message[complete:])
	tail[rem] = 0x80
	padded := 64
	if rem >= 56 {
		padded = 128
	}
	binary.BigEndian.PutUint64(tail[padded-8:padded], uint64(len(message))*8)
	for off := 0; off < padded; off += 64 {
		st = arithmeticHashCompress(st, tail[off:off+64])
	}
	var out [32]byte
	for i, w := range st {
		binary.BigEndian.PutUint32(out[i*4:i*4+4], w)
	}
	return out
}

// decodeStoreSecondary decrypts the 272-byte store secondary block.
func decodeStoreSecondary(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext)%16 != 0 {
		return nil, errors.New("auth: store secondary must be complete AES blocks")
	}
	p := getStoreParams().secondaryCipher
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
			out[off+(i^3)] = p.apply(i, val)
		}
		prev = blk
	}
	return out, nil
}

// decodeStoreDeviceKey derives the 16-byte AES device key from a decoded 272-byte store secondary block.
func decodeStoreDeviceKey(decodedSecondary []byte) ([]byte, error) {
	if len(decodedSecondary) != 272 {
		return nil, fmt.Errorf("auth: expected 272-byte store secondary, got %d", len(decodedSecondary))
	}
	params := decodedSecondary[208:272]
	var bases [8][8]byte
	for idx, mc := range storeMatrixCodecs {
		basis := mc.basisOffset
		for _, col := range mc.columns {
			img := applyLinear(col.columnMap[:], params[col.sourceByte])
			for bit := uint(0); bit < 8; bit++ {
				if (col.rowMask>>bit)&1 != 0 {
					basis[bit] ^= img
				}
			}
		}
		bases[idx] = basis
	}
	var finalRK [16]byte
	for i := 0; i < 16; i++ {
		pos := 160 + i
		encoded := decodedSecondary[pos] ^
			decodedSecondary[176+pos%32] ^
			storeWordMask[i%4] ^
			adiEncodedKeyOffsets[i]
		inter := applyLinear(bases[i%4][:], encoded)
		finalRK[i^3] = applyLinear(storeKeyOutputMaps[8*(i%4):8*(i%4)+8], inter) ^ adiDecodedKeyOffsets[i]
	}
	return recoverAES128Key(finalRK[:])
}

// generateStoreOTP computes the 16-byte Store OTP payload.
func generateStoreOTP(seed []byte, counter uint32, deviceKey []byte) ([]byte, error) {
	seedHash := arithmeticHash(seed)
	exp := expandArithmeticDigest(seedHash[:])
	cnt := storeCounterMessage(seed, counter)
	hashes := [3][32]byte{
		seedHash,
		arithmeticHash(exp[:]),
		arithmeticHash(cnt[:]),
	}
	return computeOTPMAC(hashes, deviceKey)
}
